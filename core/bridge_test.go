package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// helpers ------------------------------------------------------------------

func TestBridge_CommentarySnapshotsRequireChatCapability(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		stream      bool
	}{
		{"supported", "cmsg-test", true}, {"legacy", "cmsg-test", false}, {"task", "llm-test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs, wsURL := startTestBridge(t, "")
			conn := dialWS(t, wsURL, nil)
			caps := []string{"text", "agent_trace"}
			if tc.stream {
				caps = append(caps, "commentary_stream")
			}
			register(t, conn, "java-backend", caps)
			bp := bs.NewPlatform("proj")
			rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "session", tc.reply)
			for n := int64(1); n <= 2; n++ {
				if err := bp.ReportAgentTrace(context.Background(), rc, AgentTraceEvent{
					Type: EventCommentary, TraceID: "note", Content: fmt.Sprintf("snapshot %d", n), ContentVersion: n, ContentDone: n == 2,
				}); err != nil {
					t.Fatal(err)
				}
			}
			first := readMsg(t, conn)
			if tc.name == "supported" {
				if first["content_version"] != float64(1) || first["content_done"] != false {
					t.Fatalf("missing snapshot metadata: %#v", first)
				}
				last := readMsg(t, conn)
				if last["content_done"] != true || last["trace_id"] != first["trace_id"] {
					t.Fatalf("missing seal: %#v", last)
				}
			} else if first["content"] != "snapshot 2" || first["content_version"] != nil {
				t.Fatalf("legacy consumer received intermediate snapshot: %#v", first)
			}
		})
	}
}

func TestBridge_PublicProgressRetainsPhaseAndTurn(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "agent_trace"})
	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "session", "llm-progress")
	rc.TurnNo = 3
	for _, phase := range []EventType{EventCommentary, EventThinking} {
		if err := bp.ReportAgentTrace(context.Background(), rc, AgentTraceEvent{
			Type: phase, TraceID: "item-1", Content: "progress",
		}); err != nil {
			t.Fatal(err)
		}
		frame := readMsg(t, conn)
		if frame["type"] != "agent_thinking" || frame["phase"] != string(phase) || frame["turn_no"] != float64(3) {
			t.Fatalf("phase/turn lost in bridge frame: %#v", frame)
		}
	}
}

func TestBridge_PartialThinkingReachesChatTurnsOnly(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "agent_trace"})
	bp := bs.NewPlatform("proj")
	adapter := bs.getAdapter("java-backend")
	partial := AgentTraceEvent{Type: EventThinking, Content: "weighing three interview questions", ContentKind: "raw", ContentPartial: true}
	// A backend task persists every thinking frame, so a slice would duplicate the completed block.
	if err := bp.ReportAgentTrace(context.Background(), newBridgeReplyCtx(adapter, "session", "llm-task"), partial); err != nil {
		t.Fatal(err)
	}
	if err := bp.ReportAgentTrace(context.Background(), newBridgeReplyCtx(adapter, "session", "cmsg-chat"), partial); err != nil {
		t.Fatal(err)
	}
	frame := readMsg(t, conn)
	if frame["reply_ctx"] != "cmsg-chat" || frame["phase"] != "thinking" || frame["reasoning_kind"] != "raw" ||
		frame["content"] != "weighing three interview questions" {
		t.Fatalf("chat turn must receive the slice as a raw thinking frame first: %#v", frame)
	}
}

func startTestBridge(t *testing.T, token string) (*BridgeServer, string) {
	t.Helper()
	var bs *BridgeServer
	if token == "" {
		// Use insecure mode for tests without token
		bs = NewBridgeServerInsecure(0, token, "/bridge/ws", nil)
	} else {
		bs = NewBridgeServer(0, token, "/bridge/ws", nil)
	}
	if bs == nil {
		t.Fatalf("failed to create bridge server")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/bridge/ws", bs.handleWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/bridge/ws"
	return bs, wsURL
}

func dialWS(t *testing.T, url string, headers http.Header) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, headers)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func register(t *testing.T, conn *websocket.Conn, platform string, caps []string) {
	t.Helper()
	msg := map[string]any{
		"type":         "register",
		"platform":     platform,
		"capabilities": caps,
	}
	mustWriteJSON(t, conn, msg)
	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	if ack["ok"] != true {
		t.Fatalf("register failed: %v", ack["error"])
	}
	capsOut, _ := ack["runtime_capabilities"].([]any)
	for _, required := range []string{"output_schema_v1", "turn_budget_v1", "team_coordination_tool_v1", "execution_profile_v1", "external_isolation_v1", "turn_steer_v1", "interaction_text_v1", "authority_rotation_v1",
		"sealed_session_v1", "skill_allowlist_v1", "session_purge_v1", "forget_conversation_v1", turnRedeliveryDedupeCapability, "turn_priority_v1"} {
		found := false
		for _, capability := range capsOut {
			if capability == required {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing runtime capability %s: %#v", required, ack)
		}
	}

}

func registerWithMetadata(t *testing.T, conn *websocket.Conn, platform string, caps []string, metadata map[string]any) {
	t.Helper()
	msg := map[string]any{
		"type":         "register",
		"platform":     platform,
		"capabilities": caps,
		"metadata":     metadata,
	}
	mustWriteJSON(t, conn, msg)
	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	if ack["ok"] != true {
		t.Fatalf("register failed: %v", ack["error"])
	}
}

func readMsg(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var m map[string]any
	if err := conn.ReadJSON(&m); err != nil {
		t.Fatalf("read message: %v", err)
	}
	return m
}

func mustWriteJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	if err := conn.WriteJSON(v); err != nil {
		t.Fatalf("write JSON: %v", err)
	}
}

func mustReadJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	if err := conn.ReadJSON(v); err != nil {
		t.Fatalf("read JSON: %v", err)
	}
}

func mustDecodeJSON(t *testing.T, r io.Reader, v any) {
	t.Helper()
	if err := json.NewDecoder(r).Decode(v); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
}

func mustEncodeJSON(t *testing.T, w io.Writer, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode JSON: %v", err)
	}
}

func mustUnmarshalJSON(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}
}

// tests --------------------------------------------------------------------

func TestBridge_RegisterAndConnect(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "test-chat", []string{"text", "buttons"})

	adapters := bs.ConnectedAdapters()
	if len(adapters) != 1 || adapters[0] != "test-chat" {
		t.Fatalf("expected [test-chat], got %v", adapters)
	}
}

func TestBridge_RegisterSendsCapabilitiesSnapshotWhenAdapterSupportsIt(t *testing.T) {
	prevVersion, prevCommit, prevBuildTime := CurrentVersion, CurrentCommit, CurrentBuildTime
	CurrentVersion = "v2.0.0"
	CurrentCommit = "deadbeef"
	CurrentBuildTime = "2026-04-11T00:00:00Z"
	defer func() {
		CurrentVersion = prevVersion
		CurrentCommit = prevCommit
		CurrentBuildTime = prevBuildTime
	}()

	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	e.AddCommand("deploy", "Deploy app", "ship it", "", "", "config")
	bs.RegisterEngine("test-proj", e, bp)

	conn := dialWS(t, wsURL, nil)
	registerWithMetadata(t, conn, "bridge", []string{"text"}, map[string]any{
		"control_plane": []string{bridgeCapabilitiesSnapshotProto},
	})

	msg := readMsg(t, conn)
	if msg["type"] != bridgeCapabilitiesSnapshotType {
		t.Fatalf("type = %v, want %q", msg["type"], bridgeCapabilitiesSnapshotType)
	}
	if got := int(msg["v"].(float64)); got != 1 {
		t.Fatalf("v = %d, want 1", got)
	}
	host, ok := msg["host"].(map[string]any)
	if !ok {
		t.Fatalf("host = %T, want object", msg["host"])
	}
	if host["cc_connect_version"] != "v2.0.0" {
		t.Fatalf("cc_connect_version = %v, want %q", host["cc_connect_version"], "v2.0.0")
	}
	projects, ok := msg["projects"].([]any)
	if !ok || len(projects) != 1 {
		t.Fatalf("projects = %T/%d, want 1 project", msg["projects"], len(projects))
	}
	project, ok := projects[0].(map[string]any)
	if !ok {
		t.Fatalf("project = %T, want object", projects[0])
	}
	if project["project"] != "test-proj" {
		t.Fatalf("project name = %v, want %q", project["project"], "test-proj")
	}
	commands, ok := project["commands"].([]any)
	if !ok || len(commands) == 0 {
		t.Fatalf("commands = %T/%d, want non-empty list", project["commands"], len(commands))
	}
	foundDeploy := false
	for _, raw := range commands {
		cmd, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("command = %T, want object", raw)
		}
		if cmd["name"] == "deploy" {
			foundDeploy = true
		}
	}
	if !foundDeploy {
		t.Fatal("expected deploy command in capabilities snapshot")
	}
}

func TestBridge_AuthRequired(t *testing.T) {
	_, wsURL := startTestBridge(t, "secret123")

	// No auth → should fail
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatal("expected connection to be rejected")
	}
	if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// With auth → should succeed
	headers := http.Header{}
	headers.Set("Authorization", "Bearer secret123")
	conn := dialWS(t, wsURL, headers)
	register(t, conn, "authed-chat", []string{"text"})
}

