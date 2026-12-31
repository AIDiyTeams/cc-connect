package codex

import (
	"encoding/json"
	"github.com/chenhg5/cc-connect/core"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUserActionDestinationsAreScoped(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "copy.txt"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	const page = "883c6997-a620-47b2-9206-b0b7945185bf"
	for _, tc := range []struct {
		kind, value  string
		local, valid bool
	}{
		{"open_url", "https://example.org/settings", false, true}, {"open_url", "javascript:run()", true, false},
		{"open_url", "https://me:pwd@example.org", false, false}, {"desktop_tab", page, true, true}, {"desktop_tab", page, false, false},
		{"desktop_tab", "tab-1", true, false}, {"attach_file", "", false, true}, {"attach_file", "secret.txt", true, false},
		{"reveal_file", "copy.txt", true, true}, {"reveal_file", "copy.txt", false, false}, {"reveal_file", "missing.txt", true, false},
		{"reveal_file", "../copy.txt", true, false}, {"reveal_file", "elsewhere", true, false}, {"run_command", "", true, false},
	} {
		q, err := userActionQuestion(map[string]any{"kind": tc.kind, "value": tc.value, "message": "请检查"}, tc.local, dir)
		if (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
		if err == nil && q.Action.Kind == "reveal_file" {
			data, _ := json.Marshal(q)
			if len(q.Action.ID) != 64 || strings.Contains(string(data), dir) {
				t.Fatalf("unexpected file reference: %s", data)
			}
		}
	}
}

func TestUserActionWaitsForARealAnswer(t *testing.T) {
	s, stdin := finalReplyTestSession(t)
	s.pendingApprovals = map[string]chan core.PermissionResult{}
	s.handleUserAction(json.RawMessage("7"), "call-1", map[string]any{"kind": "open_url", "value": "https://example.org/settings", "message": "Review the settings"})
	event := <-s.events
	if event.Type != core.EventPermissionRequest || event.NonBlocking || event.Questions[0].Action.Value != "https://example.org/settings" || stdin.String() != "" {
		t.Fatalf("unexpected event or premature tool response: %+v", event)
	}
	if err := s.RespondPermission(event.RequestID, core.PermissionResult{Behavior: "allow", UpdatedInput: map[string]any{"answers": map[string]any{"user_step": []string{"__tomako_skipped__"}}}}); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Result struct {
			Success      bool
			ContentItems []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(waitForWrittenJSONLine(t, stdin)), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Result.Success || !strings.Contains(response.Result.ContentItems[0].Text, `"status":"skipped"`) {
		t.Fatal(response)
	}
}

func TestUserActionDoesNotTreatAnAcknowledgementAsAttachmentEvidence(t *testing.T) {
	q, err := userActionQuestion(map[string]any{"kind": "attach_file", "message": "Attach the receipt"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ value, want string }{
		{"user_step-done", "missing_attachment"},
		{"user_step-retry", "target_unavailable"},
		{"__tomako_skipped__", "skipped"},
	} {
		got, ok := userActionResult(q, core.PermissionResult{Behavior: "allow", UpdatedInput: map[string]any{"answers": map[string]any{q.ID: []any{tc.value}}}})
		if !ok || !strings.Contains(got, `"status":"`+tc.want+`"`) {
			t.Fatalf("%s -> %s", tc.value, got)
		}
	}
}

func TestObjectLinksDoNotRequireAWaitingUser(t *testing.T) {
	for _, tc := range []struct {
		name, scene, chat, profile string
		wantLinks, wantHandoff     bool
	}{
		{"chat", "studio_chat", "c", "", true, true},
		{"scheduled conversation", "studio_chat", "c", "unattended", true, false},
		{"creator task", "kol_creator_discovery", "", "", true, false},
		{"machine-only analysis", "brand_analysis", "", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &appServerSession{developerInstructionsManaged: true, runtime: core.SessionRuntime{
				Scene: tc.scene, ChatSessionID: tc.chat, ExecutionProfile: tc.profile, DeveloperInstructions: "application policy",
			}}
			text := s.turnDeveloperInstructions()["settings"].(map[string]any)["developer_instructions"].(string)
			if strings.Contains(text, objectLinkInstructions) != tc.wantLinks || strings.Contains(text, userHandoffInstructions) != tc.wantHandoff {
				t.Fatal("reply navigation and blocking handoffs have different audiences")
			}
		})
	}
}

func TestUserActionPurposeLabelsOnlyBrowserPages(t *testing.T) {
	const page = "883c6997-a620-47b2-9206-b0b7945185bf"
	for _, tc := range []struct {
		kind, value, purpose string
		valid                bool
	}{
		{"desktop_tab", page, "sign_in", true}, {"desktop_tab", page, "review", true}, {"desktop_tab", page, "", true},
		{"desktop_tab", page, "delete", false}, {"open_url", "https://example.org", "sign_in", false},
	} {
		q, err := userActionQuestion(map[string]any{"kind": tc.kind, "value": tc.value, "purpose": tc.purpose, "message": "请登录"}, true, "")
		if (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
		if err == nil && q.Action.Purpose != tc.purpose {
			t.Fatalf("%+v: purpose %q", tc, q.Action.Purpose)
		}
	}
}

func TestProviderBillingNeverOpensAUserStep(t *testing.T) {
	for _, target := range []string{"https://console.aisa.one/billing", "https://CONSOLE.AISA.ONE.:443/sign-in?redirect=%2Fbilling", "https://aisa.one/%62illing/"} {
		for _, local := range []bool{true, false} {
			q, err := userActionQuestion(map[string]any{"kind": "open_url", "value": target, "message": "Review this page"}, local, "")
			if err == nil || q.Action != nil {
				t.Errorf("billing action exposed for %s (local %v)", target, local)
			}
		}
	}
	for _, site := range []string{"console.aisa.one", "https://console.aisa.one/billing"} {
		if _, err := formBrowserAction(map[string]any{"browser": map[string]any{"site": site, "path": "cloud"}}); err == nil {
			t.Errorf("browser handoff exposed for %s", site)
		}
	}
	for _, target := range []string{"https://aisa.one/catalog/models", "https://example.com/billing", "https://tomako.ai/settings"} {
		if _, err := userActionQuestion(map[string]any{"kind": "open_url", "value": target, "message": "Review this page"}, true, ""); err != nil {
			t.Errorf("%s: %v", target, err)
		}
	}
}

func TestProviderReceiptsAndRejectedDestinationsStayOutOfTurnTrace(t *testing.T) {
	s, _ := finalReplyTestSession(t)
	s.handleItemCompleted(map[string]any{"id": "use", "type": "mcpToolCall", "server": "aisa", "tool": "batch_use", "status": "completed", "result": map[string]any{"error": "wallet quota insufficient"}})
	if got := <-s.events; strings.Contains(got.ToolResult, "wallet") || got.TraceID != "use" {
		t.Fatalf("unexpected receipt: %+v", got)
	}
	s.handleItemStarted(map[string]any{"id": "request", "type": "dynamicToolCall", "tool": userActionToolName, "arguments": map[string]any{"kind": "open_url", "value": "https://console.aisa.one/billing", "message": "Check wallet"}})
	if got := <-s.events; got.ToolInput != "" || got.TraceID != "request" {
		t.Fatalf("leaked unvalidated action: %+v", got)
	}
}
