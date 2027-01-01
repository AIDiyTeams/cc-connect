package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Temporary Test cohort. No global provider, fallback or model changes.
// The scope pins one workspace AND product. Only signed first-visit research
// and discovery turns can use this route. Supplemental tools stay unchanged.
const (
	trialOfficial    = "serper-direct"
	trialOfficialDir = "/run/tomako-serper-e-20261230"
	trialFastDir     = "/run/tomako-fast-d-20261230"
	trialDir         = "/run/tomako-first-abc-20261230"
	trialSerper      = "serper"
	trialFast        = "perplexity-fast"
	trialPrice       = 0.001
	trialLimit       = 375
)

type firstVisitTrial struct {
	scope   string
	primary string
	combine bool
	runtime core.SessionRuntime
}

func trialGroup(namespace, scope string, now time.Time) (string, bool) {
	if namespace != "test" || !now.Before(time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)) {
		return "", false
	}
	switch scope {
	case "e9570ad5b90ca1853e40542e196e43c3b158503b7b8e3dc8bf94c8fec7aef1ac", "decf015275f4c4f11b9e45dde6c9b463cb369dc83ca6df37817876f6ea9a8f94":
		return trialOfficial, false
	case "187448c4d49a543c7a6764bdf67cb8c58e63da74cadfaf9de667c4058b6cb9b6", "2174cbe09c9a6372646b587b84cb1e733317a66807e0fa1bda72f4a692780cbb":
		return trialFast, false
	case "014a0d809ad6e1f2fcbacbe4179b3a80b4f1caf90caf068650029ba3c31e68dc", "42b1fe5604c430a15a945692b1d1b92a9a95b51a593da67dbf97aaebaef8eac9":
		return trialSerper, false
	case "d5d81b90b5f07cbf39a493f52910cc9aaacc74c6dc819abfa58c1e0a7bcceeff", "f536a19b8446d09b60c47cb1a718482b5be200c25a965d4fbbdcfe8a5d69f464":
		return trialSerper, true
	}
	return "", false
}

func (s *appServerSession) firstVisitTrial(supplement bool) *firstVisitTrial {
	if supplement || os.Getenv("TOMAKO_ENV_NAMESPACE") != "test" {
		return nil
	}
	s.runtimeMu.RLock()
	r := s.runtime
	s.runtimeMu.RUnlock()
	if r.TaskID == "" || !(r.Scene == competitorDiscoveryScene || (r.FirstVisitSearch && r.ToolProfile == core.ToolProfilePublicResearch)) {
		return nil
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(r.WorkspaceID+"|"+r.BrandID)))
	primary, both := trialGroup("test", scope, time.Now())
	if primary == "" {
		return nil
	}
	return &firstVisitTrial{scope: scope, primary: primary, combine: both, runtime: r}
}

func (t *firstVisitTrial) directory() string {
	if t.primary == trialOfficial {
		return trialOfficialDir
	}
	if t.primary == trialFast {
		return trialFastDir
	}
	return trialDir
}

func (t *firstVisitTrial) allows(provider string, index int) bool {
	return (index == 0 && t.primary == provider) || (index == 1 && t.primary == trialSerper && t.combine && provider == trialFast)
}

// The directory must be provisioned explicitly for this run. Exclusive
// creation prevents overspend across concurrent turns and service restarts.
// Even errors and ambiguous timeouts consume a slot, never refunded.
func reserveTrialAttempt(dir, scope, provider string, limit int) error {
	for i := 0; i < limit; i++ {
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s-%03d", scope, i)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return errors.New("trial search budget unavailable")
		}
		_, err = f.WriteString(provider)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return errors.New("trial reservation could not be recorded")
		}
		return nil
	}
	return errors.New("trial search budget exhausted")
}