func TestBridge_AuthQueryParam(t *testing.T) {
	_, wsURL := startTestBridge(t, "qtoken")

	conn := dialWS(t, wsURL+"?token=qtoken", nil)
	register(t, conn, "qp-chat", []string{"text"})
}

func TestBridge_RegisterMissingPlatform(t *testing.T) {
	_, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)

	mustWriteJSON(t, conn, map[string]any{
		"type":         "register",
		"platform":     "",
		"capabilities": []string{"text"},
	})

	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	if ack["ok"] == true {
		t.Fatal("expected registration to fail for empty platform")
	}
}

func TestBridge_MessageRouting(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	var received *Message
	var receivedMu sync.Mutex

	bp := bs.NewPlatform("test-proj")

	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		receivedMu.Lock()
		received = msg
		receivedMu.Unlock()
	}

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "mychat", []string{"text"})

	imgData := base64.StdEncoding.EncodeToString([]byte("fakepng"))
	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "mychat:user1:user1",
		"user_id":     "user1",
		"user_name":   "Alice",
		"content":     "hello bridge",
		"reply_ctx":   "conv-1",
		"images":      []map[string]any{{"mime_type": "image/png", "data": imgData, "file_name": "test.png"}},
	})

	time.Sleep(100 * time.Millisecond)

	receivedMu.Lock()
	defer receivedMu.Unlock()
	if received == nil {
		t.Fatal("expected message to be received")
	}
	if received.Content != "hello bridge" {
		t.Fatalf("content = %q, want %q", received.Content, "hello bridge")
	}
	if received.Platform != "mychat" {
		t.Fatalf("platform = %q, want %q", received.Platform, "mychat")
	}
	if received.UserName != "Alice" {
		t.Fatalf("user_name = %q, want %q", received.UserName, "Alice")
	}
	if len(received.Images) != 1 {
		t.Fatalf("images count = %d, want 1", len(received.Images))
	}
	if received.Images[0].FileName != "test.png" {
		t.Fatalf("image filename = %q, want %q", received.Images[0].FileName, "test.png")
	}
}

type bridgeAuthoritySession struct {
	stubAgentSession
	runtime   SessionRuntime
	prompt    string
	outOfBand bool
}

func (s *bridgeAuthoritySession) SetSessionRuntime(runtime SessionRuntime) error {
	s.runtime = runtime
	return nil
}
func (s *bridgeAuthoritySession) SupportsToolAuthority() bool { return s.outOfBand }
func (s *bridgeAuthoritySession) Send(prompt string, _ []ImageAttachment, _ []FileAttachment) error {
	s.prompt = prompt
	return nil
}

func TestBridge_TrustedRuntimeUnblocksSkillRoutingWithoutModelCredentials(t *testing.T) {
	bs, wsURL := startTestBridge(t, "test-bridge-key")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	received := make(chan *Message, 1)
	bp.handler = func(_ Platform, msg *Message) { received <- msg }
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer test-bridge-key"}})
	register(t, conn, "mychat", []string{"text"})
	runtime := SessionRuntime{TaskID: "llm-test", MachineCapabilityToken: "cap-test", ImageCapabilityToken: "img-test", TaskAuthorityEnvelopeB64: "envelope-test"}
	plain := "/test-skill Read the current value"
	legacyPrompt := promptWithScopedRuntime(runtime, plain)
	for _, tc := range []struct {
		name, content, want string
		runtime             SessionRuntime
	}{
		{"trusted legacy prefix", legacyPrompt, plain, runtime},
		{"user text grants no authority", legacyPrompt, legacyPrompt, SessionRuntime{}},
		{"embedded quotation preserved", "Explain this example: " + legacyPrompt, "Explain this example: " + legacyPrompt, runtime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustWriteJSON(t, conn, map[string]any{
				"type": "message", "msg_id": tc.name, "session_key": "mychat:user1:user1",
				"user_id": "user1", "content": tc.content, "runtime": tc.runtime,
			})
			var msg *Message
			select {
			case msg = <-received:
			case <-time.After(time.Second):
				t.Fatal("bridge did not route the turn")
			}
			if msg.Content != tc.want {
				t.Fatal("trusted prefix handling lost the Skill route or altered user prose")
			}
			if msg.Runtime.MachineCapabilityToken != tc.runtime.MachineCapabilityToken {
				t.Fatal("authority did not travel exclusively through runtime metadata")
			}
			if tc.name != "trusted legacy prefix" {
				return
			}
			session := &bridgeAuthoritySession{outOfBand: true}
			if err := sendWithSessionRuntime(session, msg.Runtime, msg.Content, nil, nil); err != nil {
				t.Fatal(err)
			}
			if session.prompt != plain || session.runtime.MachineCapabilityToken != "cap-test" {
				t.Fatal("tool-capable session received credentials in model prompt or lost scoped authority")
			}
			legacy := &bridgeAuthoritySession{}
			if err := sendWithSessionRuntime(legacy, msg.Runtime, msg.Content, nil, nil); err != nil {
				t.Fatal(err)
			}
			if legacy.prompt != legacyPrompt {
				t.Fatal("legacy adapter compatibility lost")
			}
		})
	}
}

func TestBridge_MessageWithoutEngineReturnsTypedRejection(t *testing.T) {
	_, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m-no-engine",
		"session_key": "java-backend:tn:1:project:missing",
		"user_id":     "1",
		"content":     "hello",
		"reply_ctx":   "cmsg-no-engine",
	})

	msg := readMsg(t, conn)
	if msg["type"] != "turn_status" || msg["state"] != "rejected" {
		t.Fatalf("unexpected rejection frame: %v", msg)
	}
	if msg["reply_ctx"] != "cmsg-no-engine" || msg["code"] != "ENGINE_UNAVAILABLE" {
		t.Fatalf("unexpected rejection identity: %v", msg)
	}
}

func TestBridge_MessageWithoutHandlerReturnsTypedRejection(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = nil

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})
	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m-no-handler",
		"session_key": "java-backend:tn:1:project:test-proj",
		"user_id":     "1",
		"content":     "hello",
		"reply_ctx":   "cmsg-no-handler",
		"project":     "test-proj",
	})

	msg := readMsg(t, conn)
	if msg["type"] != "turn_status" || msg["state"] != "rejected" {
		t.Fatalf("unexpected rejection frame: %v", msg)
	}
	if msg["reply_ctx"] != "cmsg-no-handler" || msg["code"] != "ENGINE_NOT_READY" {
		t.Fatalf("unexpected rejection identity: %v", msg)
	}
}

type bridgeInteractionResponse struct {
	requestID string
	result    PermissionResult
}

type bridgeInteractionAgentSession struct {
	*blockingSendAgentSession
	responses chan bridgeInteractionResponse
}

func newBridgeInteractionAgentSession(id string) *bridgeInteractionAgentSession {
	return &bridgeInteractionAgentSession{
		blockingSendAgentSession: newBlockingSendSession(id),
		responses:                make(chan bridgeInteractionResponse, 1),
	}
}

func (s *bridgeInteractionAgentSession) RespondPermission(requestID string, result PermissionResult) error {
	s.responses <- bridgeInteractionResponse{requestID: requestID, result: result}
	return nil
}

