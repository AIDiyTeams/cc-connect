package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestThreadParamsIncludeTaskScopedNativeWebSearch(t *testing.T) {
	s := &appServerSession{
		workDir:   "/srv/tomako/workspaces/brand-42",
		model:     "tomako/deepseek-v4-flash-search",
		webSearch: "live",
	}

	params := s.threadRequestParams()
	config, ok := params["config"].(map[string]any)
	if !ok || config["web_search"] != "live" {
		t.Fatalf("thread params missing task-scoped native web search: %#v", params)
	}
	if config["features.default_mode_request_user_input"] != true {
		t.Fatalf("thread params missing Default mode request_user_input feature: %#v", params)
	}
}

func TestThreadParamsEnableDefaultModeRequestUserInputWithoutWebSearch(t *testing.T) {
	s := &appServerSession{workDir: "/srv/tomako"}

	params := s.threadRequestParams()
	config, ok := params["config"].(map[string]any)
	if !ok || config["features.default_mode_request_user_input"] != true {
		t.Fatalf("thread params missing Default mode request_user_input feature: %#v", params)
	}
	if _, ok := config["web_search"]; ok {
		t.Fatalf("thread params unexpectedly enabled web search: %#v", params)
	}
}

func TestBrandAnalysisRuntimeRegistersOnlyDedicatedDynamicTools(t *testing.T) {
	s := &appServerSession{workDir: "/srv/tomako"}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}

	params := s.threadRequestParams()
	tools, ok := params["dynamicTools"].([]map[string]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("dynamic tools = %#v", params["dynamicTools"])
	}
	if tools[0]["name"] != "collect_brand_evidence" || tools[1]["name"] != "publish_brand_analysis_stage" {
		t.Fatalf("unexpected brand tools: %#v", tools)
	}
}

func TestBrandCompletionRequiresAcceptedCoreBeforePublicSuccess(t *testing.T) {
	s := &appServerSession{
		events: make(chan core.Event, 8), currentTurn: "brand-turn",
		runtime:     core.SessionRuntime{Scene: "brand_analysis"},
		brandFlow:   brandAnalysisFlow{evidenceReady: true},
		pendingMsgs: []string{"Core profile completed."},
	}
	s.handleAgentMessageDelta("reply", "Core profile completed.")
	s.completeTurn("brand-turn", nil)
	if len(s.events) != 1 {
		t.Fatalf("unpersisted core leaked success/text events: %d", len(s.events))
	}
	if event := <-s.events; event.Type != core.EventError || event.Error == nil {
		t.Fatalf("missing core was treated as success: %#v", event)
	}
}

func TestAcceptedBrandCoreAndOrdinaryDiscussionCanComplete(t *testing.T) {
	for _, scene := range []string{"brand_analysis", "studio_chat", "kol_creator_discovery"} {
		s := &appServerSession{
			events: make(chan core.Event, 8), currentTurn: "turn",
			runtime:     core.SessionRuntime{Scene: scene},
			brandFlow:   brandAnalysisFlow{corePublished: scene == "brand_analysis"},
			pendingMsgs: []string{"Visible reply"},
		}
		s.completeTurn("turn", nil)
		if text := <-s.events; text.Type != core.EventText || text.Content != "Visible reply" {
			t.Fatalf("%s lost public reply: %#v", scene, text)
		}
		if result := <-s.events; result.Type != core.EventResult || !result.Done {
			t.Fatalf("%s did not complete: %#v", scene, result)
		}
	}
}

func TestBrandAnalysisRuntimeIsAppliedBeforeDeferredThreadCreation(t *testing.T) {
	s := &appServerSession{workDir: "/srv/tomako"}
	s.alive.Store(true)
	if err := s.SetSessionRuntime(core.SessionRuntime{
		Scene:           "brand_analysis",
		GatewayModel:    "tomako/deepseek-v4-flash",
		WebSearch:       "live",
		ReasoningEffort: "low",
	}); err != nil {
		t.Fatalf("SetSessionRuntime: %v", err)
	}

	params := s.threadRequestParams()
	if params["model"] != "tomako/deepseek-v4-flash" {
		t.Fatalf("thread model = %#v", params["model"])
	}
	config, _ := params["config"].(map[string]any)
	if config["web_search"] != "live" {
		t.Fatalf("thread config = %#v", params["config"])
	}
	tools, _ := params["dynamicTools"].([]map[string]any)
	if len(tools) != 2 {
		t.Fatalf("dynamic tools = %#v", params["dynamicTools"])
	}
}

func TestSessionRuntimeReplacesThreadAcrossBrandToolBoundary(t *testing.T) {
	s := &appServerSession{}
	s.alive.Store(true)
	s.threadID.Store("thread-without-brand-tools")

	if err := s.SetSessionRuntime(core.SessionRuntime{Scene: "brand_analysis"}); err != nil {
		t.Fatalf("enter brand runtime: %v", err)
	}
	if got := s.CurrentSessionID(); got != "" {
		t.Fatalf("thread without brand tools was reused: %q", got)
	}

	s.threadID.Store("thread-with-brand-tools")
	s.threadBrandTools = true
	if err := s.SetSessionRuntime(core.SessionRuntime{Scene: "studio_chat"}); err != nil {
		t.Fatalf("leave brand runtime: %v", err)
	}
	if got := s.CurrentSessionID(); got != "" {
		t.Fatalf("brand-tool thread leaked into a non-brand turn: %q", got)
	}
}

