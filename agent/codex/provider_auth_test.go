package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/chenhg5/cc-connect/core"
)

// Use the same provider preparation and frame shape as a cloud first-visit
// brief. No process should be started before Send and no real credentials
// are read. An unexpected fallback can only execute the local stub.
func TestFencedBriefKeepsExplicitProviderGeneration(t *testing.T) {
	global := t.TempDir()
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", global)
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("TOMAKO_ENV_NAMESPACE", "test")
	t.Setenv("SKILL_RESULT_API_URL", "https://test.tomako.ai")
	t.Setenv("SKILLS_OL_DIR", "")
	t.Setenv("PATH", global)
	const profile = "tomako-brand-fence"
	const config = "[permissions.tomako-brand-fence.network]\nenabled = true\n"
	for name, data := range map[string]string{
		"config.toml": config,
		"auth.json":   "global-login",
		"codex":       "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(global, name), []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	original := researchWorkers
	researchWorkers = newRuntimePool(256)
	t.Cleanup(func() { researchWorkers = original })
	newAgent, err := New(map[string]any{"work_dir": work, "backend": "app_server",
		"app_server_url": "stdio", "permissions_profile": profile})
	if err != nil {
		t.Fatal(err)
	}
	a := newAgent.(*Agent)
	start := func(id, key string) *runtimePlan {
		t.Helper()
		a.SetProviders([]core.ProviderConfig{{Name: "test-router", BaseURL: "https://gateway.invalid",
			APIKey: key, CodexWireAPI: "responses", CodexHTTPHeaders: map[string]string{"Z": "z", "A": "a"}}})
		if !a.SetActiveProvider("test-router") {
			t.Fatal("provider selection failed")
		}
		session, err := a.StartSessionWithRuntime(t.Context(), "", core.SessionRuntime{
			SchedulingClass: "background", ToolProfile: core.ToolProfilePublicResearch,
			DeveloperInstructions: "Return the research brief.",
			WorkspaceID:           "w", BrandID: "b", UserID: "1", ChatSessionID: "chat-" + id, TaskID: "task-" + id,
			GatewayModel: "tomako/deepseek-v4-flash-vision-exp", LogicalModel: "DEEPSEEK_V4_FLASH",
			RoutePolicyID: "rp-deepseek-v4-flash", RoutePolicyVersion: 1, RouteGrant: "grant-" + id,
			OutputSchema: json.RawMessage(`{"type":"object","properties":{"tomako_daily_brief":{}},"required":["tomako_daily_brief"],"additionalProperties":false}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		s := session.(*appServerSession)
		if s.lease == nil {
			t.Fatal("cloud brief not eligible for a worker")
		}
		plan := s.lease.plan
		if envValue(plan.env, "CODEX_HOME") != filepath.Join(work, ".codex") ||
			envValue(plan.env, "OPENAI_API_KEY") != "" || strings.Contains(strings.Join(plan.args, " "), key) {
			t.Fatal("worker must authenticate with the private home only")
		}
		return plan
	}
	first := start("one", "fake-key-A")
	second := start("two", "fake-key-A")
	if !os.SameFile(first.auth, second.auth) || !first.auth.ModTime().Equal(second.auth.ModTime()) || !first.compatible(second) {
		t.Fatal("identical provider key must preserve auth generation and worker compatibility")
	}
	third := start("three", "fake-key-B")
	if os.SameFile(second.auth, third.auth) || second.compatible(third) {
		t.Fatal("rotated credential reused a previous worker")
	}
	home := filepath.Join(work, ".codex")
	var cfg struct {
		Providers map[string]map[string]any `toml:"model_providers"`
	}
	if _, err := toml.DecodeFile(filepath.Join(home, "config.toml"), &cfg); err != nil {
		t.Fatal(err)
	}
	provider := cfg.Providers["test-router"]
	if provider["requires_openai_auth"] != true || provider["env_key"] != nil {
		t.Fatal("fenced provider must use auth.json with no API key in the process environment")
	}
	if data, err := os.ReadFile(filepath.Join(global, "auth.json")); err != nil || string(data) != "global-login" {
		t.Fatal("workspace provider modified the global login")
	}
	if err := ensureCodexHomeInheritedConfig(home, profile, "", providerOverride{}); err != nil {
		t.Fatal(err)
	}
	if path, err := os.Readlink(filepath.Join(home, "auth.json")); err != nil || path != filepath.Join(global, "auth.json") {
		t.Fatal("switching back to inherited auth did not restore the global link")
	}
}

func TestEnsureCodexAuthReplacesUnsafeIdenticalFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := ensureCodexAuth(home, "fake-key"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureCodexAuth(home, "fake-key"); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode() != 0o600 || os.SameFile(before, after) {
		t.Fatal("an overly permissive auth file must be replaced with a private one")
	}
}

func TestEmployeeStartupReusesUnchangedPrivateConfig(t *testing.T) {
	global, home := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", global)
	path := filepath.Join(home, "config.toml")
	globalPath := filepath.Join(global, "config.toml")
	var previous os.FileInfo
	for _, step := range []struct {
		model   string
		changed bool
	}{{"a", true}, {"a", false}, {"b", true}} {
		if err := os.WriteFile(globalPath, []byte("model = \""+step.model+"\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		provider := newProviderOverride("router", "https://gateway.invalid", "responses", nil, providerEnvAuth)
		if err := ensureCodexHomeInheritedConfig(home, "", "", provider); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if previous != nil && os.SameFile(previous, info) == step.changed {
			t.Fatal("private provider config generation did not follow source changes")
		}
		previous = info
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syncPrivateConfig(path, raw, string(raw)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode() != 0600 {
		t.Fatal("retained overly permissive config")
	}
}
