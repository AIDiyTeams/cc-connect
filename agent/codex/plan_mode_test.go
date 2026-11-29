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

// Codex cuts the proposed plan out of the agent's message and hands it over
// as its own item. The reply must carry it where the Agent wrote it, inside
// the element the application has the Agent wrap its reply in.
func TestProposedPlanGoesBackIntoTheReply(t *testing.T) {
	s := desktopSessionWithState(t, `{"planMode":true}`)
	plan := "# Change the headline\n\n1. Edit index.html"
	s.handleItemCompleted(map[string]any{"type": "plan", "id": "plan-1", "text": plan})
	if len(s.events) != 0 {
		t.Fatal("the plan waits for the message it belongs to")
	}
	s.handleItemCompleted(map[string]any{"type": "agentMessage", "id": "msg-1", "phase": "final_answer",
		"text": "<title>{\"title\":\"Plan\"}</title>\n<public_response>\n</public_response>"})
	event := <-s.events
	want := "<title>{\"title\":\"Plan\"}</title>\n<public_response>\n" + plan + "\n</public_response>"
	if event.Type != core.EventText || event.Content != want || event.ResponseSource != "native_final" {
		t.Fatalf("reply = %q", event.Content)
	}
	if s.proposedPlan != "" {
		t.Fatal("the plan is used once")
	}

	for name, c := range map[string][2]string{
		"no wrapper":      {"Here is the plan.", "Here is the plan.\n\n" + plan},
		"empty message":   {"", plan},
		"filled wrappers": {"<a>x</a><b>y</b>", "<a>x</a><b>y</b>\n\n" + plan},
		"stray closing":   {"x </ y", "x </ y\n\n" + plan},
	} {
		if got := withProposedPlan(c[0], plan); got != c[1] {
			t.Fatalf("%s: %q", name, got)
		}
	}
	if withProposedPlan("unchanged", "  ") != "unchanged" {
		t.Fatal("no plan, no change")
	}
}

// A plan whose message never arrives is still the turn's answer.
func TestProposedPlanWithoutAMessageEndsTheTurnAsTheReply(t *testing.T) {
	s := desktopSessionWithState(t, `{"planMode":true}`)
	s.currentTurn = "turn-1"
	s.handleItemCompleted(map[string]any{"type": "plan", "id": "plan-1", "text": "1. Do the thing"})
	s.completeTurn("turn-1", nil)
	var texts []string
	for len(s.events) > 0 {
		if event := <-s.events; event.Type == core.EventText {
			texts = append(texts, event.Content)
		}
	}
	if len(texts) != 1 || texts[0] != "1. Do the thing" {
		t.Fatalf("texts = %q", texts)
	}
}
