package codex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const testResultID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func externalDataToolNames(params map[string]any) []string {
	tools, _ := params["dynamicTools"].([]map[string]any)
	var names []string
	for _, tool := range tools {
		names = append(names, tool["name"].(string))
	}
	return names
}

func TestExternalDataToolOnlyForFlaggedPublicResearch(t *testing.T) {
	s := webReadTestSession(t, "")
	writeWebSearchConfig(t, "DEEPSEEK_API_KEY=ds\n")
	s.runtime.DeveloperInstructions = "research"
	s.developerInstructionsManaged = true

	// The flag alone does nothing outside public research.
	s.runtime.ResearchExternalData = true
	if names := externalDataToolNames(s.threadRequestParams()); strings.Contains(strings.Join(names, ","), externalDataToolName) {
		t.Fatalf("ordinary conversation got the external data tool: %v", names)
	}

	// Research without the flag keeps exactly its current tools and base.
	s.runtime.ToolProfile = core.ToolProfilePublicResearch
	s.runtime.ResearchExternalData = false
	params := s.threadRequestParams()
	if names := externalDataToolNames(params); strings.Join(names, ",") != webSearchToolName+","+webReadToolName {
		t.Fatalf("unflagged research tools changed: %v", names)
	}
	if params["baseInstructions"] != publicResearchBaseInstructions {
		t.Fatal("unflagged research base changed")
	}

	s.runtime.ResearchExternalData = true
	params = s.threadRequestParams()
	names := externalDataToolNames(params)
	if strings.Join(names, ",") != webSearchToolName+","+webReadToolName+","+externalDataToolName {
		t.Fatalf("flagged research tools: %v", names)
	}
	if params["config"].(map[string]any)["features.shell_tool"] != false {
		t.Fatal("external data reopened the shell")
	}
	if base := params["baseInstructions"].(string); !strings.HasSuffix(base, "\n"+researchExternalDataMarker) {
		t.Fatal("flagged research thread is not pinned by its marker")
	}
	tool := externalDataDynamicTool()
	description := tool["description"].(string)
	for _, want := range []string{"Read-only", "keyword difficulty", "G2", "Product Hunt", "Reddit", "AI answer engines", "citationMarkdown"} {
		if !strings.Contains(description, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	schema := tool["inputSchema"].(map[string]any)
	if schema["additionalProperties"] != false || len(schema["properties"].(map[string]any)) != 14 {
		t.Fatalf("schema: %#v", schema)
	}

	// First-visit research keeps its search marker before the external marker.
	s.runtime.FirstVisitSearch = true
	if base := s.threadRequestParams()["baseInstructions"].(string); !strings.HasSuffix(base, "\n"+firstVisitSearchMarker+"\n"+researchExternalDataMarker) {
		t.Fatalf("first-visit marker order: %q", base[len(base)-80:])
	}
}

func TestExternalDataToolCallRefusedWithoutTheFlag(t *testing.T) {
	s := webReadTestSession(t, "")
	s.runtime.ToolProfile = core.ToolProfilePublicResearch
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	s.stdin = writer
	s.handleDynamicToolCall(json.RawMessage(`9`), json.RawMessage(`{"tool":"tomako_external_data","arguments":{"action":"discover","query":"kd"}}`))
	var response struct {
		Result struct {
			Success bool `json:"success"`
		} `json:"result"`
	}
	if err := json.NewDecoder(reader).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Result.Success {
		t.Fatal("unflagged research executed external data")
	}
}

func TestBuildExternalDataRequestMirrorsTheSkillClient(t *testing.T) {
	runtime := core.SessionRuntime{WorkspaceID: "ws-a", BrandID: "b-a"}
	base := "https://test.tomako.ai/api/workspaces/ws-a/products/b-a/external-data/"
	build := func(arguments map[string]any) *externalDataRequest {
		t.Helper()
		request, err := buildExternalDataRequest("https://test.tomako.ai", runtime, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	query := func(raw string) url.Values {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.Query()
	}

	discover := build(map[string]any{"action": "discover", "query": "US keyword difficulty", "provider": "semrush"})
	if discover.Method != "GET" || !strings.HasPrefix(discover.URL, base+"discover?") || len(discover.Body) != 0 ||
		query(discover.URL).Get("query") != "US keyword difficulty" || query(discover.URL).Get("provider") != "semrush" {
		t.Fatalf("discover: %+v", discover)
	}

	describe := build(map[string]any{"action": "describe", "operationId": "semrush_kd", "arguments": map[string]any{"phrase": "crm"}, "view": "full"})
	if describe.Method != "GET" || !strings.HasPrefix(describe.URL, base+"describe?") || describe.View != "full" ||
		query(describe.URL).Get("operationId") != "semrush_kd" || query(describe.URL).Get("arguments") != `{"phrase":"crm"}` || query(describe.URL).Has("view") {
		t.Fatalf("describe: %+v", describe)
	}

	execute := build(map[string]any{"action": "execute", "requestId": "kd-crm-1", "operationId": "semrush_kd",
		"contractRevision": "rev-3", "arguments": map[string]any{"phrase": "crm", "database": "us"}, "maxPriceUsd": 0.1})
	var body map[string]any
	if err := json.Unmarshal(execute.Body, &body); err != nil {
		t.Fatal(err)
	}
	if execute.Method != "POST" || execute.URL != base+"execute" || body["requestId"] != "kd-crm-1" || body["operationId"] != "semrush_kd" ||
		body["contractRevision"] != "rev-3" || body["maxPriceUsd"] != 0.1 || body["arguments"].(map[string]any)["database"] != "us" || body["action"] != nil {
		t.Fatalf("execute: %+v %s", execute, execute.Body)
	}

	read := build(map[string]any{"action": "read", "resultId": testResultID, "pointer": "/data/items", "offset": float64(20), "limit": float64(10),
		"select": []any{"/keyword", "/keyword_info/search_volume"}})
	values := query(read.URL)
	if read.Method != "GET" || !strings.HasPrefix(read.URL, base+"results/"+testResultID+"?") || values.Get("pointer") != "/data/items" ||
		values.Get("offset") != "20" || values.Get("limit") != "10" || values.Get("select") != `["/keyword","/keyword_info/search_volume"]` {
		t.Fatalf("read: %+v", read)
	}

	for name, arguments := range map[string]map[string]any{
		"unknown action":       {"action": "delete"},
		"discover needs query": {"action": "discover"},
		"field of another act": {"action": "discover", "query": "x", "resultId": testResultID},
		"describe needs id":    {"action": "describe"},
		"bad view":             {"action": "describe", "operationId": "x", "view": "short"},
		"execute needs id":     {"action": "execute", "operationId": "x"},
		"bad price":            {"action": "execute", "operationId": "x", "requestId": "r", "maxPriceUsd": -1.0},
		"bad result id":        {"action": "read", "resultId": "../../admin"},
		"fractional offset":    {"action": "read", "resultId": testResultID, "offset": 1.5},
		"bad select":           {"action": "read", "resultId": testResultID, "select": []any{"keyword"}},
		"bad select escape":    {"action": "read", "resultId": testResultID, "select": []any{"/a~2"}},
		"empty select":         {"action": "read", "resultId": testResultID, "select": []any{}},
	} {
		if _, err := buildExternalDataRequest("https://test.tomako.ai", runtime, arguments); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := buildExternalDataRequest("https://evil.example", runtime, map[string]any{"action": "discover", "query": "x"}); err == nil {
		t.Error("untrusted origin accepted")
	}
	if _, err := buildExternalDataRequest("https://tomako.ai", core.SessionRuntime{WorkspaceID: "ws/../x", BrandID: "b"}, map[string]any{"action": "discover", "query": "x"}); err == nil {
		t.Error("unsafe workspace accepted")
	}
}

type externalDataCapture struct {
	method, path, query, capability, nonce, contentType string
	body                                                []byte
}

// externalDataTestServer points the tool at a TLS test Portal for one test.
func externalDataTestServer(t *testing.T, s *appServerSession, handler func(http.ResponseWriter, *http.Request)) *[]externalDataCapture {
	t.Helper()
	captured := &[]externalDataCapture{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*captured = append(*captured, externalDataCapture{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Tomako-Machine-Capability"),
			r.Header.Get("X-Tomako-Machine-Nonce"), r.Header.Get("Content-Type"), body})
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	previousOrigins, previousClient := externalDataTrustedOrigins, externalDataHTTPClient
	externalDataTrustedOrigins = map[string]bool{server.URL: true}
	client := server.Client()
	client.CheckRedirect = previousClient.CheckRedirect
	externalDataHTTPClient = client
	t.Cleanup(func() { externalDataTrustedOrigins, externalDataHTTPClient = previousOrigins, previousClient })
	s.extraEnv = append(s.extraEnv, "SKILL_RESULT_API_URL="+server.URL+"/")
	s.runtime.ToolProfile = core.ToolProfilePublicResearch
	s.runtime.ResearchExternalData = true
	return captured
}

func TestExternalDataCallsPortalWithTheMachineCapability(t *testing.T) {
	s := webReadTestSession(t, "")
	captured := externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/execute"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"resultId":"`+testResultID+`","status":"SUCCEEDED","citationMarkdown":"[Semrush](https://www.semrush.com)"}}`)
		case strings.HasSuffix(r.URL.Path, "/describe"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"operationId":"semrush_kd","contractRevision":"rev-3","price":{"amount_usd":0.02},"request_schema":{"type":"object"},"response_schema":{"type":"object","description":"long"}}}`)
		default:
			_, _ = io.WriteString(w, `{"code":0,"data":{"candidates":[{"operationId":"semrush_kd"}]}}`)
		}
	})
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	s.runtime.ImageCapabilityToken = "image-capability-secret"

	out, err := s.callExternalData(map[string]any{"action": "discover", "query": "keyword difficulty"})
	if err != nil || out != `{"candidates":[{"operationId":"semrush_kd"}]}` {
		t.Fatalf("discover: %q %v", out, err)
	}
	out, err = s.callExternalData(map[string]any{"action": "describe", "operationId": "semrush_kd"})
	if err != nil || strings.Contains(out, "response_schema\":{") || !strings.Contains(out, `"contractRevision":"rev-3"`) || !strings.Contains(out, "_tomakoDescribeProjection") {
		t.Fatalf("compact describe: %q %v", out, err)
	}
	out, err = s.callExternalData(map[string]any{"action": "describe", "operationId": "semrush_kd", "view": "full"})
	if err != nil || !strings.Contains(out, `"response_schema"`) || strings.Contains(out, "_tomakoDescribeProjection") {
		t.Fatalf("full describe: %q %v", out, err)
	}
	out, err = s.callExternalData(map[string]any{"action": "execute", "requestId": "kd-1", "operationId": "semrush_kd", "contractRevision": "rev-3",
		"arguments": map[string]any{"phrase": "crm"}, "maxPriceUsd": 0.05})
	if err != nil || !strings.Contains(out, "citationMarkdown") {
		t.Fatalf("execute: %q %v", out, err)
	}
	nonce := regexp.MustCompile(`^[a-f0-9]{32}$`)
	seen := map[string]bool{}
	for _, call := range *captured {
		if call.capability != "machine-capability-secret" || !nonce.MatchString(call.nonce) || seen[call.nonce] || call.contentType != "application/json" ||
			!strings.HasPrefix(call.path, "/api/workspaces/ws-a/products/b-a/external-data/") {
			t.Fatalf("request %+v", call)
		}
		seen[call.nonce] = true
	}
	last := (*captured)[len(*captured)-1]
	if last.method != "POST" || !strings.Contains(string(last.body), `"requestId":"kd-1"`) {
		t.Fatalf("execute request %+v", last)
	}

	// Without a machine token the image capability is used, as in the Skill client.
	s.runtime.MachineCapabilityToken = ""
	if _, err = s.callExternalData(map[string]any{"action": "discover", "query": "x"}); err != nil || (*captured)[len(*captured)-1].capability != "image-capability-secret" {
		t.Fatalf("image fallback: %v %+v", err, (*captured)[len(*captured)-1])
	}
	s.runtime.ImageCapabilityToken = ""
	calls := len(*captured)
	if _, err = s.callExternalData(map[string]any{"action": "discover", "query": "x"}); err == nil || len(*captured) != calls {
		t.Fatal("a turn without capability reached Portal")
	}
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	s.runtime.ResearchExternalData = false
	if _, err = s.callExternalData(map[string]any{"action": "discover", "query": "x"}); err == nil || len(*captured) != calls {
		t.Fatal("an unflagged turn reached Portal")
	}
}

func TestExternalDataReportsPortalRefusalsWithoutLeakingCapability(t *testing.T) {
	s := webReadTestSession(t, "")
	status, body := 0, ""
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	for _, tc := range []struct {
		status    int
		body, sub string
	}{
		{402, `{"code":402,"msg":"任务预算不足"}`, "(HTTP 402): 任务预算不足"},
		{200, `{"code":40010,"message":"operationId 未开放"}`, "operationId 未开放"},
		{503, `{"code":503,"msg":"internal stack"}`, "HTTP 503"},
		{200, `not json`, "never replay an execute"},
		{200, `{"code":0,"data":"machine-capability-secret"}`, "withheld"},
	} {
		status, body = tc.status, tc.body
		_, err := s.callExternalData(map[string]any{"action": "discover", "query": "x"})
		if err == nil || !strings.Contains(err.Error(), tc.sub) || strings.Contains(err.Error(), "internal stack") || strings.Contains(err.Error(), "machine-capability-secret") {
			t.Errorf("status %d: %v", tc.status, err)
		}
	}
}

func TestExternalDataTimeoutKeepsTheSameRequestID(t *testing.T) {
	s := webReadTestSession(t, "")
	release := make(chan struct{})
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	previous := externalDataTimeout
	externalDataTimeout = 150 * time.Millisecond
	t.Cleanup(func() { externalDataTimeout = previous })
	if previous != 110*time.Second {
		t.Fatalf("default timeout = %s, want 110s", previous)
	}
	started := time.Now()
	_, err := s.callExternalData(map[string]any{"action": "execute", "requestId": "kd-1", "operationId": "semrush_kd"})
	if err == nil || !strings.Contains(err.Error(), "same requestId") || time.Since(started) > 5*time.Second {
		t.Fatalf("execute timeout: %v after %s", err, time.Since(started))
	}
	if _, err = s.callExternalData(map[string]any{"action": "read", "resultId": testResultID}); err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("read timeout: %v", err)
	}
}

func TestExternalDataTruncatesLargeAnswersAndPointsToRead(t *testing.T) {
	s := webReadTestSession(t, "")
	large := strings.Repeat("词", 4000) // 12000 bytes of multi-byte text
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"resultId":"`+testResultID+`","status":"SUCCEEDED","items":"`+large+`"}}`)
	})
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	previous := externalDataOutputLimit
	externalDataOutputLimit = 1000
	t.Cleanup(func() { externalDataOutputLimit = previous })

	out, err := s.callExternalData(map[string]any{"action": "execute", "requestId": "kd-1", "operationId": "semrush_kd"})
	if err != nil {
		t.Fatal(err)
	}
	head, note, found := strings.Cut(out, "\n\n[truncated: ")
	if !found || len(head) > 1000 || !strings.HasPrefix(head, `{"resultId":"`+testResultID) || !strings.Contains(note, "action=read, resultId="+testResultID) ||
		!strings.Contains(note, "Do not execute again") {
		t.Fatalf("execute truncation: %q", out[len(out)-200:])
	}
	if !strings.HasSuffix(strings.TrimRight(head, "词"), `"items":"`) {
		t.Fatal("truncation split a UTF-8 character")
	}
	out, err = s.callExternalData(map[string]any{"action": "read", "resultId": testResultID, "pointer": "/data"})
	if err != nil || !strings.Contains(out, "[truncated: ") || !strings.Contains(out, "nextOffset") {
		t.Fatalf("read truncation: %v", err)
	}
	externalDataOutputLimit = previous
	if out, err = s.callExternalData(map[string]any{"action": "read", "resultId": testResultID}); err != nil || strings.Contains(out, "[truncated") {
		t.Fatalf("small answer truncated: %v", err)
	}
}

func TestCompactExternalDataDescribeKeepsReferencedResponseSchema(t *testing.T) {
	contract := map[string]any{"contractRevision": "r", "response_schema": map[string]any{"type": "object"}}
	if compact := compactExternalDataDescribe(contract).(map[string]any); compact["response_schema"] != nil || compact["contractRevision"] != "r" {
		t.Fatalf("compact: %#v", compact)
	}
	for _, ref := range []string{"#/response_schema", "#/response_schema/properties/a", "#anchor", "%E0%A4%A"} {
		referenced := map[string]any{"request_schema": map[string]any{"items": []any{map[string]any{"$ref": ref}}}, "response_schema": map[string]any{}}
		if compact := compactExternalDataDescribe(referenced).(map[string]any); compact["response_schema"] == nil {
			t.Errorf("dropped a referenced response schema for %q", ref)
		}
	}
}

func TestResumedResearchThreadRestartsWhenExternalDataShapeChanges(t *testing.T) {
	s := webReadTestSession(t, "")
	s.runtime.ToolProfile = core.ToolProfilePublicResearch
	rollout := filepath.Join(t.TempDir(), "rollout.jsonl")
	write := func(base string) {
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"base_instructions": map[string]any{"text": base}}})
		if err := os.WriteFile(rollout, append(meta, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, previous      string
		firstVisit, enabled bool
		wantChanged         bool
	}{
		{"unflagged unchanged", publicResearchBaseInstructions, false, false, false},
		{"flag added", publicResearchBaseInstructions, false, true, true},
		{"flag kept", publicResearchBaseInstructions + "\n" + researchExternalDataMarker, false, true, false},
		{"flag removed", publicResearchBaseInstructions + "\n" + researchExternalDataMarker, false, false, true},
		{"first visit kept", publicResearchBaseInstructions + "\n" + firstVisitSearchMarker + "\n" + researchExternalDataMarker, true, true, false},
		{"first visit flag removed", publicResearchBaseInstructions + "\n" + firstVisitSearchMarker + "\n" + researchExternalDataMarker, true, false, true},
		{"first visit flag added", publicResearchBaseInstructions + "\n" + firstVisitSearchMarker, true, true, true},
		{"first visit lost", publicResearchBaseInstructions + "\n" + firstVisitSearchMarker + "\n" + researchExternalDataMarker, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.previous)
			s.runtime.FirstVisitSearch, s.runtime.ResearchExternalData = tc.firstVisit, tc.enabled
			if got := s.resumedToolProfileChanged(readRolloutProfile(rollout)); got != tc.wantChanged {
				t.Fatalf("changed = %v, want %v", got, tc.wantChanged)
			}
			// The marker this session would write is exactly what resume accepts.
			s.runtime.DeveloperInstructions = "research"
			write(s.baseInstructionsOverride())
			if s.resumedToolProfileChanged(readRolloutProfile(rollout)) {
				t.Fatal("a thread created with the current shape reads as changed")
			}
			// Fenced application threads store the same base followed by the static sandbox note.
			params, config := map[string]any{"baseInstructions": s.baseInstructionsOverride()}, map[string]any{}
			s.permissionsProfile = "tomako"
			s.shareFencedPromptPrefix(params, config)
			s.permissionsProfile = ""
			write(params["baseInstructions"].(string))
			if s.resumedToolProfileChanged(readRolloutProfile(rollout)) {
				t.Fatal("a fenced thread created with the current shape reads as changed")
			}
			if tc.wantChanged {
				write(tc.previous + "\n\n" + fencedSandboxNote + "\n")
				if !s.resumedToolProfileChanged(readRolloutProfile(rollout)) {
					t.Fatal("the sandbox note hid a real profile change")
				}
			}
		})
	}
}

