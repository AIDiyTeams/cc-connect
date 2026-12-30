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
		if got, b := trialGroup("test", tc.scope, now); got != trialSerper || b != tc.combined {
			t.Fatal("wrong arm")
		}
		if ok, _ := trialGroup("prod", tc.scope, now); ok != "" {
			t.Fatal("not Test")
		}
		if ok, _ := trialGroup("test", tc.scope, now.Add(24*time.Hour)); ok != "" {
			t.Fatal("expired")
		}
		if ok, _ := trialGroup("test", "not-enrolled", now); ok != "" {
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

func TestFastOnlyFirstVisitTrial(t *testing.T) {
	expiration := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	now := expiration.Add(-time.Minute)
	for _, scope := range []string{"187448c4d49a543c7a6764bdf67cb8c58e63da74cadfaf9de667c4058b6cb9b6", "2174cbe09c9a6372646b587b84cb1e733317a66807e0fa1bda72f4a692780cbb"} {
		p, b := trialGroup("test", scope, now)
		d := firstVisitTrial{primary: p, combine: b}
		if p != trialFast || b || !d.allows(trialFast, 0) || d.allows(trialSerper, 0) || d.allows(trialFast, 1) || d.directory() != trialFastDir || d.directory() == trialDir {
			t.Fatal("must only allow a single Fast call and a separate key and budget")
		}
		if p, _ := trialGroup("prod", scope, now); p != "" {
			t.Fatal("invalid namespace")
		}
		if p, _ := trialGroup("test", scope, expiration); p != "" {
			t.Fatal("enrollment did not expire")
		}
	}
	for _, both := range []bool{true, false} {
		t0 := firstVisitTrial{primary: trialSerper, combine: both}
		if !t0.allows(trialSerper, 0) || t0.allows(trialFast, 0) || t0.allows(trialFast, 1) != both || t0.directory() != trialDir {
			t.Fatal("other cohort changed")
		}
	}
}

func TestOfficialSerperOnlyFirstVisitTrial(t *testing.T) {
	end := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	for _, id := range []string{"e9570ad5b90ca1853e40542e196e43c3b158503b7b8e3dc8bf94c8fec7aef1ac", "decf015275f4c4f11b9e45dde6c9b463cb369dc83ca6df37817876f6ea9a8f94"} {
		provider, both := trialGroup("test", id, end.Add(-time.Minute))
		trial := firstVisitTrial{primary: provider, combine: both}
		prod, _ := trialGroup("prod", id, end.Add(-time.Minute))
		expired, _ := trialGroup("test", id, end)
		if provider != trialOfficial || both || trial.directory() != trialOfficialDir || !trial.allows(trialOfficial, 0) || trial.allows(trialFast, 1) || trial.allows(trialSerper, 0) || expired != "" || prod != "" {
			t.Fatal("unscoped Serper access")
		}
	}
	old := http.DefaultClient
	defer func() { http.DefaultClient = old }()
	n := 0
	http.DefaultClient = &http.Client{Transport: trialTransport(func(r *http.Request) (*http.Response, error) {
		n++
		if r.URL.String() != "https://google.serper.dev/search" || r.Method != "POST" || r.Header.Get("X-API-Key") != "test" {
			t.Fatal("credential destination or method changed")
		}
		var x map[string]any
		if json.NewDecoder(r.Body).Decode(&x) != nil || x["q"] != "check" || x["num"] != float64(10) || x["gl"] != "us" || x["hl"] != "en" || x["autocorrect"] != false || len(x) != 5 {
			t.Fatal("expected same request as AIsa")
		}
		response := &http.Response{StatusCode: 200, Header: make(http.Header)}
		data := `{"organic":[{"link":"https://sample.org/","title":"A"},{"link":"https://sample.org/#dup","snippet":"A"},{"link":"https://other.org","title":"B"}],"credits":1}`
		switch n {
		case 2:
			data = `{"organic":[],"credits":1}`
		case 3:
			response.StatusCode = 429
		case 4:
			response.StatusCode = 307
			response.Header.Set("Location", "https://example.org/redirect")
		case 5:
			data = `{"credits":1}`
		}
		response.Body = io.NopCloser(strings.NewReader(data))
		return response, nil
	})}
	res, err := officialSerperRequest(context.Background(), "check", 2, "test")
	if err != nil || len(res.Items) != 2 || res.Items[1].Title != "B" {
		t.Fatal("wrong search results")
	}
	res, err = officialSerperRequest(context.Background(), "check", 2, "test")
	if err != nil || len(res.Items) != 0 {
		t.Fatal("empty success must remain empty")
	}
	for i := 3; i <= 5; i++ {
		if _, err := officialSerperRequest(context.Background(), "check", 2, "test"); err == nil || n != i {
			t.Fatal("unexpected retry, redirect or malformed response accepted")
		}
	}
}