func TestBrandAnalysisRuntimeResetsPerTaskFlowOnReusedBrandThread(t *testing.T) {
	s := &appServerSession{}
	s.alive.Store(true)
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}
	s.threadID.Store("warm-brand-thread")
	s.threadBrandTools = true
	s.brandFlow = brandAnalysisFlow{
		evidenceReady:        true,
		corePublished:        true,
		searchAttempts:       1,
		searchCompleted:      true,
		competitorsPublished: true,
	}

	if err := s.SetSessionRuntime(core.SessionRuntime{Scene: "brand_analysis"}); err != nil {
		t.Fatalf("reuse brand runtime: %v", err)
	}
	if got := s.CurrentSessionID(); got != "warm-brand-thread" {
		t.Fatalf("warm brand thread should be reused, got %q", got)
	}
	if s.brandFlow != (brandAnalysisFlow{}) {
		t.Fatalf("brand flow leaked from previous task: %#v", s.brandFlow)
	}
}

func TestBrandAnalysisFlowEnforcesEvidenceCoreSearchCompetitorOrder(t *testing.T) {
	s := &appServerSession{}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}

	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err == nil {
		t.Fatal("core published before evidence")
	}
	if err := s.beginBrandEvidenceCollection(); err != nil {
		t.Fatalf("begin evidence: %v", err)
	}
	if err := s.beginBrandEvidenceCollection(); err == nil {
		t.Fatal("duplicate evidence collection accepted")
	}
	s.finishBrandEvidenceCollection(true)
	if err := s.beginBrandEvidenceCollection(); err == nil {
		t.Fatal("second successful evidence collection accepted")
	}
	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err != nil {
		t.Fatalf("publish core: %v", err)
	}
	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err == nil {
		t.Fatal("duplicate core publication accepted")
	}
	readyCompetitors := map[string]any{"status": "complete", "competitors": []any{map[string]any{"name": "Canva"}}}
	if err := s.advanceBrandAnalysisStage("competitors", readyCompetitors); err == nil {
		t.Fatal("ready competitors published before native web search")
	}
	s.noteBrandWebSearchStarted("search-1")
	if err := s.advanceBrandAnalysisStage("competitors", readyCompetitors); err == nil {
		t.Fatal("ready competitors published while native web search was running")
	}
	s.noteBrandWebSearchCompleted("search-1")
	if err := s.advanceBrandAnalysisStage("competitors", readyCompetitors); err != nil {
		t.Fatalf("publish competitors: %v", err)
	}
	if err := s.advanceBrandAnalysisStage("competitors", readyCompetitors); err == nil {
		t.Fatal("duplicate competitor publication accepted")
	}
}

func TestBrandAnalysisFlowCanCloseUnavailableSearchAfterCore(t *testing.T) {
	s := &appServerSession{}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}
	if err := s.beginBrandEvidenceCollection(); err != nil {
		t.Fatalf("begin evidence: %v", err)
	}
	s.finishBrandEvidenceCollection(true)
	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err != nil {
		t.Fatalf("publish core: %v", err)
	}
	if err := s.advanceBrandAnalysisStage("competitors", map[string]any{
		"status": "unavailable", "competitors": []any{},
	}); err != nil {
		t.Fatalf("close unavailable competitors: %v", err)
	}
}

func TestBrandAnalysisFlowRejectsMultipleNativeSearchAttempts(t *testing.T) {
	s := &appServerSession{}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}
	if err := s.beginBrandEvidenceCollection(); err != nil {
		t.Fatalf("begin evidence: %v", err)
	}
	s.finishBrandEvidenceCollection(true)
	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err != nil {
		t.Fatalf("publish core: %v", err)
	}
	s.noteBrandWebSearchStarted("search-1")
	s.noteBrandWebSearchCompleted("search-1")
	s.noteBrandWebSearchStarted("search-2")
	if err := s.advanceBrandAnalysisStage("competitors", map[string]any{
		"status": "complete", "competitors": []any{map[string]any{"name": "Canva"}},
	}); err == nil {
		t.Fatal("competitors published after multiple search attempts")
	}
}

func TestBrandAnalysisFlowRejectsCoreAfterEarlyNativeSearch(t *testing.T) {
	s := &appServerSession{}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}
	if err := s.beginBrandEvidenceCollection(); err != nil {
		t.Fatalf("begin evidence: %v", err)
	}
	s.finishBrandEvidenceCollection(true)
	s.noteBrandWebSearchStarted("search-too-early")
	if err := s.advanceBrandAnalysisStage("core", map[string]any{}); err == nil {
		t.Fatal("core published after an early native web search")
	}
}

func TestBrandStructuredResultWaitsForQueueCapacityAndDeliveryAck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &appServerSession{ctx: ctx, events: make(chan core.Event, 1)}
	s.events <- core.Event{Type: core.EventThinking}

	done := make(chan error, 1)
	go func() {
		done <- s.publishStructuredResult("core", map[string]any{"productType": "SaaS"})
	}()
	select {
	case err := <-done:
		t.Fatalf("publish returned before queue capacity was available: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	<-s.events
	var event core.Event
	select {
	case event = <-s.events:
	case <-time.After(time.Second):
		t.Fatal("structured result was not enqueued after capacity became available")
	}
	if event.Type != core.EventStructuredResult || event.DeliveryAck == nil {
		t.Fatalf("structured event = %#v", event)
	}
	event.DeliveryAck <- nil
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("publish structured result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("publish did not finish after delivery acknowledgement")
	}
}

func TestBrandStructuredResultReturnsDeliveryFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &appServerSession{ctx: ctx, events: make(chan core.Event, 1)}
	done := make(chan error, 1)
	go func() {
		done <- s.publishStructuredResult("core", map[string]any{"productType": "SaaS"})
	}()
	event := <-s.events
	event.DeliveryAck <- io.ErrClosedPipe
	if err := <-done; err == nil || !strings.Contains(err.Error(), "delivery failed") {
		t.Fatalf("publish error = %v, want delivery failure", err)
	}
}

