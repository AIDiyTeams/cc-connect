package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestContactSubscription(t *testing.T) {
	for _, harness := range []string{"codex", "claude"} {
		t.Run(harness, func(t *testing.T) {
			m, _ := subscriptionMachine(t)
			m.SubscriptionClaude = m.SubscriptionCodex
			r := subscriptionRuntime("42")
			r.IsolationKey = strings.Repeat("a", 64)
			r.SubscriptionHarness = harness
			r.DeveloperInstructions = "Make a draft."
			r.OutputSchema = json.RawMessage(`{"type":"object"}`)
			a := &Agent{localMachine: m}
			if !a.SupportsContactSubscription() || (&Agent{}).SupportsContactSubscription() {
				t.Fatal("incorrect desktop capability")
			}
			if _, err := a.StartContactSubscription(context.Background(), r); !errors.Is(err, core.ErrContactPlanUnavailable) {
				t.Fatal("no sign-in", err)
			}
			home := m.subscriptionCodexHome("42")
			if harness == "claude" {
				home = m.subscriptionClaudeHome("42")
			}
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
set -eu
test -z "${CC_CONNECT_BRIDGE_TOKEN:-}${OPENAI_API_KEY:-}${ANTHROPIC_API_KEY:-}"
test "$(cat)" = "Just a question"
case "$1" in
  exec)
    test -f "$CODEX_HOME/auth.json"
    case "$*" in *--ephemeral*--ignore-user-config*--output-schema*--disable*shell_tool*) ;; *) exit 2;; esac
    echo '{"reply":"draft"}' ;;
  --print)
    test -d "$CLAUDE_CONFIG_DIR"
    case "$*" in *--restricted*--tools*--strict-mcp-config*--no-session-persistence*--json-schema*) ;; *) exit 3;; esac
    echo '{"structured_output":{"reply":"draft"}}' ;;
  *) exit 4;;
esac
`
			t.Setenv("CC_CONNECT_BRIDGE_TOKEN", "secret")
			t.Setenv("OPENAI_API_KEY", "secret")
			t.Setenv("ANTHROPIC_API_KEY", "secret")
			if err := os.WriteFile(m.SubscriptionCodex, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			s, err := a.StartContactSubscription(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			other := r
			other.UserID = "41"
			if s.(core.SessionRuntimeConfigurer).SetSessionRuntime(other) == nil {
				t.Fatal("cross-account switch")
			}
			if err := s.Send("Just a question", nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Send("again", nil, nil); err == nil {
				t.Fatal("repeated customer turn")
			}
			if ev := <-s.Events(); ev.Type != core.EventText || ev.Content != `{"reply":"draft"}` {
				t.Fatal(ev.Type, ev.Error)
			}
			if ev := <-s.Events(); ev.Type != core.EventResult || !ev.Done {
				t.Fatal(ev)
			}
			if err := os.WriteFile(m.SubscriptionCodex, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			failed, err := a.StartContactSubscription(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			defer failed.Close()
			if err := failed.Send("draft", nil, nil); err != nil {
				t.Fatal(err)
			}
			if ev := <-failed.Events(); !errors.Is(ev.Error, core.ErrContactPlanUnavailable) {
				t.Fatal(ev)
			}
		})
	}
}
