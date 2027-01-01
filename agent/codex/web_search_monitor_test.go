package codex

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMonitorSearchProviderChain(t *testing.T) {
	s := webSearchTestSession(t)
	s.runtime.Scene = "competitor_deep_research"
	writeWebSearchConfig(t, "DEEPSEEK_API_KEY=control\nSEARCH_PROVIDERS_COMPETITOR_MONITOR=serper-direct,perplexity-fast\nSERPER_API_KEY=short\nPERPLEXITY_API_KEY=fast\nSEARCH_PRICE_USD_SERPER_DIRECT=0.001\nSEARCH_PRICE_USD_PERPLEXITY_FAST=0.001")
	old := http.DefaultClient
	defer func() { http.DefaultClient = old }()
	var calls []string
	http.DefaultClient = &http.Client{Transport: trialTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Host)
		var args map[string]any
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
			t.Fatal(err)
		}
		var data string
		switch r.URL.Host {
		case "google.serper.dev":
			if r.Header.Get("X-API-KEY") != "short" || args["q"] != "Acme release" {
				t.Fatal("incorrect key or query")
			}
			data = `{"organic":[],"credits":1}`
		case "api.perplexity.ai":
			if r.Header.Get("Authorization") != "Bearer fast" || args["query"] != "Acme release" || args["search_type"] != "fast" {
				t.Fatal("incorrect request")
			}
			data = `{"results":[{"url":"https://example.org/news","title":"News"}]}`
		default:
			t.Fatalf("unexpected host %q", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{}}, nil
	})}
	got := s.brokerWebSearchBatch("Acme release", 10)
	receipts := drainUsageReceipts(s)
	if len(calls) != 2 || got.Provider != "perplexity-fast" || len(got.Results) != 1 || len(receipts) != 2 || receipts[0]["status"] != "EMPTY" || receipts[0]["cost_usd"] != 0.001 || receipts[1]["status"] != "SUCCEEDED" {
		t.Fatalf("got=%+v calls=%v receipts=%+v", got, calls, receipts)
	}
	s.runtime.Scene = "industry_news"
	config, err := loadWebSearchConfig()
	if err != nil || strings.Join(config.chain(s.webSearchScenario(false)), ",") != "deepseek" {
		t.Fatal("monitor settings affected other tasks")
	}
}

func TestMonitorSearchInheritsExistingRoute(t *testing.T) {
	s := webSearchTestSession(t)
	s.runtime.Scene = "competitor_deep_research"
	writeWebSearchConfig(t, "SEARCH_PROVIDERS_CONVERSATION=brave,deepseek\nPERPLEXITY_API_KEY=unused")
	cfg, err := loadWebSearchConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.chain(s.webSearchScenario(false)), ","); got != "brave,deepseek" {
		t.Fatalf("inherited route = %q", got)
	}
}

func TestWatchIdentityAndVisibility(t *testing.T) {
	w := watchComparison{Domains: []string{"example.org"}}
	for _, tc := range []struct {
		q, u string
		gap  bool
	}{
		{"example.org Demo", "https://example.org.evil.org/event", true},
		{"example.org Demo", "https://example.org/", true},
		{"example.org Demo", "https://news.example.org/a", false},
		{"site:x.com/demo/status/ from:demo", "https://x.com/demolition/status/42", true},
		{"site:x.com/demo/status/ from:demo", "https://x.com/Demo/status/42", false},
		{"site:youtube.com Demo", "https://youtube.com/@demo", true},
		{"site:youtube.com Demo", "https://youtube.com/shorts/new", false},
		{"unrelated", "https://example.net/a", false},
	} {
		if got := w.gap(tc.q, []webSearchItem{{URL: tc.u}}); got != tc.gap {
			t.Errorf("gap for %s %s: %t", tc.q, tc.u, got)
		}
	}
	a := webSearchItem{URL: "https://example.org/a", Title: "A"}
	b := webSearchItem{URL: "https://example.org/b", Title: "B"}
	c := webSearchItem{URL: "https://example.org/c", Title: "C"}
	got := watchMerge([]webSearchItem{a, b}, []webSearchItem{c, a}, 2)
	if len(got) != 2 || got[0].URL != a.URL || got[1].URL != c.URL {
		t.Fatal(got)
	}
	if len(watchMerge([]webSearchItem{a, b}, []webSearchItem{a, c}, 10)) != 3 {
		t.Fatal("duplicates")
	}
	at := time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)
	if watchWindow(at) || !watchWindow(at.Add(-time.Second)) || watchWindow(at.Add(-25*time.Hour)) {
		t.Fatal("invalid enrollment period")
	}
}