func TestBrandStageCanRetryAfterDeliveryFailure(t *testing.T) {
	s := &appServerSession{}
	s.runtime = core.SessionRuntime{Scene: "brand_analysis"}
	if err := s.beginBrandEvidenceCollection(); err != nil {
		t.Fatalf("begin evidence: %v", err)
	}
	s.finishBrandEvidenceCollection(true)
	if err := s.beginBrandAnalysisStagePublication("core", map[string]any{}); err != nil {
		t.Fatalf("begin core publication: %v", err)
	}
	s.finishBrandAnalysisStagePublication("core", false)
	if err := s.beginBrandAnalysisStagePublication("core", map[string]any{}); err != nil {
		t.Fatalf("retry core publication: %v", err)
	}
	s.finishBrandAnalysisStagePublication("core", true)
	if err := s.beginBrandAnalysisStagePublication("core", map[string]any{}); err == nil {
		t.Fatal("published core accepted another retry")
	}
}

func TestBrandEvidenceForModelIsBoundedAndExcludesVisualAssets(t *testing.T) {
	long := strings.Repeat("product evidence ", 200)
	pages := make([]any, 0, 12)
	for index := 0; index < 12; index++ {
		pages = append(pages, map[string]any{
			"url":      "https://example.com/product",
			"title":    long,
			"headings": []any{long, long, long, long, long, long, long, long, long},
			"snippets": []any{long, long, long, long, long, long, long, long, long},
		})
	}
	compact := brandEvidenceForModel(map[string]any{
		"brandName":     "Example",
		"evidencePages": pages,
		"logoUrl":       "https://example.com/logo.svg",
		"brandColors":   []any{"#ff0000"},
		"jsonLd": []any{map[string]any{
			"@type": "SoftwareApplication", "name": "Example", "unused": long,
		}},
	})
	encoded, err := json.Marshal(compact)
	if err != nil {
		t.Fatalf("marshal compact evidence: %v", err)
	}
	if len(encoded) > 30_000 {
		t.Fatalf("compact evidence too large: %d bytes", len(encoded))
	}
	if _, exists := compact["logoUrl"]; exists {
		t.Fatalf("visual asset leaked into model evidence: %#v", compact)
	}
	compactPages, _ := compact["evidencePages"].([]any)
	if len(compactPages) != 6 {
		t.Fatalf("evidence pages = %d, want 6", len(compactPages))
	}
}

func TestValidateBrandAnalysisStageKeepsOnlyCoreSemanticFields(t *testing.T) {
	stage, result, err := validateBrandAnalysisStage(map[string]any{
		"stage": "core",
		"result": map[string]any{
			"productType": "SaaS",
			"platforms":   []any{"Web"},
			"audience":    "Marketing teams",
			"keyFeatures": []any{"Generate", "Edit", "Review"},
			"logoUrl":     "https://attacker.invalid/logo.svg",
		},
	})
	if err != nil || stage != "core" {
		t.Fatalf("validate stage: stage=%q err=%v", stage, err)
	}
	if _, ok := result["logoUrl"]; ok {
		t.Fatalf("model must not replace deterministic logo: %#v", result)
	}
}

func TestNormalizeCompetitorCandidatesChecksURLsWithoutVisitingThem(t *testing.T) {
	items := normalizeCompetitorCandidates([]any{
		map[string]any{"name": "Canva", "websiteUrl": "http://www.canva.com/design?utm_source=x#hero", "confidence": "high"},
		map[string]any{"name": "Local", "websiteUrl": "http://127.0.0.1:8080/"},
		map[string]any{"name": "Canva duplicate", "websiteUrl": "https://www.canva.com/other"},
	})
	if len(items) != 1 {
		t.Fatalf("normalized candidates = %#v", items)
	}
	got := items[0].(map[string]any)
	if got["websiteUrl"] != "https://www.canva.com/" || got["confidence"] != "low" {
		t.Fatalf("normalized candidate = %#v", got)
	}
}

func TestBrandAnalysisRejectsPrivateHostsAndInvalidCoreEnums(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "10.0.0.8", "service.internal"} {
		if isPublicHostname(host) {
			t.Fatalf("private host accepted: %s", host)
		}
	}
	if !isPublicHostname("tomako.ai") {
		t.Fatal("public hostname rejected")
	}
	_, _, err := validateBrandAnalysisStage(map[string]any{
		"stage": "core",
		"result": map[string]any{
			"productType": "website",
			"platforms":   []any{"Web"},
			"audience":    "Teams",
			"keyFeatures": []any{"One", "Two", "Three"},
		},
	})
	if err == nil {
		t.Fatal("invalid product type accepted")
	}
}

func TestAppServerSession_ApplyThreadRuntimeState(t *testing.T) {
	s := &appServerSession{}
	effort := "xhigh"

	s.applyThreadRuntimeState("/tmp/project", "gpt-5.4", &effort)

	if got := s.GetWorkDir(); got != "/tmp/project" {
		t.Fatalf("GetWorkDir() = %q, want /tmp/project", got)
	}
	if got := s.GetModel(); got != "gpt-5.4" {
		t.Fatalf("GetModel() = %q, want gpt-5.4", got)
	}
	if got := s.GetReasoningEffort(); got != "xhigh" {
		t.Fatalf("GetReasoningEffort() = %q, want xhigh", got)
	}
}

