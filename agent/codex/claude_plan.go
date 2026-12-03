package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// useClaudePlan starts this session on the person's Claude plan: the process
// is this bridge's `claude-app-server`, which speaks the app-server protocol
// and drives Anthropic's unmodified claude (agent/claudeplan). claude's home
// has none of Tomako's configuration, so the session passes it as it does for
// the person's own ~/.codex: the desktop MCP servers as -c overrides, the
// desktop rules and skills with the instructions. The plan's usage readings go
// beside Tomako's sign-in choice for the account (<home>.limits.json), where
// the desktop app's usage panel reads them.
func (s *appServerSession) useClaudePlan(machine *localMachine, userID string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("codex: locate the bridge for the Claude plan: %w", err)
	}
	s.claudePlan = strings.TrimSpace(machine.SubscriptionClaude)
	s.binary = self
	own := strings.TrimSpace(machine.UserClaudeHome)
	s.claudePlanOwn = own != "" && filepath.Clean(own) == filepath.Clean(s.codexHome)
	if home := machine.subscriptionClaudeHome(userID); home != "" {
		s.claudePlanLimits = home + ".limits.json"
	}
	return s.prepareOwnHome()
}

// claudePlanArgs replaces Codex's `app-server` with the Claude plan adapter,
// keeping the -c overrides it reads (model, desktop MCP servers).
func (s *appServerSession) claudePlanArgs(args []string) []string {
	if s.claudePlan == "" {
		return args
	}
	out := []string{"claude-app-server", "--claude", s.claudePlan}
	if s.claudePlanOwn {
		out = append(out, "--own")
	}
	if s.claudePlanLimits != "" {
		out = append(out, "--limits", s.claudePlanLimits)
	}
	if len(args) > 0 && args[0] == "app-server" {
		args = args[1:]
	}
	return append(out, args...)
}