func TestBridge_CodexQuestionInteractionRoundTrip(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	sess := newBridgeInteractionAgentSession("codex-interaction")
	e := NewEngine("test-proj", &controllableAgent{nextSession: sess}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions"})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m-interaction-1",
		"session_key": "bridge:room-1:user-1",
		"user_id":     "user-1",
		"content":     "Ask me which database to use",
		"reply_ctx":   "llm-interaction-1",
	})

	select {
	case <-sess.sendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("agent prompt did not start")
	}

	sess.events <- Event{
		Type:         EventPermissionRequest,
		RequestID:    `"rui-live-1"`,
		ToolName:     "AskUserQuestion",
		ToolInput:    `{"questions":[{"id":"database","question":"Which database should we use?"}]}`,
		ToolInputRaw: map[string]any{"questions": []any{map[string]any{"id": "database", "question": "Which database should we use?"}}},
		Questions: []UserQuestion{{
			ID:       "database",
			Header:   "Database",
			Question: "Which database should we use?",
			Options: []UserQuestionOption{
				{ID: "postgres", Label: "PostgreSQL", Description: "Use the existing relational database"},
				{ID: "sqlite", Label: "SQLite", Description: "Keep it embedded"},
			},
		}},
	}

	request := readMsg(t, conn)
	if request["type"] != "interaction_requested" {
		t.Fatalf("type = %q, want interaction_requested", request["type"])
	}
	interactionID, _ := request["interaction_id"].(string)
	if interactionID == "" {
		t.Fatal("interaction_id should be present")
	}
	questions, ok := request["questions"].([]any)
	if !ok || len(questions) != 1 {
		t.Fatalf("questions = %#v, want one question", request["questions"])
	}
	question, ok := questions[0].(map[string]any)
	if !ok || question["id"] != "database" || question["question"] != "Which database should we use?" {
		t.Fatalf("question = %#v", questions[0])
	}

	mustWriteJSON(t, conn, map[string]any{
		"type":           "respond_interaction",
		"session_key":    "bridge:room-1:user-1",
		"reply_ctx":      "llm-interaction-1",
		"interaction_id": interactionID,
		"answers": map[string][]string{
			"database": {"postgres"},
		},
	})

	select {
	case response := <-sess.responses:
		if response.requestID != `"rui-live-1"` {
			t.Fatalf("native request id = %q, want raw Codex JSON-RPC id", response.requestID)
		}
		answers, ok := response.result.UpdatedInput["answers"].(map[string]any)
		if !ok || answers["database"] != "PostgreSQL" {
			t.Fatalf("Codex answers = %#v, want database=PostgreSQL", response.result.UpdatedInput["answers"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("respond_interaction did not reach the Codex session")
	}

	close(sess.unblock)
	sess.events <- Event{Type: EventResult, Content: "done", Done: true}
}

// A desktop Codex asks before running a command outside its sandbox; the
// person sees the exact command, and "allow for this conversation" approves
// the requests that follow, as in Codex.
func TestBridge_CodexApprovalShowsCommandAndAllowsForConversation(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	sess := newBridgeInteractionAgentSession("codex-approval")
	e := NewEngine("test-proj", &controllableAgent{nextSession: sess}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions"})
	mustWriteJSON(t, conn, map[string]any{
		"type": "message", "msg_id": "m-approval-1", "session_key": "bridge:room-1:user-1",
		"user_id": "user-1", "content": "Push my changes", "reply_ctx": "llm-approval-1",
	})
	select {
	case <-sess.sendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("agent prompt did not start")
	}

	sess.events <- Event{Type: EventPermissionRequest, RequestID: `"approve-1"`, ToolName: "Bash",
		ToolInput: "git push origin main\n(in /Users/a/site)", ToolInputRaw: map[string]any{"command": "git push origin main"},
		ApprovalReason: "Publish your finished changes to GitHub?"}
	request := readMsg(t, conn)
	if request["type"] != "interaction_requested" || request["kind"] != "approval" {
		t.Fatalf("request = %#v", request)
	}
	if request["tool_name"] != "Bash" || request["input_preview"] != "git push origin main\n(in /Users/a/site)" {
		t.Fatalf("the person must see the command: %#v", request)
	}
	if request["approval_reason"] != "Publish your finished changes to GitHub?" {
		t.Fatalf("the person must see why the Agent asks: %#v", request)
	}
	options, _ := request["options"].([]any)
	if len(options) != 3 {
		t.Fatalf("options = %#v", request["options"])
	}
	mustWriteJSON(t, conn, map[string]any{
		"type": "respond_interaction", "session_key": "bridge:room-1:user-1", "reply_ctx": "llm-approval-1",
		"interaction_id": request["interaction_id"], "decision": "allow_all",
	})
	for _, want := range []string{`"approve-1"`, `"approve-2"`} {
		if want == `"approve-2"` {
			sess.events <- Event{Type: EventPermissionRequest, RequestID: want, ToolName: "Bash", ToolInput: "npm install"}
		}
		select {
		case response := <-sess.responses:
			if response.requestID != want || response.result.Behavior != "allow" {
				t.Fatalf("response = %+v, want %s allowed", response, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s was not answered", want)
		}
	}
	close(sess.unblock)
	sess.events <- Event{Type: EventResult, Content: "done", Done: true}
}

func TestBridge_InteractionResponseRoutesPendingAcrossEnginesWithoutProject(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	targetPlatform := bs.NewPlatform("target-proj")
	targetSession := newBridgeInteractionAgentSession("target-session")
	targetEngine := NewEngine("target-proj", &controllableAgent{nextSession: targetSession}, []Platform{targetPlatform}, "", LangEnglish)
	bs.RegisterEngine("target-proj", targetEngine, targetPlatform)

	otherPlatform := bs.NewPlatform("other-proj")
	otherEngine := NewEngine("other-proj", &stubAgent{}, []Platform{otherPlatform}, "", LangEnglish)
	bs.RegisterEngine("other-proj", otherEngine, otherPlatform)

	sessionKey := "bridge:room-multi:user-1"
	targetEngine.interactiveMu.Lock()
	targetEngine.interactiveStates["workspace-a:"+sessionKey] = &interactiveState{
		agentSession: targetSession,
		pending: &pendingPermission{
			RequestID:     `"rui-multi-1"`,
			InteractionID: "interaction-multi-1",
			ToolName:      "AskUserQuestion",
			ToolInput:     map[string]any{"questions": []any{}},
			Questions: []UserQuestion{{
				ID:       "mode",
				Question: "Which mode?",
				Options:  []UserQuestionOption{{ID: "advice", Label: "Advice only"}},
			}},
			Resolved: make(chan struct{}),
		},
	}
	targetEngine.interactiveMu.Unlock()

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions"})
	mustWriteJSON(t, conn, map[string]any{
		"type":           "respond_interaction",
		"session_key":    sessionKey,
		"reply_ctx":      "llm-multi-1",
		"interaction_id": "interaction-multi-1",
		"answers": map[string][]string{
			"mode": {"advice"},
		},
	})

	select {
	case response := <-targetSession.responses:
		if response.requestID != `"rui-multi-1"` {
			t.Fatalf("native request id = %q, want raw Codex JSON-RPC id", response.requestID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("respond_interaction without project did not reach the pending engine")
	}
}

type refreshingInteractionAgentSession struct {
	*bridgeInteractionAgentSession
	refreshed chan SessionRuntime
}

func (s *refreshingInteractionAgentSession) RefreshCapabilityAuthority(runtime SessionRuntime) error {
	s.refreshed <- runtime
	return nil
}

func TestBridge_InteractionResponseHandsFreshAuthorityToThePausedTurn(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	platform := bs.NewPlatform("authority-proj")
	session := &refreshingInteractionAgentSession{
		bridgeInteractionAgentSession: newBridgeInteractionAgentSession("authority-session"),
		refreshed:                     make(chan SessionRuntime, 1),
	}
	engine := NewEngine("authority-proj", &controllableAgent{nextSession: session}, []Platform{platform}, "", LangEnglish)
	bs.RegisterEngine("authority-proj", engine, platform)

	sessionKey := "bridge:room-late:user-1"
	engine.interactiveMu.Lock()
	engine.interactiveStates[sessionKey] = &interactiveState{
		agentSession: session,
		pending: &pendingPermission{
			RequestID:     `"rui-late-1"`,
			InteractionID: "interaction-late-1",
			ToolName:      "AskUserQuestion",
			ToolInput:     map[string]any{"questions": []any{}},
			Questions:     []UserQuestion{{ID: "audience", Question: "Who is it for?"}},
			Resolved:      make(chan struct{}),
		},
	}
	engine.interactiveMu.Unlock()

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions"})
	mustWriteJSON(t, conn, map[string]any{
		"type":           "respond_interaction",
		"session_key":    sessionKey,
		"reply_ctx":      "cmsg-late-1",
		"interaction_id": "interaction-late-1",
		"answers":        map[string][]string{"audience": {"Developers"}},
		"runtime": map[string]any{
			"task_id":                           "cmsg-late-1",
			"workspace_id":                      "w",
			"brand_id":                          "b",
			"employee_command_capability_token": "fresh-employee-token",
		},
	})

	select {
	case runtime := <-session.refreshed:
		if runtime.TaskID != "cmsg-late-1" || runtime.EmployeeCommandCapabilityToken != "fresh-employee-token" {
			t.Fatalf("refreshed authority = %#v", runtime)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fresh authority did not reach the paused turn")
	}
	select {
	case <-session.responses:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer must still resume the turn")
	}
}

func TestBridge_MessageReplyCtxCarriesProgressHints(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	gotCh := make(chan *bridgeReplyCtx, 1)

	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		rc, ok := msg.ReplyCtx.(*bridgeReplyCtx)
		if !ok {
			t.Fatalf("reply ctx type = %T, want *bridgeReplyCtx", msg.ReplyCtx)
		}
		gotCh <- rc
	}

	conn := dialWS(t, wsURL, nil)
	registerWithMetadata(t, conn, "bridge", []string{"text", "card", "preview", "update_message"}, map[string]any{
		"adapter": "bot-gateway",
	})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "bridge:room-1:user-1",
		"user_id":     "user-1",
		"content":     "hello",
		"reply_ctx":   "ctx-1",
	})

	var got *bridgeReplyCtx
	select {
	case got = <-gotCh:
	case <-time.After(5 * time.Second):
		t.Fatal("expected reply ctx to be captured")
	}
	if got.progressStyleHint() != progressStyleCard {
		t.Fatalf("progressStyleHint() = %q, want %q", got.progressStyleHint(), progressStyleCard)
	}
	if !got.supportsProgressCardPayloadHint() {
		t.Fatal("supportsProgressCardPayloadHint() = false, want true")
	}
}

func TestBridge_ReplyRouting(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	bp := bs.NewPlatform("test-proj")

	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		if err := p.Reply(context.TODO(), msg.ReplyCtx, "pong"); err != nil {
			t.Fatalf("Reply: %v", err)
		}
	}

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "rc", []string{"text"})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "rc:u1:u1",
		"user_id":     "u1",
		"content":     "ping",
		"reply_ctx":   "ctx-1",
	})

	reply := readMsg(t, conn)
	if reply["type"] != "reply" {
		t.Fatalf("type = %q, want reply", reply["type"])
	}
	if reply["content"] != "pong" {
		t.Fatalf("content = %q, want pong", reply["content"])
	}
	if reply["reply_ctx"] != "ctx-1" {
		t.Fatalf("reply_ctx = %q, want ctx-1", reply["reply_ctx"])
	}
}

func TestBridge_ReconstructReplyCtx_RequiresCapability(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("advisor-gemini")

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text"})

	_, err := bp.ReconstructReplyCtx("bridge:1491487450722341088:relay")
	if err == nil || !strings.Contains(err.Error(), "does not support reconstruct_reply") {
		t.Fatalf("ReconstructReplyCtx() error = %v, want reconstruct_reply capability error", err)
	}
}

func TestBridge_ReconstructReplyCtx_UsesStructuredPayload(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("advisor-gemini")

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "reconstruct_reply"})

	replyCtx, err := bp.ReconstructReplyCtx("bridge:1491487450722341088:relay")
	if err != nil {
		t.Fatalf("ReconstructReplyCtx() error = %v", err)
	}

	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		t.Fatalf("reply ctx type = %T, want *bridgeReplyCtx", replyCtx)
	}
	if rc.Platform != "bridge" {
		t.Fatalf("Platform = %q, want bridge", rc.Platform)
	}
	if rc.SessionKey != "bridge:1491487450722341088:relay" {
		t.Fatalf("SessionKey = %q, want relay session key", rc.SessionKey)
	}

	var payload bridgeReconstructReplyCtxPayload
	if err := json.Unmarshal([]byte(rc.ReplyCtx), &payload); err != nil {
		t.Fatalf("unmarshal reply_ctx: %v", err)
	}
	if payload.Kind != bridgeReconstructReplyCtxKind {
		t.Fatalf("kind = %q, want %q", payload.Kind, bridgeReconstructReplyCtxKind)
	}
	if payload.Version != 1 {
		t.Fatalf("version = %d, want 1", payload.Version)
	}
	if payload.SenderProject != "advisor-gemini" {
		t.Fatalf("sender_project = %q, want advisor-gemini", payload.SenderProject)
	}
	if payload.TransportChatID != "1491487450722341088" {
		t.Fatalf("transport_chat_id = %q, want 1491487450722341088", payload.TransportChatID)
	}
	if payload.TransportSessionKey != "bridge:1491487450722341088:relay" {
		t.Fatalf("transport_session_key = %q, want relay session key", payload.TransportSessionKey)
	}
}

