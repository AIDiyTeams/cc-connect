package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Hosted renders reuse the platform's licensed crawler through Portal
// ExternalData, exactly as the tomako_external_data tool does: Portal checks the
// provider contract, reserves and settles the task budget, and writes the usage
// ledger. The bridge holds no crawler credentials and adds no provider client.
const (
	webHostedOperation   = "post_firecrawl_scrape"
	webHostedMaxPriceUSD = 0.02
	webHostedMaxChars    = 400000
	webHostedReadLimit   = 100 // Portal pages text in fixed 12000-character parts; limit must be 1..100
	webHostedContractTTL = 10 * time.Minute
)

// webHostedPage is the input web-read.mjs --hosted-stdin turns into a page.
type webHostedPage struct {
	FinalURL    string `json:"finalUrl"`
	HTTPStatus  int    `json:"httpStatus"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Markdown    string `json:"markdown"`
}

// errHostedSiteRefused marks a crawler answer that refuses the site itself (the
// provider does not serve it at all), as opposed to a page that failed to load
// once. Retrying another address on that site only repeats the refusal.
var errHostedSiteRefused = errors.New("the hosted crawler does not support this site")

// A refused site is remembered for a while on this bridge so that the next
// reads of it (the same Agent trying old., .json or another thread, or another
// conversation) answer at once instead of buying the same refusal again. The
// entry expires so a provider that starts serving the site is noticed.
const (
	webHostedRefusalTTL     = 6 * time.Hour
	webHostedRefusalMaxSite = 512
)

var webHostedRefusedSites = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func webHostedSiteRefused(host string) bool {
	host = strings.ToLower(host)
	webHostedRefusedSites.Lock()
	defer webHostedRefusedSites.Unlock()
	until, ok := webHostedRefusedSites.until[host]
	if ok && time.Now().After(until) {
		delete(webHostedRefusedSites.until, host)
		return false
	}
	return ok
}

func rememberWebHostedRefusal(host string) {
	host = strings.ToLower(host)
	now := time.Now()
	webHostedRefusedSites.Lock()
	defer webHostedRefusedSites.Unlock()
	if len(webHostedRefusedSites.until) >= webHostedRefusalMaxSite {
		for site, until := range webHostedRefusedSites.until {
			if now.After(until) {
				delete(webHostedRefusedSites.until, site)
			}
		}
		if len(webHostedRefusedSites.until) >= webHostedRefusalMaxSite {
			return
		}
	}
	webHostedRefusedSites.until[host] = now.Add(webHostedRefusalTTL)
}

// webHostedRefusal reports whether a failed crawl's provider error refuses the
// site itself. Wallet, rate and engine failures are not about the site.
func webHostedRefusal(providerError json.RawMessage) bool {
	var failure struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(providerError, &failure) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(failure.Code), "forbidden") ||
		strings.Contains(strings.ToLower(failure.Message), "do not support this site")
}

var webHostedContracts = struct {
	sync.Mutex
	revision map[string]string
	at       map[string]time.Time
}{revision: map[string]string{}, at: map[string]time.Time{}}

func (s *appServerSession) hostedRenderCredentials() (string, string, core.SessionRuntime, bool) {
	s.runtimeMu.RLock()
	runtime := s.runtime
	s.runtimeMu.RUnlock()
	if runtime.ToolProfile == core.ToolProfilePublicResearch && !runtime.ResearchExternalData {
		return "", "", runtime, false
	}
	token := strings.TrimSpace(runtime.MachineCapabilityToken)
	if token == "" {
		token = strings.TrimSpace(runtime.ImageCapabilityToken)
	}
	origin := strings.TrimRight(envValue(core.MergeEnv(os.Environ(), s.extraEnv), "SKILL_RESULT_API_URL"), "/")
	if origin == "" {
		origin = "https://tomako.ai"
	}
	ok := token != "" && externalDataTrustedOrigins[origin] &&
		taskRuntimeIDPattern.MatchString(runtime.WorkspaceID) && taskRuntimeIDPattern.MatchString(runtime.BrandID)
	return origin, token, runtime, ok
}

func (s *appServerSession) hostedRenderAvailable() bool {
	_, _, _, ok := s.hostedRenderCredentials()
	return ok
}

func webHostedArguments(address string) map[string]any {
	return map[string]any{"body": map[string]any{
		"url": address, "formats": []any{"markdown"}, "onlyCleanContent": false, "proxy": "basic",
	}}
}

// renderHosted renders one public https page with the hosted crawler.
func (s *appServerSession) renderHosted(address string) (webHostedPage, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || strings.HasSuffix(strings.ToLower(parsed.Path), ".pdf") {
		return webHostedPage{}, errors.New("the hosted crawler reads https HTML pages only")
	}
	origin, token, runtime, ok := s.hostedRenderCredentials()
	if !ok {
		return webHostedPage{}, errors.New("no hosted crawler for this task")
	}
	if webHostedSiteRefused(parsed.Hostname()) {
		return webHostedPage{}, errHostedSiteRefused
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, webHostedRenderBudget)
	defer cancel()
	call := func(arguments map[string]any) (json.RawMessage, error) {
		request, err := buildExternalDataRequest(origin, runtime, arguments)
		if err != nil {
			return nil, err
		}
		return doExternalDataRequest(ctx, request, token, runtime)
	}

	began := time.Now()
	var receipt struct {
		ResultID      string          `json:"resultId"`
		Status        string          `json:"status"`
		ActualCostUSD json.Number     `json:"actualCostUsd"`
		ProviderError json.RawMessage `json:"providerError"`
	}
	for attempt := 0; attempt < 2; attempt++ {
		revision, err := webHostedContract(origin, address, attempt > 0, call)
		if err != nil {
			return webHostedPage{}, err
		}
		sum := sha256.Sum256([]byte(strings.Join([]string{runtime.WorkspaceID, runtime.BrandID, runtime.TaskID, address, revision,
			fmt.Sprint(time.Now().Unix() / int64(webHostedContractTTL/time.Second))}, "\n")))
		data, err := call(map[string]any{"action": "execute", "operationId": webHostedOperation,
			"requestId": "tomako-web-read-" + hex.EncodeToString(sum[:])[:40], "contractRevision": revision,
			"arguments": webHostedArguments(address), "maxPriceUsd": webHostedMaxPriceUSD})
		if err != nil {
			if attempt == 0 && strings.Contains(err.Error(), "HTTP 400") {
				continue // usually a changed contract revision; describe again once
			}
			return webHostedPage{}, err
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.UseNumber()
		if err := decoder.Decode(&receipt); err != nil {
			return webHostedPage{}, fmt.Errorf("hosted crawler receipt unreadable: %w", err)
		}
		break
	}
	if receipt.Status == "FAILED" && webHostedRefusal(receipt.ProviderError) {
		rememberWebHostedRefusal(parsed.Hostname())
		return webHostedPage{}, fmt.Errorf("%w: %s", errHostedSiteRefused, limitRunes(string(receipt.ProviderError), 200))
	}
	if receipt.Status != "SUCCEEDED" || !externalDataResultID.MatchString(receipt.ResultID) {
		return webHostedPage{}, fmt.Errorf("hosted crawler status %q %s", receipt.Status, limitRunes(string(receipt.ProviderError), 200))
	}

	page := webHostedPage{FinalURL: address, HTTPStatus: 200}
	markdown, err := webHostedMarkdown(receipt.ResultID, call)
	if err != nil {
		return webHostedPage{}, err
	}
	page.Markdown = markdown
	if data, err := call(map[string]any{"action": "read", "resultId": receipt.ResultID, "pointer": "/data/data/metadata"}); err == nil {
		var envelope struct {
			Data struct {
				StatusCode  json.Number `json:"statusCode"`
				Title       any         `json:"title"`
				Description any         `json:"description"`
				URL         string      `json:"url"`
				SourceURL   string      `json:"sourceURL"`
			} `json:"data"`
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.UseNumber()
		if decoder.Decode(&envelope) == nil {
			meta := envelope.Data
			if code, err := meta.StatusCode.Int64(); err == nil && code > 0 {
				page.HTTPStatus = int(code)
			}
			page.Title, page.Description = webHostedText(meta.Title), webHostedText(meta.Description)
			if final, err := url.Parse(meta.URL); err == nil && final.Scheme == "https" && isPublicHostname(final.Hostname()) {
				page.FinalURL = final.String()
			}
		}
	}
	slog.Info("codex web reader: hosted render", "host", parsed.Hostname(), "operation", webHostedOperation,
		"costUsd", receipt.ActualCostUSD.String(), "elapsedMs", time.Since(began).Milliseconds(),
		"chars", len(page.Markdown), "resultId", receipt.ResultID, "task", runtime.TaskID)
	return page, nil
}

// webHostedContract returns the operation's current contract revision, cached
// per Portal origin; refresh describes it again.
func webHostedContract(origin, address string, refresh bool, call func(map[string]any) (json.RawMessage, error)) (string, error) {
	webHostedContracts.Lock()
	revision, at := webHostedContracts.revision[origin], webHostedContracts.at[origin]
	webHostedContracts.Unlock()
	if !refresh && revision != "" && time.Since(at) < webHostedContractTTL {
		return revision, nil
	}
	data, err := call(map[string]any{"action": "describe", "operationId": webHostedOperation, "view": "compact",
		"arguments": webHostedArguments(address)})
	if err != nil {
		return "", err
	}
	var contract struct {
		ContractRevision   string `json:"contractRevision"`
		ExecutionSupported *bool  `json:"execution_supported"`
	}
	if json.Unmarshal(data, &contract) != nil || contract.ContractRevision == "" ||
		(contract.ExecutionSupported != nil && !*contract.ExecutionSupported) {
		return "", errors.New("hosted crawler contract unavailable")
	}
	webHostedContracts.Lock()
	webHostedContracts.revision[origin], webHostedContracts.at[origin] = contract.ContractRevision, time.Now()
	webHostedContracts.Unlock()
	return contract.ContractRevision, nil
}

func webHostedMarkdown(resultID string, call func(map[string]any) (json.RawMessage, error)) (string, error) {
	var text strings.Builder
	for _, pointer := range []string{"/data/data/markdown", "/data/markdown"} {
		offset := 0
		for text.Len() < webHostedMaxChars {
			data, err := call(map[string]any{"action": "read", "resultId": resultID, "pointer": pointer,
				"offset": float64(offset), "limit": float64(webHostedReadLimit)})
			if err != nil {
				break
			}
			var part struct {
				Data       *string `json:"data"`
				NextOffset *int    `json:"nextOffset"`
				HasMore    bool    `json:"hasMore"`
			}
			if json.Unmarshal(data, &part) != nil || part.Data == nil {
				break
			}
			text.WriteString(*part.Data)
			if !part.HasMore || part.NextOffset == nil || *part.NextOffset <= offset {
				return text.String(), nil
			}
			offset = *part.NextOffset
		}
		if text.Len() > 0 {
			return text.String(), nil
		}
	}
	return "", errors.New("hosted crawler returned no page text")
}

func webHostedText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		if len(typed) > 0 {
			if first, ok := typed[0].(string); ok {
				return first
			}
		}
	}
	return ""
}
