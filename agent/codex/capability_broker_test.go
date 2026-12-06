package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

type brokerRoundTrip func(*http.Request) (*http.Response, error)

func (f brokerRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func brokerFixture(t *testing.T) (*capabilityBroker, core.SessionRuntime) {
	t.Helper()
	dir := t.TempDir()
	s := &appServerSession{taskRuntimeEnvFile: filepath.Join(dir, "machine.env")}
	s.alive.Store(true)
	runtime := core.SessionRuntime{TaskID: "cmsg-task-a", WorkspaceID: "ws-a", BrandID: "brand-a",
		GatewayModel: "test-routing/selected-model", ReasoningEffort: "medium",
		ImageCapabilityToken: "synthetic-image-secret-4631", DocumentCapabilityToken: "synthetic-doc-secret-7913",
		EmployeeCommandCapabilityToken: "synthetic-employee-secret-1589", ProductUpdateCapabilityToken: "synthetic-product-secret-6023"}
	b := &capabilityBroker{session: s, origin: "https://test.tomako.ai", socket: filepath.Join(dir, "cap.sock")}
	s.capabilityBroker = b
	if _, err := b.writeRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	s.runtime = runtime
	return b, runtime
}

func brokerInput(b *capabilityBroker) brokerRequest {
	return brokerRequest{Revision: b.revision, URL: b.origin + "/api/workspaces/ws-a/products/brand-a/content-documents/agent-operations",
		Method: "POST", CapabilityKind: "document", ContentType: "application/json", BodyBase64: base64.StdEncoding.EncodeToString([]byte(`{"action":"read","documentId":"doc-own"}`))}
}

func invokeBroker(t *testing.T, b *capabilityBroker, input brokerRequest) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(input)
	w := httptest.NewRecorder()
	b.serve(w, httptest.NewRequest(http.MethodPost, "/v1/portal", bytes.NewReader(data)))
	return w
}