func TestBridge_ReconstructReplyCtx_UsesAdapterProgressHints(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")

	conn := dialWS(t, wsURL, nil)
	registerWithMetadata(t, conn, "bridge", []string{"text", "card", "preview", "update_message", "reconstruct_reply"}, map[string]any{
		"adapter": "bot-gateway",
	})

	replyCtx, err := bp.ReconstructReplyCtx("bridge:room-1:user-1")
	if err != nil {
		t.Fatalf("ReconstructReplyCtx() error = %v", err)
	}

	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		t.Fatalf("reply ctx type = %T, want *bridgeReplyCtx", replyCtx)
	}
	if rc.progressStyleHint() != progressStyleCard {
		t.Fatalf("progressStyleHint() = %q, want %q", rc.progressStyleHint(), progressStyleCard)
	}
	if !rc.supportsProgressCardPayloadHint() {
		t.Fatal("supportsProgressCardPayloadHint() = false, want true")
	}
}

func TestBridge_CardFallback(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	bp := bs.NewPlatform("test-proj")

	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		cs, ok := p.(CardSender)
		if !ok {
			t.Fatal("BridgePlatform should implement CardSender")
		}
		card := NewCard().Title("Test", "blue").Markdown("hello").Build()
		if err := cs.SendCard(context.TODO(), msg.ReplyCtx, card); err != nil {
			t.Fatalf("SendCard: %v", err)
		}
	}

	// Adapter declares NO card capability → should get text fallback
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "nocards", []string{"text"})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "nocards:u1:u1",
		"user_id":     "u1",
		"content":     "hi",
		"reply_ctx":   "c1",
	})

	reply := readMsg(t, conn)
	if reply["type"] != "reply" {
		t.Fatalf("expected text fallback, got type=%q", reply["type"])
	}
	content, _ := reply["content"].(string)
	if !strings.Contains(content, "hello") {
		t.Fatalf("fallback should contain 'hello', got %q", content)
	}
}

func TestBridge_CardNative(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	bp := bs.NewPlatform("test-proj")

	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		cs := p.(CardSender)
		card := NewCard().Title("Test", "blue").Markdown("hello").Build()
		if err := cs.SendCard(context.TODO(), msg.ReplyCtx, card); err != nil {
			t.Fatalf("SendCard: %v", err)
		}
	}

	// Adapter declares card capability → should get card
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "withcards", []string{"text", "card"})

	mustWriteJSON(t, conn, map[string]any{
		"type":        "message",
		"msg_id":      "m1",
		"session_key": "withcards:u1:u1",
		"user_id":     "u1",
		"content":     "hi",
		"reply_ctx":   "c1",
	})

	reply := readMsg(t, conn)
	if reply["type"] != "card" {
		t.Fatalf("expected card, got type=%q", reply["type"])
	}
	cardData, ok := reply["card"].(map[string]any)
	if !ok {
		t.Fatal("card field should be a map")
	}
	header, _ := cardData["header"].(map[string]any)
	if header["title"] != "Test" {
		t.Fatalf("card title = %q, want Test", header["title"])
	}
}

func TestBridge_Ping(t *testing.T) {
	_, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "pingtest", []string{"text"})

	mustWriteJSON(t, conn, map[string]any{"type": "ping", "ts": time.Now().UnixMilli()})
	pong := readMsg(t, conn)
	if pong["type"] != "pong" {
		t.Fatalf("expected pong, got %q", pong["type"])
	}
}

func TestBridge_AdapterReplace(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")

	conn1 := dialWS(t, wsURL, nil)
	register(t, conn1, "replaceme", []string{"text"})

	if len(bs.ConnectedAdapters()) != 1 {
		t.Fatal("expected 1 adapter")
	}

	conn2 := dialWS(t, wsURL, nil)
	register(t, conn2, "replaceme", []string{"text", "card"})

	if len(bs.ConnectedAdapters()) != 1 {
		t.Fatal("expected still 1 adapter after replace")
	}

	a := bs.getAdapter("replaceme")
	if !a.capabilities["card"] {
		t.Fatal("replaced adapter should have card capability")
	}
}

func TestSerializeCard(t *testing.T) {
	card := NewCard().
		Title("Model", "blue").
		Markdown("Choose:").
		Buttons(PrimaryBtn("GPT-4", "cmd:/model switch gpt-4"), DefaultBtn("Claude", "cmd:/model switch claude")).
		Divider().
		Note("tip").
		Build()

	result := serializeCard(card)

	header, _ := result["header"].(map[string]string)
	if header["title"] != "Model" || header["color"] != "blue" {
		t.Fatalf("header = %v", header)
	}

	elements, _ := result["elements"].([]map[string]any)
	if len(elements) != 4 {
		t.Fatalf("elements count = %d, want 4", len(elements))
	}
	if elements[0]["type"] != "markdown" {
		t.Fatalf("first element type = %q", elements[0]["type"])
	}
	if elements[1]["type"] != "actions" {
		t.Fatalf("second element type = %q", elements[1]["type"])
	}
	if elements[2]["type"] != "divider" {
		t.Fatalf("third element type = %q", elements[2]["type"])
	}
	if elements[3]["type"] != "note" {
		t.Fatalf("fourth element type = %q", elements[3]["type"])
	}

	btns, _ := elements[1]["buttons"].([]map[string]any)
	if len(btns) != 2 {
		t.Fatalf("buttons count = %d", len(btns))
	}
	if btns[0]["text"] != "GPT-4" || btns[0]["value"] != "cmd:/model switch gpt-4" {
		t.Fatalf("button[0] = %v", btns[0])
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("serialized card is empty")
	}
}

// ---------------------------------------------------------------------------
// Session Management REST API tests
// ---------------------------------------------------------------------------

