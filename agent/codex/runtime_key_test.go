package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func researchWorkspace(t *testing.T, binary string) *appServerSession {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, ".codex")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"synthetic"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`default_permissions="brand"
model_provider="test"
[model_providers.test]
name="test"
base_url="http://127.0.0.1:1/v1"
wire_api="responses"
requires_openai_auth=true
[permissions.brand.filesystem]
":minimal"="read"
[permissions.brand.filesystem.":workspace_roots"]
"."="write"
".codex"="none"
".tmp"="none"
[permissions.brand.network]
enabled=true
`), 0600); err != nil {
		t.Fatal(err)
	}
	runtime := researchRuntime("one")
	return &appServerSession{workDir: dir, codexHome: home, extraEnv: []string{"TOMAKO_ENV_NAMESPACE=test", "CC_SESSION_KEY=secret", "TOMAKO_TASK_ENV_FILE=/test/secret"},
		binary: binary, permissionsProfile: "brand", url: "stdio://", model: runtime.GatewayModel, runtime: runtime}
}

func TestRuntimePoolPlanIsolation(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := researchWorkspace(t, binary)
	r := s.runtime
	p, why := s.researchPlan(r)
	if p == nil {
		t.Fatal(why)
	}
	for _, v := range []string{"grant-one", "secret", "TOMAKO_TASK_ENV_FILE", "CC_SESSION_KEY", "chat-one"} {
		if strings.Contains(strings.Join(p.env, " ")+strings.Join(p.args, " "), v) {
			t.Fatalf("worker inherits %s", v)
		}
	}
	other := researchRuntime("two")
	next, _ := s.researchPlan(other)
	if next == nil || !p.compatible(next) {
		t.Fatal("task-specific tokens poisoned reuse")
	}
	for _, field := range []*string{&other.UserID, &other.BrandID, &other.WorkspaceID, &other.RoutePolicyID, &other.ModelFunding} {
		prev := *field
		*field = "changed"
		if next, _ := s.researchPlan(other); next != nil && p.compatible(next) {
			t.Fatal("scope change reused worker")
		}
		*field = prev
	}
	for _, field := range []*string{&other.IsolationKey, &other.WorkingDir, &other.SchedulingClass, &other.ToolProfile} {
		prev := *field
		*field = "unpoolable"
		if next, _ := s.researchPlan(other); next != nil {
			t.Fatal("invalid runtime accepted")
		}
		*field = prev
	}
	s.resumeID = "old"
	if next, _ := s.researchPlan(r); next != nil {
		t.Fatal("resume entered pool")
	}
	s.resumeID = ""
	file := filepath.Join(s.codexHome, "auth.json")
	if err := os.WriteFile(file+".new", []byte(`{"OPENAI_API_KEY":"rotated!!"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file+".new", p.auth.ModTime(), p.auth.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".new", file); err != nil {
		t.Fatal(err)
	}
	if next, _ := s.researchPlan(r); next == nil || p.compatible(next) || p.current() {
		t.Fatal("rotated credential reused")
	}
	if err := os.WriteFile(filepath.Join(s.codexHome, "config.toml"), []byte("default_permissions=\"brand\"\n[mcp_servers]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if next, _ := s.researchPlan(r); next != nil {
		t.Fatal("MCP accepted")
	}
}

// This probe uses disposable credentials, blocks network, and never starts a turn.
func TestRuntimePoolThreadProtocol(t *testing.T) {
	binary := os.Getenv("TOMAKO_TEST_CODEX_BIN")
	if binary == "" {
		t.Skip("requires a local Codex executable and macOS sandbox")
	}
	s := researchWorkspace(t, binary)
	p, why := s.researchPlan(s.runtime)
	if p == nil {
		t.Fatal(why)
	}
	p.args = append([]string{"-p", "(version 1)(allow default)(deny network*)", p.binary}, p.args...)
	p.binary = "/usr/bin/sandbox-exec"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	since := time.Now()
	transport, err := startRuntimeTransport(ctx, ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { transport.stop(); <-transport.done }()
	s.lease = newThreadLease(nil, p)
	var ids []string
	for range 2 {
		var r threadStartResponse
		if err := transport.call(ctx, "thread/start", s.threadRequestParams(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Thread.ID == "" || len(ids) > 0 && ids[0] == r.Thread.ID {
			t.Fatal("missing fresh thread")
		}
		t.Logf("opening index=%d elapsed_us=%d", len(ids), time.Since(since).Microseconds())
		ids = append(ids, r.Thread.ID)
		since = time.Now()
	}
	for _, id := range ids {
		var res struct{ Status string }
		if err := transport.call(ctx, "thread/unsubscribe", map[string]string{"threadId": id}, &res); err != nil || res.Status != "unsubscribed" {
			t.Fatalf("detach: %v %q", err, res.Status)
		}
	}
}
