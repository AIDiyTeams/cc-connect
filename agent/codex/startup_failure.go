package codex

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	stderrTailLines = 8
	stderrTailBytes = 1024
	// startupExitWait bounds how long a failed handshake waits to learn whether
	// the process itself has ended (its stdout can close just before Wait returns).
	startupExitWait = 2 * time.Second
)

// stderrTail keeps the last few stderr lines of an app-server process, so a
// process that dies during startup can say why at the default log level.
type stderrTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *stderrTail) add(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > stderrTailLines {
		t.lines = t.lines[len(t.lines)-stderrTailLines:]
	}
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := strings.Join(t.lines, " | ")
	if len(text) > stderrTailBytes {
		text = text[len(text)-stderrTailBytes:]
	}
	return text
}

// startupFailure explains a failed initialize handshake. When the process has
// ended, the failure is marked core.ErrAgentStartInterrupted so the engine
// retries the start once, and it carries the process's last stderr lines.
func (s *appServerSession) startupFailure(err error) error {
	exited := false
	select {
	case <-s.exited:
		exited = true
	case <-time.After(startupExitWait):
	}
	if !exited {
		return err
	}
	if tail := s.stderr.String(); tail != "" && !s.sealed {
		return fmt.Errorf("%w: %w (stderr: %s)", core.ErrAgentStartInterrupted, err, tail)
	}
	return fmt.Errorf("%w: %w", core.ErrAgentStartInterrupted, err)
}