// startTestBridgeWithREST creates a bridge server with both WS and REST endpoints.
func startTestBridgeWithREST(t *testing.T, token string) (*BridgeServer, string) {
	t.Helper()
	var bs *BridgeServer
	if token == "" {
		bs = NewBridgeServerInsecure(0, token, "/bridge/ws", nil)
	} else {
		bs = NewBridgeServer(0, token, "/bridge/ws", nil)
	}
	if bs == nil {
		t.Fatalf("failed to create bridge server")
	}

	agent := &stubAgent{}
	sm := NewSessionManager("")
	engine := NewEngine("test-proj", agent, nil, "", LangEnglish)
	engine.sessions = sm

	bp := bs.NewPlatform("test-proj")
	bs.RegisterEngine("test-proj", engine, bp)

	mux := http.NewServeMux()
	mux.HandleFunc("/bridge/ws", bs.handleWS)
	mux.HandleFunc("/bridge/sessions", bs.authHTTP(bs.handleSessions))
	mux.HandleFunc("/bridge/sessions/", bs.authHTTP(bs.handleSessionRoutes))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return bs, srv.URL
}

type bridgeAPIResponse struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

func bridgeGet(t *testing.T, url, token string) bridgeAPIResponse {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var r bridgeAPIResponse
	mustDecodeJSON(t, resp.Body, &r)
	return r
}

func bridgePost(t *testing.T, url, token string, body any) bridgeAPIResponse {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		mustEncodeJSON(t, &buf, body)
	}
	req, _ := http.NewRequest("POST", url, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var r bridgeAPIResponse
	mustDecodeJSON(t, resp.Body, &r)
	return r
}

func bridgeDel(t *testing.T, url, token string) bridgeAPIResponse {
	t.Helper()
	req, _ := http.NewRequest("DELETE", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE %s: %v", url, err)
	}
	defer resp.Body.Close()
	var r bridgeAPIResponse
	mustDecodeJSON(t, resp.Body, &r)
	return r
}

func TestBridge_SessionList(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "tok")

	// List sessions for a new key — should create a default session
	r := bridgeGet(t, baseURL+"/bridge/sessions?session_key=test:u1:u1&token=tok", "")
	if !r.OK {
		t.Logf("no sessions yet: %s", r.Error)
	}

	// Create a session first
	r = bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"name":        "work",
	})
	if !r.OK {
		t.Fatalf("create session failed: %s", r.Error)
	}
	var created struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	mustUnmarshalJSON(t, r.Data, &created)
	if created.ID == "" {
		t.Fatal("expected session ID")
	}
	if created.Name != "work" {
		t.Fatalf("expected name 'work', got %q", created.Name)
	}

	// Now list — should have 1 session
	r = bridgeGet(t, baseURL+"/bridge/sessions?session_key=test:u1:u1", "tok")
	if !r.OK {
		t.Fatalf("list sessions failed: %s", r.Error)
	}
	var listData struct {
		Sessions []map[string]any `json:"sessions"`
	}
	mustUnmarshalJSON(t, r.Data, &listData)
	if len(listData.Sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(listData.Sessions))
	}
}

func TestBridge_SessionCreateAndDetail(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "tok")

	// Create
	r := bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"name":        "dev",
	})
	if !r.OK {
		t.Fatalf("create failed: %s", r.Error)
	}
	var created struct {
		ID string `json:"id"`
	}
	mustUnmarshalJSON(t, r.Data, &created)

	// Get detail
	r = bridgeGet(t, baseURL+"/bridge/sessions/"+created.ID+"?session_key=test:u1:u1", "tok")
	if !r.OK {
		t.Fatalf("get detail failed: %s", r.Error)
	}
	var detail struct {
		ID      string           `json:"id"`
		Name    string           `json:"name"`
		History []map[string]any `json:"history"`
	}
	mustUnmarshalJSON(t, r.Data, &detail)
	if detail.ID != created.ID {
		t.Fatalf("expected id %q, got %q", created.ID, detail.ID)
	}
	if detail.Name != "dev" {
		t.Fatalf("expected name 'dev', got %q", detail.Name)
	}
}

func TestBridge_SessionDelete(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "tok")

	r := bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"name":        "temp",
	})
	if !r.OK {
		t.Fatalf("create failed: %s", r.Error)
	}
	var created struct {
		ID string `json:"id"`
	}
	mustUnmarshalJSON(t, r.Data, &created)

	// Delete
	r = bridgeDel(t, baseURL+"/bridge/sessions/"+created.ID+"?session_key=test:u1:u1", "tok")
	if !r.OK {
		t.Fatalf("delete failed: %s", r.Error)
	}

	// Verify deleted
	r = bridgeGet(t, baseURL+"/bridge/sessions/"+created.ID+"?session_key=test:u1:u1", "tok")
	if r.OK {
		t.Fatal("expected 404 after deletion")
	}
}

func TestBridge_SessionSwitch(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "tok")

	// Create two sessions
	r := bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"name":        "first",
	})
	if !r.OK {
		t.Fatalf("create first failed: %s", r.Error)
	}

	r = bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"name":        "second",
	})
	if !r.OK {
		t.Fatalf("create second failed: %s", r.Error)
	}
	var second struct {
		ID string `json:"id"`
	}
	mustUnmarshalJSON(t, r.Data, &second)

	// Switch to second
	r = bridgePost(t, baseURL+"/bridge/sessions/switch", "tok", map[string]string{
		"session_key": "test:u1:u1",
		"target":      second.ID,
	})
	if !r.OK {
		t.Fatalf("switch failed: %s", r.Error)
	}
	var switched struct {
		ActiveSessionID string `json:"active_session_id"`
	}
	mustUnmarshalJSON(t, r.Data, &switched)
	if switched.ActiveSessionID != second.ID {
		t.Fatalf("expected active=%s, got %s", second.ID, switched.ActiveSessionID)
	}
}

func TestBridge_SessionAuthRequired(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "secret")

	r := bridgeGet(t, baseURL+"/bridge/sessions?session_key=test:u1:u1", "")
	if r.OK {
		t.Fatal("expected auth failure without token")
	}

	r = bridgeGet(t, baseURL+"/bridge/sessions?session_key=test:u1:u1", "secret")
	if !r.OK {
		t.Fatalf("expected success with token, got: %s", r.Error)
	}
}

func TestBridge_SessionMissingParams(t *testing.T) {
	_, baseURL := startTestBridgeWithREST(t, "tok")

	// Missing session_key
	r := bridgeGet(t, baseURL+"/bridge/sessions", "tok")
	if r.OK {
		t.Fatal("expected error without session_key")
	}

	// Missing session_key in POST
	r = bridgePost(t, baseURL+"/bridge/sessions", "tok", map[string]string{
		"name": "test",
	})
	if r.OK {
		t.Fatal("expected error without session_key in POST")
	}

	// Missing params in switch
	r = bridgePost(t, baseURL+"/bridge/sessions/switch", "tok", map[string]string{
		"session_key": "test:u1:u1",
	})
	if r.OK {
		t.Fatal("expected error without target in switch")
	}
}

func TestBridge_TokenStreamReplyStream(t *testing.T) {
	for _, replyCtx := range []string{"cmsg-abc", "llm-task-1"} {
		t.Run(replyCtx, func(t *testing.T) {
			bs, wsURL := startTestBridge(t, "")
			conn := dialWS(t, wsURL, nil)
			register(t, conn, "java-backend", []string{"text", "preview", "token_stream", "update_message"})

			bp := bs.NewPlatform("proj")
			rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "java-backend:tn:1:project:p1", replyCtx)
			if !rc.tokenStream {
				t.Fatal("registered reply_ctx should enable tokenStream when capability present")
			}

			handle, err := bp.SendPreviewStart(context.Background(), rc, "Hel")
			if err != nil {
				t.Fatalf("SendPreviewStart: %v", err)
			}
			msg := readMsg(t, conn)
			if msg["type"] != "reply_stream" {
				t.Fatalf("first frame type=%v want reply_stream", msg["type"])
			}
			if msg["reply_ctx"] != replyCtx {
				t.Fatalf("reply_ctx=%v must preserve the original reply_ctx (not preview handle)", msg["reply_ctx"])
			}
			if msg["full_text"] != "Hel" {
				t.Fatalf("full_text=%v", msg["full_text"])
			}
			if msg["done"] == true {
				t.Fatal("first frame should not be done")
			}

			if err := bp.UpdateMessage(context.Background(), handle, "Hello"); err != nil {
				t.Fatalf("UpdateMessage: %v", err)
			}
			msg = readMsg(t, conn)
			if msg["type"] != "reply_stream" {
				t.Fatalf("update frame type=%v", msg["type"])
			}
			if msg["delta"] != "lo" {
				t.Fatalf("delta=%v want lo", msg["delta"])
			}
			if msg["full_text"] != "Hello" {
				t.Fatalf("full_text=%v", msg["full_text"])
			}

			if err := bp.CompleteStream(context.Background(), handle, "Hello"); err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			msg = readMsg(t, conn)
			if msg["type"] != "reply_stream" || msg["done"] != true {
				t.Fatalf("done frame=%v", msg)
			}
			if msg["reply_ctx"] != replyCtx {
				t.Fatalf("done reply_ctx=%v", msg["reply_ctx"])
			}
		})
	}
}

