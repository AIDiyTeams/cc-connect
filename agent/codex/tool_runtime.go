package codex

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// Tomako's platform tools are small Node clients (image, team, web read, cloud
// browser) that call Portal with the turn's capability tokens. A cloud host
// finds them in the skill library (SKILLS_OL_DIR) and runs them with `node`.
// The desktop app ships only these clients (TOMAKO_TOOLS_DIR) and runs them with
// its own binary (TOMAKO_TOOL_NODE), so a person's own `node` on PATH, used by
// their projects, is never replaced.

// toolNode is the command that runs a tool script.
func toolNode() string {
	if node := strings.TrimSpace(os.Getenv("TOMAKO_TOOL_NODE")); node != "" {
		return node
	}
	return "node"
}

// toolScript returns the named tool client, preferring the desktop tool
// directory over the skill library.
func (s *appServerSession) toolScript(name string) string {
	env := core.MergeEnv(os.Environ(), s.extraEnv)
	for _, key := range []string{"TOMAKO_TOOLS_DIR=", "SKILLS_OL_DIR="} {
		for _, entry := range env {
			root, ok := strings.CutPrefix(entry, key)
			if !ok || root == "" {
				continue
			}
			path := filepath.Join(root, name)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				return path
			}
		}
	}
	return ""
}
