package codex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// A sealed session's workspace is encrypted and removed after every turn (see
// core/sealed_session.go). Codex keeps the thread under the workspace's own
// CODEX_HOME, so what this file adds is ending the process for certain before
// the workspace is archived, and keeping content out of everything else.

// sealedScratchName is the scratch directory of a sealed session that has no
// conversation: the same one every turn, because each turn is a new process.
const sealedScratchName = "session"

// sealedGracefulExit is how long codex may take to flush and exit by itself.
const sealedGracefulExit = 5 * time.Second

// sealedProcesses holds the started sessions of every sealed workspace until
// their process is known to be gone.
var sealedProcesses = struct {
	sync.Mutex
	byWorkspace map[string]map[*appServerSession]struct{}
}{byWorkspace: make(map[string]map[*appServerSession]struct{})}

func trackSealedProcess(s *appServerSession) {
	sealedProcesses.Lock()
	defer sealedProcesses.Unlock()
	set := sealedProcesses.byWorkspace[s.sealedWorkspace]
	if set == nil {
		set = make(map[*appServerSession]struct{})
		sealedProcesses.byWorkspace[s.sealedWorkspace] = set
	}
	set[s] = struct{}{}
}

func untrackSealedProcess(s *appServerSession) {
	sealedProcesses.Lock()
	defer sealedProcesses.Unlock()
	set := sealedProcesses.byWorkspace[s.sealedWorkspace]
	delete(set, s)
	if len(set) == 0 {
		delete(sealedProcesses.byWorkspace, s.sealedWorkspace)
	}
}

func sealedSessionsOf(workspace string) []*appServerSession {
	sealedProcesses.Lock()
	defer sealedProcesses.Unlock()
	var sessions []*appServerSession
	for s := range sealedProcesses.byWorkspace[workspace] {
		sessions = append(sessions, s)
	}
	return sessions
}

// SealedWorkspaceContents implements core.SealedSessionAgent. Links out of the
// workspace (the shared library, the host's login) are never archived.
func (a *Agent) SealedWorkspaceContents() (skip, scratch []string) {
	return []string{
		// A login, or a copy of a key, is written again by every start.
		".codex/auth.json",
		".codex/tmp", ".codex/.tmp", ".codex/cache", ".codex/log", ".codex/logs_*.sqlite*",
		".codex/shell_snapshots", ".codex/models_cache.json",
		".codex/cc-connect-task-runtime-*", ".tmp/cc-connect-task-runtime-*", ".tmp/tasks/cc-connect-task-runtime-*",
	}, []string{
		".tmp",
	}
}

// ReleaseSealedWorkspace implements core.SealedSessionAgent.
func (a *Agent) ReleaseSealedWorkspace(ctx context.Context, workspace string) (string, error) {
	workspace = filepath.Clean(workspace)
	threadID := ""
	for _, s := range sealedSessionsOf(workspace) {
		_ = s.Close()
		if id := s.CurrentSessionID(); id != "" {
			threadID = id
		}
		select {
		case <-s.exited:
			untrackSealedProcess(s)
		case <-ctx.Done():
			return threadID, fmt.Errorf("codex: a sealed session's process did not end: %w", ctx.Err())
		}
	}
	// Commands end with codex; a background one that does not is ended here.
	keep := map[int]bool{os.Getpid(): true}
	for killProcessesInDir(workspace, keep) > 0 {
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return threadID, fmt.Errorf("codex: a sealed session's commands did not end: %w", ctx.Err())
		}
	}
	return threadID, nil
}

// endSealedProcess lets codex flush and exit before it is killed. Closing its
// input is how an app-server is told to stop.
func (s *appServerSession) endSealedProcess() {
	s.procMu.Lock()
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	started := s.cmd != nil
	s.procMu.Unlock()
	if !started {
		return
	}
	select {
	case <-s.exited:
	case <-time.After(sealedGracefulExit):
	}
}

// sealedStartupArgs keeps a sealed session's content out of Codex's memories.
func sealedStartupArgs() []string {
	return []string{"-c", "features.memories=false"}
}

// checkSealedThread reports material as unavailable when the thread to resume
// has no record in the restored workspace.
func (s *appServerSession) checkSealedThread(threadID string) error {
	if !s.sealed || findSessionFile(threadID, s.codexHome) != "" {
		return nil
	}
	return fmt.Errorf("%w: the conversation has no record", core.ErrSessionMaterialUnavailable)
}

var _ core.SealedSessionAgent = (*Agent)(nil)
