package codex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
)

// Test-only enrollment is outside the tool and task inputs. The ordinary
// monitor has neither provider credentials here nor a standing override.
const watchDir = "/run/tomako-watch-270101/"

type watchComparison struct {
	Arm     string
	Domains []string
	trial   firstVisitTrial
}

func watchWindow(now time.Time) bool {
	return now.UTC().Format("2006-01-02T15") >= "2026-12-31T16" && now.UTC().Format("2006-01-02T15") < "2027-01-01T16"
}
func (s *appServerSession) watchRun(entry string, supplement bool) *watchComparison {
	if entry != webSearchEntryBroker || supplement || os.Getenv("TOMAKO_ENV_NAMESPACE") != "test" || !watchWindow(time.Now()) {
		return nil
	}
	s.runtimeMu.RLock()
	r := s.runtime
	s.runtimeMu.RUnlock()
	if r.Scene != "competitor_deep_research" || r.TaskID == "" || r.WorkspaceID == "" || r.BrandID == "" {
		return nil
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(r.WorkspaceID+"|"+r.BrandID)))
	b, err := os.ReadFile(watchDir + digest + ".json")
	var w watchComparison
	if err != nil || json.Unmarshal(b, &w) != nil || len(w.Domains) != 6 || (w.Arm != "d" && w.Arm != "f" && w.Arm != "s") {
		return nil
	}
	w.trial = firstVisitTrial{scope: digest, runtime: r}
	return &w
}

// The initial probes have a structured site target. Open probes bind the
// public domain as a separate token. Look for a detail URL in the first
// three results, not an arbitrary namesake or the publisher's front page.
func (w *watchComparison) gap(q string, items []webSearchItem) bool {
	words := strings.Fields(strings.ToLower(q))
	if len(words) == 0 {
		return false
	}
	host, path := "", ""
	if strings.HasPrefix(words[0], "site:") {
		site := strings.TrimPrefix(words[0], "site:")
		host, path, _ = strings.Cut(site, "/")
	} else {
		for _, d := range w.Domains {
			if words[0] == d {
				host = d
				break
			}
		}
	}
	if host == "" {
		return false
	}
	for _, item := range items[:min(3, len(items))] {
		u, e := url.Parse(item.URL)
		if e != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
			continue
		}
		h, p := strings.ToLower(u.Hostname()), strings.TrimPrefix(strings.ToLower(u.Path), "/")
		if h != host && !strings.HasSuffix(h, "."+host) {
			continue
		}
		if !strings.HasPrefix(p, path) || strings.Trim(p, "/") == strings.Trim(path, "/") {
			continue
		}
		if host == "youtube.com" && !(p == "watch" && u.Query().Get("v") != "" || strings.HasPrefix(p, "shorts/")) {
			continue
		}
		return false
	}
	return true
}

func watchDigests(task, search, engine string, items []webSearchItem) {
	var digests []string
	for _, v := range items {
		digests = append(digests, fmt.Sprintf("%x", sha256.Sum256([]byte(trialURL(v.URL)))))
	}
	slog.Info("watch comparison links", "task", task, "search", search, "engine", engine, "urls", strings.Join(digests, ","))
}
func watchMerge(primary, extra []webSearchItem, limit int) []webSearchItem {
	var ordered []webSearchItem
	for i := 0; i < max(len(primary), len(extra)); i++ {
		if i < len(primary) {
			ordered = append(ordered, primary[i])
		}
		if i < len(extra) {
			ordered = append(ordered, extra[i])
		}
	}
	return mergeTrialItems(ordered, nil, limit)
}
func (s *appServerSession) watchSupplement(w *watchComparison, orig webSearchAttemptRecord, primary *webSearchResponse, limit int) *webSearchResponse {
	items := []webSearchItem(nil)
	if primary != nil {
		items = primary.Items
	}
	task := w.trial.runtime.TaskID
	watchDigests(task, orig.searchID, orig.provider, items)
	if w.Arm == "d" || !watchWindow(time.Now()) || !w.gap(orig.query, items) {
		return primary
	}
	rec := webSearchAttemptRecord{searchID: orig.searchID, entry: orig.entry, index: 1, scenario: orig.scenario, query: orig.query, occurred: time.Now()}
	ctx, cancel := context.WithTimeout(s.ctx, webSearchAttemptTimeout)
	defer cancel()
	var res *webSearchResponse
	var err error
	price := 0.0
	switch w.Arm {
	case "f":
		rec.provider = trialFast
		key, e := os.ReadFile(watchDir + "fast.key")
		if e != nil || !strings.HasPrefix(string(key), "pplx-") {
			err = attemptError(trialFast, webSearchNotConfigured, 0, "temporary Fast access unavailable")
		} else {
			res, err = officialFastRequest(ctx, orig.query, limit, strings.TrimSpace(string(key)))
			if err == nil {
				price = trialPrice
			}
		}
	case "s":
		// External data ledger owns the charge.
		rec.provider = webSearchProviderAIsa
		res, err = w.trial.serper(ctx, orig.query, limit)
	default:
		return primary
	}
	rec.latency = time.Since(rec.occurred)
	rec.costUSD = &price
	if err != nil {
		rec.status, rec.err = webSearchStatusFailed, classifyAttemptError(rec.provider, err)
	} else {
		rec.results = len(res.Items)
		rec.status = webSearchStatusEmpty
		if rec.results > 0 {
			rec.status = webSearchStatusSucceeded
		}
		watchDigests(task, orig.searchID, rec.provider, res.Items)
	}
	s.recordWebSearchAttempt(rec)
	slog.Info("watch comparison supplement", "task", task, "search", orig.searchID, "engine", rec.provider, "ms", rec.latency.Milliseconds(), "status", string(rec.status), "count", rec.results)
	if err != nil || rec.results == 0 {
		return primary
	}
	if primary == nil || len(items) == 0 {
		return res
	}
	merged := *primary
	merged.Items = watchMerge(items, res.Items, limit)
	watchDigests(task, orig.searchID, "merged", merged.Items)
	return &merged
}
