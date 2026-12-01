package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func captureDesktopActivity(t *testing.T) *bytes.Buffer {
	t.Helper()
	out := &bytes.Buffer{}
	previous := desktopActivityOut
	desktopActivityOut = out
	t.Cleanup(func() { desktopActivityOut = previous })
	return out
}

func desktopActivities(t *testing.T, out *bytes.Buffer) []desktopActivity {
	t.Helper()
	var activities []desktopActivity
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, desktopActivityPrefix) {
			t.Fatalf("line without the app's prefix: %q", line)
		}
		var activity desktopActivity
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, desktopActivityPrefix)), &activity); err != nil {
			t.Fatal(err)
		}
		activities = append(activities, activity)
	}
	return activities
}

// The app keeps the computer awake while a desktop conversation works and
// notifies the person when it ends or waits for them.
func TestDesktopAppHearsWhenAConversationEndsOrNeedsApproval(t *testing.T) {
	out := captureDesktopActivity(t)
	s := &appServerSession{
		events:       make(chan core.Event, 8),
		localMachine: &localMachine{Name: "MacBook-Pro"},
		runtime:      core.SessionRuntime{ChatSessionID: "csess-1", TaskID: "cmsg-9", WorkspaceID: "tomako", BrandID: "gp-1"},
	}
	s.reportDesktopActivity("turn_started", false, "")
	s.emit(core.Event{Type: core.EventText, Content: "working"})
	s.emit(core.Event{Type: core.EventPermissionRequest, ToolName: "Bash", ToolInput: "npm install\nsecond line " + strings.Repeat("x", 400)})
	s.emit(core.Event{Type: core.EventResult, Done: true})
	s.emitError(errors.New("model unavailable"))
	s.emit(core.Event{Type: core.EventPermissionRequest, ToolName: "AskUserQuestion", ToolInput: `{"questions":[]}`})

	got := desktopActivities(t, out)
	if len(got) != 5 || got[4].Event != "approval_needed" || got[4].Detail != "" {
		t.Fatalf("activities = %+v", got)
	}
	want := []desktopActivity{
		{Event: "turn_started", SessionID: "csess-1", ResponseID: "cmsg-9", WorkspaceID: "tomako", ProductID: "gp-1"},
		{Event: "approval_needed", SessionID: "csess-1", ResponseID: "cmsg-9", WorkspaceID: "tomako", ProductID: "gp-1", Detail: "Bash npm install"},
		{Event: "turn_ended", SessionID: "csess-1", ResponseID: "cmsg-9", WorkspaceID: "tomako", ProductID: "gp-1"},
		{Event: "turn_ended", SessionID: "csess-1", ResponseID: "cmsg-9", WorkspaceID: "tomako", ProductID: "gp-1", Failed: true},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("activity %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestCloudHostsWriteNoDesktopActivity(t *testing.T) {
	out := captureDesktopActivity(t)
	s := &appServerSession{events: make(chan core.Event, 2), runtime: core.SessionRuntime{ChatSessionID: "csess-1", TaskID: "cmsg-9"}}
	s.reportDesktopActivity("turn_started", false, "")
	s.emit(core.Event{Type: core.EventResult, Done: true})
	if out.Len() != 0 {
		t.Fatalf("a cloud host wrote %q", out.String())
	}
}