func TestAppServerSession_SessionRuntimeSelectsTurnModelAndMetadata(t *testing.T) {
	s := &appServerSession{}
	s.alive.Store(true)
	err := s.SetSessionRuntime(core.SessionRuntime{
		Scene:              "brand_analysis",
		LogicalModel:       "VISION_BALANCED_V1",
		GatewayModel:       "tomako/vision-balanced-v1",
		WebSearch:          "live",
		RoutePolicyID:      "rp-vision-balanced",
		RoutePolicyVersion: 7,
		InferenceRequestID: "infer-123",
		RequiredModalities: []string{"TEXT", "IMAGE"},
		WorkspaceID:        "ws-1",
		BrandID:            "brand-1",
		UserID:             "42",
		ChatSessionID:      "csess-1",
		TaskID:             "cmsg-1",
		ReasoningEffort:    "low",
		TurnNo:             2,
	})
	if err != nil {
		t.Fatalf("SetSessionRuntime: %v", err)
	}
	if got := s.GetModel(); got != "tomako/vision-balanced-v1" {
		t.Fatalf("model = %q", got)
	}
	if got := s.getWebSearch(); got != "live" {
		t.Fatalf("web search = %q", got)
	}
	if got := s.GetReasoningEffort(); got != "low" {
		t.Fatalf("reasoning effort = %q", got)
	}
	s.runtime.RouteGrant = "one-turn-fixture"
	metadata := s.responsesAPIClientMetadata()
	if metadata["tomako.route_grant"] != "one-turn-fixture" {
		t.Fatal("missing main grant")
	}
	helper := s.webReaderMetadata(core.HelperModelRoute{LogicalModel: "search", RouteGrant: "reader-fixture"})
	if helper["tomako.route_grant"] != "reader-fixture" || helper["tomako.purpose"] != "web_reader" {
		t.Fatal("reader did not replace the main grant")
	}
	if _, ok := s.webReaderMetadata(core.HelperModelRoute{LogicalModel: "search"})["tomako.route_grant"]; ok {
		t.Fatal("unsigned helper reused the main grant")
	}

	if metadata["tomako.inference_request_id"] != "infer-123" {
		t.Fatalf("metadata = %#v", metadata)
	}
	if metadata["tomako.required_modalities"] != "TEXT,IMAGE" {
		t.Fatalf("required modalities = %q", metadata["tomako.required_modalities"])
	}
	if metadata["tomako.user_id"] != "42" {
		t.Fatalf("user metadata = %#v", metadata)
	}
	if _, ok := metadata["tomako.gateway_model"]; ok {
		t.Fatalf("gateway model must travel as turn/start.model, not metadata: %#v", metadata)
	}
}

func TestAppServerSession_FencedThreadParamsOverrideUnsafeGlobalMode(t *testing.T) {
	s := &appServerSession{
		workDir:            "/srv/tomako/workspaces/brand-42",
		mode:               "yolo",
		permissionsProfile: "tomako-brand-fence",
	}

	params := s.threadRequestParams()
	want := map[string]any{
		"experimentalRawEvents":  false,
		"persistExtendedHistory": false,
		"cwd":                    "/srv/tomako/workspaces/brand-42",
		"config": map[string]any{
			"features.default_mode_request_user_input":  true,
			"shell_environment_policy.set.NODE_OPTIONS": agentNodeOptions,
		},
		"permissions":    "tomako-brand-fence",
		"approvalPolicy": "never",
	}
	if !reflect.DeepEqual(params, want) {
		t.Fatalf("thread params = %#v, want %#v", params, want)
	}
	if _, ok := params["sandbox"]; ok {
		t.Fatalf("fenced thread must select permissions profile instead of legacy sandbox: %#v", params)
	}
}

func TestAppServerSession_FencedTurnKeepsPermissionsProfile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdin := &lockedWriteCloser{}
	s := &appServerSession{
		workDir:            "/srv/tomako/workspaces/brand-42",
		mode:               "yolo",
		permissionsProfile: "tomako-brand-fence",
		stdin:              stdin,
		ctx:                ctx,
		pending:            make(map[int64]chan rpcResponseEnvelope),
	}
	s.alive.Store(true)
	schema := json.RawMessage(`{"type":"object","properties":{"decision":{"enum":["KEEP","REJECT"]}},"required":["decision"],"additionalProperties":false}`)
	if err := s.SetSessionRuntime(core.SessionRuntime{OutputSchema: schema, ReasoningEffort: "high", GatewayModel: "test-model", DeveloperInstructions: "Use the user's language for public findings."}); err != nil {
		t.Fatal(err)
	}
	s.threadID.Store("thread-42")

	done := make(chan error, 1)
	go func() {
		done <- s.Send("update my files", nil, nil)
	}()

	line := waitForWrittenJSONLine(t, stdin)
	var request struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if request.Method != "turn/start" {
		t.Fatalf("method = %q, want turn/start", request.Method)
	}
	mode := request.Params["collaborationMode"].(map[string]any)
	settings := mode["settings"].(map[string]any)
	if mode["mode"] != "default" || settings["model"] != "test-model" || settings["reasoning_effort"] != "high" || !strings.Contains(settings["developer_instructions"].(string), "Use the user's language for public findings.") {
		t.Fatalf("native developer policy/model/effort lost: %#v", mode)
	}
	input := request.Params["input"].([]any)[0].(map[string]any)
	if input["text"] != "update my files" || request.Params["threadId"] != "thread-42" {
		t.Fatal("developer policy contaminated user input or reset conversation history")
	}
	actualSchema, err := json.Marshal(request.Params["outputSchema"])
	if err != nil {
		t.Fatal(err)
	}
	var wantSchema any
	_ = json.Unmarshal(schema, &wantSchema)
	var gotSchema any
	_ = json.Unmarshal(actualSchema, &gotSchema)
	if !reflect.DeepEqual(gotSchema, wantSchema) || request.Params["effort"] != "high" {
		t.Fatalf("native schema/effort lost: %#v", request.Params)
	}
	if request.Params["permissions"] != "tomako-brand-fence" || request.Params["approvalPolicy"] != "never" {
		t.Fatalf("turn permissions = %#v", request.Params)
	}
	if request.Params["cwd"] != "/srv/tomako/workspaces/brand-42" {
		t.Fatalf("turn cwd = %#v", request.Params["cwd"])
	}

	s.handleResponse(rpcResponseEnvelope{
		ID:     request.ID,
		Result: json.RawMessage(`{"turn":{"id":"turn-42"}}`),
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Send() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send() did not complete")
	}
}

