package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestScratchQuotaBytesReadsMiBAndAllowsTurningItOff(t *testing.T) {
	for value, want := range map[string]int64{
		"":     defaultScratchQuotaBytes,
		"512":  512 << 20,
		"0":    0,
		"-1":   defaultScratchQuotaBytes,
		"lots": defaultScratchQuotaBytes,
	} {
		got := scratchQuotaBytes(func(string) string { return value })
		if got != want {
			t.Fatalf("quota for %q = %d, want %d", value, got, want)
		}
	}
}

func TestScratchUsageStopsOncePastTheLimit(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if size, over := scratchUsage(dir, 1000); over || size != 300 {
		t.Fatalf("usage = %d over=%v, want 300 under the limit", size, over)
	}
	if _, over := scratchUsage(dir, 150); !over {
		t.Fatal("usage of 300 bytes was not over a 150-byte limit")
	}
}

// Regression for csess-a13236a4 (2026-12-01): a cloud conversation filled its
// scratch directory with a machine-learning runtime. Over the quota, the
// running turn is interrupted, the directory is emptied and the reply fails
// with the quota message the engine turns into a plain explanation.
func TestScratchQuotaStopsTheTurnAndEmptiesTheDirectory(t *testing.T) {
	s, stdin := finalReplyTestSession(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "venv", "lib"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "venv", "lib", "torch.so"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		s.enforceScratchQuota(dir, 4096, 1024)
		close(done)
	}()
	var req rpcRequestLine
	if err := json.Unmarshal([]byte(waitForWrittenJSONLine(t, stdin)), &req); err != nil {
		t.Fatalf("decode interrupt request: %v", err)
	}
	if req.Method != "turn/interrupt" || req.Params["turnId"] != "turn-1" {
		t.Fatalf("request = %+v, want turn/interrupt for turn-1", req)
	}
	s.handleResponse(rpcResponseEnvelope{ID: float64(req.ID), Result: json.RawMessage(`{}`)})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enforceScratchQuota never returned")
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("scratch dir after quota: entries=%v err=%v, want an empty directory", entries, err)
	}

	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"interrupted"}}`))
	var turnErr error
	for len(s.events) > 0 {
		if e := <-s.events; e.Type == core.EventError {
			turnErr = e.Error
		}
	}
	if turnErr == nil || !strings.Contains(turnErr.Error(), scratchQuotaMessage) {
		t.Fatalf("turn error = %v, want the scratch quota message", turnErr)
	}
	if note := s.takeScratchQuotaNote(); note != "" {
		t.Fatalf("the reported quota stop also left a note for the next prompt: %q", note)
	}
}

// Between turns (a backgrounded install keeps writing) there is no turn to
// fail, so the next prompt carries a note instead, once.
func TestScratchQuotaBetweenTurnsLeavesANoteForTheNextPrompt(t *testing.T) {
	s, stdin := finalReplyTestSession(t)
	s.stateMu.Lock()
	s.currentTurn = ""
	s.stateMu.Unlock()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.bin"), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}

	s.enforceScratchQuota(dir, 2048, 1024)

	if written := stdin.String(); written != "" {
		t.Fatalf("no turn was running but the quota wrote %q", written)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("scratch dir still has %d entries", len(entries))
	}
	if note := s.takeScratchQuotaNote(); note != scratchQuotaNote {
		t.Fatalf("note = %q, want the quota note", note)
	}
	if note := s.takeScratchQuotaNote(); note != "" {
		t.Fatalf("second note = %q, want it only once", note)
	}
}

// A user's own interruption is not a quota stop.
func TestOtherInterruptionsKeepTheirOwnError(t *testing.T) {
	s, _ := finalReplyTestSession(t)
	s.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"interrupted"}}`))
	for len(s.events) > 0 {
		if e := <-s.events; e.Type == core.EventError && strings.Contains(e.Error.Error(), scratchQuotaMessage) {
			t.Fatalf("an ordinary interruption reported the quota message: %v", e.Error)
		}
	}
}

func TestPathWithin(t *testing.T) {
	root := "/w/.tmp/conversations/csess-1"
	for path, want := range map[string]bool{
		root:                             true,
		root + "/tts":                    true,
		root + "/tts (deleted)":          true,
		"/w/.tmp/conversations/csess-10": false,
		"/w/.tmp/conversations":          false,
		"/home/ubuntu":                   false,
	} {
		if got := pathWithin(root, path); got != want {
			t.Fatalf("pathWithin(%q) = %v, want %v", path, got, want)
		}
	}
}
