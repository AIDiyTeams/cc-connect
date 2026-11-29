package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebSearchRelayNeedsTheManagementTokenAndARegisteredSearch(t *testing.T) {
	webSearchRelay.RLock()
	previous := webSearchRelay.run
	webSearchRelay.RUnlock()
	t.Cleanup(func() { RegisterWebSearchRelay(previous) })

	handler := NewManagementServer(0, "mgmt-secret", nil).buildHandler(http.NewServeMux())
	call := func(method, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, webSearchRelayPath, strings.NewReader(`{"query":"q"}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	RegisterWebSearchRelay(nil)
	if rec := call(http.MethodPost, "mgmt-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("unregistered search: %d", rec.Code)
	}
	var got string
	RegisterWebSearchRelay(func(_ context.Context, body []byte) (int, any) {
		got = string(body)
		return http.StatusOK, map[string]any{"items": []any{}}
	})
	if rec := call(http.MethodPost, ""); rec.Code != http.StatusUnauthorized || got != "" {
		t.Fatalf("no management token: %d body=%q", rec.Code, got)
	}
	if rec := call(http.MethodGet, "mgmt-secret"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", rec.Code)
	}
	rec := call(http.MethodPost, "mgmt-secret")
	if rec.Code != http.StatusOK || got != `{"query":"q"}` || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("relayed: %d %s body=%q", rec.Code, rec.Body.String(), got)
	}
}