func TestAppServerSession_RuntimeSchemaIsCopiedClearedAndPreservesTaskEffort(t *testing.T) {
	s := &appServerSession{}
	s.alive.Store(true)
	schema := json.RawMessage(`{"type":"object"}`)
	defer func() { removeTaskRuntimeEnv(s.currentTaskRuntimeEnvFile()) }()
	if err := s.SetSessionRuntime(core.SessionRuntime{
		OutputSchema: schema, WebSearch: "live", ReasoningEffort: "high",
		TaskID: "schema-authority-test", MachineCapabilityToken: "test-capability",
		TaskAuthorityEnvelopeB64: "test-authority",
	}); err != nil {
		t.Fatal(err)
	}
	schema[0] = '!'
	if string(s.outputSchema()) != `{"type":"object"}` {
		t.Fatal("caller mutation altered active schema")
	}
	low := "low"
	s.applyThreadRuntimeState("", "", &low)
	if s.GetReasoningEffort() != "high" {
		t.Fatal("thread creation replaced the task's high reasoning with a default")
	}
	config := s.threadRequestParams()["config"].(map[string]any)
	if config["web_search"] != "live" || config["model_reasoning_effort"] != "high" {
		t.Fatalf("thread runtime lost: %#v", config)
	}
	if s.currentTaskRuntimeEnvFile() == "" || config["shell_environment_policy.set.TOMAKO_TASK_ENV_FILE"] != s.currentTaskRuntimeEnvFile() || config["features.default_mode_request_user_input"] != true {
		t.Fatal("native schema runtime replaced the trusted task environment or interaction config")
	}
	s.threadID.Store("search-enabled-thread")
	if err := s.SetSessionRuntime(core.SessionRuntime{}); err != nil {
		t.Fatal(err)
	}
	if len(s.outputSchema()) != 0 || s.CurrentSessionID() != "" {
		t.Fatal("previous schema or thread-scoped search leaked into next task")
	}
	if err := s.SetSessionRuntime(core.SessionRuntime{OutputSchema: json.RawMessage(`null`)}); err == nil {
		t.Fatal("invalid schema accepted")
	}
}

func TestAppServerSession_HandleRateLimitsUpdatedCachesUsage(t *testing.T) {
	s := &appServerSession{}
	raw, err := json.Marshal(appServerRateLimitsResponse{
		RateLimits: appServerRateLimitSnapshot{
			LimitID:   "codex",
			PlanType:  "pro",
			Primary:   &appServerRateLimitWindow{UsedPercent: 25, WindowDurationMins: 15, ResetsAt: 1730947200},
			Secondary: &appServerRateLimitWindow{UsedPercent: 42, WindowDurationMins: 60, ResetsAt: 1730950800},
			Credits:   &appServerCreditsSnapshot{HasCredits: true, Unlimited: false},
		},
	})
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}

	s.handleNotification("account/rateLimits/updated", raw)

	report, err := s.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage() returned error: %v", err)
	}
	if report.Provider != "codex" {
		t.Fatalf("provider = %q, want codex", report.Provider)
	}
	if report.Plan != "pro" {
		t.Fatalf("plan = %q, want pro", report.Plan)
	}
	if len(report.Buckets) != 1 {
		t.Fatalf("buckets = %d, want 1", len(report.Buckets))
	}
	if got := report.Buckets[0].Name; got != "codex" {
		t.Fatalf("bucket name = %q, want codex", got)
	}
	if got := report.Buckets[0].Windows[0].WindowSeconds; got != 15*60 {
		t.Fatalf("primary window seconds = %d, want %d", got, 15*60)
	}
	if got := report.Buckets[0].Windows[1].UsedPercent; got != 42 {
		t.Fatalf("secondary used percent = %d, want 42", got)
	}
	if report.Credits == nil || !report.Credits.HasCredits {
		t.Fatalf("credits = %#v, want has credits", report.Credits)
	}
}

func TestAppServerSession_HandleThreadTokenUsageUpdatedCachesContextUsage(t *testing.T) {
	s := &appServerSession{}
	raw, err := json.Marshal(appServerThreadTokenUsageNotification{
		ThreadID: "thread-1",
		TurnID:   "turn-1",
		TokenUsage: struct {
			Total              codexTokenUsage `json:"total"`
			Last               codexTokenUsage `json:"last"`
			ModelContextWindow int             `json:"modelContextWindow"`
		}{
			Total: codexTokenUsage{
				TotalTokens:           52011395,
				InputTokens:           51847383,
				CachedInputTokens:     48187904,
				OutputTokens:          164012,
				ReasoningOutputTokens: 78910,
			},
			Last: codexTokenUsage{
				TotalTokens:           41061,
				InputTokens:           40849,
				CachedInputTokens:     36864,
				OutputTokens:          212,
				ReasoningOutputTokens: 32,
			},
			ModelContextWindow: 258400,
		},
	})
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}

	s.handleNotification("thread/tokenUsage/updated", raw)

	usage := s.GetContextUsage()
	if usage == nil {
		t.Fatal("GetContextUsage() = nil, want cached context usage")
	}
	if usage.UsedTokens != 41061 {
		t.Fatalf("used tokens = %d, want 41061", usage.UsedTokens)
	}
	if usage.BaselineTokens != codexContextBaselineTokens {
		t.Fatalf("baseline tokens = %d, want %d", usage.BaselineTokens, codexContextBaselineTokens)
	}
	if usage.TotalTokens != 41061 {
		t.Fatalf("total tokens = %d, want 41061", usage.TotalTokens)
	}
	if usage.ContextWindow != 258400 {
		t.Fatalf("context window = %d, want 258400", usage.ContextWindow)
	}
	if usage.CachedInputTokens != 36864 {
		t.Fatalf("cached input tokens = %d, want 36864", usage.CachedInputTokens)
	}
	if usage.InputTokens != 40849 {
		t.Fatalf("input tokens = %d, want 40849", usage.InputTokens)
	}
}