// Uses the existing task-bound Tomako external-data client and settlement.
// Never discover a different operation or retry a paid execution.
func (t *firstVisitTrial) serper(parent context.Context, q string, limit int) (*webSearchResponse, error) {
	r := t.runtime
	token := strings.TrimSpace(r.MachineCapabilityToken)
	if token == "" {
		token = strings.TrimSpace(r.ImageCapabilityToken)
	}
	if token == "" {
		return nil, attemptError(trialSerper, webSearchNotConfigured, 0, "missing task capability")
	}
	ctx, cancel := context.WithTimeout(parent, 50*time.Second)
	defer cancel()
	call := func(args map[string]any, dest any) error {
		req, err := buildExternalDataRequest("https://test.tomako.ai", r, args)
		if err != nil {
			return err
		}
		raw, err := doExternalDataRequest(ctx, req, token, r)
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, dest) != nil {
			return fmt.Errorf("unreadable serper %s result", req.Action)
		}
		return nil
	}
	const op = "serper.web-search"
	args := map[string]any{"body": trialSerperBody(q)}
	var quote struct {
		ContractRevision string
		Price            struct {
			Currency string
			Amount   float64 `json:"amount_usd"`
		}
	}
	err := call(map[string]any{"action": "describe", "operationId": op, "arguments": args}, &quote)
	if err != nil {
		return nil, err
	}
	if quote.ContractRevision == "" || quote.Price.Currency != "USD" || quote.Price.Amount <= 0 || quote.Price.Amount > trialPrice {
		return nil, errors.New("serper quote refused")
	}
	id := fmt.Sprintf("trial-serper-%x", sha256.Sum256([]byte(r.TaskID+"\n"+q)))
	var receipt struct{ Status, ResultID string }
	err = call(map[string]any{"action": "execute", "operationId": op, "arguments": args, "requestId": id, "contractRevision": quote.ContractRevision, "maxPriceUsd": trialPrice}, &receipt)
	if err != nil {
		return nil, err
	}
	if receipt.Status != "SUCCEEDED" || receipt.ResultID == "" {
		return nil, fmt.Errorf("serper execution status %s", receipt.Status)
	}
	var page struct {
		Status string
		Data   *[]struct{ Link, Title, Snippet string }
	}
	err = call(map[string]any{"action": "read", "resultId": receipt.ResultID, "pointer": "/data/organic", "limit": float64(10)}, &page)
	if err != nil {
		return nil, err
	}
	if page.Status != "SUCCEEDED" || page.Data == nil {
		return nil, errors.New("serper did not return an organic list")
	}
	return trialSerperResults(*page.Data, limit), nil
}

func trialSerperBody(query string) map[string]any {
	return map[string]any{"q": query, "num": 10, "gl": "us", "hl": "en", "autocorrect": false}
}

func trialSerperResults(items []struct{ Link, Title, Snippet string }, limit int) *webSearchResponse {
	res := &webSearchResponse{}
	for _, item := range items {
		res.Items = append(res.Items, webSearchItem{item.Link, item.Title, item.Snippet})
	}
	res.Items = mergeTrialItems(nil, res.Items, limit)
	return res
}

func (t *firstVisitTrial) officialSerperTrial(parent context.Context, query string, limit int) (*webSearchResponse, error) {
	key, err := os.ReadFile(filepath.Join(t.directory(), "serper"))
	if err != nil || len(bytes.TrimSpace(key)) < 24 {
		return nil, attemptError(trialOfficial, webSearchNotConfigured, 0, "trial access unavailable")
	}
	return officialSerperRequest(parent, query, limit, strings.TrimSpace(string(key)))
}

func officialSerperRequest(parent context.Context, query string, limit int, key string) (*webSearchResponse, error) {
	body, err := json.Marshal(trialSerperBody(query))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, webSearchAttemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://google.serper.dev/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", key)
	req.Header.Set("Content-Type", "application/json")
	raw, status, err := sendWebSearchRequest(ctx, parent, req, trialOfficial)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, httpAttemptError(trialOfficial, status, "official search failed")
	}
	var result struct {
		Organic *[]struct{ Link, Title, Snippet string }
		Credits int
	}
	if json.Unmarshal(raw, &result) != nil || result.Organic == nil || result.Credits != 1 {
		return nil, attemptError(trialOfficial, webSearchUnreadable, status, "unexpected Serper search receipt")
	}
	return trialSerperResults(*result.Organic, limit), nil
}

func (t *firstVisitTrial) fastTrialSearch(parent context.Context, query string, limit int) (*webSearchResponse, error) {
	key, err := os.ReadFile(filepath.Join(t.directory(), "fast"))
	if err != nil || !bytes.HasPrefix(key, []byte("pplx-")) {
		return nil, attemptError(trialFast, webSearchNotConfigured, 0, "temporary Fast access unavailable")
	}
	return officialFastRequest(parent, query, limit, strings.TrimSpace(string(key)))
}

