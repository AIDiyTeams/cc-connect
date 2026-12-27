package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPageClipBoundary(t *testing.T) {
	t.Setenv("SKILLS_OL_DIR", t.TempDir())
	for _, tc := range []struct {
		token, auth, body string
		status            int
	}{
		{"", "", "{}", 401}, {"secret", "Bearer bad", "{}", 401}, {"secret", "", "{}", 401},
		{"secret", "Bearer secret", `{"url":"https://example.org","quote":"a public passage","script":"no"}`, 400},
		{"secret", "Bearer secret", `{"url":"https://user@example.org","quote":"a public passage"}`, 400},
		{"secret", "Bearer secret", `{"url":"https://example.org/?x=1","quote":"a public passage"}`, 400},
		{"secret", "Bearer secret", `{"url":"file:///private","quote":"a public passage"}`, 400},
	} {
		m := NewManagementServer(0, tc.token, nil)
		r := httptest.NewRequest("POST", "/api/v1/page-clip?token=secret", strings.NewReader(tc.body))
		r.Header.Set("Authorization", tc.auth)
		w := httptest.NewRecorder()
		m.buildHandler(http.NewServeMux()).ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("status %d want %d", w.Code, tc.status)
		}
	}
	if !(pageClipRequest{URL: "https://example.org/path", Quote: "A real passage"}).valid() {
		t.Fatal("public passage rejected")
	}
}

func TestEditorialPageClipModes(t *testing.T) {
	const url = "https://example.org/list"
	const text = "A real passage in a row"
	for _, good := range []pageClipRequest{{URL: url, Mode: "overview"}, {URL: url, Mode: "focus", Quote: text}, {URL: url, Mode: "crop", Quote: text}, {URL: url, Mode: "mark", Quote: text, Marks: []string{text}}} {
		if !good.valid() {
			t.Errorf("rejected %v", good)
		}
	}
	for _, bad := range []pageClipRequest{{URL: url}, {URL: url + "?token=a", Mode: "overview"}, {URL: url, Mode: "overview", Quote: text}, {URL: url, Mode: "focus", Quote: text, Marks: []string{text}}, {URL: url, Mode: "mark", Quote: text, Marks: []string{text, text, text}}, {URL: url, Mode: "other", Quote: text}} {
		if bad.valid() {
			t.Errorf("accepted %v", bad)
		}
	}
}
