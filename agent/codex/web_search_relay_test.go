package codex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakePortalWebSearch stands in for Portal: it checks the machine credential
// and the grant, adds the turn identity it would take from the grant, runs the
// cloud search and keeps the receipts Portal would record.
func fakePortalWebSearch(t *testing.T) *[]map[string]any {
	t.Helper()
	receipts := &[]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer machine-a" || r.Header.Get(routeGrantHeader) != "grant-a" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		for key, value := range map[string]any{"workspace_id": "ws-grant", "brand_id": "b-grant", "user_id": "7",
			"chat_session_id": "csess-grant", "task_id": "cmsg-grant", "turn_no": 2} {
			body[key] = value
		}
		raw, _ = json.Marshal(body)
		status, answer := RelayWebSearch(r.Context(), raw)
		var decoded webSearchRelayAnswer
		encoded, _ := json.Marshal(answer)
		_ = json.Unmarshal(encoded, &decoded)
		*receipts = append(*receipts, decoded.Receipts...)
		w.WriteHeader(status)
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(server.Close)
	t.Setenv(webSearchRelayURLEnv, server.URL)
	t.Setenv(machineTokenEnv, "machine-a")
	return receipts
}

func TestDesktopWebSearchRunsOnTheCloudAndPortalGetsTheReceipts(t *testing.T) {
	useDeepSeekOnly(t)
	calls := fakeDeepSeekAPI(t, 200, `{"results":[{"url":"https://buffer.com/pricing","title":"Buffer Pricing","summary":"Essentials $6"}]}`)
	portal := fakePortalWebSearch(t)
	s := webSearchTestSession(t)
	s.runtime.RouteGrant = "grant-a"

	if !s.webSearchToolAvailable() {
		t.Fatal("a desktop conversation with the relay should get the search")
	}
	output, err := s.searchWeb(map[string]any{"query": "buffer pricing desktop", "limit": float64(3)})
	if err != nil || !strings.Contains(output, "Results: 1 from deepseek") || !strings.Contains(output, "Essentials $6") {
		t.Fatalf("output=%q err=%v", output, err)
	}
	if len(*calls) != 1 || (*calls)[0].Authorization != "Bearer ds-env" {
		t.Fatalf("provider calls=%+v", *calls)
	}
	if local := drainUsageReceipts(s); len(local) != 0 {
		t.Fatalf("the desktop recorded receipts itself: %+v", local)
	}
	if len(*portal) != 1 {
		t.Fatalf("portal receipts=%+v", *portal)
	}
	r := (*portal)[0]
	for key, want := range map[string]any{"provider": "deepseek", "status": "SUCCEEDED", "entry": "tool",
		"workspace_id": "ws-grant", "chat_session_id": "csess-grant", "task_id": "cmsg-grant", "user_id": "7", "turn_no": float64(2)} {
		if r[key] != want {
			t.Fatalf("receipt[%s]=%v, want %v (%+v)", key, r[key], want, r)
		}
	}
}

func TestDesktopWebSearchWithoutATurnGrantIsNotSent(t *testing.T) {
	useDeepSeekOnly(t)
	calls := fakeDeepSeekAPI(t, 200, `{"results":[]}`)
	portal := fakePortalWebSearch(t)
	s := webSearchTestSession(t)
	if _, err := s.searchWeb(map[string]any{"query": "no grant"}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("err=%v", err)
	}
	if len(*calls) != 0 || len(*portal) != 0 {
		t.Fatalf("calls=%d portal=%d", len(*calls), len(*portal))
	}
}

func TestRelayWebSearchRejectsRequestsWithoutAConversation(t *testing.T) {
	for name, body := range map[string]string{
		"unknown entry":      `{"entry":"other","query":"q","limit":3,"workspace_id":"ws","chat_session_id":"c"}`,
		"no workspace":       `{"entry":"tool","query":"q","limit":3,"chat_session_id":"c"}`,
		"no conversation":    `{"entry":"tool","query":"q","limit":3,"workspace_id":"ws"}`,
		"limit out of range": `{"entry":"tool","query":"q","limit":99,"workspace_id":"ws","chat_session_id":"c"}`,
		"unknown field":      `{"entry":"tool","query":"q","limit":3,"workspace_id":"ws","chat_session_id":"c","scenario":"first_visit"}`,
	} {
		if status, _ := RelayWebSearch(context.Background(), []byte(body)); status != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, status)
		}
	}
}