func TestAppServerSession_HandleTurnPlanUpdatedEmitsAgentPlan(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 1)}
	raw := json.RawMessage(`{
		"turnId":"turn-1",
		"plan":[
			{"step":"明确 Reddit 帖子角度","status":"completed"},
			{"step":"生成对应封面与配图","status":"inProgress"}
		]
	}`)

	s.handleNotification("turn/plan/updated", raw)

	select {
	case event := <-s.events:
		if event.Type != core.EventPlanUpdate {
			t.Fatalf("event type = %q, want %q", event.Type, core.EventPlanUpdate)
		}
		if len(event.ProgressTasks) != 2 {
			t.Fatalf("tasks = %#v, want 2", event.ProgressTasks)
		}
		if event.ProgressTasks[0].Title != "明确 Reddit 帖子角度" || event.ProgressTasks[0].Status != core.ProgressTaskCompleted {
			t.Fatalf("first task = %#v", event.ProgressTasks[0])
		}
		if event.ProgressTasks[1].Title != "生成对应封面与配图" || event.ProgressTasks[1].Status != core.ProgressTaskInProgress {
			t.Fatalf("second task = %#v", event.ProgressTasks[1])
		}
	default:
		t.Fatal("turn/plan/updated did not emit an event")
	}
}

func TestAppServerSession_AgentMessageDeltaStreamsProvisionalSnapshot(t *testing.T) {
	s := terminalTestSession()
	s.handleItemStarted(map[string]any{"type": "agentMessage", "id": "msg-1", "phase": "final_answer"})
	s.handleAgentMessageDelta("msg-1", "你好，")
	first := <-s.events
	if first.Type != core.EventCommentary || !first.ContentProvisional || first.Content != "你好，" {
		t.Fatalf("not live: %#v", first)
	}
	s.handleAgentMessageDelta("msg-1", "这是流式文字")
	if len(s.events) != 0 {
		t.Fatal("snapshot throttle bypassed")
	}
	s.handleItemCompleted(map[string]any{"type": "agentMessage", "id": "msg-1", "text": "你好，这是流式文字"})
	final := <-s.events
	if final.Type != core.EventText || final.Content != "你好，这是流式文字" || final.TraceID != "msg-1" {
		t.Fatalf("wrong final: %#v", final)
	}
	s.handleItemCompleted(map[string]any{"type": "agentMessage", "id": "msg-1", "phase": "final_answer", "text": "你好，这是流式文字"})
	if len(s.events) != 0 {
		t.Fatal("duplicate completion")
	}
}

func TestAppServerSession_ToolEventsKeepStableTraceID(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 4)}
	s.handleItemStarted(map[string]any{"type": "webSearch", "id": "search-42", "query": "Tomako AI growth"})
	started := <-s.events
	if started.Type != core.EventToolUse || started.TraceID != "search-42" || started.ToolInput != "Tomako AI growth" {
		t.Fatalf("started trace = %#v", started)
	}
	s.handleItemCompleted(map[string]any{"type": "webSearch", "id": "search-42", "query": "Tomako AI growth"})
	completed := <-s.events
	if completed.Type != core.EventToolResult || completed.TraceID != "search-42" {
		t.Fatalf("completed trace = %#v", completed)
	}
}

func TestAppServerSession_ContextCompactionIsAPublicReceipt(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 4)}
	item := map[string]any{"type": "contextCompaction", "id": "compact-1"}
	s.handleItemStarted(item)
	started := <-s.events
	if started.Type != core.EventToolUse || started.TraceID != "compact-1" || started.PublicActivity == nil ||
		*started.PublicActivity != (core.PublicActivity{Kind: "context_compaction", Status: "running"}) {
		t.Fatalf("started = %#v", started)
	}
	s.handleItemCompleted(item)
	completed := <-s.events
	if completed.Type != core.EventToolResult || completed.TraceID != "compact-1" || completed.PublicActivity == nil ||
		*completed.PublicActivity != (core.PublicActivity{Kind: "context_compaction", Status: "returned"}) {
		t.Fatalf("completed = %#v", completed)
	}
}

func TestAppServerSession_WebActionsPreserveURLsAndAllQueries(t *testing.T) {
	for _, action := range []map[string]any{
		{"type": "openPage", "url": "https://example.com/alternatives"},
		{"type": "search", "query": "first query", "queries": []any{"first query", "second query"}},
		{"type": "findInPage", "url": "https://example.com/post", "pattern": "workflow"},
	} {
		t.Run(action["type"].(string), func(t *testing.T) {
			s := &appServerSession{events: make(chan core.Event, 4)}
			item := map[string]any{"type": "webSearch", "id": "native-web-1", "query": "", "action": action}
			s.handleItemStarted(item)
			started := <-s.events
			s.handleItemCompleted(item)
			completed := <-s.events
			for _, content := range []string{started.ToolInput, completed.ToolResult} {
				var decoded map[string]any
				if err := json.Unmarshal([]byte(content), &decoded); err != nil || !reflect.DeepEqual(decoded, action) {
					t.Fatalf("public web action lost: %q, want %#v", content, action)
				}
			}
			if started.TraceID != completed.TraceID || completed.TraceID != "native-web-1" {
				t.Fatal("native action trace changed")
			}
		})
	}
}

func TestAppServerSession_AgentMessageDeltaEmitsMissingTailOnCompletion(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 8)}
	s.handleItemStarted(map[string]any{"type": "agentMessage", "id": "msg-1", "phase": "final_answer"})

	s.handleNotification("item/agentMessage/delta",
		json.RawMessage(`{"itemId":"msg-1","delta":"部分"}`))
	<-s.events

	s.handleItemCompleted(map[string]any{
		"type": "agentMessage",
		"id":   "msg-1",
		"text": "部分文字被跳过",
	})
	tail := <-s.events
	if tail.Type != core.EventText || tail.Content != "部分文字被跳过" {
		t.Fatalf("tail event = %#v", tail)
	}
}

