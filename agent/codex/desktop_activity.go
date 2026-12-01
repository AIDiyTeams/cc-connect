package codex

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

// The desktop app starts cc-connect and reads its stdout. A line that begins
// with desktopActivityPrefix tells the app what a conversation on this computer
// is doing, so it can keep the computer awake while one works and notify the
// person when one ends or waits for their approval. A cloud host writes none.
const desktopActivityPrefix = "@tomako-desktop "

var (
	desktopActivityOut io.Writer = os.Stdout
	desktopActivityMu  sync.Mutex
)

type desktopActivity struct {
	Event       string `json:"event"` // turn_started, turn_ended, approval_needed
	SessionID   string `json:"sessionId"`
	ResponseID  string `json:"responseId"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	ProductID   string `json:"productId,omitempty"`
	Failed      bool   `json:"failed,omitempty"`
	// Detail is the command or tool waiting for approval, one bounded line.
	Detail string `json:"detail,omitempty"`
}

func (s *appServerSession) reportDesktopActivity(event string, failed bool, detail string) {
	if s.localMachine == nil {
		return
	}
	s.runtimeMu.RLock()
	activity := desktopActivity{Event: event, SessionID: s.runtime.ChatSessionID, ResponseID: s.runtime.TaskID,
		WorkspaceID: s.runtime.WorkspaceID, ProductID: s.runtime.BrandID, Failed: failed, Detail: oneBoundedLine(detail, 160)}
	s.runtimeMu.RUnlock()
	if activity.SessionID == "" {
		return
	}
	line, err := json.Marshal(activity)
	if err != nil {
		return
	}
	desktopActivityMu.Lock()
	defer desktopActivityMu.Unlock()
	_, _ = io.WriteString(desktopActivityOut, desktopActivityPrefix+string(line)+"\n")
}

// reportDesktopEvent maps what the session tells the bridge onto the app's three activities.
func (s *appServerSession) reportDesktopEvent(event core.Event) {
	switch event.Type {
	case core.EventResult:
		s.reportDesktopActivity("turn_ended", false, "")
	case core.EventError:
		s.reportDesktopActivity("turn_ended", true, "")
	case core.EventPermissionRequest:
		// A question to the person carries its form as input; only a command or tool call is worth quoting.
		detail := ""
		if event.ToolName != "AskUserQuestion" {
			detail = strings.TrimSpace(event.ToolName + " " + event.ToolInput)
		}
		s.reportDesktopActivity("approval_needed", false, detail)
	}
}

func oneBoundedLine(text string, limit int) string {
	text = strings.TrimSpace(text)
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}