// A desktop session addresses the socket itself; only a fenced cloud session
// reaches it through Codex's proxy relay.
func TestCapabilityBrokerProxyRelayOnlyForFencedSessions(t *testing.T) {
	b, runtime := brokerFixture(t)
	read := func() string {
		data, err := os.ReadFile(b.session.taskRuntimeEnvFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if !strings.Contains(read(), "export TOMAKO_CAPABILITY_PROXY='1'\n") {
		t.Fatal("a fenced session lost its proxy relay")
	}
	b.direct = true
	if _, err := b.writeRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	if data := read(); strings.Contains(data, "TOMAKO_CAPABILITY_PROXY") || !strings.Contains(data, "export TOMAKO_CAPABILITY_SOCKET=") ||
		strings.Contains(data, runtime.DocumentCapabilityToken) {
		t.Fatalf("desktop runtime file = %s", data)
	}
}

func TestCapabilityBrokerKeepsCredentialsOutOfRuntimeFiles(t *testing.T) {
	b, runtime := brokerFixture(t)
	data, err := os.ReadFile(b.session.taskRuntimeEnvFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{runtime.ImageCapabilityToken, runtime.DocumentCapabilityToken, runtime.EmployeeCommandCapabilityToken, runtime.ProductUpdateCapabilityToken} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("runtime file contains a bearer")
		}
	}
	for _, value := range []string{brokerHandlePrefix + "image", brokerHandlePrefix + "document", brokerHandlePrefix + "employee", brokerHandlePrefix + "product", "TOMAKO_CAPABILITY_SOCKET", b.revision} {
		if !bytes.Contains(data, []byte(value)) {
			t.Fatalf("missing non-secret runtime field %s", value)
		}
	}
}

func TestCapabilityBrokerPreservesReceiptAndInjectsCurrentAuthority(t *testing.T) {
	b, runtime := brokerFixture(t)
	receipt := `{"code":0,"data":{"documentId":"doc-own","content":{"text":"model/Skill/收入是用户自己的正常内容"}}}`
	b.client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Tomako-Machine-Capability") != runtime.DocumentCapabilityToken || len(r.Header.Get("X-Tomako-Machine-Nonce")) != 32 {
			t.Fatal("missing trusted authority")
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"action":"read","documentId":"doc-own"}` {
			t.Fatal("business payload changed")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(receipt)), Header: http.Header{"Set-Cookie": []string{"private=secret"}}}, nil
	})}
	w := invokeBroker(t, b, brokerInput(b))
	if w.Code != 200 || w.Body.String() != receipt || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("public receipt changed: %d", w.Code)
	}
}

func TestCapabilityBrokerRejectsCrossScopeAndUnregisteredTransport(t *testing.T) {
	b, _ := brokerFixture(t)
	b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("forbidden request reached upstream")
		return nil, nil
	})}
	tests := map[string]func(*brokerRequest){
		"sibling-workspace": func(i *brokerRequest) { i.URL = strings.Replace(i.URL, "/ws-a/", "/ws-b/", 1) },
		"sibling-brand":     func(i *brokerRequest) { i.URL = strings.Replace(i.URL, "/brand-a/", "/brand-b/", 1) },
		"arbitrary-origin":  func(i *brokerRequest) { i.URL = strings.Replace(i.URL, b.origin, "https://attacker.invalid", 1) },
		"production-origin": func(i *brokerRequest) { i.URL = strings.Replace(i.URL, b.origin, "https://tomako.ai", 1) },
		"userinfo":          func(i *brokerRequest) { i.URL = strings.Replace(i.URL, "https://", "https://user@", 1) },
		"fragment":          func(i *brokerRequest) { i.URL += "#secret" },
		"dot-traversal": func(i *brokerRequest) {
			i.URL = b.origin + "/api/workspaces/ws-a/products/brand-a/../brand-b/content-documents/agent-operations"
		},
		"encoded-slash":    func(i *brokerRequest) { i.URL = strings.Replace(i.URL, "/ws-a/", "/ws-a%2f../", 1) },
		"double-slash":     func(i *brokerRequest) { i.URL = strings.Replace(i.URL, "/products/", "//products/", 1) },
		"header-injection": func(i *brokerRequest) { i.ContentType = "application/json\r\nAuthorization: evil" },
		"admin-route": func(i *brokerRequest) {
			i.URL = b.origin + "/api/metadata/domain-graph"
			i.Method = "GET"
			i.BodyBase64 = ""
		},
		"semicolon-segment": func(i *brokerRequest) {
			i.URL = strings.Replace(i.URL, "/agent-operations", "/agent-operations;x=1", 1)
		},
		"invented-kind":      func(i *brokerRequest) { i.CapabilityKind = "admin" },
		"missing-kind":       func(i *brokerRequest) { i.CapabilityKind = "" },
		"missing-generation": func(i *brokerRequest) { i.Revision = "" },
		"sibling-generation": func(i *brokerRequest) { i.Revision = "another-session" },
		"delete":             func(i *brokerRequest) { i.Method = "DELETE" },
		"get-with-body":      func(i *brokerRequest) { i.Method = "GET" },
		"broken-body":        func(i *brokerRequest) { i.BodyBase64 = "not base64!" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			input := brokerInput(b)
			change(&input)
			w := invokeBroker(t, b, input)
			if w.Code < 400 || strings.Contains(w.Body.String(), "synthetic-") {
				t.Fatalf("unsafe rejection: %d", w.Code)
			}
		})
	}
}

func TestCapabilityBrokerRevokesOldTaskAndClosedSession(t *testing.T) {
	b, runtime := brokerFixture(t)
	old := brokerInput(b)
	runtime.TaskID = "cmsg-task-b"
	b.session.runtimeMu.Lock()
	_, err := b.writeRuntime(runtime)
	b.session.runtime = runtime
	b.session.runtimeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if w := invokeBroker(t, b, old); w.Code != 403 {
		t.Fatal("previous task authority survived rotation")
	}
	b.session.alive.Store(false)
	if w := invokeBroker(t, b, brokerInput(b)); w.Code != 403 {
		t.Fatal("closed session retained authority")
	}
}

func TestCapabilityBrokerDoesNotReflectCredentialOrRedirect(t *testing.T) {
	for _, status := range []int{200, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			b, runtime := brokerFixture(t)
			b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://attacker.invalid"}}, Body: io.NopCloser(strings.NewReader(`{"debug":"` + runtime.DocumentCapabilityToken + `"}`))}, nil
			})}
			w := invokeBroker(t, b, brokerInput(b))
			if w.Code != 502 || strings.Contains(w.Body.String(), runtime.DocumentCapabilityToken) || w.Header().Get("Location") != "" {
				t.Fatal("credential or redirect escaped")
			}
		})
	}
}

func TestCapabilityBrokerPreservesExistingScopedRouteFamilies(t *testing.T) {
	b, runtime := brokerFixture(t)
	prefix := b.origin + "/api/workspaces/ws-a/products/brand-a"
	cases := []struct{ kind, method, path string }{
		{"image", "POST", "/images/generate"}, {"image", "GET", "/images/img-one/status"}, {"image", "POST", "/images/reference-upload"},
		{"image", "POST", "/images/img-one/attach"},
		{"image", "POST", "/visual-assets/video-upload"}, {"image", "GET", "/agent-context?section=brand"},
		{"product", "PATCH", "/agent-update"}, {"image", "POST", "/cmo/reception"},
		{"employee", "GET", "/employees/moki/capabilities/content.operations"}, {"employee", "POST", "/employees/moki/commands"},
		{"employee", "GET", "/employees/moki/capabilities/content.operations/versions"},
		{"employee", "POST", "/employees/moki/capabilities/content.operations/versions/v2/restore"},
		{"image", "POST", "/images/batch-reservation"}, {"image", "POST", "/images/batch-reservation/settle"},
		{"document", "PUT", "/chat/agent-reply-checklists"}, {"document", "GET", "/chat/agent-reply-checklists"},
		{"image", "GET", "/external-data/discover?query=public"}, {"image", "POST", "/external-data/execute"},
		{"image", "GET", "/backlinks?page=1"}, {"image", "POST", "/blog-seo-skill-reads"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			input := brokerRequest{URL: prefix + c.path, Method: c.method, CapabilityKind: c.kind}
			if _, err := validateBrokerRequest(input, nil, runtime, b.origin); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Regression: broker mode admitted only POST /cmo/reception, so the CMO could
// not read its roster or hand work to a colleague (2026-10-11 Test rollout).
func TestCapabilityBrokerCmoCoordination_AdmitsHandoffLifecycle(t *testing.T) {
	b, runtime := brokerFixture(t)
	prefix := b.origin + "/api/workspaces/ws-a/products/brand-a"
	const plan = "/cmo/handoffs/wp-0f8e4a2c-9b1d-3c5e-8a7f-1234567890ab"
	cases := []struct{ method, path, body string }{
		{"GET", "/cmo/reception", ""}, {"POST", "/cmo/reception", `{"action":"pause"}`},
		{"GET", "/cmo/context", ""},
		{"POST", "/cmo/handoffs", `{"sourceMessageId":"cmsg-user","employeeId":"emp-a","executionKind":"conversation"}`},
		{"GET", plan, ""}, {"POST", plan + "/messages", `{"sourceMessageId":"cmsg-user"}`},
		{"POST", plan + "/review", `{"verdict":"accepted"}`}, {"POST", "/cmo/reports", `{"sourceMessageId":"cmsg-user","asks":[]}`},
	}
	for _, kind := range []string{"image", "machine"} {
		for _, c := range cases {
			t.Run(kind+" "+c.method+" "+c.path, func(t *testing.T) {
				input := brokerRequest{URL: prefix + c.path, Method: c.method, CapabilityKind: kind}
				if _, err := validateBrokerRequest(input, []byte(c.body), runtime, b.origin); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// Operation shape, token kind and conversation are Portal's to decide (its capability scope, and
// CmoAgentService takes the conversation from the token); the broker keeps scope and transport rules.
func TestCapabilityBrokerCmoCoordination_RejectsOutsideCurrentScope(t *testing.T) {
	b, runtime := brokerFixture(t)
	prefix := b.origin + "/api/workspaces/ws-a/products/brand-a"
	cases := []struct{ name, method, url, body string }{
		{"get-with-body", "GET", prefix + "/cmo/context", "{}"},
		{"sibling-brand-traversal", "GET", prefix + "/../brand-b/cmo/context", ""},
		{"sibling-brand", "GET", b.origin + "/api/workspaces/ws-a/products/brand-b/cmo/context", ""},
		{"sibling-workspace", "GET", b.origin + "/api/workspaces/ws-b/products/brand-a/cmo/context", ""},
		{"delete", "DELETE", prefix + "/cmo/handoffs", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			input := brokerRequest{URL: c.url, Method: c.method, CapabilityKind: "image"}
			if _, err := validateBrokerRequest(input, []byte(c.body), runtime, b.origin); err == nil {
				t.Fatal("accepted a request outside the current scope")
			}
		})
	}
}

// Regression: the per-route registry lagged Portal, so KOL discovery, user-voice research and every
// newly added Agent endpoint reached the Agent as "unavailable" until a bridge release.
func TestCapabilityBrokerForwardsAnyCurrentProductRouteToPortal(t *testing.T) {
	b, runtime := brokerFixture(t)
	prefix := b.origin + "/api/workspaces/ws-a/products/brand-a"
	for _, c := range []struct{ kind, method, path string }{
		{"machine", "POST", "/kol-employees/emp-kol/match"},
		{"machine", "GET", "/kol-employees/emp-kol/discovery-tasks/cmsg-one/candidates?limit=20"},
		{"machine", "POST", "/growth-opportunities/user-voice/research"},
		{"employee", "GET", "/employees/moki/capabilities/content.operations/versions"},
		{"image", "POST", "/a-future-agent-endpoint"},
	} {
		input := brokerRequest{URL: prefix + c.path, Method: c.method, CapabilityKind: c.kind}
		if _, err := validateBrokerRequest(input, nil, runtime, b.origin); err != nil {
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
	}
}

func TestCapabilityBrokerCmoHandoffForwardsCurrentImageAuthority(t *testing.T) {
	b, runtime := brokerFixture(t)
	const handoff = `{"sourceMessageId":"cmsg-user","contextMessageIds":[],"employeeId":"emp-a","executionKind":"conversation","title":"t","brief":"b"}`
	receipt := `{"code":0,"data":{"planId":"wp-0f8e4a2c-9b1d-3c5e-8a7f-1234567890ab","status":"SCHEDULED"}}`
	var seen []string
	b.client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Tomako-Machine-Capability") != runtime.ImageCapabilityToken || len(r.Header.Get("X-Tomako-Machine-Nonce")) != 32 {
			t.Fatal("missing current CMO authority")
		}
		seen = append(seen, r.Method+" "+r.URL.Path+" "+string(body))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(receipt)), Header: http.Header{}}, nil
	})}
	prefix := b.origin + "/api/workspaces/ws-a/products/brand-a"
	for _, c := range []struct{ method, path, body string }{{"GET", "/cmo/context", ""}, {"POST", "/cmo/handoffs", handoff}} {
		input := brokerRequest{Revision: b.revision, URL: prefix + c.path, Method: c.method, CapabilityKind: "image",
			ContentType: "application/json", BodyBase64: base64.StdEncoding.EncodeToString([]byte(c.body))}
		if w := invokeBroker(t, b, input); w.Code != 200 || w.Body.String() != receipt {
			t.Fatalf("%s %s: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
	want := []string{"GET /api/workspaces/ws-a/products/brand-a/cmo/context ", "POST /api/workspaces/ws-a/products/brand-a/cmo/handoffs " + handoff}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("upstream requests changed: %q", seen)
	}
}

func TestCapabilityBrokerHidesServerFailureDiagnostics(t *testing.T) {
	for _, status := range []int{500, 502, 503} {
		b, _ := brokerFixture(t)
		b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"message":"provider route and stack trace synthetic-private"}`))}, nil
		})}
		w := invokeBroker(t, b, brokerInput(b))
		if w.Code != status || strings.Contains(w.Body.String(), "synthetic-private") || !strings.Contains(w.Body.String(), "CAPABILITY_UNAVAILABLE") {
			t.Fatalf("unsafe status %d", status)
		}
	}
}

