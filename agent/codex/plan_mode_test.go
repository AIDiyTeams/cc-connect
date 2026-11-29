package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func desktopSessionWithState(t *testing.T, state string) *appServerSession {
	t.Helper()
	file := filepath.Join(t.TempDir(), "folders.json")
	if err := os.WriteFile(file, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	return &appServerSession{
		workDir: t.TempDir(), events: make(chan core.Event, 8),
		localMachine: &localMachine{Name: "MacBook-Pro", System: "macOS 15.6", PermissionFile: file},
		runtime:      core.SessionRuntime{ChatSessionID: "csess-1", TaskID: "cmsg-1", DeveloperInstructions: "Reply in the person's language."},
	}
}

// The person switches plan mode in the desktop app; the next turn plans and
// changes nothing, under Codex's own Plan rules plus the application's.
func TestDesktopPlanModeSendsCodexPlanRulesWithTheApplicationPolicy(t *testing.T) {
	planning := desktopSessionWithState(t, `{"permissionMode":"workspace","planMode":true}`).turnDeveloperInstructions()
	settings := planning["settings"].(map[string]any)
	text, _ := settings["developer_instructions"].(string)
	if planning["mode"] != "plan" {
		t.Fatalf("mode = %v", planning["mode"])
	}
	if !strings.HasPrefix(text, "# Plan Mode") || !strings.Contains(text, "<proposed_plan>") {
		t.Fatalf("Codex's plan rules must lead: %.80q", text)
	}
	if !strings.Contains(text, "# Application instructions") || !strings.Contains(text, "Reply in the person's language.") || !strings.Contains(text, "MacBook-Pro") {
		t.Fatal("the application's instructions and the machine description must follow the plan rules")
	}
	if strings.Contains(text, "You are in Default mode") {
		t.Fatal("a planning turn must not be told it is in Default mode")
	}

	for name, state := range map[string]string{"off": `{"planMode":false}`, "absent": `{"permissionMode":"full-access"}`, "unreadable": `not json`} {
		working := desktopSessionWithState(t, state).turnDeveloperInstructions()
		text, _ := working["settings"].(map[string]any)["developer_instructions"].(string)
		if working["mode"] != "default" || !strings.Contains(text, "You are in Default mode") || strings.Contains(text, "# Plan Mode") {
			t.Fatalf("%s: mode = %v", name, working["mode"])
		}
	}
	cloud := &appServerSession{workDir: t.TempDir(), developerInstructionsManaged: true, runtime: core.SessionRuntime{DeveloperInstructions: "x"}}
	if cloud.turnDeveloperInstructions()["mode"] != "default" {
		t.Fatal("a cloud host has no plan mode")
	}
}

// Codex hands the proposed plan over as its own item; it is the reply.
func TestProposedPlanIsShownAsTheReply(t *testing.T) {
	s := desktopSessionWithState(t, `{"planMode":true}`)
	s.handleItemCompleted(map[string]any{"type": "plan", "id": "plan-1", "text": "1. Change the headline\n2. Add the FAQ"})
	s.handleItemCompleted(map[string]any{"type": "plan", "id": "plan-2", "text": "   "})
	select {
	case event := <-s.events:
		if event.Type != core.EventText || event.Content != "1. Change the headline\n2. Add the FAQ" || event.ResponseSource != "native_final" {
			t.Fatalf("event = %+v", event)
		}
	default:
		t.Fatal("the plan was not shown")
	}
	if len(s.events) != 0 {
		t.Fatal("an empty plan must not produce a reply")
	}
	if !s.replyShownFinal {
		t.Fatal("a plan counts as the turn's answer")
	}
}
