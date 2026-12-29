package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestSessionToolCatalogPreservesWireSchemasAndOrder(t *testing.T) {
	s := teamToolSession(t, "")
	dir := t.TempDir()
	s.extraEnv = []string{"TOMAKO_TOOLS_DIR=" + dir}
	for _, name := range []string{"tomako-image-tool.mjs", "cmo-handoff.mjs", "browser-tool.mjs", "web-read.mjs", "web-inventory.mjs"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(webSearchRelayURLEnv, "https://relay.invalid")
	s.localMachine = &localMachine{}
	s.runtime.WebReader = &core.HelperModelRoute{GatewayModel: "reader"}
	want := append(imageDynamicTools(), formDynamicTool(), browserHelpDynamicTool(), userActionDynamicTool(true),
		teamCoordinationDynamicTool(), browserDynamicTool(), s.webReadThreadTool(), webInventoryDynamicTool(), s.webSearchDynamicTool())
	tools, _ := s.threadRequestParams()["dynamicTools"].([]map[string]any)
	if !reflect.DeepEqual(tools, want) {
		t.Fatalf("wire declarations changed: %v", toolNames(map[string]any{"dynamicTools": tools}))
	}
	bindings := [][3]string{
		{"image.generate", "cloud", "async"},
		{"image.status", "cloud", "sync"},
		{"user.form", "conversation", "interactive"},
		{"browser.help", "conversation", "interactive"},
		{"user.action", "conversation", "interactive"},
		{"team.coordinate", "cloud", "async"},
		{"browser.step", "managed-browser", "sync"},
		{"web.read", "runtime", "sync"},
		{"web.inventory", "runtime", "sync"},
		{"web.search", "cloud", "sync"},
	}
	if len(conversationTools.ordered) != len(want) || len(bindings) != len(want) {
		t.Fatalf("got %d bindings for %d tools", len(conversationTools.ordered), len(want))
	}
	for i, binding := range conversationTools.ordered {
		if binding.version != 1 || binding.provider != "dynamic" || binding.wireName != want[i]["name"] ||
			[3]string{binding.id, binding.target, binding.mode} != bindings[i] {
			t.Errorf("unexpected binding for %q: %#v", want[i]["name"], binding)
		}
	}
	// A cloud conversation must not inherit the desktop-only user actions,
	// or a question mode that the current turn cannot use.
	s.localMachine, s.runtime.WebReader = nil, nil
	want[4], want[7] = userActionDynamicTool(false), webReadDynamicTool()
	if !reflect.DeepEqual(conversationTools.schemas(s), want) {
		t.Fatal("a previous turn's schema leaked into this conversation")
	}
}

func TestSessionToolCatalogRejectsConflictingBindings(t *testing.T) {
	first := conversationTools.ordered[0]
	other := conversationTools.ordered[1]
	for name, change := range map[string]func(*sessionTool){
		"same wire name": func(tool *sessionTool) { tool.wireName = first.wireName },
		"same binding":   func(tool *sessionTool) { tool.id, tool.target = first.id, first.target },
		"version":        func(tool *sessionTool) { tool.version = 2 },
		"provider":       func(tool *sessionTool) { tool.provider = "mcp" },
		"missing policy": func(tool *sessionTool) { tool.available = nil },
		"missing route":  func(tool *sessionTool) { tool.handle = nil },
	} {
		t.Run(name, func(t *testing.T) {
			bad := other
			change(&bad)
			if catalog, err := newSessionToolCatalog(first, bad); err == nil || len(catalog.ordered) != 0 {
				t.Fatalf("invalid binding produced a usable catalog: %v", err)
			}
		})
	}
}

func TestSessionToolCatalogDispatchChecksOnlyRequestedTool(t *testing.T) {
	var checks, calls int
	selected, unrelated := conversationTools.ordered[0], conversationTools.ordered[1]
	unrelated.available = func(*appServerSession) bool { t.Fatal("checked unrelated tool"); return false }
	selected.schema = func(*appServerSession) map[string]any { t.Fatal("built schema on dispatch"); return nil }
	selected.available = func(*appServerSession) bool { checks++; return true }
	selected.handle = func(_ *appServerSession, raw json.RawMessage, call dynamicToolRequest) {
		calls++
		if string(raw) != "7" || call.CallID != "call-1" || call.Arguments["prompt"] != "asset" {
			t.Fatalf("lost tool call identity or arguments: %s, %v", raw, call)
		}
	}
	catalog, err := newSessionToolCatalog(unrelated, selected)
	if err != nil {
		t.Fatal(err)
	}
	s := &appServerSession{}
	id := json.RawMessage("7")
	if catalog.dispatch(s, id, dynamicToolRequest{Tool: "unknown"}) {
		t.Fatal("unknown tool was claimed")
	}
	req := dynamicToolRequest{Tool: selected.wireName, CallID: "call-1", Arguments: map[string]any{"prompt": "asset"}}
	if !catalog.dispatch(s, id, req) || checks != 1 || calls != 1 {
		t.Fatalf("checks=%d calls=%d", checks, calls)
	}
}

func TestSessionToolCatalogRejectsStaleAndForeignCalls(t *testing.T) {
	for _, tc := range []struct {
		name, call string
		mutate     func(*core.SessionRuntime)
	}{
		{"namespace", `{"tool":"tomako_request_form","namespace":"other"}`, nil},
		{"target", `{"tool":"tomako_request_form","target":"mac"}`, nil},
		{"provider", `{"tool":"tomako_request_form","provider":"mcp"}`, nil},
		{"unattended", `{"tool":"tomako_request_form"}`, func(r *core.SessionRuntime) { r.ExecutionProfile = core.ExecutionProfileUnattended }},
		{"special workflow", `{"tool":"tomako_request_form"}`, func(r *core.SessionRuntime) { r.Scene = "brand_analysis" }},
		{"no conversation", `{"tool":"tomako_request_form"}`, func(r *core.SessionRuntime) { r.ChatSessionID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &lockedWriteCloser{}
			s := &appServerSession{stdin: w, runtime: core.SessionRuntime{ChatSessionID: "test-chat"}}
			if !dynamicToolsInclude(s.threadRequestParams(), formToolName) {
				t.Fatal("form was not originally advertised")
			}
			if tc.mutate != nil {
				tc.mutate(&s.runtime)
			}
			s.handleDynamicToolCall(json.RawMessage("9"), json.RawMessage(tc.call))
			var response struct {
				Result struct {
					Success      bool
					ContentItems []struct{ Text string }
				}
			}
			if err := json.Unmarshal([]byte(w.String()), &response); err != nil {
				t.Fatal(err)
			}
			if response.Result.Success || len(response.Result.ContentItems) != 1 {
				t.Fatalf("expected one refusal, got %s", w.String())
			}
			switch response.Result.ContentItems[0].Text {
			case "forms are only available in a conversation", "tool not available for this task":
			default:
				t.Fatalf("request reached the form handler: %s", w.String())
			}
		})
	}
}

func TestSessionToolCatalogImageStatusCannotSubmitAgain(t *testing.T) {
	requireNode(t)
	s := imageToolTestSession(t, `let input = "";
for await (const chunk of process.stdin) input += chunk;
const {tool, arguments: args} = JSON.parse(input);
console.log(JSON.stringify({code: "pending", data: {tool, imageTaskId:args.imageTaskId}}));`)
	w := &lockedWriteCloser{}
	s.stdin = w
	s.handleDynamicToolCall(json.RawMessage("3"), json.RawMessage(`{"tool":"tomako_image_status","arguments":{"imageTaskId":"img-123"}}`))
	var response struct {
		ID     int
		Result struct {
			Success      bool
			ContentItems []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(waitForWrittenJSONLine(t, w)), &response); err != nil {
		t.Fatal(err)
	}
	if response.ID != 3 || !response.Result.Success || len(response.Result.ContentItems) != 1 ||
		response.Result.ContentItems[0].Text != `{"code":"pending","data":{"imageTaskId":"img-123","tool":"tomako_image_status"}}` {
		t.Fatalf("status was misrouted or lost the pending receipt: %s", w.String())
	}
}
