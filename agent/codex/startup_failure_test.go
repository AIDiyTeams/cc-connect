package codex

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Regression: an app-server that died during initialize was reported only as
// "read |0: file already closed"; its stderr was logged at debug level.
func TestStartupFailure_ExitedProcessIsInterruptedAndExplained(t *testing.T) {
	s := &appServerSession{exited: make(chan struct{})}
	for i := 0; i < stderrTailLines+2; i++ {
		s.stderr.add("noise")
	}
	s.stderr.add("Error: failed to initialize state runtime: database is locked")
	close(s.exited)

	err := s.startupFailure(io.EOF)
	if !errors.Is(err, core.ErrAgentStartInterrupted) || !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v; want an interrupted start wrapping the handshake error", err)
	}
	if !strings.Contains(err.Error(), "database is locked") {
		t.Fatalf("err = %v; want the process's last stderr line", err)
	}
	if got := strings.Count(s.stderr.String(), "|") + 1; got != stderrTailLines {
		t.Fatalf("tail kept %d lines, want %d", got, stderrTailLines)
	}
}

func TestStartupFailure_SealedSessionKeepsStderrOut(t *testing.T) {
	s := &appServerSession{exited: make(chan struct{}), sealed: true}
	s.stderr.add("conversation text")
	close(s.exited)
	if err := s.startupFailure(io.EOF); strings.Contains(err.Error(), "conversation text") {
		t.Fatalf("err = %v; a sealed session's stderr must not be reported", err)
	}
}