// A validation or quota error must reach the Agent as Portal states it, otherwise
// the Agent reads "unavailable" as missing authority and stops a valid task.
func TestCapabilityBrokerReturnsClientErrorMessageOnly(t *testing.T) {
	for _, status := range []int{400, 402, 403, 404, 409, 429} {
		b, _ := brokerFixture(t)
		b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": []string{"7"}, "Set-Cookie": []string{"private=secret"}},
				Body: io.NopCloser(strings.NewReader(`{"code":40001,"message":"keywords[2].intent is required","data":{"trace":"synthetic-private"},"path":"/internal"}`))}, nil
		})}
		w := invokeBroker(t, b, brokerInput(b))
		want := fmt.Sprintf(`{"code":%d,"message":"keywords[2].intent is required"}`, status)
		if w.Code != status || w.Body.String() != want || w.Header().Get("Retry-After") != "7" || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("client error changed: %d %s", w.Code, w.Body.String())
		}
	}
	for _, body := range []string{"<html>Bad Request</html>", `{"message":" "}`, `{"error":"no message"}`} {
		b, _ := brokerFixture(t)
		b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		if w := invokeBroker(t, b, brokerInput(b)); w.Code != 400 || !strings.Contains(w.Body.String(), "CAPABILITY_UNAVAILABLE") {
			t.Fatalf("unstructured client error escaped: %s", w.Body.String())
		}
	}
}

