package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type recordedAppServerRequest struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

// startModelSwitchAppServer runs a fake app-server that records every request.
// The resume numbered failResume (1-based; 0 = never) answers with an error.
func startModelSwitchAppServer(t *testing.T, model, effort string, failResume int) (*appServerSession, func() []recordedAppServerRequest) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake app-server script is POSIX shell")
	}
	workDir := t.TempDir()
	requestsFile := filepath.Join(workDir, "requests.jsonl")
	script := `#!/bin/sh
CC_TEST_REQUESTS=` + shellSingleQuote(requestsFile) + `
resumes=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$CC_TEST_REQUESTS"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":[[:space:]]*\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) result='{}' ;;
    *'"method":"thread/resume"'*)
      resumes=$((resumes+1))
      if [ "$resumes" = "` + itoaForScript(failResume) + `" ]; then
        printf '{"id":%s,"error":{"code":-32600,"message":"thread is closing; retry thread/resume after the thread is closed"}}\n' "$id"
        continue
      fi
      result='{"thread":{"id":"thread-existing"},"reasoningEffort":"medium"}' ;;
    *'"method":"thread/unsubscribe"'*) result='{"status":"unsubscribed"}' ;;
    *'"method":"thread/start"'*) result='{"thread":{"id":"thread-new"}}' ;;
    *'"method":"account/rateLimits/read"'*) result='{}' ;;
    *) continue ;;
  esac
  printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`
	writeFakeCodexScript(t, workDir, script, "")
	t.Setenv("PATH", workDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	s, err := newAppServerSession(context.Background(), nil, "", workDir, model, effort, "", "", "thread-existing", "", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func() []recordedAppServerRequest {
		body, err := os.ReadFile(requestsFile)
		if err != nil {
			t.Fatal(err)
		}
		var out []recordedAppServerRequest
		for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
			var request recordedAppServerRequest
			if err := json.Unmarshal([]byte(line), &request); err != nil {
				t.Fatal(err)
			}
			if request.Method != "initialized" && request.Method != "initialize" {
				out = append(out, request)
			}
		}
		return out
	}
}

func itoaForScript(n int) string {
	if n <= 0 {
		return "never"
	}
	return string(rune('0' + n))
}

func reasoningSummaries(request recordedAppServerRequest) any {
	config, _ := request.Params["config"].(map[string]any)
	return config["model_supports_reasoning_summaries"]
}

// Regression for csess-b15f75fad35c4831 (2026-12-02): GPT, then Claude, then
// GPT again in one conversation. Each switch flips the thread-level reasoning
// capability, which used to start an empty thread, so the Agent forgot the
// conversation. The same thread must be rebuilt with the new setting instead.
func TestModelSwitchAcrossReasoningCapabilityKeepsTheThread(t *testing.T) {
	for _, tc := range []struct {
		name          string
		from, to      string
		wantSummaries any
	}{
		{"claude to gpt", "anthropic-promo/claude-sonnet-5-5", "openrouter/openai/gpt-6-astra", true},
		{"gpt to claude", "openrouter/openai/gpt-6-astra", "anthropic-promo/claude-sonnet-5-5", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, requests := startModelSwitchAppServer(t, tc.from, "medium", 0)
			if err := s.SetSessionRuntime(core.SessionRuntime{GatewayModel: tc.to, ReasoningEffort: "medium"}); err != nil {
				t.Fatal(err)
			}
			if err := s.ensureThreadForSend(); err != nil {
				t.Fatal(err)
			}
			if got := s.CurrentSessionID(); got != "thread-existing" {
				t.Fatalf("model switch moved the conversation to thread %q", got)
			}
			got := requests()
			if len(got) != 3 || got[0].Method != "thread/resume" ||
				got[1].Method != "thread/unsubscribe" || got[1].Params["threadId"] != "thread-existing" ||
				got[2].Method != "thread/resume" || got[2].Params["threadId"] != "thread-existing" ||
				got[2].Params["model"] != tc.to || reasoningSummaries(got[2]) != tc.wantSummaries {
				t.Fatalf("want resume, release, resume of the same thread with the new model's settings; got %+v", got)
			}
		})
	}
}

// When the rebuild fails, the turn reports the error and the next message
// retries the same thread; it never falls back to a fresh, empty thread.
func TestFailedThreadRebuildIsReportedAndRetried(t *testing.T) {
	s, requests := startModelSwitchAppServer(t, "anthropic-promo/claude-sonnet-5-5", "medium", 2)
	if err := s.SetSessionRuntime(core.SessionRuntime{GatewayModel: "openrouter/openai/gpt-6-astra", ReasoningEffort: "medium"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureThreadForSend(); err == nil {
		t.Fatal("a failed rebuild must fail the turn visibly")
	}
	if err := s.ensureThreadForSend(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if s.CurrentSessionID() != "thread-existing" {
		t.Fatalf("retry moved the conversation to %q", s.CurrentSessionID())
	}
	for _, request := range requests() {
		if request.Method == "thread/start" {
			t.Fatal("a failed rebuild silently started an empty thread")
		}
	}
}

func TestEmployeeTurnExpiredBeforeThreadOpen(t *testing.T) {
	s := &appServerSession{ctx: t.Context(), runtime: core.SessionRuntime{
		ChatSessionID: "employee", SchedulingClass: "interactive", TurnDeadline: time.Now().Add(-time.Second),
	}}
	if err := s.ensureThreadForSend(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("thread opened after startup budget: %v", err)
	}
}