func TestAppServerSession_AgentMessageSeparatorBetweenStreamedItems(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 8)}
	s.handleItemStarted(map[string]any{"type": "agentMessage", "id": "msg-1", "phase": "final_answer"})
	s.handleItemStarted(map[string]any{"type": "agentMessage", "id": "msg-2", "phase": "final_answer"})

	s.handleNotification("item/agentMessage/delta",
		json.RawMessage(`{"itemId":"msg-1","delta":"第一段"}`))
	<-s.events
	s.handleNotification("item/agentMessage/delta",
		json.RawMessage(`{"itemId":"msg-2","delta":"第二段"}`))

	event := <-s.events
	if event.Content != "第二段" || event.TraceID != "msg-2" || !event.ContentProvisional {
		t.Fatalf("second item first delta = %q, want independent provisional item", event.Content)
	}
}

func TestAppServerSession_CompletedFinalMessagesRetainParagraphBoundary(t *testing.T) {
	s := terminalTestSession()
	for _, id := range []string{"a", "b"} {
		s.handleItemCompleted(map[string]any{"type": "agentMessage", "id": id, "phase": "final_answer", "text": id})
	}
	if (<-s.events).Content != "a" || (<-s.events).Content != "\n\nb" {
		t.Fatal("lost paragraph boundary")
	}
}

func TestAppServerSession_UnstreamedAgentMessageStillBuffers(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 8)}

	s.handleItemCompleted(map[string]any{
		"type": "agentMessage",
		"id":   "msg-9",
		"text": "fallback message",
	})
	s.stateMu.Lock()
	pending := len(s.pendingMsgs)
	s.stateMu.Unlock()
	if pending != 1 {
		t.Fatalf("pendingMsgs = %d, want 1 for unstreamed item", pending)
	}
}

func TestMapAppServerRateLimits_PrefersMultiBucketView(t *testing.T) {
	report := mapAppServerRateLimits(appServerRateLimitsResponse{
		RateLimits: appServerRateLimitSnapshot{
			LimitID:  "legacy",
			PlanType: "team",
			Primary:  &appServerRateLimitWindow{UsedPercent: 99, WindowDurationMins: 15},
		},
		RateLimitsByLimitID: map[string]appServerRateLimitSnapshot{
			"codex": {
				LimitID:   "codex",
				LimitName: "Codex",
				PlanType:  "team",
				Primary:   &appServerRateLimitWindow{UsedPercent: 10, WindowDurationMins: 15},
			},
			"codex_other": {
				LimitID:  "codex_other",
				PlanType: "team",
				Primary:  &appServerRateLimitWindow{UsedPercent: 20, WindowDurationMins: 60},
			},
		},
	})

	if report.Plan != "team" {
		t.Fatalf("plan = %q, want team", report.Plan)
	}
	if len(report.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(report.Buckets))
	}
	if report.Buckets[0].Name != "Codex" {
		t.Fatalf("first bucket = %q, want Codex", report.Buckets[0].Name)
	}
	if report.Buckets[1].Name != "codex_other" {
		t.Fatalf("second bucket = %q, want codex_other", report.Buckets[1].Name)
	}
}

func TestAppServerSession_RequestUserInputWaitsForUserUntilSessionEnds(t *testing.T) {
	for _, finish := range []string{"answer", "cancel", "disconnect"} {
		t.Run(finish, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				stdin := &lockedWriteCloser{}
				s := &appServerSession{
					events: make(chan core.Event, 4), ctx: ctx,
					pendingApprovals: make(map[string]chan core.PermissionResult), stdin: stdin,
				}
				s.handleServerRequest(serverRequestProbe(t, `"delayed-question"`, "item/tool/requestUserInput", map[string]any{
					"questions": []any{map[string]any{
						"id": "goal", "question": "Which goal?",
						"options": []any{map[string]any{"label": "Conversion"}},
					}},
				}))
				event := <-s.events
				// Virtual time reproduces a person returning to the panel after
				// the former five-minute timeout, without slowing the test suite.
				time.Sleep(15 * time.Minute)
				synctest.Wait()
				if got := stdin.String(); got != "" {
					t.Fatalf("question answered without user input: %s", got)
				}
				switch finish {
				case "answer":
					if err := s.RespondPermission(event.RequestID, core.PermissionResult{
						Behavior: "allow", UpdatedInput: map[string]any{"answers": map[string]any{"goal": "Conversion"}},
					}); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					cancel()
				case "disconnect":
					s.rejectPendingApprovals(io.EOF)
				}
				synctest.Wait()
				var response struct {
					Result appServerRequestUserInputResponse `json:"result"`
				}
				if err := json.Unmarshal([]byte(stdin.String()), &response); err != nil {
					t.Fatalf("invalid tool response: %v", err)
				}
				if finish == "answer" {
					if got := response.Result.Answers["goal"].Answers; !reflect.DeepEqual(got, []string{"Conversion"}) {
						t.Fatalf("lost delayed answer: %#v", got)
					}
				} else if len(response.Result.Answers) != 0 {
					t.Fatalf("session end invented an answer: %#v", response.Result.Answers)
				}
				if err := s.RespondPermission(event.RequestID, core.PermissionResult{Behavior: "allow"}); err == nil {
					t.Fatal("completed question accepted a late or duplicate answer")
				}
			})
		})
	}
}