func TestCapabilityBrokerPreservesOnlyPortalPublicErrorContract(t *testing.T) {
	const conflict = `{"code":409,"message":"Read the current document before continuing","data":{"currentRevision":8,"currentOffset":12,"pendingProposalRevision":9}}`
	cases := []struct {
		name   string
		status int
		marker string
		body   string
		allow  bool
	}{
		{"document-recovery", 409, "v1", conflict, true},
		{"public-validation", 400, "v1", `{"code":400,"message":"A required public field is missing"}`, true},
		{"server-diagnostic", 500, "v1", `{"code":500,"message":"internal private stack"}`, false},
		{"blank-message", 409, "v1", `{"code":409,"message":" "}`, false},
		{"oversized-message", 409, "v1", `{"code":409,"message":"` + strings.Repeat("x", 1025) + `"}`, false},
		{"reflected-secret", 409, "v1", `{"code":409,"message":"synthetic-doc-secret-7913"}`, false},
	}
	// Without a valid marker only the message survives; recovery values and other fields are dropped.
	for _, c := range []struct{ name, marker, body string }{
		{"unmarked", "", conflict},
		{"unknown-version", "v2", conflict},
		{"unknown-field", "v1", `{"code":409,"message":"Read the current document before continuing","stack":"private"}`},
		{"unknown-recovery", "v1", `{"code":409,"message":"Read the current document before continuing","data":{"provider":"private"}}`},
		{"mismatched-status", "v1", `{"code":400,"message":"Read the current document before continuing"}`},
		{"trailing-json", "v1", conflict + `{}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := brokerFixture(t)
			b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(c.body)),
					Header: http.Header{"X-Tomako-Public-Error": []string{c.marker}}}, nil
			})}
			w := invokeBroker(t, b, brokerInput(b))
			if c.name == "trailing-json" {
				if !strings.Contains(w.Body.String(), "CAPABILITY_UNAVAILABLE") {
					t.Fatalf("malformed body escaped: %s", w.Body.String())
				}
				return
			}
			if w.Code != 409 || w.Body.String() != `{"code":409,"message":"Read the current document before continuing"}` {
				t.Fatalf("unexpected projection: %s", w.Body.String())
			}
		})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := brokerFixture(t)
			b.client = &http.Client{Transport: brokerRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body)),
					Header: http.Header{"X-Tomako-Public-Error": []string{c.marker}, "Set-Cookie": []string{"private=secret"}}}, nil
			})}
			w := invokeBroker(t, b, brokerInput(b))
			if c.allow {
				if w.Code != c.status || w.Body.String() != c.body {
					t.Fatalf("public recovery receipt changed: %d %s", w.Code, w.Body.String())
				}
			} else if !strings.Contains(w.Body.String(), "CAPABILITY_UNAVAILABLE") || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "synthetic-doc-secret") {
				t.Fatal("untrusted error escaped")
			}
			if w.Header().Get("Set-Cookie") != "" || w.Header().Get("X-Tomako-Public-Error") != "" {
				t.Fatal("upstream headers escaped")
			}
		})
	}
}

func TestCapabilityBrokerMetadataUsesDeclaredCurrentScope(t *testing.T) {
	b, runtime := brokerFixture(t)
	for _, capability := range []string{"tomako.generate-video", "tomako.read-fal-video", "tomako.list-backlink-tasks", "tomako.read-backlink-task", "tomako.read-backlink-mailbox", "tomako.list-backlink-approvals", "tomako.create-backlink-task", "tomako.update-backlink-task", "tomako.send-backlink-email", "tomako.verify-backlink-task", "tomako.reconcile-backlink-email", "tomako.sync-backlink-replies"} {
		body, _ := json.Marshal(map[string]any{"capability": capability, "submittedBy": runtime.TaskID, "params": map[string]any{"workspaceId": runtime.WorkspaceID, "productId": runtime.BrandID}})
		input := brokerRequest{URL: b.origin + "/api/metadata/invoke", Method: "POST", CapabilityKind: "image"}
		if _, err := validateBrokerRequest(input, body, runtime, b.origin); err != nil {
			t.Fatalf("lost %s", capability)
		}
		for _, wrong := range []string{strings.Replace(string(body), runtime.TaskID, "cmsg-other", 1), strings.Replace(string(body), runtime.BrandID, "brand-other", 1)} {
			if _, err := validateBrokerRequest(input, []byte(wrong), runtime, b.origin); err == nil {
				t.Fatal("accepted unscoped metadata request")
			}
		}
	}
}

func TestCapabilityBrokerDisclaimerPreservesGeneratedResultWithoutExposingProvider(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node required")
	}
	b, _ := brokerFixture(t)
	dir := t.TempDir()
	b.session.extraEnv = []string{"SKILLS_OL_DIR=" + dir, "OPENAI_API_KEY=synthetic-trusted-key"}
	script := `let input=""; for await(const part of process.stdin) input+=part; const {brief}=JSON.parse(input);
if(process.argv[2]!=="--broker-execute" || process.env.TOMAKO_DISCLAIMER_MODEL_ENDPOINT!=="http://127.0.0.1:11446/v1/responses" || process.env.OPENAI_API_KEY!=="synthetic-trusted-key" || process.env.TOMAKO_CAPABILITY_SOCKET || process.env.TOMAKO_DISCLAIMER_MODEL!=="test-routing/selected-model" || process.env.TOMAKO_DISCLAIMER_REASONING_EFFORT!=="medium") process.exit(2);
process.stdout.write(JSON.stringify({generationMode:"model",sections:[{body:brief.description}]}));`
	if err := os.WriteFile(filepath.Join(dir, "disclaimer-generator.mjs"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"revision": b.revision, "brief": map[string]any{"description": "用户自己的model、Skill与收入信息"}}
	call := func() *httptest.ResponseRecorder {
		data, _ := json.Marshal(input)
		w := httptest.NewRecorder()
		b.serve(w, httptest.NewRequest("POST", "/v1/disclaimer", bytes.NewReader(data)))
		return w
	}
	if w := call(); w.Code != 200 || !strings.Contains(w.Body.String(), "用户自己的model、Skill与收入信息") || strings.Contains(w.Body.String(), "synthetic-trusted-key") {
		t.Fatalf("receipt changed: %d %s", w.Code, w.Body.String())
	}
	input["model"] = "caller-route"
	if w := call(); w.Code != 400 {
		t.Fatal("caller can select provider parameters")
	}
	delete(input, "model")
	selected := b.session.runtime.GatewayModel
	b.session.runtime.GatewayModel = ""
	if w := call(); w.Code != 503 {
		t.Fatal("missing trusted route must not select a bridge default")
	}
	b.session.runtime.GatewayModel = selected
	input["revision"] = "revoked"
	if w := call(); w.Code != 403 {
		t.Fatal("revoked task can generate")
	}
}

func TestBrokerShellEnvironmentAllowsRuntimeButNeverUnknownSupervisorSecrets(t *testing.T) {
	t.Setenv("FUTURE_PROVIDER_SECRET", "never-copy-this")
	t.Setenv("XAI_API_KEY", "never-copy-xai")
	t.Setenv("OPENAI_API_KEY", "never-copy-provider")
	names := envNames(codexProcessEnv([]string{"TOMAKO_CAPABILITY_BROKER_REQUIRED=1", "CODEX_HOME=/brand/.codex", "TOMAKO_TASK_ENV_FILE=/tmp/broker/machine.env", "SKILLS_OL_DIR=/skills"}))
	for _, key := range []string{"FUTURE_PROVIDER_SECRET", "XAI_API_KEY", "OPENAI_API_KEY"} {
		if names[key] {
			t.Fatalf("supervisor secret inherited: %s", key)
		}
	}
	for _, key := range []string{"PATH", "CODEX_HOME", "TOMAKO_TASK_ENV_FILE", "SKILLS_OL_DIR"} {
		if !names[key] {
			t.Fatalf("runtime variable lost: %s", key)
		}
	}
}

func TestCapabilityBrokerXSearchRunsOnlyPrivateWorker(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required")
	}
	b, _ := brokerFixture(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	b.session.extraEnv = []string{"SKILLS_OL_DIR=" + dir, "XAI_API_KEY=synthetic-trusted-key",
		"XAI_X_SEARCH_MODEL=private-retrieval-model", "XAI_X_SEARCH_ENDPOINT=https://provider.invalid/responses"}
	// The public entry deliberately fails: trusted execution must use the
	// private worker that the Agent's filesystem profile hides.
	if err := os.WriteFile(filepath.Join(dir, "scripts", "signals-x-search.py"), []byte("raise RuntimeError('public wrapper executed')"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `import json, os, sys
assert sys.argv[1:] == ['--broker-execute'] and sys.dont_write_bytecode
assert os.environ['XAI_API_KEY'] == 'synthetic-trusted-key'
assert os.environ['XAI_X_SEARCH_MODEL'] == 'private-retrieval-model'
assert os.environ['XAI_X_SEARCH_ENDPOINT'] == 'https://provider.invalid/responses'
assert not os.environ.get('TOMAKO_CAPABILITY_SOCKET')
request = json.load(sys.stdin)
assert set(request) == {'query', 'maximum', 'allowedHandles', 'excludedHandles', 'fromDate', 'toDate'}
assert request['allowedHandles'] == [] and request['excludedHandles'] == []
print(json.dumps({'model': 'x-search', 'query': request['query'],
 'posts': [{'exactOriginalText': 'A public post can discuss Grok or xAI.', 'evidenceMethod': 'X_SEARCH_CITATION_GATED'}],
 'rejected': [{'reason': 'STATUS_URL_NOT_IN_CITATIONS'}], 'citations': ['https://x.com/author/status/123'],
 'usage': {'xToolCalls': 1, 'costUsd': 0.007, 'costBasis': 'PROVIDER_REPORTED_TICKS'}}))`
	if err := os.WriteFile(filepath.Join(dir, "scripts", "signals-x-search-worker.py"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"revision": b.revision, "query": "normal business research", "maximum": 2}
	call := func() *httptest.ResponseRecorder {
		data, _ := json.Marshal(input)
		w := httptest.NewRecorder()
		b.serve(w, httptest.NewRequest("POST", "/v1/x-search", bytes.NewReader(data)))
		return w
	}
	if w := call(); w.Code != 200 || !strings.Contains(w.Body.String(), "A public post can discuss Grok or xAI.") ||
		!strings.Contains(w.Body.String(), `"costUsd":0.007`) || strings.Contains(w.Body.String(), "synthetic-trusted-key") ||
		strings.Contains(w.Body.String(), "private-retrieval-model") || strings.Contains(w.Body.String(), "provider.invalid") {
		t.Fatalf("public capability receipt changed: %d %s", w.Code, w.Body.String())
	}
	for _, field := range []string{"model", "endpoint", "script", "headers"} {
		input[field] = "caller-controlled"
		if w := call(); w.Code != 400 {
			t.Fatalf("caller can choose private worker %s: %d", field, w.Code)
		}
		delete(input, field)
	}
	input["revision"] = "revoked"
	if w := call(); w.Code != 403 {
		t.Fatal("revoked task can invoke private worker")
	}
}

// Run with CC_X_SEARCH_WORKER_SCRIPT pointing to the matching Skills checkout.
// The optional cross-repository test calls only an in-process synthetic server.
func TestCapabilityBrokerXSearchWithPrivateWorkerIntegration(t *testing.T) {
	worker := os.Getenv("CC_X_SEARCH_WORKER_SCRIPT")
	if worker == "" {
		t.Skip("set CC_X_SEARCH_WORKER_SCRIPT for the real Python worker contract test")
	}
	data, err := os.ReadFile(worker)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := brokerFixture(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "signals-x-search-worker.py"), data, 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var request map[string]any
		if r.Header.Get("Authorization") != "Bearer synthetic-private-key" || json.NewDecoder(r.Body).Decode(&request) != nil || request["model"] != "synthetic-private-model" {
			t.Error("trusted provider request changed")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"synthetic-private-model","citations":["https://x.com/author/status/123"],"output":[{"type":"message","content":[{"type":"output_text","text":"{\"posts\":[{\"url\":\"https://x.com/author/status/123\",\"exactOriginalText\":\"A public post can discuss Grok.\"},{\"url\":\"https://x.com/uncited/status/456\",\"exactOriginalText\":\"Unverified\"}]}"}]}],"usage":{"input_tokens":1000,"output_tokens":500,"server_side_tool_usage":{"x_search":1},"cost_in_usd_ticks":70000000}}`)
	}))
	defer server.Close()
	b.session.extraEnv = []string{"SKILLS_OL_DIR=" + dir, "XAI_API_KEY=synthetic-private-key",
		"XAI_X_SEARCH_MODEL=synthetic-private-model", "XAI_X_SEARCH_ENDPOINT=" + server.URL}
	input, _ := json.Marshal(map[string]any{"revision": b.revision, "query": "normal business research", "maximum": 2})
	w := httptest.NewRecorder()
	b.serve(w, httptest.NewRequest("POST", "/v1/x-search", bytes.NewReader(input)))
	if w.Code != 200 || calls != 1 {
		t.Fatalf("real broker/worker protocol failed: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	var receipt struct {
		Model    string
		Posts    []map[string]any
		Rejected []map[string]any
		Usage    map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Model != "x-search" || len(receipt.Posts) != 1 || receipt.Posts[0]["exactOriginalText"] != "A public post can discuss Grok." ||
		receipt.Posts[0]["evidenceMethod"] != "X_SEARCH_CITATION_GATED" || len(receipt.Rejected) != 1 ||
		receipt.Rejected[0]["reason"] != "STATUS_URL_NOT_IN_CITATIONS" || receipt.Usage["costBasis"] != "PROVIDER_REPORTED_TICKS" ||
		receipt.Usage["costUsd"] != 0.007 || receipt.Usage["xToolCalls"] != float64(1) {
		t.Fatalf("real worker public receipt changed: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "synthetic-private") || strings.Contains(w.Body.String(), server.URL) {
		t.Fatal("trusted provider identity or credentials escaped")
	}
}

func TestCapabilityBrokerAllowsCurrentConversationFileUpload(t *testing.T) {
	b, runtime := brokerFixture(t)
	b.client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Tomako-Machine-Capability") != runtime.DocumentCapabilityToken {
			t.Fatal("wrong authority")
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte("month,profit")) {
			t.Fatal("file bytes lost")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"artifactUid":"art-file","url":"https://test.tomako.ai/file.csv"}}`)), Header: http.Header{}}, nil
	})}
	input := brokerInput(b)
	input.URL = b.origin + "/api/workspaces/ws-a/products/brand-a/artifacts/upload"
	input.ContentType = "multipart/form-data; boundary=file-boundary"
	input.BodyBase64 = base64.StdEncoding.EncodeToString([]byte("--file-boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"profit.csv\"\r\nContent-Type: text/csv\r\n\r\nmonth,profit\nJan,60\r\n--file-boundary--\r\n"))
	if w := invokeBroker(t, b, input); w.Code != 200 {
		t.Fatalf("current response file delivery rejected: %d", w.Code)
	}
	for _, change := range []func(*brokerRequest){
		func(r *brokerRequest) { r.URL = b.origin + "/api/workspaces/ws-a/products/other/artifacts/upload" },
		func(r *brokerRequest) { r.Revision = "old" },
	} {
		denied := input
		change(&denied)
		if w := invokeBroker(t, b, denied); w.Code != 403 {
			t.Fatalf("invalid file route allowed: %d", w.Code)
		}
	}
}

// Optional matching Skills checkout makes this a real helper -> broker -> Portal-adapter boundary test.
func TestCapabilityBrokerRealFileHelperMultipartReceipt(t *testing.T) {
	helper := os.Getenv("CC_FILE_UPLOAD_HELPER")
	if helper == "" {
		t.Skip("set CC_FILE_UPLOAD_HELPER to the matching Skills helper")
	}
	b, runtime := brokerFixture(t)
	content := []byte("month,profit\nJan,60")
	filename := filepath.Join(t.TempDir(), "profit.csv")
	if err := os.WriteFile(filename, content, 0600); err != nil {
		t.Fatal(err)
	}
	b.client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Tomako-Machine-Capability") != runtime.DocumentCapabilityToken {
			t.Error("wrong capability")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		if !bytes.Equal(data, content) || header.Filename != "profit.csv" || r.FormValue("type") != "text/csv" {
			t.Error("file changed in transport")
		}
		for _, key := range []string{"taskId", "userId", "sourceType", "conversationId"} {
			if r.FormValue(key) != "" {
				t.Error("identity supplied by helper")
			}
		}
		data, _ = json.Marshal(map[string]any{"code": 0, "data": map[string]any{"artifactUid": "art-receipt", "url": "/api/workspaces/" + runtime.WorkspaceID + "/products/" + runtime.BrandID + "/artifacts/files/" + strings.Repeat("a", 64), "fileName": "profit.csv", "mimeType": "text/csv", "sizeBytes": len(content), "contentSha256": fmt.Sprintf("%x", sha256.Sum256(content)), "origin": map[string]any{"source": "chat", "conversationId": "csess-current", "responseId": runtime.TaskID}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data)), Header: http.Header{}}, nil
	})}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-unix-socket") != b.socket {
			t.Error("wrong relay socket")
		}
		r.RequestURI = r.URL.Path
		b.serve(w, r)
	}))
	defer proxy.Close()
	program := `const {uploadFile}=await import(process.argv[2]); const data=await uploadFile({file:process.argv[3],title:"profit"}); process.stdout.write(JSON.stringify(data));`
	cmd := exec.Command("node", "--input-type=module", "-e", program, os.Args[0], helper, filename)
	cmd.Env = append(os.Environ(), "TOMAKO_TASK_ENV_FILE=", "DOCUMENT_CAPABILITY_TOKEN=tomako-broker:document", "TOMAKO_TASK_ID="+runtime.TaskID, "TOMAKO_WORKSPACE_ID="+runtime.WorkspaceID, "TOMAKO_BRAND_ID="+runtime.BrandID, "SKILL_RESULT_API_URL="+b.origin, "TOMAKO_CAPABILITY_SOCKET="+b.socket, "TOMAKO_CAPABILITY_REVISION="+b.revision, "TOMAKO_CAPABILITY_PROXY=1", "HTTP_PROXY="+proxy.URL)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real helper failed: %v %s", err, output)
	}
	if !bytes.Contains(output, []byte(`"artifactUid":"art-receipt"`)) || bytes.Contains(output, []byte(runtime.DocumentCapabilityToken)) {
		t.Fatal("invalid public file receipt")
	}
}

// 10-18/19 on Test the Agent read every rejection as the same "unavailable" and guessed: a restart as expired
// authorization, a missing permission as a control hand-back. Each kind now says what happened and what helps.
func TestBrokerRejectionSaysWhatKindOfFailureItWas(t *testing.T) {
	cases := map[int]string{502: "restarting for a release", 503: "restarting for a release", 504: "restarting for a release", 500: "internal error", 403: "not permitted to use this capability", 400: "nothing was done"}
	for status, want := range cases {
		w := httptest.NewRecorder()
		brokerReject(w, status)
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != status || body["code"] != "CAPABILITY_UNAVAILABLE" || !strings.Contains(body["message"], want) {
			t.Fatalf("status %d: code=%d body=%s", status, w.Code, w.Body.String())
		}
	}
}

func TestCapabilityBrokerVisualConvertOnlyForDesktopSessions(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node required")
	}
	b, _ := brokerFixture(t)
	dir := t.TempDir()
	b.session.extraEnv = []string{"SKILLS_OL_DIR=" + dir, "TOMAKO_VISUAL_ASSETS_DIR=/app/assets", "OPENAI_API_KEY=synthetic-trusted-key"}
	script := `let raw=""; for await(const part of process.stdin) raw+=part; const {input}=JSON.parse(raw);
if (process.env.OPENAI_API_KEY || process.env.TOMAKO_VISUAL_ASSETS_DIR!=="/app/assets" || process.argv.length!==2) process.exit(3);
if (input.title==="fail") { process.stderr.write("Google Chrome was not found on this Mac"); process.exit(1); }
process.stdout.write(JSON.stringify({content:{format:"tomako-visual",title:input.title,pages:[]},diagnostics:[],elapsedMs:1}));`
	if err := os.WriteFile(filepath.Join(dir, "visual-convert-host.mjs"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(body map[string]any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		b.serve(w, httptest.NewRequest("POST", "/v1/visual-convert", bytes.NewReader(data)))
		return w
	}
	deck := map[string]any{"revision": b.revision, "input": map[string]any{"title": "Deck", "pages": []any{}}}
	if w := call(deck); w.Code != 404 {
		t.Fatalf("a cloud session must convert inside its own sandbox, got %d", w.Code)
	}
	b.direct = true
	if w := call(deck); w.Code != 200 || !strings.Contains(w.Body.String(), `"title":"Deck"`) {
		t.Fatalf("desktop conversion failed: %d %s", w.Code, w.Body.String())
	}
	failing := map[string]any{"revision": b.revision, "input": map[string]any{"title": "fail"}}
	if w := call(failing); w.Code != 422 || !strings.Contains(w.Body.String(), "Google Chrome was not found") {
		t.Fatalf("the converter's reason must reach the Agent: %d %s", w.Code, w.Body.String())
	}
	if w := call(map[string]any{"revision": b.revision, "input": deck["input"], "executablePath": "/bin/sh"}); w.Code != 400 {
		t.Fatal("the caller can only send converter input")
	}
	if w := call(map[string]any{"revision": "revoked", "input": deck["input"]}); w.Code != 403 {
		t.Fatal("a revoked turn can convert")
	}
}

func TestVisualAssetHostsAreOnlyTheCanvasImageHosts(t *testing.T) {
	for _, raw := range []string{"https://static.tomako.ai/brand/logo.png", "https://tomako-public.oss-cn-hongkong.aliyuncs.com/a.png",
		"https://test.tomako.ai/media/oss/a.png", "https://tomako.ai/media/oss/b/c.webp?x-oss-process=image/resize,w_10"} {
		if _, ok := visualAssetURL(raw); !ok {
			t.Fatalf("canvas image host refused: %s", raw)
		}
	}
	for _, raw := range []string{"http://static.tomako.ai/a.png", "https://test.tomako.ai/api/workspaces/w/x", "https://evil.example/a.png",
		"https://static.tomako.ai:8443/a.png", "https://user@static.tomako.ai/a.png", "https://test.tomako.ai/media/oss/../api/x",
		"https://tomako.ai.evil.example/media/oss/a.png", "file:///etc/passwd"} {
		if _, ok := visualAssetURL(raw); ok {
			t.Fatalf("outside the canvas image hosts: %s", raw)
		}
	}
}

func TestCapabilityBrokerVisualAssetOnlyForDesktopSessions(t *testing.T) {
	b, _ := brokerFixture(t)
	call := func(body map[string]any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		b.serve(w, httptest.NewRequest("POST", "/v1/visual-asset", bytes.NewReader(data)))
		return w
	}
	asset := map[string]any{"revision": b.revision, "url": "https://evil.example/a.png"}
	if w := call(asset); w.Code != 404 {
		t.Fatalf("a cloud session must use its own network, got %d", w.Code)
	}
	b.direct = true
	if w := call(asset); w.Code != 403 {
		t.Fatalf("a host outside the canvas image hosts was fetched: %d", w.Code)
	}
	if w := call(map[string]any{"revision": "revoked", "url": "https://static.tomako.ai/a.png"}); w.Code != 403 {
		t.Fatal("a revoked turn can download")
	}
	if w := call(map[string]any{"revision": b.revision, "url": "https://static.tomako.ai/a.png", "headers": map[string]string{"Cookie": "x"}}); w.Code != 400 {
		t.Fatal("the caller can only name a picture")
	}
}
