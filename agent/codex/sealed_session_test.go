package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/chenhg5/cc-connect/core"
)

var sealedTestKey = strings.Repeat("ab", 32)

// sealedFakeAgent is an Agent whose codex is a script, ready to run the isolated
// workspace it returns. Each start of the script appends its arguments to argv.
func sealedFakeAgent(t *testing.T, threadID string) (agent *Agent, workspace, argv string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake app-server")
	}
	dir := mustEval(t, t.TempDir())
	argv = filepath.Join(dir, "argv")
	script := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellSingleQuote(argv) + `
env > ` + shellSingleQuote(filepath.Join(dir, "env")) + `
echo stderr-with-content >&2
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":[[:space:]]*\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"thread/start"'*|*'"method":"thread/resume"'*) result='{"thread":{"id":"` + threadID + `"}}' ;;
    *'"method":"turn/start"'*) result='{"turn":{"id":"turn-1"}}' ;;
    *) result='{}' ;;
  esac
  [ -n "$id" ] && printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done
: > ` + shellSingleQuote(filepath.Join(dir, "flushed")) + `
`
	bin := filepath.Join(dir, "bin")
	home := filepath.Join(dir, "home")
	for _, d := range []string{bin, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[permissions.fence.filesystem]\n\":minimal\" = \"read\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", home)
	t.Setenv("SKILLS_OL_DIR", "")
	t.Setenv("SKILL_RESULT_API_URL", "https://test.tomako.ai")
	workspace = filepath.Join(dir, "external-conversations", sealedTestKey)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	return &Agent{backend: "app_server", appServerURL: "stdio://", permissionsProfile: "fence", workDir: workspace, activeIdx: -1}, workspace, argv
}

func sealedTestRuntime() core.SessionRuntime {
	return core.SessionRuntime{IsolationKey: sealedTestKey, Sealed: true, TaskID: "llm-1", WorkspaceID: "ws-a", BrandID: "prod-a",
		MachineCapabilityToken: "synthetic-machine-token", TaskAuthorityEnvelopeB64: "c3ludGhldGlj"}
}

