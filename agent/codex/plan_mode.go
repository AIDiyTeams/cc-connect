package codex

import (
	_ "embed"
	"encoding/json"
	"os"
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
