package codex

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// A handle selects a credential kind, never authenticates a request. Only the
// session's sandbox can reach its socket; Portal still owns all business ACLs.
const brokerHandlePrefix = "tomako-broker:"
const brokerMaxBody = 32 << 20

type capabilityBroker struct {
	session  *appServerSession
	origin   string
	socket   string
	server   *http.Server
	client   *http.Client
	revision string // protected by session.runtimeMu
	// direct: commands connect to the socket itself (a desktop session, see
	// desktop_channel.go) instead of through Codex's proxy relay.
	direct bool
}

type brokerRequest struct {
	Revision       string `json:"revision"`
	URL            string `json:"url"`
	Method         string `json:"method"`
	CapabilityKind string `json:"capabilityKind"`
	ContentType    string `json:"contentType"`
	BodyBase64     string `json:"bodyBase64"`
}

func newCapabilityBroker(s *appServerSession) (*capabilityBroker, error) {
	origin := strings.TrimRight(envValue(core.MergeEnv(os.Environ(), s.extraEnv), "SKILL_RESULT_API_URL"), "/")
	if origin != "https://test.tomako.ai" && origin != "https://tomako.ai" {
		return nil, fmt.Errorf("capability broker requires a trusted Portal origin")
	}
	socket := filepath.Join(filepath.Dir(s.taskRuntimeEnvFile), "cap.sock")
	// Linux sockaddr_un has a small fixed path limit. A long brand root must
	// fail before starting an unprotected session, never fall back to bearer.
	if len(socket) >= 104 {
		return nil, fmt.Errorf("capability broker socket path exceeds the platform limit")
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("create capability broker: %w", err)
	}
	if err := os.Chmod(socket, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	b := &capabilityBroker{session: s, origin: origin, socket: socket,
		client: &http.Client{Timeout: 180 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	b.server = &http.Server{Handler: http.HandlerFunc(b.serve), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 190 * time.Second, MaxHeaderBytes: 8192}
	go func() { _ = b.server.Serve(listener) }()
	return b, nil
}

func (b *capabilityBroker) close() {
	if b != nil {
		_ = b.server.Close()
		_ = os.Remove(b.socket)
	}
}

// Called under runtimeMu. The public file has the same scope schema as legacy
// tools, but no credential bytes. Rotate the generation on each new task; a
// refreshed token for the same task does not invalidate in-flight tool work.
func (b *capabilityBroker) writeRuntime(runtime core.SessionRuntime) (string, error) {
	public := runtime
	public.MachineCapabilityToken = brokerHandle("machine", runtime.MachineCapabilityToken)
	public.ImageCapabilityToken = brokerHandle("image", runtime.ImageCapabilityToken)
	if public.ImageCapabilityToken == "" && runtime.MachineCapabilityToken != "" {
		public.ImageCapabilityToken = brokerHandlePrefix + "machine"
	}
	public.DocumentCapabilityToken = brokerHandle("document", runtime.DocumentCapabilityToken)
	public.EmployeeCommandCapabilityToken = brokerHandle("employee", runtime.EmployeeCommandCapabilityToken)
	public.ProductUpdateCapabilityToken = brokerHandle("product", runtime.ProductUpdateCapabilityToken)
	content, err := taskRuntimeEnvContent(public)
	if err != nil {
		return b.session.taskRuntimeEnvFile, err
	}
	revision := b.revision
	if revision == "" || runtime.TaskID != b.session.runtime.TaskID {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return b.session.taskRuntimeEnvFile, err
		}
		revision = hex.EncodeToString(random[:])
	}
	content += "\nexport TOMAKO_CAPABILITY_SOCKET=" + shellSingleQuote(b.socket)
	content += "\nexport TOMAKO_CAPABILITY_REVISION=" + shellSingleQuote(revision) + "\n"
	if !b.direct {
		content += "export TOMAKO_CAPABILITY_PROXY='1'\n"
	}
	path, err := writeTaskRuntimeEnv(b.session.taskRuntimeEnvFile, content)
	if err == nil {
		b.revision = revision
	}
	return path, err
}

func brokerHandle(kind, value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return brokerHandlePrefix + kind
}

func brokerToken(runtime core.SessionRuntime, kind string) string {
	switch kind {
	case "machine":
		return runtime.MachineCapabilityToken
	case "image":
		return runtime.ImageCapabilityToken
	case "document":
		return runtime.DocumentCapabilityToken
	case "employee":
		return runtime.EmployeeCommandCapabilityToken
	case "product":
		return runtime.ProductUpdateCapabilityToken
	default:
		return ""
	}
}

func brokerReject(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]string{"code": "CAPABILITY_UNAVAILABLE", "message": brokerRejectMessage(status)})
	_, _ = w.Write(body)
}

