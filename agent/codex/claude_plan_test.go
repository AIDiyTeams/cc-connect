package codex

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func claudeRuntime(userID string) core.SessionRuntime {
	r := subscriptionRuntime(userID)
	r.SubscriptionHarness, r.SubscriptionModel = core.SubscriptionHarnessClaude, "opus"
	return r
}

func TestClaudePlanRunsAnthropicsClaudeInTheChosenHome(t *testing.T) {
	m, dir := subscriptionMachine(t)
	if got, err := m.subscriptionFor(claudeRuntime("42"), ""); got != nil || !errors.Is(err, errSubscriptionUnavailable) {
		t.Fatalf("without claude downloaded: %+v, %v", got, err)
	}
	m.SubscriptionClaude = filepath.Join(dir, "official-claude")
	if err := os.WriteFile(m.SubscriptionClaude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := m.subscriptionFor(claudeRuntime("42"), ""); got != nil || !errors.Is(err, errSubscriptionUnavailable) {
		t.Fatalf("not connected yet: %+v, %v", got, err)
	}
	if got, err := m.subscriptionFor(claudeRuntime("42"), "brand"); got != nil || !errors.Is(err, errSubscriptionUnavailable) {
		t.Fatalf("a cloud task: %+v, %v", got, err)
	}
	home := filepath.Join(dir, "subscription", "claude", "42")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := m.subscriptionFor(claudeRuntime("42"), "")
	if err != nil || !got.claude() || got.home != home || got.own || got.model != "opus" || got.binary != m.SubscriptionClaude {
		t.Fatalf("Tomako sign-in: %+v, %v", got, err)
	}
	if again, err := got.forThread(m, "42", "some-thread"); err != nil || again != got {
		t.Fatalf("forThread = %+v, %v", again, err)
	}

	m.UserClaudeHome = filepath.Join(dir, "dot-claude")
	if err := os.WriteFile(home+".json", []byte(`{"home":"own"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err = m.subscriptionFor(claudeRuntime("42"), ""); err != nil || !got.own || got.home != m.UserClaudeHome {
		t.Fatalf("own sign-in: %+v, %v", got, err)
	}
	if err := os.WriteFile(home+".json", []byte(`{"home":"off"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err = m.subscriptionFor(claudeRuntime("42"), ""); got != nil || !errors.Is(err, errSubscriptionUnavailable) {
		t.Fatalf("disconnected: %+v, %v", got, err)
	}
	// The Codex choice is separate: disconnecting Claude leaves ChatGPT alone.
	if choice := m.codexSignInChoice("42"); choice != "" {
		t.Fatalf("codex choice = %q", choice)
	}
}

func TestClaudePlanSessionStartsTheBridgeAdapter(t *testing.T) {
	s := &appServerSession{claudePlan: "/Users/me/claude"}
	got := s.claudePlanArgs([]string{"app-server", "-c", `model="opus"`})
	want := []string{"claude-app-server", "--claude", "/Users/me/claude", "-c", `model="opus"`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args = %q", got)
	}
	s.claudePlanOwn = true
	if got := s.claudePlanArgs([]string{"app-server"}); !reflect.DeepEqual(got, []string{"claude-app-server", "--claude", "/Users/me/claude", "--own"}) {
		t.Fatalf("own args = %q", got)
	}
	s.claudePlanLimits = "/m/subscription/claude/42.limits.json"
	if got := s.claudePlanArgs([]string{"app-server"}); !reflect.DeepEqual(got, []string{"claude-app-server", "--claude", "/Users/me/claude", "--own", "--limits", "/m/subscription/claude/42.limits.json"}) {
		t.Fatalf("limits args = %q", got)
	}
	codex := &appServerSession{}
	if got := codex.claudePlanArgs([]string{"app-server"}); !reflect.DeepEqual(got, []string{"app-server"}) {
		t.Fatalf("a Codex session's args changed: %q", got)
	}
}

func TestClaudePlanMachineOptionsRoundTrip(t *testing.T) {
	m := parseLocalMachine(map[string]any{"local_machine_name": "Mac", "local_user_claude_home": "/Users/me/.claude",
		"local_subscription_claude": "/app/claude"})
	if m.UserClaudeHome != "/Users/me/.claude" || m.SubscriptionClaude != "/app/claude" {
		t.Fatalf("machine = %+v", m)
	}
}

func TestClaudePlanKeepsUsageBesideTomakosSignInChoiceEvenOnTheOwnSignIn(t *testing.T) {
	m, dir := subscriptionMachine(t)
	m.SubscriptionClaude = "/app/claude"
	m.UserClaudeHome = filepath.Join(dir, "dot-claude")
	s := &appServerSession{codexHome: m.UserClaudeHome}
	if err := s.useClaudePlan(m, "42"); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "subscription", "claude", "42") + ".limits.json"; s.claudePlanLimits != want || !s.claudePlanOwn {
		t.Fatalf("limits = %q (own %v), want %q", s.claudePlanLimits, s.claudePlanOwn, want)
	}
	other := &appServerSession{codexHome: m.UserClaudeHome}
	if err := other.useClaudePlan(m, "../x"); err != nil || other.claudePlanLimits != "" {
		t.Fatalf("an unusable account id: %q, %v", other.claudePlanLimits, err)
	}
}