func writeRollout(t *testing.T, codexHome, threadID string) {
	t.Helper()
	dir := filepath.Join(codexHome, "sessions", "2026", "12", "03")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-12-03T00-00-00-"+threadID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSealedSessionEndsItsProcessBeforeItIsReleased(t *testing.T) {
	agent, workspace, argv := sealedFakeAgent(t, "thread-1")
	started, err := agent.StartSessionWithRuntime(context.Background(), "", sealedTestRuntime())
	if err != nil {
		t.Fatal(err)
	}
	s := started.(*appServerSession)
	if err := s.Send("hello", nil, nil); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Dir(s.taskRuntimeEnvFile)
	if _, err := os.Stat(taskDir); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argv)
	if !strings.Contains(string(args), "features.memories=false") {
		t.Fatalf("memories are not off: %s", args)
	}
	// Without a conversation the scratch directory is the same every turn.
	if s.sandboxScratchDir != filepath.Join(workspace, ".tmp", "tasks", sealedScratchName) {
		t.Fatalf("scratch %s", s.sandboxScratchDir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Another instance of the agent releases it, as after a dropped workspace agent.
	id, err := (&Agent{}).ReleaseSealedWorkspace(ctx, workspace)
	if err != nil || id != "thread-1" {
		t.Fatalf("%q %v", id, err)
	}
	if err := s.cmd.Process.Signal(os.Interrupt); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("the process is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(workspace)), "flushed")); err != nil {
		t.Fatal("the process was killed before it could finish by itself")
	}
	if _, err := os.Stat(taskDir); !os.IsNotExist(err) {
		t.Fatal("the task's runtime directory outlived the turn")
	}
	if len(sealedSessionsOf(workspace)) != 0 {
		t.Fatal("an ended session is still tracked")
	}
	if id, err := agent.ReleaseSealedWorkspace(ctx, workspace); err != nil || id != "" {
		t.Fatalf("releasing again: %q %v", id, err)
	}
}

func TestSealedSessionResumesOnlyARecordedThread(t *testing.T) {
	agent, workspace, _ := sealedFakeAgent(t, "thread-1")
	failed, err := agent.StartSessionWithRuntime(context.Background(), "thread-1", sealedTestRuntime())
	if failed != nil {
		t.Fatalf("failed start returned a closable session of type %T", failed)
	}
	if !errors.Is(err, core.ErrSessionMaterialUnavailable) {
		t.Fatalf("resumed a thread that is not in the workspace: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := agent.ReleaseSealedWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	writeRollout(t, filepath.Join(workspace, ".codex"), "thread-1")
	session, err := agent.StartSessionWithRuntime(context.Background(), "thread-1", sealedTestRuntime())
	if err != nil || session.CurrentSessionID() != "thread-1" {
		t.Fatal(err)
	}
	if _, err := agent.ReleaseSealedWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
}

func TestSealedAndSkillScopedSessionsRequireTheFence(t *testing.T) {
	_, workspace, argv := sealedFakeAgent(t, "thread-1")
	for name, tc := range map[string]struct {
		agent   *Agent
		runtime core.SessionRuntime
	}{
		"exec":          {&Agent{backend: "exec", permissionsProfile: "fence", workDir: workspace, activeIdx: -1}, sealedTestRuntime()},
		"no fence":      {&Agent{backend: "app_server", appServerURL: "stdio://", workDir: workspace, activeIdx: -1}, sealedTestRuntime()},
		"not isolated":  {&Agent{backend: "app_server", appServerURL: "stdio://", permissionsProfile: "fence", workDir: workspace, activeIdx: -1}, core.SessionRuntime{Sealed: true}},
		"scope no jail": {&Agent{backend: "app_server", appServerURL: "stdio://", workDir: t.TempDir(), activeIdx: -1}, core.SessionRuntime{SkillAllowlist: []string{"skills/a"}}},
		"scope exec":    {&Agent{backend: "exec", workDir: t.TempDir(), activeIdx: -1}, core.SessionRuntime{SkillAllowlist: []string{}}},
	} {
		if _, err := tc.agent.StartSessionWithRuntime(context.Background(), "", tc.runtime); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	if _, err := os.Stat(argv); !os.IsNotExist(err) {
		t.Fatal("a refused session started a process")
	}
}

func TestSessionScopeCannotChangeOnALiveSession(t *testing.T) {
	base := sealedTestRuntime()
	base.SkillAllowlist = []string{"skills/a"}
	s := &appServerSession{isolationKey: sealedTestKey, sealed: true, skillAllowlist: base.SkillAllowlist, runtime: base}
	s.alive.Store(true)
	if !s.SupportsSessionRuntime(base) {
		t.Fatal("the same scope needs no new process")
	}
	for name, change := range map[string]func(*core.SessionRuntime){
		"unsealed":        func(r *core.SessionRuntime) { r.Sealed = false },
		"other allowlist": func(r *core.SessionRuntime) { r.SkillAllowlist = []string{"skills/b"} },
		"empty allowlist": func(r *core.SessionRuntime) { r.SkillAllowlist = []string{} },
		"no allowlist":    func(r *core.SessionRuntime) { r.SkillAllowlist = nil },
	} {
		next := base
		change(&next)
		if s.SupportsSessionRuntime(next) || s.SetSessionRuntime(next) == nil {
			t.Errorf("%s: reused", name)
		}
	}
}

func TestMethodFilesAPIReachesTheTaskOnlyForItsOwnProduct(t *testing.T) {
	runtime := sealedTestRuntime()
	content, err := taskRuntimeEnvContent(runtime)
	if err != nil || strings.Contains(content, "METHOD_FILES_API") {
		t.Fatalf("%v %s", err, content)
	}
	runtime.MethodFilesAPI = "https://test.tomako.ai/api/workspaces/ws-a/products/prod-a/cmo/method-files"
	runtime.SealKey = core.SealKey("must-not-appear")
	content, err = taskRuntimeEnvContent(runtime)
	if err != nil || !strings.Contains(content, "export METHOD_FILES_API='"+runtime.MethodFilesAPI+"'") || strings.Contains(content, "must-not-appear") {
		t.Fatalf("%v %s", err, content)
	}
	for _, api := range []string{
		"https://test.tomako.ai/api/workspaces/ws-a/products/prod-b/cmo/method-files",
		"https://test.tomako.ai/api/workspaces/ws-a/products/prod-a/cmo/methods",
		"http://evil.example/api/workspaces/ws-a/products/prod-a/cmo/method-files",
		"x'; echo",
	} {
		runtime.MethodFilesAPI = api
		if _, err := taskRuntimeEnvContent(runtime); err == nil {
			t.Errorf("accepted %s", api)
		}
	}
}

// ── Skill allowlist ───────────────────────────────────────────

func allowlistLibrary(t *testing.T) string {
	t.Helper()
	root := mustEval(t, t.TempDir())
	for _, name := range []string{"skills/plan/SKILL.md", "skills/plan/scripts/a.py", "skills/shared/common.md", "skills/other/SKILL.md",
		"skills/group/inner/SKILL.md", "platform-facts/x.md", "method-file.mjs", "cmo-handoff.mjs", "docs/secret.md"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func scopedRules(t *testing.T, workspace, library string, scope skillScope) (filesystem map[string]any, all string) {
	t.Helper()
	args, err := scopedWorkspaceSecurityArgs("fence", workspace, filepath.Join(workspace, ".tmp", "tasks", "session"), "", library, scope)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Permissions map[string]struct {
			Filesystem map[string]any
		}
	}
	if _, err := toml.Decode(args[1], &config); err != nil {
		t.Fatal(err)
	}
	return config.Permissions["fence"].Filesystem, strings.Join(args, "\n")
}

func TestSkillAllowlistShowsOnlyTheListedPaths(t *testing.T) {
	library, workspace := allowlistLibrary(t), mustEval(t, t.TempDir())
	outside := mustEval(t, t.TempDir())
	for link, target := range map[string]string{"skills/leak": outside, "skills/alias": filepath.Join(library, "skills", "other")} {
		if err := os.Symlink(target, filepath.Join(library, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	scope, err := allowlistedSkillScope(library, []string{"skills/plan", "skills/plan/scripts", "skills/shared", "method-file.mjs", "missing", "skills/leak", "docs"})
	if err != nil {
		t.Fatal(err)
	}
	at := func(name string) string { return filepath.Join(library, filepath.FromSlash(name)) }
	if !slices.Equal(scope.allowed, []string{at("docs"), at("method-file.mjs"), at("skills/plan"), at("skills/shared")}) {
		t.Fatalf("allowed %v", scope.allowed)
	}
	if !slices.Equal(scope.disabledDocs, []string{at("skills/group/inner/SKILL.md"), at("skills/other/SKILL.md")}) {
		t.Fatalf("disabled %v", scope.disabledDocs)
	}
	rules, args := scopedRules(t, workspace, library, scope)
	for path, want := range map[string]any{library: "none", at("skills/plan"): "read", at("skills/shared"): "read", at("method-file.mjs"): "read"} {
		if rules[path] != want {
			t.Errorf("%s = %v, want %v", path, rules[path], want)
		}
	}
	// The library's own private parts stay hidden even when listed, and nothing else is opened.
	for path := range rules {
		if strings.HasPrefix(path, library) && rules[path] != "none" && !slices.Contains([]string{at("skills/plan"), at("skills/shared"), at("method-file.mjs")}, path) {
			t.Errorf("%s = %v", path, rules[path])
		}
	}
	if strings.Contains(args, outside) {
		t.Fatal("a link out of the library was granted")
	}
	for _, doc := range scope.disabledDocs {
		if !strings.Contains(args, doc) {
			t.Errorf("%s is still offered as a skill", doc)
		}
	}
	if strings.Contains(args, `path = "`+at("skills/plan/SKILL.md")) {
		t.Error("the allowed skill is disabled")
	}
}

func TestEmptySkillAllowlistHidesTheWholeLibrary(t *testing.T) {
	library, workspace := allowlistLibrary(t), mustEval(t, t.TempDir())
	scope, err := skillScopeFor(core.SessionRuntime{SkillAllowlist: []string{}}, library)
	if err != nil || !scope.allowlisted || len(scope.allowed) != 0 || len(scope.disabledDocs) != 3 {
		t.Fatalf("%+v %v", scope, err)
	}
	rules, _ := scopedRules(t, workspace, library, scope)
	for path, access := range rules {
		if strings.HasPrefix(path, library) && access != "none" {
			t.Errorf("%s = %v", path, access)
		}
	}
	if rules[library] != "none" {
		t.Fatal("the library is visible")
	}
	if scope, err := skillScopeFor(core.SessionRuntime{}, library); err != nil || scope.allowlisted {
		t.Fatal("no allowlist became one")
	}
	if _, err := allowlistedSkillScope(filepath.Join(library, "gone"), nil); err == nil {
		t.Fatal("an unreadable library passed")
	}
	for _, path := range []string{"relative", "/etc", library, library + "/a\nb"} {
		if _, err := scopedWorkspaceSecurityArgs("fence", workspace, filepath.Join(workspace, ".tmp", "s"), "", library, skillScope{allowlisted: true, allowed: []string{path}}); err == nil {
			t.Errorf("granted %q", path)
		}
	}
}

// The grant of the whole library must not come back through the inherited config.
func TestSkillScopedStartGrantsNoSharedLibrary(t *testing.T) {
	agent, workspace, argv := sealedFakeAgent(t, "thread-1")
	library := allowlistLibrary(t)
	t.Setenv("SKILLS_OL_DIR", library)
	runtime := sealedTestRuntime()
	runtime.SkillAllowlist = []string{"skills/plan"}
	if _, err := agent.StartSessionWithRuntime(context.Background(), "", runtime); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := agent.ReleaseSealedWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	config, _ := os.ReadFile(filepath.Join(workspace, ".codex", "config.toml"))
	if strings.Contains(string(config), library) {
		t.Fatalf("the inherited config still grants the library: %s", config)
	}
	args, _ := os.ReadFile(argv)
	quoted, _ := json.Marshal(library)
	if !strings.Contains(string(args), string(quoted)+` = "none"`) || !strings.Contains(string(args), `skills/plan" = "read"`) {
		t.Fatalf("startup arguments: %s", args)
	}
}