func TestAppServerSession_HandleRequestUserInputEmitsAskQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdin := &lockedWriteCloser{}
	s := &appServerSession{
		events:           make(chan core.Event, 4),
		ctx:              ctx,
		pendingApprovals: make(map[string]chan core.PermissionResult),
		stdin:            stdin,
	}

	s.handleServerRequest(serverRequestProbe(t, `"rui-1"`, "item/tool/requestUserInput", map[string]any{
		"threadId": "thread-1",
		"turnId":   "turn-1",
		"itemId":   "call-1",
		"questions": []any{
			map[string]any{
				"id":       "database",
				"header":   "Database",
				"question": "Which database should we use?",
				"isOther":  true,
				"isSecret": false,
				"options": []any{
					map[string]any{"label": "Postgres", "description": "Use the existing relational database"},
					map[string]any{"label": "SQLite", "description": "Keep it embedded"},
				},
			},
		},
	}))

	var event core.Event
	select {
	case event = <-s.events:
	case <-time.After(time.Second):
		t.Fatal("expected AskUserQuestion event")
	}
	if event.Type != core.EventPermissionRequest {
		t.Fatalf("event type = %s, want %s", event.Type, core.EventPermissionRequest)
	}
	if event.ToolName != "AskUserQuestion" {
		t.Fatalf("tool name = %q, want AskUserQuestion", event.ToolName)
	}
	if event.RequestID != `"rui-1"` {
		t.Fatalf("request id = %q, want raw JSON id", event.RequestID)
	}
	if len(event.Questions) != 1 {
		t.Fatalf("questions = %d, want 1", len(event.Questions))
	}
	q := event.Questions[0]
	if q.ID != "database" {
		t.Fatalf("question id = %q, want database", q.ID)
	}
	if q.Question != "Which database should we use?" || q.Header != "Database" {
		t.Fatalf("question = %#v", q)
	}
	if len(q.Options) != 2 || q.Options[0].Label != "Postgres" || q.Options[1].Description != "Keep it embedded" {
		t.Fatalf("options = %#v", q.Options)
	}
	if q.Options[0].ID != "database-option-1" || q.Options[1].ID != "database-option-2" {
		t.Fatalf("option ids = %#v", q.Options)
	}
	if stdin.String() != "" {
		t.Fatalf("request_user_input should not write before the answer, got %q", stdin.String())
	}
}

func TestAppServerSession_HandleRequestUserInputPreservesIDKeyedMultiSelectAnswers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdin := &lockedWriteCloser{}
	s := &appServerSession{
		events:           make(chan core.Event, 4),
		ctx:              ctx,
		pendingApprovals: make(map[string]chan core.PermissionResult),
		stdin:            stdin,
	}

	s.handleServerRequest(serverRequestProbe(t, `"rui-2"`, "item/tool/requestUserInput", map[string]any{
		"threadId": "thread-1",
		"turnId":   "turn-1",
		"itemId":   "call-2",
		"questions": []any{
			map[string]any{
				"id":       "database",
				"header":   "Database",
				"question": "Which database should we use?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "Use the existing relational database"},
					map[string]any{"label": "SQLite", "description": "Keep it embedded"},
				},
			},
		},
	}))

	var event core.Event
	select {
	case event = <-s.events:
	case <-time.After(time.Second):
		t.Fatal("expected AskUserQuestion event")
	}
	if err := s.RespondPermission(event.RequestID, core.PermissionResult{
		Behavior: "allow",
		UpdatedInput: map[string]any{
			"answers": map[string]any{
				"database": "Postgres, SQLite",
			},
		},
	}); err != nil {
		t.Fatalf("RespondPermission() error = %v", err)
	}

	line := waitForWrittenJSONLine(t, stdin)
	var envelope struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Result  struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &envelope); err != nil {
		t.Fatalf("decode response %q: %v", line, err)
	}
	if envelope.JSONRPC != "2.0" || envelope.ID != "rui-2" {
		t.Fatalf("envelope = %#v", envelope)
	}
	got := envelope.Result.Answers["database"].Answers
	if len(got) != 1 || got[0] != "Postgres, SQLite" {
		t.Fatalf("answers[database] = %#v, want [Postgres, SQLite]", got)
	}
}

func TestAppServerRequestUserInputResponseRetainsLegacyQuestionTextAnswers(t *testing.T) {
	response := appServerRequestUserInputResponseFromResult(
		[]appServerRequestUserInputQuestion{{
			ID:       "database",
			Question: "Which database should we use?",
		}},
		core.PermissionResult{
			Behavior: "allow",
			UpdatedInput: map[string]any{
				"answers": map[string]any{
					"Which database should we use?": "Postgres",
				},
			},
		},
	)

	got := response.Answers["database"].Answers
	if len(got) != 1 || got[0] != "Postgres" {
		t.Fatalf("answers[database] = %#v, want [Postgres]", got)
	}
}

var _ interface {
	GetUsage(context.Context) (*core.UsageReport, error)
} = (*appServerSession)(nil)

var _ interface {
	GetContextUsage() *core.ContextUsage
} = (*appServerSession)(nil)

type lockedWriteCloser struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriteCloser) Close() error { return nil }

func (w *lockedWriteCloser) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

var _ io.WriteCloser = (*lockedWriteCloser)(nil)

func serverRequestProbe(t *testing.T, idJSON, method string, params any) map[string]json.RawMessage {
	t.Helper()
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	methodJSON, err := json.Marshal(method)
	if err != nil {
		t.Fatalf("marshal method: %v", err)
	}
	return map[string]json.RawMessage{
		"id":     json.RawMessage(idJSON),
		"method": methodJSON,
		"params": paramsJSON,
	}
}

func waitForWrittenJSONLine(t *testing.T, w *lockedWriteCloser) string {
	t.Helper()
	deadline := time.After(time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for JSON response, buffer=%q", w.String())
		case <-ticker.C:
			for _, line := range strings.Split(w.String(), "\n") {
				line = strings.TrimSpace(line)
				if line != "" {
					return line
				}
			}
		}
	}
}

func TestFencedWorkspacesStartCodexWithoutThePluginMarketplace(t *testing.T) {
	fenced := strings.Join((&appServerSession{permissionsProfile: "tomako-brand-fence"}).startupArgs(), " ")
	if !strings.Contains(fenced, "-c features.plugins=false") {
		t.Fatalf("fenced startup keeps plugins on: %s", fenced)
	}
	if unfenced := strings.Join((&appServerSession{}).startupArgs(), " "); strings.Contains(unfenced, "features.plugins") {
		t.Fatalf("unfenced startup changed plugins: %s", unfenced)
	}
}