func TestBridge_TurnDispatchStatusIsNotAReply(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(
		bs.getAdapter("java-backend"),
		"java-backend:tn:1:project:p1",
		"cmsg-queued",
	)
	if err := bp.ReportTurnDispatchStatus(context.Background(), rc, TurnDispatchStatus{
		State: "queued", QueueDepth: 2, Message: "queued",
	}); err != nil {
		t.Fatalf("ReportTurnDispatchStatus: %v", err)
	}
	msg := readMsg(t, conn)
	if msg["type"] != "turn_status" {
		t.Fatalf("type=%v want turn_status", msg["type"])
	}
	if msg["state"] != "queued" || msg["queue_depth"] != float64(2) {
		t.Fatalf("unexpected turn status: %v", msg)
	}
	if msg["reply_ctx"] != "cmsg-queued" {
		t.Fatalf("reply_ctx=%v", msg["reply_ctx"])
	}
}

func TestBridge_TurnFailureUsesTypedErrorEvent(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(
		bs.getAdapter("java-backend"),
		"java-backend:tn:1:project:p1",
		"cmsg-runtime-error",
	)
	if err := bp.ReportTurnFailure(context.Background(), rc, TurnFailure{
		Code: "AGENT_RUNTIME_ERROR", Message: "agent failed",
	}); err != nil {
		t.Fatalf("ReportTurnFailure: %v", err)
	}
	msg := readMsg(t, conn)
	if msg["type"] != "error" || msg["reply_ctx"] != "cmsg-runtime-error" {
		t.Fatalf("unexpected failure frame: %v", msg)
	}
	if msg["code"] != "AGENT_RUNTIME_ERROR" || msg["error"] != "agent failed" {
		t.Fatalf("unexpected failure details: %v", msg)
	}
}

func TestBridge_InteractionResponseStatusUsesTypedEvent(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "interaction_status"})

	adapter := bs.getAdapter("java-backend")
	adapter.sendInteractionResponseStatus(bridgeRespondInteraction{
		SessionKey:    "java-backend:tn:1:project:p1",
		ReplyCtx:      "cmsg-interaction",
		InteractionID: "interaction-1",
	}, "rejected", "INTERACTION_NOT_PENDING")

	msg := readMsg(t, conn)
	if msg["type"] != "interaction_response_status" || msg["state"] != "rejected" {
		t.Fatalf("unexpected interaction status: %v", msg)
	}
	if msg["code"] != "INTERACTION_NOT_PENDING" {
		t.Fatalf("code=%v", msg["code"])
	}
}

func TestBridge_PlatformReportsInteractionResponseStatusWithoutReply(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "interaction_status"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(
		bs.getAdapter("java-backend"),
		"java-backend:tn:1:project:p1",
		"cmsg-interaction-platform",
	)
	if err := bp.ReportInteractionResponseStatus(context.Background(), rc, InteractionResponseStatus{
		InteractionID: "interaction-platform-1",
		State:         "accepted",
	}); err != nil {
		t.Fatalf("ReportInteractionResponseStatus: %v", err)
	}

	msg := readMsg(t, conn)
	if msg["type"] != "interaction_response_status" || msg["state"] != "accepted" {
		t.Fatalf("unexpected interaction status: %v", msg)
	}
	if msg["interaction_id"] != "interaction-platform-1" {
		t.Fatalf("interaction_id=%v", msg["interaction_id"])
	}
}

func TestBridge_LlmTaskWithoutTokenStreamKeepsCoarseUpdateMessage(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "preview", "update_message"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "java-backend:tn:1", "llm-task-1")
	if rc.tokenStream {
		t.Fatal("llm- reply_ctx must not enable tokenStream when the adapter lacks that capability")
	}

	errCh := make(chan error, 1)
	go func() {
		msg := readMsg(t, conn)
		if msg["type"] != "preview_start" {
			errCh <- fmt.Errorf("expected preview_start, got %v", msg["type"])
			return
		}
		refID, _ := msg["ref_id"].(string)
		if err := conn.WriteJSON(map[string]any{
			"type":           "preview_ack",
			"ref_id":         refID,
			"preview_handle": "ph-llm-1",
		}); err != nil {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	handle, err := bp.SendPreviewStart(context.Background(), rc, "Hi")
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	h, ok := handle.(*bridgeReplyCtx)
	if !ok || h.PreviewHandle != "ph-llm-1" {
		t.Fatalf("handle=%#v", handle)
	}
	if h.ReplyCtx != "llm-task-1" {
		t.Fatalf("ReplyCtx overwritten: %q", h.ReplyCtx)
	}
	// The engine learns token usage only when the terminal agent event arrives,
	// after the preview handle has already been cloned. The done frame must see
	// that late usage update through the shared reply context state.
	rc.setResult(time.Now(), 120, 30, "")

	if err := bp.UpdateMessage(context.Background(), handle, "Hi there"); err != nil {
		t.Fatalf("UpdateMessage: %v", err)
	}
	msg := readMsg(t, conn)
	if msg["type"] != "update_message" {
		t.Fatalf("LLM Task update type=%v want update_message (coarse)", msg["type"])
	}
	if msg["reply_ctx"] != "llm-task-1" {
		t.Fatalf("reply_ctx=%v", msg["reply_ctx"])
	}
	if msg["content"] != "Hi there" {
		t.Fatalf("content=%v", msg["content"])
	}

	if err := bp.CompleteStream(context.Background(), handle, "Hi there"); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	msg = readMsg(t, conn)
	if msg["type"] != "reply_stream" || msg["done"] != true {
		t.Fatalf("done frame=%v", msg)
	}
	usage, ok := msg["usage"].(map[string]any)
	if !ok {
		t.Fatalf("done frame missing usage: %v", msg)
	}
	if usage["input_tokens"] != float64(120) || usage["output_tokens"] != float64(30) ||
		usage["total_tokens"] != float64(150) {
		t.Fatalf("done frame usage=%v", usage)
	}
}

func TestBridge_ReplyCtxStreamPreviewOverrides(t *testing.T) {
	rc := &bridgeReplyCtx{tokenStream: true}
	interval, minDelta, maxChars, ok := rc.StreamPreviewOverrides()
	if !ok || interval != 50 || minDelta != 1 {
		t.Fatalf("overrides=%d,%d,%v", interval, minDelta, ok)
	}
	rc2 := &bridgeReplyCtx{}
	if maxChars != 0 {
		t.Fatalf("token streams must not truncate long answers: maxChars=%d", maxChars)
	}
	if _, _, _, ok := rc2.StreamPreviewOverrides(); ok {
		t.Fatal("expected no overrides without token_stream")
	}
}

func TestParseBridgeStatusFooter(t *testing.T) {
	got := parseBridgeStatusFooter("[ctx: ~6%] · deepseek-v4-flash · medium · ~/workspaces/user-6")
	if got["context"] != "[ctx: ~6%]" {
		t.Fatalf("context=%v", got["context"])
	}
	if got["context_pct"] != 6 {
		t.Fatalf("context_pct=%v", got["context_pct"])
	}
	if got["model"] != "deepseek-v4-flash" {
		t.Fatalf("model=%v", got["model"])
	}
	if got["effort"] != "medium" {
		t.Fatalf("effort=%v", got["effort"])
	}
	if got["workdir"] != "~/workspaces/user-6" {
		t.Fatalf("workdir=%v", got["workdir"])
	}
}

func TestBridge_StatusFooterStructuredNotInlined(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "preview", "token_stream", "update_message"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "java-backend:tn:1:project:p1", "cmsg-status")
	handle, err := bp.SendPreviewStart(context.Background(), rc, "Hello")
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	_ = readMsg(t, conn) // first reply_stream

	footer := "[ctx: ~6%] · deepseek-v4-flash · medium · ~/workspaces/user-6"
	if err := bp.UpdateMessageWithStatusFooter(context.Background(), handle, "Hello", footer); err != nil {
		t.Fatalf("UpdateMessageWithStatusFooter: %v", err)
	}
	msg := readMsg(t, conn)
	if msg["type"] != "reply_stream" {
		t.Fatalf("type=%v", msg["type"])
	}
	if strings.Contains(fmt.Sprint(msg["full_text"]), "ctx:") {
		t.Fatalf("footer leaked into full_text: %v", msg["full_text"])
	}

	if err := bp.CompleteStream(context.Background(), handle, "Hello"); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	msg = readMsg(t, conn)
	if msg["done"] != true {
		t.Fatalf("done frame=%v", msg)
	}
	status, ok := msg["status"].(map[string]any)
	if !ok {
		t.Fatalf("missing status: %v", msg)
	}
	if status["model"] != "deepseek-v4-flash" {
		t.Fatalf("status.model=%v", status["model"])
	}
	if status["context"] != "[ctx: ~6%]" {
		t.Fatalf("status.context=%v", status["context"])
	}
}