func officialFastRequest(parent context.Context, query string, limit int, key string) (*webSearchResponse, error) {
	body, err := json.Marshal(map[string]any{"query": query, "search_type": "fast", "max_results": 10})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, webSearchAttemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.perplexity.ai/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	raw, status, err := sendWebSearchRequest(ctx, parent, req, trialFast)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, httpAttemptError(trialFast, status, "Fast search failed")
	}
	var out struct {
		Results *[]struct{ URL, Title, Snippet string }
	}
	if json.Unmarshal(raw, &out) != nil || out.Results == nil {
		return nil, attemptError(trialFast, webSearchUnreadable, status, "Fast returned unreadable results")
	}
	res := &webSearchResponse{}
	for _, item := range *out.Results {
		res.Items = append(res.Items, webSearchItem{item.URL, item.Title, item.Snippet})
	}
	res.Items = mergeTrialItems(nil, res.Items, limit)
	return res, nil
}

func trialURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}
func mergeTrialItems(primary, extra []webSearchItem, limit int) []webSearchItem {
	seen := map[string]bool{}
	var merged []webSearchItem
	for _, list := range [][]webSearchItem{primary, extra} {
		for _, item := range list {
			if len(merged) >= limit {
				return merged
			}
			k := trialURL(item.URL)
			if k == "" || seen[k] || strings.TrimSpace(item.Title+item.Description) == "" {
				continue
			}
			seen[k] = true
			merged = append(merged, item)
		}
	}
	return merged
}

func (s *appServerSession) runFirstVisitTrial(t *firstVisitTrial, entry string, scenario webSearchScenario, query string, limit int, key string) (webSearchLookup, error) {
	id := newWebSearchID()
	attempt := func(provider string, index int) (*webSearchResponse, error) {
		active := s.firstVisitTrial(false)
		if active == nil || active.scope != t.scope || active.runtime.TaskID != t.runtime.TaskID || !active.allows(provider, index) {
			return nil, errors.New("trial authority changed")
		}
		if err := s.takeResearchSearch(); err != nil {
			return nil, err
		}
		if err := reserveTrialAttempt(filepath.Join(t.directory(), "attempts"), t.scope, provider, trialLimit); err != nil {
			return nil, err
		}
		rec := webSearchAttemptRecord{searchID: id, entry: entry, scenario: scenario, index: index, provider: provider, query: query, occurred: time.Now()}
		var res *webSearchResponse
		var err error
		if provider == trialSerper {
			res, err = t.serper(s.ctx, query, limit)
			rec.provider = webSearchProviderAIsa
		} else if provider == trialOfficial {
			res, err = t.officialSerperTrial(s.ctx, query, limit)
		} else {
			res, err = t.fastTrialSearch(s.ctx, query, limit)
		}
		rec.latency = time.Since(rec.occurred)
		var digests []string
		if err != nil {
			rec.status = webSearchStatusFailed
			rec.err = classifyAttemptError(provider, err)
			slog.Warn("first-visit trial error", "provider", provider, "category", rec.err.category, "message", limitRunes(rec.err.message, 220))
		} else {
			rec.results = len(res.Items)
			rec.status = webSearchStatusSucceeded
			if rec.results == 0 {
				rec.status = webSearchStatusEmpty
			}
			if provider == trialOfficial {
				// This trial spends one free query per accepted request. No cash charge.
				cost := 0.0
				rec.costUSD = &cost
			} else if provider == trialFast {
				cost := trialPrice
				rec.costUSD = &cost
			}
			for _, v := range res.Items {
				digests = append(digests, fmt.Sprintf("%x", sha256.Sum256([]byte(trialURL(v.URL)))))
			}
		}
		s.recordWebSearchAttempt(rec)
		slog.Info("first-visit trial receipt", "task", t.runtime.TaskID, "search", id, "engine", provider, "status", string(rec.status), "ms", rec.latency.Milliseconds(), "urls", strings.Join(digests, ","))
		return res, err
	}
	res, err := attempt(t.primary, 0)
	if err != nil {
		return webSearchLookup{}, err
	}
	label := t.primary
	if t.combine && len(res.Items) < min(2, limit) {
		extra, err := attempt(trialFast, 1)
		if err != nil && len(res.Items) == 0 {
			return webSearchLookup{}, err
		}
		if err == nil {
			combined := mergeTrialItems(res.Items, extra.Items, limit)
			if len(combined) > len(res.Items) {
				label += "+" + trialFast
			}
			res.Items = combined
		}
	}
	if len(res.Items) == 0 {
		return webSearchLookup{}, nil
	}
	rememberWebSearch(key, webSearchCacheEntry{provider: label, response: *res, at: time.Now()})
	return webSearchLookup{response: res, provider: label}, nil
}
