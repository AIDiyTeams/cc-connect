package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	got := localMachineInstructions(nil, []string{dir}, "", "", "")
	if !strings.Contains(got, dir) {
		t.Fatalf("instructions do not name the folder: %q", got)
	}
	if !strings.Contains(got, "is stopped when that command returns") {
		t.Fatalf("instructions do not say how a server keeps running: %q", got)
	}
}

// Regression: on the desktop app with no folder granted, the Agent was told
// nothing and answered that it could not see which computer it ran on.
func TestDesktopAgentKnowsItsComputer(t *testing.T) {
	machine := parseLocalMachine(map[string]any{
		"local_machine_name": "MacBook-Pro", "local_machine_system": "macOS 15.6", "local_computer_control": true,
	})
	got := localMachineInstructions(machine, nil, "", "", "")
	for _, want := range []string{"\"MacBook-Pro\"", "macOS 15.6", "not on a Tomako server", "本机 → 添加项目文件夹", "tomako_desktop_computer", "computer_open_app", "app_inspect", "app_set_value", "Screen Recording"} {
		if !strings.Contains(got, want) {
			t.Fatalf("desktop instructions lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "For a named application, start with app_inspect") {
		t.Fatal("opening a known target should not require inspecting an unrelated current window")
	}

	// Not managed: the application sent no policy this turn; the machine still describes itself.
	s := &appServerSession{workDir: t.TempDir(), localMachine: machine}
	block := s.turnDeveloperInstructions()
	if block == nil || !strings.Contains(fmt.Sprint(block), "MacBook-Pro") {
		t.Fatalf("turn instructions do not carry the computer: %v", block)
	}

	if parseLocalMachine(map[string]any{}) != nil || localMachineInstructions(nil, nil, "", "", "") != "" {
		t.Fatal("a cloud host must not be described as the user's computer")
	}
	noControl := localMachineInstructions(parseLocalMachine(map[string]any{"local_machine_name": "Mac"}), nil, "", "", "")
	if strings.Contains(noControl, "tomako_desktop_computer") {
		t.Fatal("computer control promised without the tools")
	}
}

func TestPointedFilesOutsideGrantedFoldersAreRead(t *testing.T) {
	machine := parseLocalMachine(map[string]any{"local_machine_name": "Mac"})
	for name, dirs := range map[string][]string{"no folder": nil, "granted folders": {t.TempDir()}} {
		got := localMachineInstructions(machine, dirs, "", "", "")
		if !strings.Contains(got, "read it directly under the current permission mode") || !strings.Contains(got, "do not ask them to upload") {
			t.Fatalf("%s: a file the user points to outside the granted folders reads as off limits:\n%s", name, got)
		}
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

// A desktop conversation opened in a folder runs there, like Codex or Claude
// Code; the cloud cannot move it to a folder the user did not grant.
func TestConversationRunsInItsGrantedFolder(t *testing.T) {
	root := t.TempDir()
	granted := filepath.Join(root, "site")
	nested := filepath.Join(granted, "web")
	other := filepath.Join(root, "private")
	for _, dir := range []string{nested, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	granted, _ = filepath.EvalSymlinks(granted)
	nested, _ = filepath.EvalSymlinks(nested)
	state := t.TempDir()
	machine := &localMachine{Name: "Mac"}

	for requested, want := range map[string]string{"": state, granted: granted, nested: nested} {
		got, err := resolveWorkingDir(machine, []string{granted}, requested, state)
		if err != nil || got != want {
			t.Fatalf("%q -> %q, %v; want %q", requested, got, err, want)
		}
	}
	for _, requested := range []string{other, granted + "-evil", "relative", filepath.Join(root, "missing")} {
		if _, err := resolveWorkingDir(machine, []string{granted}, requested, state); err == nil {
			t.Fatalf("%q was accepted", requested)
		}
	}
	if got, _ := resolveWorkingDir(nil, nil, other, state); got != state {
		t.Fatal("a cloud host must ignore a working folder")
	}

	s := &appServerSession{workDir: state, mode: "workspace", localMachine: machine, localProjectDirs: []string{granted}}
	s.runtime.WorkingDir = nested
	if s.threadRequestParams()["cwd"] != nested || s.turnStartParams("t", nil)["cwd"] != nested {
		t.Fatal("the turn does not run in the conversation's folder")
	}
	roots := s.threadRequestParams()["config"].(map[string]any)["sandbox_workspace_write.writable_roots"].([]string)
	if len(roots) != 2 || roots[1] != state {
		t.Fatalf("Tomako's workspace must stay writable: %v", roots)
	}
	if text := fmt.Sprint(s.turnDeveloperInstructions()); !strings.Contains(text, "opened this conversation in the folder "+nested) ||
		!strings.Contains(text, filepath.Join(state, "outputs")) {
		t.Fatalf("instructions do not name the working folder: %s", text)
	}
	// Regression: the started thread reports the folder as its cwd; that must
	// not replace Tomako's workspace, or later turns drop the working folder
	// (and a subscription thread got the whole policy injected a second time).
	first := fmt.Sprint(s.turnDeveloperInstructions())
	s.applyThreadRuntimeState(nested, "", nil)
	if s.workDir != state || fmt.Sprint(s.turnDeveloperInstructions()) != first {
		t.Fatalf("thread start changed the instructions; workDir = %s", s.workDir)
	}
	s.runtime.WorkingDir = other
	if _, err := s.turnWorkingDir(); err == nil || s.turnCwd() != state {
		t.Fatal("an ungranted folder must be refused")
	}
}

// Regression: brand workspace agents were created without the desktop options,
// so granted folders, the machine description and working folders were lost.
func TestBrandAgentsInheritTheDesktopMachine(t *testing.T) {
	binDir := t.TempDir()
	writeFakeCodexScript(t, binDir, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in *'"method":"initialize"'*) printf '{"id":1,"result":{}}\n' ;; esac
done
`, `
while (($line = [Console]::In.ReadLine()) -ne $null) {
  if ($line -like '*"method":"initialize"*') { [Console]::Out.WriteLine('{"id":1,"result":{}}') }
}
`)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	base, err := New(map[string]any{
		"work_dir": t.TempDir(), "backend": "app_server", "app_server_url": "stdio", "mode": "workspace",
		"local_project_dirs": []any{dir}, "local_machine_name": "MacBook-Pro",
		"local_machine_system": "macOS 15.6", "local_computer_control": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := base.(*Agent).WorkspaceAgentOptions()
	opts["work_dir"] = t.TempDir()
	brand, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	got := brand.(*Agent)
	if len(got.localProjectDirs) != 1 || got.localProjectDirs[0] != resolved {
		t.Fatalf("granted folders = %v", got.localProjectDirs)
	}
	if got.localMachine == nil || got.localMachine.Name != "MacBook-Pro" || !got.localMachine.ComputerControl {
		t.Fatalf("machine = %+v", got.localMachine)
	}
	session, err := got.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	args := strings.Join(session.(*appServerSession).cmd.Args, " ")
	if !strings.Contains(args, "-c mcp_optional_startup_grace_ms=4000") {
		t.Fatalf("desktop brand app-server lost its MCP startup grace: %s", args)
	}
	// Without a trusted Portal origin there is no Tomako channel: the session
	// keeps the previous sandbox, with no proxy and no forced start mode.
	if strings.Contains(args, "network_proxy") || strings.Contains(args, "network_access") || session.(*appServerSession).capabilityBroker != nil {
		t.Fatalf("a desktop session without a trusted origin got a channel: %s", args)
	}

	t.Setenv("SKILL_RESULT_API_URL", "https://test.tomako.ai")
	t.Setenv("TMPDIR", "/tmp")
	channel, err := got.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer channel.Close()
	s := channel.(*appServerSession)
	args = strings.Join(s.cmd.Args, " ")
	socket, _ := json.Marshal(filepath.Join(mustEvalSymlinks(t, filepath.Dir(s.capabilityBroker.socket)), "cap.sock"))
	if s.capabilityBroker == nil || !s.capabilityBroker.direct ||
		!strings.Contains(args, "-c sandbox_workspace_write.network_access=true") ||
		!strings.Contains(args, `unix_sockets = { `+string(socket)+` = "allow" }`) || strings.Contains(args, "domains") {
		t.Fatalf("desktop Tomako channel = %s", args)
	}
	// A conversation that starts in read-only still opens in workspace mode, so
	// Codex builds the proxy; its turns keep the person's read-only policy.
	file := filepath.Join(t.TempDir(), "mode.json")
	if err := os.WriteFile(file, []byte(`{"permissionMode":"read-only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.localMachine = &localMachine{Name: "Mac", PermissionFile: file}
	if got := s.threadRequestParams()["sandbox"]; got != "workspace-write" {
		t.Fatalf("thread sandbox = %v", got)
	}
	if policy, _ := s.turnStartParams("t", nil)["sandboxPolicy"].(map[string]any); policy["type"] != "readOnly" || policy["networkAccess"] != false {
		t.Fatalf("turn sandbox = %v", policy)
	}
}

func mustEvalSymlinks(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// The three Codex permission modes, read from the desktop app on every turn.
func TestDesktopTurnsFollowThePersonsPermissionMode(t *testing.T) {
	state := t.TempDir()
	project := t.TempDir()
	file := filepath.Join(t.TempDir(), "folders.json")
	s := &appServerSession{workDir: state, mode: "workspace", localProjectDirs: []string{project},
		localMachine: &localMachine{Name: "Mac", PermissionFile: file}}

	cases := []struct {
		content, approval, sandbox, reviewer string
	}{
		{"", "on-request", "workspaceWrite", "auto_review"}, // missing file: the default, never wider
		{`{"permissionMode":"read-only"}`, "on-request", "readOnly", "user"},
		{`{"permissionMode":"full-access"}`, "never", "dangerFullAccess", "user"},
		{`{"permissionMode":"root"}`, "on-request", "workspaceWrite", "auto_review"},
		{`not json`, "on-request", "workspaceWrite", "auto_review"},
	}
	for _, c := range cases {
		_ = os.Remove(file)
		if c.content != "" {
			if err := os.WriteFile(file, []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		params := s.turnStartParams("t", nil)
		sandbox, _ := params["sandboxPolicy"].(map[string]any)
		if params["approvalPolicy"] != c.approval || sandbox["type"] != c.sandbox {
			t.Fatalf("%q -> %v / %v", c.content, params["approvalPolicy"], sandbox)
		}
		// Only the default mode hands routine steps to the automatic review; a turn
		// always names its reviewer, or the previous turn's choice would stay.
		if thread := s.threadRequestParams(); params["approvalsReviewer"] != c.reviewer || thread["approvalsReviewer"] != c.reviewer {
			t.Fatalf("%q reviewer -> turn %v, thread %v", c.content, params["approvalsReviewer"], thread["approvalsReviewer"])
		}
		if c.sandbox == "workspaceWrite" {
			roots, _ := sandbox["writableRoots"].([]string)
			if len(roots) != 2 || roots[0] != project || roots[1] != state || sandbox["networkAccess"] != false {
				t.Fatalf("workspace sandbox = %v", sandbox)
			}
		}
	}
	if err := os.WriteFile(file, []byte(`{"permissionMode":"full-access"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.threadRequestParams(); got["sandbox"] != "danger-full-access" || got["approvalPolicy"] != "never" {
		t.Fatalf("thread = %v / %v", got["sandbox"], got["approvalPolicy"])
	}
	// A cloud session (no machine) keeps its configured policy.
	cloud := &appServerSession{workDir: state, mode: "workspace"}
	if params := cloud.turnStartParams("t", nil); params["sandboxPolicy"] != nil || params["approvalsReviewer"] != nil {
		t.Fatal("a cloud session must not get a desktop sandbox or reviewer")
	}
}

// A one-click task's conversation runs with full access while its grant lasts;
// other conversations, an expired grant and a person on read-only do not.
func TestAOneClickTaskConversationRunsWithoutApprovals(t *testing.T) {
	file := filepath.Join(t.TempDir(), "folders.json")
	machine := &localMachine{Name: "Mac", PermissionFile: file}
	later := time.Now().Add(time.Hour).UnixMilli()
	earlier := time.Now().Add(-time.Minute).UnixMilli()
	write := func(mode string) {
		content := fmt.Sprintf(`{"permissionMode":%q,"sessionGrants":{"csess-setup":%d,"csess-old":%d}}`, mode, later, earlier)
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("workspace")
	for id, want := range map[string]string{"csess-setup": "full-access", "csess-old": "workspace", "csess-other": "workspace", "": "workspace"} {
		if got := machine.permissionModeFor(id); got != want {
			t.Fatalf("%q -> %s, want %s", id, got, want)
		}
	}
	s := &appServerSession{workDir: t.TempDir(), mode: "workspace", localMachine: machine}
	s.runtime.ChatSessionID = "csess-setup"
	if params := s.turnStartParams("t", nil); params["approvalPolicy"] != "never" {
		t.Fatalf("granted conversation = %v", params["approvalPolicy"])
	}
	write("read-only")
	if got := machine.permissionModeFor("csess-setup"); got != "read-only" {
		t.Fatalf("read-only person -> %s", got)
	}
}

// The person's own Codex skills and global AGENTS.md reach desktop
// conversations, as they reach their Codex; Tomako's files are never replaced.
func TestDesktopBrandHomesLinkThePersonsCodexAssets(t *testing.T) {
	user := t.TempDir()
	for _, dir := range []string{"skills/writing", "skills/.system", "skills/shared"} {
		if err := os.MkdirAll(filepath.Join(user, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(user, "AGENTS.md"), []byte("be brief"), 0o644); err != nil {
		t.Fatal(err)
	}
	brand := t.TempDir()
	if err := os.MkdirAll(filepath.Join(brand, "skills", "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := linkUserCodexAssets(brand, user); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(brand, "skills", "writing")); err != nil || target != filepath.Join(user, "skills", "writing") {
		t.Fatalf("writing skill = %q, %v", target, err)
	}
	if _, err := os.Readlink(filepath.Join(brand, "skills", "shared")); err == nil {
		t.Fatal("an existing Tomako skill was replaced")
	}
	if _, err := os.Lstat(filepath.Join(brand, "skills", ".system")); err == nil {
		t.Fatal("hidden entries must not be linked")
	}
	if data, err := os.ReadFile(filepath.Join(brand, "AGENTS.md")); err != nil || string(data) != "be brief" {
		t.Fatalf("AGENTS.md = %q, %v", data, err)
	}
	if err := linkUserCodexAssets(brand, user); err != nil {
		t.Fatalf("linking twice must be harmless: %v", err)
	}
}

func TestAccountSharesOneCodexHomeAcrossProducts(t *testing.T) {
	state := t.TempDir()
	machine := parseLocalMachine(map[string]any{"local_machine_name": "Mac", "local_permission_file": filepath.Join(state, "folders.json")})
	if got := machine.accountCodexHome("42"); got != filepath.Join(state, "accounts", "42") {
		t.Fatalf("account home = %q", got)
	}
	// No account, an unsafe name, an app without a state file, or a cloud host: the brand home stays.
	for _, id := range []string{"", "../42", "a/b", "."} {
		if got := machine.accountCodexHome(id); got != "" {
			t.Fatalf("account %q got a home: %q", id, got)
		}
	}
	if parseLocalMachine(map[string]any{"local_machine_name": "Mac"}).accountCodexHome("42") != "" ||
		(*localMachine)(nil).accountCodexHome("42") != "" {
		t.Fatal("a home was derived without the app's state directory")
	}

	// A conversation begun under a brand home continues from the account home.
	brand, account := t.TempDir(), machine.accountCodexHome("42")
	const thread = "01a232be-3f79-75c2-96e2-909e14d7fcce"
	record := filepath.Join(brand, "sessions", "2026", "12", "02", "rollout-2026-12-02T01-54-18-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // repeating it changes nothing
		if err := adoptThread(account, brand, thread); err != nil {
			t.Fatal(err)
		}
	}
	if got := findSessionFile(thread, account); got != filepath.Join(account, "sessions", "2026", "12", "02", filepath.Base(record)) {
		t.Fatalf("adopted record = %q", got)
	}
	if findSessionFile(thread, brand) != record {
		t.Fatal("the brand home lost its record")
	}
	if err := adoptThread(account, brand, "01a232be-0000-0000-0000-000000000000"); err != nil {
		t.Fatalf("an unknown conversation is not an error: %v", err)
	}

	if !machine.usesAccountHome(account) || machine.usesAccountHome(brand) || (*localMachine)(nil).usesAccountHome(account) {
		t.Fatal("working memory must be on exactly in account homes")
	}
	on := (&appServerSession{workingMemory: true}).startupArgs()
	if !strings.Contains(strings.Join(on, " "), "features.memories=true") ||
		strings.Contains(strings.Join((&appServerSession{}).startupArgs(), " "), "features.memories") {
		t.Fatalf("memory flags = %v", on)
	}

	got := localMachineInstructions(machine, nil, "", "", filepath.Join(account, "sessions"))
	if !strings.Contains(got, filepath.Join(account, "sessions")) || !strings.Contains(got, "before asking") {
		t.Fatalf("instructions do not point at earlier conversations: %q", got)
	}
}
