package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModelRelayForwardsOnlyGrantedResponsesCalls(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	defer gateway.Close()

	m := NewManagementServer(0, "mgmt-secret", nil)
	if err := m.SetModelRelayUpstream(gateway.URL + "/v1"); err != nil {
		t.Fatal(err)
	}
	handler := m.buildHandler(http.NewServeMux())

	call := func(path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	granted := `{"model":"m","client_metadata":{"tomako.route_grant":"g.s"}}`
	if rec := call(modelRelayPrefix+"/responses", granted, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no management token: %d", rec.Code)
	}
	if rec := call(modelRelayPrefix+"/responses", `{"model":"m"}`, "mgmt-secret"); rec.Code != http.StatusForbidden {
		t.Fatalf("ungranted call: %d", rec.Code)
	}
	if rec := call(modelRelayPrefix+"/models", granted, "mgmt-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("other path: %d", rec.Code)
	}
	rec := call(modelRelayPrefix+"/responses", granted, "mgmt-secret")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data: ok") {
		t.Fatalf("relay = %d %q", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/responses" || gotAuth != "" || gotBody != granted {
		t.Fatalf("gateway saw path=%q auth=%q body=%q", gotPath, gotAuth, gotBody)
	}
}
