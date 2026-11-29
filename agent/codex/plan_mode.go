package codex

import (
	_ "embed"
	"encoding/json"
	"os"
	"strings"
)

// Plan mode on a desktop machine: the Agent explores and proposes a plan, and
// changes nothing until the person leaves the mode. It is Codex's own Plan
// collaboration mode; the person switches it in the desktop app, which keeps
// the choice next to the permission mode, so only someone at the computer
// sets it and it is read again on every turn.

// planModeTemplate is Codex's Plan mode instructions (codex-rs
// collaboration-mode-templates/templates/plan.md, same revision as the bundled
// Codex). Codex applies its built-in copy only when a turn sends no developer
// instructions of its own; desktop turns always send the application's, so the
// template is sent with them.
//
//go:embed plan_mode.md
var planModeTemplate string

const planModeApplicationHeading = "\n\n# Application instructions\n\nThe following current application instructions stay in effect while you plan. They replace earlier application instructions in this collaboration-mode block.\n\n"

// planMode reports whether the person switched the desktop app to plan mode.
// Anything unreadable means no: a turn then works as it always did.
func (m *localMachine) planMode() bool {
	if m == nil || m.PermissionFile == "" {
		return false
	}
	data, err := os.ReadFile(m.PermissionFile)
	if err != nil {
		return false
	}
	var state struct {
		PlanMode bool `json:"planMode"`
	}
	return json.Unmarshal(data, &state) == nil && state.PlanMode
}

// withProposedPlan puts the plan back into the agent's final message. The
// application may have the Agent wrap its reply in an element of its own; Codex
// cuts the proposed plan out of the message and leaves that element empty, so
// the plan goes into the last empty element. Without one it follows the text.
func withProposedPlan(message, plan string) string {
	if strings.TrimSpace(plan) == "" {
		return message
	}
	for end := strings.LastIndex(message, "</"); end >= 0; end = strings.LastIndex(message[:end], "</") {
		close := strings.IndexByte(message[end:], '>')
		if close < 0 {
			continue
		}
		open := "<" + message[end+2:end+close] + ">"
		start := strings.LastIndex(message[:end], open)
		if start < 0 || strings.TrimSpace(message[start+len(open):end]) != "" {
			continue
		}
		return message[:start+len(open)] + "\n" + plan + "\n" + message[end:]
	}
	if strings.TrimSpace(message) == "" {
		return plan
	}
	return strings.TrimRight(message, "\n") + "\n\n" + plan
}