func TestBridge_SessionNameInStatus(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "preview", "token_stream", "update_message"})

	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "java-backend:tn:1:project:p1", "cmsg-sn")
	handle, err := bp.SendPreviewStart(context.Background(), rc, "Hi")
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	_ = readMsg(t, conn)

	rc.setResult(time.Now(), 12, 5, "Greeting & product ideas")
	footer := "[ctx: ~6%] · deepseek-v4-flash · medium · ~/workspaces/user-6"
	if err := bp.UpdateMessageWithStatusFooter(context.Background(), handle, "Hi", footer); err != nil {
		t.Fatalf("UpdateMessageWithStatusFooter: %v", err)
	}
	_ = readMsg(t, conn)

	if err := bp.CompleteStream(context.Background(), handle, "Hi"); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	msg := readMsg(t, conn)
	status, ok := msg["status"].(map[string]any)
	if !ok {
		t.Fatalf("missing status: %v", msg)
	}
	if status["session_name"] != "Greeting & product ideas" {
		t.Fatalf("session_name=%v", status["session_name"])
	}
	if status["effort"] != "medium" {
		t.Fatalf("effort=%v", status["effort"])
	}
}

func TestBridge_ReportAgentStructuredResultRequiresPersistenceReceipt(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "backend", []string{"text", "agent_trace", "structured_result_ack"})
	bp := bs.NewPlatform("proj")
	adapter := bs.getAdapter("backend")
	rc := newBridgeReplyCtx(adapter, "backend:workspace:user", "llm-brand-capable")
	for _, status := range []string{"persisted", "rejected"} {
		done := make(chan error, 1)
		go func() {
			done <- bp.ReportAgentStructuredResult(context.Background(), rc, "core", map[string]any{"productType": "SaaS"})
		}()
		msg := readMsg(t, conn)
		if msg["type"] != "agent_structured_result" {
			t.Fatalf("unexpected payload: %v", msg)
		}
		// Socket delivery alone, and a receipt for another task, cannot complete the tool.
		bad, _ := json.Marshal(map[string]any{"ref_id": msg["ref_id"], "reply_ctx": "llm-other", "stage": "core", "status": "persisted"})
		adapter.handleStructuredResultAck(bad)
		select {
		case err := <-done:
			t.Fatalf("completed without matching receipt: %v", err)
		default:
		}
		if err := conn.WriteJSON(map[string]any{"type": "structured_result_ack", "ref_id": msg["ref_id"], "reply_ctx": rc.ReplyCtx, "stage": "core", "status": status}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if (err == nil) != (status == "persisted") {
				t.Fatalf("status=%s err=%v", status, err)
			}
		case <-time.After(time.Second):
			t.Fatal("receipt did not resolve pending tool")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bp.ReportAgentStructuredResult(ctx, rc, "core", map[string]any{}) }()
	readMsg(t, conn)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("missing receipt treated as success")
	}
	adapter.resultMu.Lock()
	pending := len(adapter.resultRequests)
	adapter.resultMu.Unlock()
	if pending != 0 {
		t.Fatalf("leaked %d pending requests", pending)
	}
	legacy := dialWS(t, wsURL, nil)
	register(t, legacy, "legacy", []string{"text", "agent_trace"})
	oldCtx := newBridgeReplyCtx(bs.getAdapter("legacy"), "legacy:workspace:user", "llm-old")
	if err := bp.ReportAgentStructuredResult(context.Background(), oldCtx, "core", map[string]any{}); err == nil {
		t.Fatal("legacy adapter accepted unconfirmed persistence")
	}
}

func TestNormalizeSessionRuntime_WhitelistsModalitiesAndBoundsOpaqueValues(t *testing.T) {
	runtime := normalizeSessionRuntime(SessionRuntime{
		Scene:                    strings.Repeat("s", 80),
		LogicalModel:             strings.Repeat("x", 80),
		GatewayModel:             "  tomako/vision-balanced-v1  ",
		WebSearch:                " LIVE ",
		RoutePolicyVersion:       -1,
		TurnNo:                   -2,
		RequiredModalities:       []string{"text", " IMAGE ", "unknown"},
		ReasoningEffort:          " LOW ",
		MachineCapabilityToken:   " machine-token ",
		ImageCapabilityToken:     " image-token ",
		TaskAuthorityEnvelopeB64: " envelope ",
	})

	if len(runtime.LogicalModel) != 64 {
		t.Fatalf("logical model length = %d, want 64", len(runtime.LogicalModel))
	}
	if len(runtime.Scene) != 64 || runtime.ReasoningEffort != "low" {
		t.Fatalf("scene/effort normalization failed: %#v", runtime)
	}
	if runtime.GatewayModel != "tomako/vision-balanced-v1" {
		t.Fatalf("gateway model = %q", runtime.GatewayModel)
	}
	if runtime.WebSearch != "live" {
		t.Fatalf("web search = %q", runtime.WebSearch)
	}
	if runtime.RoutePolicyVersion != 0 || runtime.TurnNo != 0 {
		t.Fatalf("negative numbers were not normalized: %#v", runtime)
	}
	if got, want := strings.Join(runtime.RequiredModalities, ","), "TEXT,IMAGE"; got != want {
		t.Fatalf("modalities = %q, want %q", got, want)
	}
	if runtime.MachineCapabilityToken != "machine-token" ||
		runtime.ImageCapabilityToken != "image-token" ||
		runtime.TaskAuthorityEnvelopeB64 != "envelope" {
		t.Fatalf("machine authority normalization failed: %#v", runtime)
	}
	invalid := normalizeSessionRuntime(SessionRuntime{
		MachineCapabilityToken: "secret\nleak",
		CmoAPI:                 "https://test.tomako.ai/api/workspaces/w/products/p/cmo\nX-Injected: 1",
	})
	if invalid.MachineCapabilityToken != "" || invalid.CmoAPI != "" {
		t.Fatalf("control-character secret was retained: %#v", invalid)
	}
	cmo := normalizeSessionRuntime(SessionRuntime{CmoAPI: " https://test.tomako.ai/api/workspaces/w/products/p/cmo "})
	if cmo.CmoAPI != "https://test.tomako.ai/api/workspaces/w/products/p/cmo" {
		t.Fatalf("CMO API = %q", cmo.CmoAPI)
	}
	if long := normalizeSessionRuntime(SessionRuntime{CmoAPI: "https://test.tomako.ai/" + strings.Repeat("a", 600)}); long.CmoAPI != "" {
		t.Fatal("an oversized CMO API must be dropped, never truncated into another path")
	}
}

func TestNormalizeSessionRuntime_KeepsOnlyAUsableWebReaderRoute(t *testing.T) {
	runtime := normalizeSessionRuntime(SessionRuntime{WebReader: &HelperModelRoute{LogicalModel: " GPT_6_LUNA ",
		GatewayModel: " tomako/gpt-6-luna ", ReasoningEffort: "LOW", RoutePolicyVersion: -2}})
	if route := runtime.WebReader; route == nil || route.GatewayModel != "tomako/gpt-6-luna" || route.LogicalModel != "GPT_6_LUNA" ||
		route.ReasoningEffort != "low" || route.RoutePolicyVersion != 0 {
		t.Fatalf("route=%+v", route)
	}
	if normalizeSessionRuntime(SessionRuntime{WebReader: &HelperModelRoute{LogicalModel: "GPT_6_LUNA"}}).WebReader != nil {
		t.Fatal("a route without a gateway model was kept")
	}
	if normalizeSessionRuntime(SessionRuntime{WebReader: &HelperModelRoute{GatewayModel: "tomako/x\nInjected: 1"}}).WebReader != nil {
		t.Fatal("a multi-line gateway model was kept")
	}
	if normalizeSessionRuntime(SessionRuntime{WebReader: &HelperModelRoute{GatewayModel: "m", ReasoningEffort: "max"}}).WebReader.ReasoningEffort != "" {
		t.Fatal("an unknown reasoning effort was kept")
	}
}

func TestBridgeReplySourceRequiresEveryChunkToBeNativeAndSurvivesPreviewClone(t *testing.T) {
	rc := newBridgeReplyCtx(nil, "session", "cmsg-test")
	preview := cloneBridgeReplyCtx(rc)
	rc.ObserveResponseSource("native_final")
	payload := map[string]any{}
	preview.attachMetadata(payload, false)
	if payload["response_source"] != "native_final" {
		t.Fatalf("preview lost provenance: %#v", payload)
	}
	rc.ObserveResponseSource("")
	rc.ObserveResponseSource("native_final")
	payload = map[string]any{}
	preview.attachMetadata(payload, false)
	if _, ok := payload["response_source"]; ok {
		t.Fatal("mixed text was promoted to native final")
	}
	fresh := newBridgeReplyCtx(nil, "session", "cmsg-next")
	payload = map[string]any{}
	fresh.attachMetadata(payload, false)
	if len(payload) != 0 {
		t.Fatal("provenance leaked to another turn")
	}
}

