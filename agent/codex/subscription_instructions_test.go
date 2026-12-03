package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Regression: OpenAI's newer models ignore collaborationMode instructions, so
// plan conversations ran without Tomako's rules. They now arrive as the
// thread's developerInstructions and, on change, as a developer message.
func TestSubscriptionInstructionsReachTheThreadNotTheMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("desktop subscriptions are macOS only")
	}
	dir := t.TempDir()
	machineHome := filepath.Join(dir, "codex-home")
	subHome := filepath.Join(dir, "machine", "subscription", "codex", "42")
	forkDir := filepath.Join(dir, "fork")
	for _, d := range []string{machineHome, subHome, forkDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(subHome, "auth.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", machineHome)
	writeFakeCodexScript(t, forkDir, "#!/bin/sh\nexit 1\n", "exit 1")
	t.Setenv("PATH", forkDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(dir, "requests")
	binary := filepath.Join(dir, "codex-official")
	script := "#!/bin/sh\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> " + shellSingleQuote(log) + `
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"thread/start"'*|*'"method":"thread/resume"'*) printf '{"id":%s,"result":{"thread":{"id":"thread-1"}}}\n' "$id" ;;
    *'"method":"turn/start"'*) printf '{"id":%s,"result":{"turn":{"id":"turn-1"}}}\n' "$id" ;;
    *'"id":'*) printf '{"id":%s,"result":{}}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(map[string]any{
		"work_dir": t.TempDir(), "backend": "app_server", "app_server_url": "stdio", "mode": "workspace",
		"local_machine_name": "Mac", "local_project_dirs": []any{t.TempDir()}, "local_permission_file": filepath.Join(dir, "machine", "permissions.json"), "local_subscription_codex": binary,
	})
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	calls := func(method string) []call {
		data, _ := os.ReadFile(log)
		var out []call
		for _, line := range strings.Split(string(data), "\n") {
			var c call
			if json.Unmarshal([]byte(line), &c) == nil && c.Method == method {
				out = append(out, c)
			}
		}
		return out
	}
	// The text depends on whether the thread has the team tool; here it does.
	if err := os.WriteFile(filepath.Join(forkDir, "cmo-handoff.mjs"), []byte("// helper"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOMAKO_TOOLS_DIR", forkDir)
	teamRuntime := func(policy string) core.SessionRuntime {
		rt, cmo := subscriptionRuntime("42"), cmoRuntime()
		rt.TaskID, rt.WorkspaceID, rt.BrandID, rt.ChatSessionID = cmo.TaskID, cmo.WorkspaceID, cmo.BrandID, cmo.ChatSessionID
		rt.ImageCapabilityToken, rt.CmoAPI, rt.DeveloperInstructions = cmo.ImageCapabilityToken, cmo.CmoAPI, policy
		return rt
	}
	start := func(resume, policy string) *appServerSession {
		rt := teamRuntime(policy)
		session, err := a.(*Agent).StartSessionWithRuntime(context.Background(), resume, rt)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session.(*appServerSession)
	}
	deliver := func(s *appServerSession) {
		t.Helper()
		if err := s.ensureThreadForSend(); err != nil {
			t.Fatal(err)
		}
		if err := s.deliverSubscriptionInstructions(s.CurrentSessionID()); err != nil {
			t.Fatal(err)
		}
	}
	s := start("", "POLICY-ONE")
	deliver(s)
	started := calls("thread/start")
	if len(started) != 1 || !strings.Contains(started[0].Params["developerInstructions"].(string), "POLICY-ONE") {
		t.Fatalf("thread/start = %+v", started)
	}
	if n := len(calls("thread/inject_items")); n != 0 {
		t.Fatalf("a new thread received its instructions twice (%d injections)", n)
	}
	settings := s.turnStartParams("thread-1", nil)["collaborationMode"].(map[string]any)["settings"].(map[string]any)
	if settings["developer_instructions"] != nil {
		t.Fatalf("the mode still carries the instructions: %v", settings)
	}
	if err := s.SetSessionRuntime(teamRuntime("POLICY-TWO")); err != nil {
		t.Fatal(err)
	}
	deliver(s)
	deliver(s)
	injected := calls("thread/inject_items")
	if len(injected) != 1 {
		t.Fatalf("changed instructions were delivered %d times", len(injected))
	}
	if data, _ := json.Marshal(injected[0].Params); !strings.Contains(string(data), "POLICY-TWO") || !strings.Contains(string(data), `"role":"developer"`) {
		t.Fatalf("injected = %s", data)
	}
	// Compaction puts the thread's own (first) instructions back.
	s.planInstructions.compacted("thread-1")
	deliver(s)
	if n := len(calls("thread/inject_items")); n != 2 {
		t.Fatalf("after compaction: %d injections, want 2", n)
	}
	// The thread's record, from which a resume learns its tools.
	tool, _ := json.Marshal(teamCoordinationDynamicTool())
	record := filepath.Join(subHome, "sessions", "2026", "12", "03", "rollout-2026-12-03T17-00-00-thread-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(`{"type":"session_meta","payload":{"id":"thread-1","dynamic_tools":[`+string(tool)+"]}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A restarted bridge does not repeat what the thread already shows...
	deliver(start("thread-1", "POLICY-TWO"))
	if n := len(calls("thread/inject_items")); n != 2 {
		t.Fatalf("resume repeated the instructions (%d injections)", n)
	}
	// ...and replaces what changed meanwhile, which resuming alone does not show.
	deliver(start("thread-1", "POLICY-THREE"))
	if n := len(calls("thread/inject_items")); n != 3 {
		t.Fatalf("resume with changed instructions: %d injections, want 3", n)
	}
	// The instructions resume loads are the ones its turn uses, so compaction needs no repeat.
	resumed := start("thread-1", "POLICY-THREE")
	deliver(resumed)
	resumed.planInstructions.compacted("thread-1")
	deliver(resumed)
	if n := len(calls("thread/inject_items")); n != 3 {
		t.Fatalf("compaction after a resume: %d injections, want 3", n)
	}
	if got := (&appServerSession{runtime: core.SessionRuntime{DeveloperInstructions: "x"}}).subscriptionInstructionText(); got != "" {
		t.Fatalf("a Tomako-funded conversation uses the subscription channel: %q", got)
	}
}