func TestExternalDataFlagChangeStartsFreshResearchThread(t *testing.T) {
	s := webReadTestSession(t, "")
	runtime := s.runtime
	runtime.ToolProfile = core.ToolProfilePublicResearch
	runtime.DeveloperInstructions = "research"
	if err := s.SetSessionRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	s.threadID.Store("research-history")
	runtime.TaskID = "review"
	if err := s.SetSessionRuntime(runtime); err != nil || s.CurrentSessionID() != "research-history" {
		t.Fatalf("same shape lost history: %v", err)
	}
	runtime.ResearchExternalData = true
	if err := s.SetSessionRuntime(runtime); err != nil || s.CurrentSessionID() != "" {
		t.Fatalf("new tool shape reused the old thread: %v", err)
	}
	s.threadID.Store("external-history")
	runtime.TaskID = "review-2"
	if err := s.SetSessionRuntime(runtime); err != nil || s.CurrentSessionID() != "external-history" {
		t.Fatalf("same external shape lost history: %v", err)
	}
	// Outside research the flag is ignored, so it does not reset an ordinary thread.
	runtime.ToolProfile = ""
	if err := s.SetSessionRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	s.threadID.Store("ordinary")
	runtime.ResearchExternalData = false
	if err := s.SetSessionRuntime(runtime); err != nil || s.CurrentSessionID() != "ordinary" {
		t.Fatalf("ignored flag reset an ordinary thread: %v", err)
	}
}