func TestBridgeProvisionalSnapshotsRequireCapabilityAndFinalIdsSurvivePreview(t *testing.T) {
	for _, supported := range []bool{false, true} {
		bs, wsURL := startTestBridge(t, "")
		conn := dialWS(t, wsURL, nil)
		caps := []string{"text", "agent_trace", "commentary_stream"}
		if supported {
			caps = append(caps, "provisional_messages")
		}
		register(t, conn, "java-backend", caps)
		bp := bs.NewPlatform("proj")
		rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "session", "cmsg-test")
		bp.ReportAgentTrace(context.Background(), rc, AgentTraceEvent{Type: EventCommentary, TraceID: "answer", Content: "live", ContentVersion: 1, ContentProvisional: true})
		bp.ReportAgentTrace(context.Background(), rc, AgentTraceEvent{Type: EventCommentary, TraceID: "note", Content: "confirmed", ContentDone: true})
		first := readMsg(t, conn)
		if supported {
			if first["phase"] != "provisional" || first["trace_id"] != "answer" {
				t.Fatalf("wrong provisional: %#v", first)
			}
			first = readMsg(t, conn)
		}
		if first["content"] != "confirmed" {
			t.Fatal("legacy received provisional content")
		}
		preview := cloneBridgeReplyCtx(rc)
		rc.ObserveResponseSource("native_final")
		rc.ObserveFinalResponseItem("answer")
		rc.ObserveFinalResponseItem("answer")
		payload := map[string]any{}
		preview.attachMetadata(payload, false)
		ids := payload["finalized_item_ids"].([]string)
		if len(ids) != 1 || ids[0] != "answer" {
			t.Fatalf("wrong final IDs: %#v", payload)
		}
	}
}

func TestBridge_ReportUsageReceiptOnlyToAdaptersThatRecordIt(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "backend", []string{"text", "agent_trace", "usage_receipt"})
	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("backend"), "backend:workspace:user", "cmsg-search")
	receipt := map[string]any{"kind": "web_search", "provider": "deepseek", "cost_usd": 0.00075}
	if err := bp.ReportUsageReceipt(context.Background(), rc, receipt); err != nil {
		t.Fatal(err)
	}
	msg := readMsg(t, conn)
	got, _ := msg["receipt"].(map[string]any)
	if msg["type"] != "usage_receipt" || msg["reply_ctx"] != "cmsg-search" || got["provider"] != "deepseek" || got["cost_usd"] != 0.00075 {
		t.Fatalf("unexpected payload: %v", msg)
	}

	legacy := dialWS(t, wsURL, nil)
	register(t, legacy, "legacy", []string{"text", "agent_trace"})
	oldCtx := newBridgeReplyCtx(bs.getAdapter("legacy"), "legacy:workspace:user", "cmsg-old")
	if err := bp.ReportUsageReceipt(context.Background(), oldCtx, receipt); err != nil {
		t.Fatalf("an adapter without the ledger failed the search: %v", err)
	}
	if err := legacy.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var unexpected map[string]any
	if err := legacy.ReadJSON(&unexpected); err == nil {
		t.Fatalf("a legacy adapter received a receipt: %v", unexpected)
	}
}

type rotatingAgentSession struct {
	*bridgeInteractionAgentSession
	rotated chan SessionRuntime
}

func (s *rotatingAgentSession) RotateCapabilityTokens(runtime SessionRuntime) error {
	s.rotated <- runtime
	return nil
}

func TestBridge_RotateAuthorityReachesTheRunningTurnOfThatReply(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	platform := bs.NewPlatform("rotate-proj")
	session := &rotatingAgentSession{
		bridgeInteractionAgentSession: newBridgeInteractionAgentSession("rotate-session"),
		rotated:                       make(chan SessionRuntime, 2),
	}
	engine := NewEngine("rotate-proj", &controllableAgent{nextSession: session}, []Platform{platform}, "", LangEnglish)
	bs.RegisterEngine("rotate-proj", engine, platform)
	sessionKey := "bridge:room-run:user-1"
	engine.interactiveMu.Lock()
	engine.interactiveStates[sessionKey] = &interactiveState{agentSession: session,
		replyCtx: &bridgeReplyCtx{SessionKey: sessionKey, ReplyCtx: "cmsg-run-1"}}
	engine.interactiveMu.Unlock()

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions"})
	for _, replyCtx := range []string{"cmsg-other", "cmsg-run-1"} {
		mustWriteJSON(t, conn, map[string]any{"type": "rotate_authority", "session_key": sessionKey, "reply_ctx": replyCtx,
			"runtime": map[string]any{"task_id": replyCtx, "workspace_id": "w", "brand_id": "b", "machine_capability_token": "fresh-" + replyCtx}})
	}
	select {
	case runtime := <-session.rotated:
		if runtime.TaskID != "cmsg-run-1" || runtime.MachineCapabilityToken != "fresh-cmsg-run-1" {
			t.Fatalf("rotated runtime = %#v (another reply's credentials must not reach this turn)", runtime)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rotation did not reach the running turn")
	}
}

func TestBridge_BrandRejectionNamesOnlyCorrelatedMissingFields(t *testing.T) {
	for _, tc := range []struct {
		stage, status string
		fields        any
		wantHint      bool
	}{
		{"core", "rejected", []string{"audienceSegments[0].concern", "audienceSegments[2].channelDetails"}, true},
		{"core", "rejected", []string{"audienceSegments[0].concern", "private input"}, false},
		{"core", "rejected", []string{"audienceSegments[1].channelDetails[private input]"}, false},
		{"core", "rejected", map[string]any{"detail": "private input"}, false},
		{"core", "rejected", nil, false},
		{"core", "persisted", []string{"audienceSegments[0].concern"}, false},
		{"competitors", "rejected", []string{"audienceSegments[0].concern"}, false},
		{"core", "unknown", []string{"audienceSegments[0].concern"}, false},
	} {
		result := &bridgeResultRequest{replyCtx: "task", stage: tc.stage, ack: make(chan error, 1)}
		adapter := &bridgeAdapter{resultRequests: map[string]*bridgeResultRequest{"ref": result}}
		reply := map[string]any{"ref_id": "ref", "stage": tc.stage, "status": tc.status, "reply_ctx": "wrong", "missing_fields": tc.fields, "detail": "private input"}
		wrong, _ := json.Marshal(reply)
		adapter.handleStructuredResultAck(wrong)
		if len(result.ack) > 0 {
			t.Fatal("other task accepted")
		}
		reply["reply_ctx"] = "task"
		raw, _ := json.Marshal(reply)
		adapter.handleStructuredResultAck(raw)
		if len(result.ack) != 1 {
			t.Fatal("missing acknowledgement")
		}
		err := <-result.ack
		msg := fmt.Sprint(err)
		if (err == nil) != (tc.status == "persisted") || strings.Contains(msg, "private input") || strings.Contains(msg, "audienceSegments[0].concern") != tc.wantHint {
			t.Errorf("%v %v: %s", tc.stage, tc.status, msg)
		}
	}
}

func TestBridge_BrandLimitsAreScopedTypedAndActionable(t *testing.T) {
	for _, tc := range []struct {
		stage, status, limit, hint string
	}{
		{"core", "rejected", `{"field":"core.categories","maximum":4,"actual":5}`, "core.categories has 5 distinct items, maximum 4"},
		{"core", "rejected", `{"field":"core.oneLiner","maximum":500,"actual":501}`, "core.oneLiner has 501 characters, maximum 500"},
		{"core", "rejected", `{"field":"core.targetMarkets[]","maximum":80,"actual":81}`, "core.targetMarkets[] has 81 characters, maximum 80"},
		{"core", "rejected", `{"field":"core.categories private data","maximum":4,"actual":5}`, ""},
		{"core", "rejected", `{"field":"core.keyFeatures","maximum":4,"actual":5}`, ""},
		{"core", "rejected", `{"field":"core.categories","maximum":4,"actual":4}`, ""},
		{"core", "rejected", `{"field":"core.categories","maximum":-4,"actual":5}`, ""},
		{"core", "rejected", `{"field":"core.categories","maximum":"private data","actual":5}`, ""},
		{"core", "rejected", `"private data"`, ""},
		{"competitors", "rejected", `{"field":"core.categories","maximum":4,"actual":5}`, ""},
		{"core", "persisted", `{"field":"core.categories","maximum":4,"actual":5}`, ""},
		{"core", "unknown", `{"field":"core.categories","maximum":4,"actual":5}`, ""},
	} {
		req := &bridgeResultRequest{replyCtx: "task", stage: tc.stage, ack: make(chan error, 1)}
		a := &bridgeAdapter{resultRequests: map[string]*bridgeResultRequest{"r": req}}
		reply := map[string]any{"ref_id": "r", "reply_ctx": "another", "stage": tc.stage, "status": tc.status, "field_limit": json.RawMessage(tc.limit), "detail": "private data"}
		raw, _ := json.Marshal(reply)
		a.handleStructuredResultAck(raw)
		if len(req.ack) != 0 {
			t.Fatal("cross-task receipt accepted")
		}
		reply["reply_ctx"] = "task"
		raw, _ = json.Marshal(reply)
		a.handleStructuredResultAck(raw)
		if len(req.ack) != 1 {
			t.Fatal("missing acknowledgement")
		}
		err := <-req.ack
		msg := fmt.Sprint(err)
		if (err == nil) != (tc.status == "persisted") || strings.Contains(msg, "private data") ||
			(tc.hint == "" && strings.Contains(msg, "maximum")) ||
			(tc.hint != "" && (!strings.Contains(msg, tc.hint) || !strings.Contains(msg, "complete profile once"))) {
			t.Errorf("%s %s: %s", tc.stage, tc.status, msg)
		}
	}
}