// The Agent picks its next step from this text alone. Each status says what kind of failure it was, so a restart is
// waited out and a missing permission is reported, without any Portal internals crossing the boundary. The text is
// written in English and asks for the user's language: an instruction in one language pulls the reply toward it.
func brokerRejectMessage(status int) string {
	switch {
	case status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
		return "Tomako is temporarily unavailable (HTTP " + strconv.Itoa(status) + "; probably restarting for a release, usually back within a few minutes). This request got no result: retry a read later; for a write, check its status later before deciding whether to retry with the same requestId."
	case status >= 500:
		return "Tomako had an internal error (HTTP " + strconv.Itoa(status) + ") and gave no reason. It is not a page or argument problem, and retrying unchanged will most likely fail again; tell the user plainly, in the user's language, that this step did not complete."
	case status == http.StatusForbidden:
		return "This task is not permitted to use this capability (HTTP 403). It is the platform's authorization setup; neither retrying nor asking the user to act on a page will fix it. Tell the user plainly, in the user's language."
	case status == http.StatusNotFound:
		return "This capability's endpoint does not exist (HTTP 404); the request was not sent."
	default:
		return "The request was not accepted (HTTP " + strconv.Itoa(status) + "); nothing was done."
	}
}

func (b *capabilityBroker) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.RequestURI() == "/v1/disclaimer" {
		b.serveDisclaimer(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.RequestURI() == "/v1/x-search" {
		b.serveXSearch(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.RequestURI() == "/v1/web-search" {
		b.serveWebSearch(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.RequestURI() == "/v1/visual-convert" && b.direct {
		b.serveVisualConvert(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.RequestURI() == "/v1/visual-asset" && b.direct {
		b.serveVisualAsset(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/portal" {
		brokerReject(w, http.StatusNotFound)
		return
	}
	var input brokerRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, (brokerMaxBody*4/3)+8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	b.session.runtimeMu.RLock()
	runtime, revision, alive := b.session.runtime, b.revision, b.session.alive.Load()
	b.session.runtimeMu.RUnlock()
	token := brokerToken(runtime, input.CapabilityKind)
	if !alive || revision == "" || input.Revision != revision || strings.TrimSpace(token) == "" {
		brokerReject(w, http.StatusForbidden)
		return
	}
	body, err := base64.StdEncoding.DecodeString(input.BodyBase64)
	if err != nil || len(body) > brokerMaxBody {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	endpoint, err := validateBrokerRequest(input, body, runtime, b.origin)
	if err == nil && b.direct && sendsToMethod(input.Method, endpoint.Path, runtime) {
		// On a person's own computer, material goes to a cloud method only through
		// the team tool, which asks the user, keeps the outbound limit and records
		// what was sent. A command must not send it around all three.
		err = fmt.Errorf("methods are started and continued with the team tool")
	}
	if err != nil {
		brokerReject(w, http.StatusForbidden)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), input.Method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	if input.ContentType != "" {
		request.Header.Set("Content-Type", input.ContentType)
	}
	request.Header.Set("X-Tomako-Machine-Capability", token)
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		brokerReject(w, http.StatusServiceUnavailable)
		return
	}
	request.Header.Set("X-Tomako-Machine-Nonce", hex.EncodeToString(nonce[:]))
	response, err := b.client.Do(request)
	if err != nil {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	// No redirect, cookie, location or diagnostic headers leave this boundary.
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	// Server failures stay inside Portal. Client errors carry the same message
	// Portal already shows the person, so the Agent can correct its input
	// instead of mistaking a validation error for missing authority.
	if response.StatusCode >= 500 {
		brokerReject(w, response.StatusCode)
		return
	}
	limit := brokerMaxBody
	if response.StatusCode >= 400 {
		limit = 16 << 10
	}
	result, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil || len(result) > limit {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	if response.StatusCode >= 400 {
		// A marked error keeps its recovery values; any other body is reduced to its message.
		if response.Header.Get("X-Tomako-Public-Error") != "v1" || !validBrokerPublicError(result, response.StatusCode) {
			if result = brokerClientErrorMessage(result, response.StatusCode); result == nil {
				brokerReject(w, response.StatusCode)
				return
			}
		}
		if retry := response.Header.Get("Retry-After"); retry != "" && len(retry) <= 32 {
			w.Header().Set("Retry-After", retry)
		}
	}
	for _, secret := range []string{runtime.MachineCapabilityToken, runtime.ImageCapabilityToken,
		runtime.DocumentCapabilityToken, runtime.EmployeeCommandCapabilityToken, runtime.ProductUpdateCapabilityToken} {
		if secret != "" && bytes.Contains(result, []byte(secret)) {
			brokerReject(w, http.StatusBadGateway)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(result)
}

// The broker keeps only checks Portal cannot make: a fixed origin, a normalized
// path inside the current workspace and product, the current task on paths
// that name it, and bounded methods. Which operation a token may perform is
// decided by Portal's capability scope, so a new Agent endpoint needs no bridge
// release, and an operation Portal does not grant is refused there.
func validateBrokerRequest(input brokerRequest, body []byte, runtime core.SessionRuntime, origin string) (*url.URL, error) {
	deny := func() (*url.URL, error) { return nil, fmt.Errorf("operation outside current capability") }
	u, err := url.Parse(input.URL)
	if err != nil || u.Scheme+"://"+u.Host != origin || u.User != nil || u.Fragment != "" ||
		u.Opaque != "" || u.RawPath != "" || strings.ContainsAny(u.Path, "\\;") || strings.Contains(u.Path, "//") ||
		strings.ContainsAny(input.ContentType, "\r\n") || len(u.RawQuery) > 4096 {
		return deny()
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return deny()
		}
	}
	if input.Method != "GET" && input.Method != "POST" && input.Method != "PATCH" && input.Method != "PUT" {
		return deny()
	}
	if input.Method == "GET" && len(body) != 0 {
		return deny()
	}
	for _, id := range []string{runtime.TaskID, runtime.WorkspaceID, runtime.BrandID} {
		if !taskRuntimeIDPattern.MatchString(id) {
			return deny()
		}
	}
	machine := input.CapabilityKind == "machine" || input.CapabilityKind == "image"
	if input.Method == "POST" && (u.Path == "/api/skill-results" || u.Path == "/api/llm-task-progress") {
		var data map[string]any
		if !machine || json.Unmarshal(body, &data) != nil || data["taskId"] != runtime.TaskID || u.RawQuery != "" {
			return deny()
		}
		return u, nil
	}
	if u.Path == "/api/metadata/invoke" && input.Method == "POST" && machine && u.RawQuery == "" {
		var data struct {
			SubmittedBy string         `json:"submittedBy"`
			Params      map[string]any `json:"params"`
		}
		if json.Unmarshal(body, &data) != nil || data.SubmittedBy != runtime.TaskID ||
			data.Params["workspaceId"] != runtime.WorkspaceID || data.Params["productId"] != runtime.BrandID {
			return deny()
		}
		return u, nil
	}
	if !strings.HasPrefix(u.Path, "/api/workspaces/"+runtime.WorkspaceID+"/products/"+runtime.BrandID+"/") {
		return deny()
	}
	return u, nil
}

var methodRunControlPath = regexp.MustCompile(`^/runs/mr-[0-9a-f]{32}/(stop|clear)$`)

// sendsToMethod reports a write to the product's cloud method API that can carry
// material: everything but stopping a run and clearing its cloud copy.
func sendsToMethod(method, path string, runtime core.SessionRuntime) bool {
	rest, ok := strings.CutPrefix(path, "/api/workspaces/"+runtime.WorkspaceID+"/products/"+runtime.BrandID+"/cmo/methods")
	if !ok || method == "GET" || (rest != "" && rest[0] != '/') {
		return false
	}
	return !methodRunControlPath.MatchString(rest)
}

type brokerXSearchRequest struct {
	Revision        string   `json:"revision"`
	Query           string   `json:"query"`
	Maximum         int      `json:"maximum"`
	AllowedHandles  []string `json:"allowedHandles"`
	ExcludedHandles []string `json:"excludedHandles"`
	FromDate        *string  `json:"fromDate"`
	ToDate          *string  `json:"toDate"`
}

var xHandle = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)

// The existing disclaimer implementation remains the only owner of its prompt,
// model parsing and grounding checks. The sandbox supplies a brief, never a
// provider URL, key, model or executable path.
func (b *capabilityBroker) serveDisclaimer(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision string          `json:"revision"`
		Brief    json.RawMessage `json:"brief"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || len(input.Brief) == 0 || input.Brief[0] != '{' {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	b.session.runtimeMu.RLock()
	runtime, revision, alive := b.session.runtime, b.revision, b.session.alive.Load()
	b.session.runtimeMu.RUnlock()
	if !alive || revision == "" || input.Revision != revision || !imageRuntimeAuthorized(runtime) {
		brokerReject(w, http.StatusForbidden)
		return
	}
	// Routing remains owned by Portal. A specialized helper must follow this
	// task's resolved model and effort, never introduce a second bridge default.
	model, effort := strings.TrimSpace(runtime.GatewayModel), strings.TrimSpace(runtime.ReasoningEffort)
	if model == "" || effort == "" || strings.ContainsAny(model+effort, "\r\n\x00") {
		brokerReject(w, http.StatusServiceUnavailable)
		return
	}
	env := core.MergeEnv(os.Environ(), b.session.extraEnv)
	key := envValue(env, "OPENAI_API_KEY")
	script := filepath.Join(envValue(env, "SKILLS_OL_DIR"), "disclaimer-generator.mjs")
	if !filepath.IsAbs(script) {
		brokerReject(w, http.StatusServiceUnavailable)
		return
	}
	endpoint := "http://127.0.0.1:11446/v1/responses"
	if b.origin == "https://tomako.ai" {
		endpoint = "http://127.0.0.1:11436/v1/responses"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", script, "--broker-execute")
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "PATH" || name == "HOME" || name == "LANG" || name == "TZ" || name == "OPENAI_API_KEY" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "TOMAKO_DISCLAIMER_MODEL_ENDPOINT="+endpoint,
		"TOMAKO_DISCLAIMER_MODEL="+model, "TOMAKO_DISCLAIMER_REASONING_EFFORT="+effort)
	encoded, _ := json.Marshal(map[string]json.RawMessage{"brief": input.Brief})
	cmd.Stdin = bytes.NewReader(encoded)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil || stdout.Len() > 256*1024 || key != "" && bytes.Contains(stdout.Bytes(), []byte(key)) || !json.Valid(stdout.Bytes()) {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(stdout.Bytes())
}

func (b *capabilityBroker) serveXSearch(w http.ResponseWriter, r *http.Request) {
	var input brokerXSearchRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || len(input.Query) == 0 || len(input.Query) > 8000 ||
		input.Maximum < 1 || input.Maximum > 10 || len(input.AllowedHandles) > 20 || len(input.ExcludedHandles) > 20 ||
		(len(input.AllowedHandles) > 0 && len(input.ExcludedHandles) > 0) {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	for _, handle := range append(append([]string{}, input.AllowedHandles...), input.ExcludedHandles...) {
		if !xHandle.MatchString(handle) {
			brokerReject(w, http.StatusBadRequest)
			return
		}
	}
	for _, date := range []*string{input.FromDate, input.ToDate} {
		if date != nil {
			if _, err := time.Parse("2006-01-02", *date); err != nil {
				brokerReject(w, http.StatusBadRequest)
				return
			}
		}
	}
	if input.FromDate != nil && input.ToDate != nil && *input.FromDate > *input.ToDate {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	b.session.runtimeMu.RLock()
	runtime, revision, alive := b.session.runtime, b.revision, b.session.alive.Load()
	b.session.runtimeMu.RUnlock()
	if !alive || revision == "" || input.Revision != revision || !imageRuntimeAuthorized(runtime) {
		brokerReject(w, http.StatusForbidden)
		return
	}
	env := core.MergeEnv(os.Environ(), b.session.extraEnv)
	key := envValue(env, "XAI_API_KEY")
	script := filepath.Join(envValue(env, "SKILLS_OL_DIR"), "scripts", "signals-x-search-worker.py")
	if key == "" || !filepath.IsAbs(script) {
		brokerReject(w, http.StatusServiceUnavailable)
		return
	}
	// Reuse the existing citation-gated implementation and its exact prompt.
	// The request cannot choose code, a file, a model, an endpoint or headers.
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-B", script, "--broker-execute")
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "PATH" || name == "HOME" || name == "LANG" || name == "TZ" ||
			name == "XAI_API_KEY" || name == "XAI_X_SEARCH_ENDPOINT" || name == "XAI_X_SEARCH_MODEL" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if envValue(cmd.Env, "XAI_X_SEARCH_MODEL") == "" {
		cmd.Env = append(cmd.Env, "XAI_X_SEARCH_MODEL=grok-4.5")
	}
	if envValue(cmd.Env, "XAI_X_SEARCH_ENDPOINT") == "" {
		cmd.Env = append(cmd.Env, "XAI_X_SEARCH_ENDPOINT=https://api.x.ai/v1/responses")
	}
	// The revision authorizes the broker call; it is not a worker parameter.
	encoded, _ := json.Marshal(map[string]any{
		"query": input.Query, "maximum": input.Maximum,
		"allowedHandles":  append([]string{}, input.AllowedHandles...),
		"excludedHandles": append([]string{}, input.ExcludedHandles...),
		"fromDate":        input.FromDate, "toDate": input.ToDate,
	})
	cmd.Stdin = bytes.NewReader(encoded)
	// This fixed script caps provider data at 4 MB and validated posts at ten.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil || stdout.Len() > 4_000_000 || bytes.Contains(stdout.Bytes(), []byte(key)) {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	var receipt map[string]any
	if json.Unmarshal(stdout.Bytes(), &receipt) != nil {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	receipt["model"] = "x-search"
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(receipt)
}

const visualConvertTimeout = 120 * time.Second

// serveVisualConvert lays a desktop session's canvas pages out outside the
// sandbox. macOS's sandbox stops every Chromium at launch, so the bridge runs the
// same converter (visual-convert-host.mjs in the shipped tools) with the
// person's own Chrome, its own sandbox on and JavaScript off. The request
// carries only the converter's input: no executable, script, file or URL to
// open. Cloud sessions convert inside their own sandbox and never reach this.
func (b *capabilityBroker) serveVisualConvert(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision string          `json:"revision"`
		Input    json.RawMessage `json:"input"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || len(input.Input) == 0 || input.Input[0] != '{' {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	b.session.runtimeMu.RLock()
	revision, alive := b.revision, b.session.alive.Load()
	b.session.runtimeMu.RUnlock()
	if !alive || revision == "" || input.Revision != revision {
		brokerReject(w, http.StatusForbidden)
		return
	}
	script := b.session.toolScript("visual-convert-host.mjs")
	if script == "" {
		brokerReject(w, http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), visualConvertTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, toolNode(), script)
	cmd.Dir = filepath.Dir(script)
	for _, entry := range core.MergeEnv(os.Environ(), b.session.extraEnv) {
		name, _, _ := strings.Cut(entry, "=")
		if name == "PATH" || name == "HOME" || name == "LANG" || name == "TZ" || name == "TMPDIR" || name == "TOMAKO_VISUAL_ASSETS_DIR" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	encoded, _ := json.Marshal(map[string]json.RawMessage{"input": input.Input})
	cmd.Stdin = bytes.NewReader(encoded)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		brokerReject(w, http.StatusGatewayTimeout)
		return
	}
	if err != nil {
		// The converter's own words (a page it cannot lay out, Chrome missing) are what the Agent acts on.
		message := strings.TrimSpace(stderr.String())
		if message == "" || len(message) > 2000 {
			brokerReject(w, http.StatusBadGateway)
			return
		}
		body, _ := json.Marshal(map[string]string{"code": "VISUAL_CONVERT_FAILED", "message": message})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write(body)
		return
	}
	if stdout.Len() > brokerMaxBody || !json.Valid(stdout.Bytes()) {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(stdout.Bytes())
}

const visualAssetMaxBytes = 20 << 20

// visualAssetURL accepts only the hosts the canvas converter trusts for saved
// pictures (Skills-OL allowedVisualResource): Tomako's static and OSS hosts and
// Tomako's own /media/oss/ path.
func visualAssetURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" || len(raw) > 4096 {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "static.tomako.ai" || host == "tomako-public.oss-cn-hongkong.aliyuncs.com":
		return u, true
	case (host == "tomako.ai" || strings.HasSuffix(host, ".tomako.ai")) && strings.HasPrefix(u.Path, "/media/oss/") && !strings.Contains(u.Path, ".."):
		return u, true
	}
	return nil, false
}

// serveVisualAsset downloads a saved canvas picture for a desktop session, whose
// sandbox has no network of its own (preview, page images and PPTX export draw
// pictures there). Every redirect must stay on the same hosts.
func (b *capabilityBroker) serveVisualAsset(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision string `json:"revision"`
		URL      string `json:"url"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	target, ok := visualAssetURL(input.URL)
	if !ok {
		brokerReject(w, http.StatusForbidden)
		return
	}
	b.session.runtimeMu.RLock()
	revision, alive := b.revision, b.session.alive.Load()
	b.session.runtimeMu.RUnlock()
	if !alive || revision == "" || input.Revision != revision {
		brokerReject(w, http.StatusForbidden)
		return
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if _, ok := visualAssetURL(next.URL.String()); !ok || len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		brokerReject(w, http.StatusBadRequest)
		return
	}
	response, err := client.Do(request)
	if err != nil {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, visualAssetMaxBytes+1))
	if err != nil || response.StatusCode != http.StatusOK || len(body) > visualAssetMaxBytes {
		brokerReject(w, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(body)
}
