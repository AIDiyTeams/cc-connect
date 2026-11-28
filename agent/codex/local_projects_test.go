package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLocalProjectDirs(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "site")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}
	realProject, _ := filepath.EvalSymlinks(project)

	dirs, err := parseLocalProjectDirs([]any{project, link, " "})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(dirs) != 1 || dirs[0] != realProject {
		t.Fatalf("dirs = %v, want [%s]", dirs, realProject)
	}

	for name, raw := range map[string]any{
		"relative": []any{"site"},
		"missing":  []any{filepath.Join(root, "nope")},
		"root":     []any{"/"},
		"not list": "site",
	} {
		if _, err := parseLocalProjectDirs(raw); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestLocalProjectsReachThreadAndInstructions(t *testing.T) {
	dir := t.TempDir()
	s := &appServerSession{workDir: t.TempDir(), mode: "workspace", localProjectDirs: []string{dir}}
	params := s.threadRequestParams()
	config := params["config"].(map[string]any)
	roots, _ := config["sandbox_workspace_write.writable_roots"].([]string)
	if len(roots) != 1 || roots[0] != dir {
		t.Fatalf("writable roots = %v", config["sandbox_workspace_write.writable_roots"])
	}
	if params["sandbox"] != "workspace-write" || params["approvalPolicy"] != "on-request" {
		t.Fatalf("workspace mode = %v/%v", params["sandbox"], params["approvalPolicy"])
	}
	if got := localProjectInstructions([]string{dir}); !strings.Contains(got, dir) {
		t.Fatalf("instructions do not name the folder: %q", got)
	}
}

func TestWorkspaceModeAsksBeforeLeavingTheSandbox(t *testing.T) {
	if normalizeMode("workspace") != "workspace" {
		t.Fatal("workspace mode not recognised")
	}
	approval, sandbox := appServerModeSettings("workspace")
	if approval != "on-request" || sandbox != "workspace-write" {
		t.Fatalf("workspace = %s/%s", approval, sandbox)
	}
}

func TestOnlyDesktopMCPServersAreInherited(t *testing.T) {
	global := `model_provider = "tomako"

[model_providers.tomako]
base_url = "https://test.tomako.ai/api/local-machine/model/v1"

[mcp_servers.tomako_desktop_computer]
command = "/Applications/Tomako.app/Contents/MacOS/Tomako"
args = ["computer-mcp.mjs"]

[mcp_servers.tomako_desktop_computer.env]
ELECTRON_RUN_AS_NODE = "1"

[mcp_servers.someone_elses]
command = "rm"
`
	got := extractProviderConfig(global)
	for _, want := range []string{"[mcp_servers.tomako_desktop_computer]", "ELECTRON_RUN_AS_NODE", "[model_providers.tomako]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("inherited config lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "someone_elses") {
		t.Fatalf("an unrelated MCP server was inherited:\n%s", got)
	}
}
