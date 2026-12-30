package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestFirstVisitTrialBoundary(t *testing.T) {
	now := time.Date(2026, 12, 30, 5, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		scope    string
		combined bool
	}{
		{"014a0d809ad6e1f2fcbacbe4179b3a80b4f1caf90caf068650029ba3c31e68dc", false},
		{"f536a19b8446d09b60c47cb1a718482b5be200c25a965d4fbbdcfe8a5d69f464", true}} {
		if ok, b := trialGroup("test", tc.scope, now); !ok || b != tc.combined {
			t.Fatal("wrong arm")
		}
		if ok, _ := trialGroup("prod", tc.scope, now); ok {
			t.Fatal("not Test")
		}
		if ok, _ := trialGroup("test", tc.scope, now.Add(24*time.Hour)); ok {
			t.Fatal("expired")
		}
		if ok, _ := trialGroup("test", "not-enrolled", now); ok {
			t.Fatal("unrelated task")
		}
	}
	dir := t.TempDir()
	var n atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if reserveTrialAttempt(dir, "one", trialSerper, 8) == nil {
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 8 || reserveTrialAttempt(dir, "one", trialFast, 8) == nil {
		t.Fatal("shared budget exceeded")
	}
	if reserveTrialAttempt(dir, "two", trialFast, 8) != nil {
		t.Fatal("unrelated budget touched")
	}
}

type trialTransport func(*http.Request) (*http.Response, error)

func (f trialTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestFirstVisitTrialProviderContract(t *testing.T) {
	old := externalDataHTTPClient
	defer func() { externalDataHTTPClient = old }()
	calls := 0
	externalDataHTTPClient = &http.Client{Transport: trialTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Host != "test.tomako.ai" || r.Header.Get("X-Tomako-Machine-Capability") != "sample" {
			t.Fatal("scope mismatch")
		}
		var data string
		switch calls {
		case 1:
			if r.URL.Query().Get("operationId") != "serper.web-search" {
				t.Fatal("wrong operation")
			}
			data = `{"contractRevision":"rev","price":{"amount_usd":0.001,"currency":"USD"}}`
		case 2:
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["maxPriceUsd"] != 0.001 || body["contractRevision"] != "rev" || !strings.HasPrefix(body["requestId"].(string), "trial-serper-") {
				t.Fatal("missing cap")
			}
			data = fmt.Sprintf(`{"status":"SUCCEEDED","resultId":"%s"}`, testResultID)
		case 3:
			if r.URL.Query().Get("pointer") != "/data/organic" {
				t.Fatal("pointer")
			}
			data = `{"status":"SUCCEEDED","data":[{"link":"https://a.example","snippet":"ok"},{"link":"https://A.example/#duplicate","title":"repeat"}]}`
		default:
			t.Fatal("unexpected paid attempt")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":` + data + "}"))}, nil
	})}
	trial := &firstVisitTrial{runtime: core.SessionRuntime{TaskID: "llm-test", WorkspaceID: "ws-test", BrandID: "brand-test", MachineCapabilityToken: "sample"}}
	primary, err := trial.serper(context.Background(), "test", 3)
	if err != nil || calls != 3 || len(primary.Items) != 1 {
		t.Fatalf("search: %v", err)
	}
	combined := mergeTrialItems(primary.Items, []webSearchItem{{"https://a.example", "dup", ""}, {"https://b.example", "new", ""}, {"https://c.example", "last", ""}}, 2)
	if len(combined) != 2 || combined[1].Title != "new" || combined[0].Description != "ok" {
		t.Fatal("primary evidence lost")
	}
}
