package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Local project folders are directories on a user's own machine that the user
// granted to Tomako from the desktop app. The brand workspace keeps holding
// Tomako's private state (AGENTS.md, skills, .codex, outputs); granted folders
// are added as extra writable roots so the Agent can read, change, build and
// run the user's own code without Tomako files being written into it.

// desktopMCPServerPrefix names the MCP servers the desktop app declares in its
// Codex home; only these are inherited into brand workspaces (and stripped
// from a workspace's own trust section so a sync never duplicates them).
const desktopMCPServerPrefix = "tomako_desktop_"

// parseLocalProjectDirs accepts the TOML list from
// [projects.agent.options] local_project_dirs and keeps only existing absolute
// directories, resolved to their real path so sandbox rules match.
func parseLocalProjectDirs(raw any) ([]string, error) {
	var items []string
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case []string:
		items = v
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("codex: local_project_dirs must be a list of paths")
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("codex: local_project_dirs must be a list of paths")
	}
	seen := make(map[string]bool, len(items))
	dirs := make([]string, 0, len(items))
	for _, item := range items {
		dir := strings.TrimSpace(item)
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("codex: local project folder %q must be an absolute path", dir)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, fmt.Errorf("codex: local project folder %q: %w", dir, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("codex: local project folder %q: %w", dir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("codex: local project folder %q is not a directory", dir)
		}
		if resolved == "/" || resolved == filepath.Dir(resolved) {
			return nil, fmt.Errorf("codex: refusing to grant the filesystem root")
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		dirs = append(dirs, resolved)
	}
	return dirs, nil
}

// localProjectInstructions tells the Agent where the user's code lives. It is
// prepended to the application's developer instructions on every turn.
func localProjectInstructions(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Projects on the user's computer\n\n")
	b.WriteString("This conversation runs on the user's own computer. The user granted you these project folders:\n\n")
	for _, dir := range dirs {
		b.WriteString("- ")
		b.WriteString(dir)
		b.WriteString("\n")
	}
	b.WriteString("\nWhen the user's request concerns their product's code, site or deployment, work directly in these folders: read the code, make the change, run the project's own build and tests, and show the result. ")
	b.WriteString("Use the project's own tooling and conventions. Commands that need the network or reach outside these folders (installing packages, git push, deploying) ask the user for approval; ")
	b.WriteString("explain in one sentence what the command will do before asking. Never delete the user's files or rewrite git history unless the user asked for exactly that. ")
	b.WriteString("Keep Tomako's own files (outputs, notes) out of the user's folders.")
	return b.String()
}
