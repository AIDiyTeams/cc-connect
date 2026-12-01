package codex

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A cloud conversation's scratch directory is the only place its commands can
// write, but it had no size limit: on 2026-12-01 one Test conversation installed
// a machine-learning runtime and model weights there (5.9 GB) on the host that
// also runs production. Cloud conversations now get a quota. When a scratch
// directory grows past it, the running turn is stopped, processes still working
// in that directory are killed and the directory is emptied. Scratch holds no
// durable work: deliverables are uploaded and knowledge lives in memories and
// saved documents. Desktop conversations run on the user's own computer and get
// no quota, as in Codex. See docs/architecture/execution-placement.md.

// scratchQuotaEnv sets the quota in MiB; 0 turns it off.
const scratchQuotaEnv = "TOMAKO_CONVERSATION_SCRATCH_QUOTA_MB"

const defaultScratchQuotaBytes int64 = 2 << 30

const scratchQuotaInterval = 20 * time.Second

// scratchQuotaMessage is matched by the engine to show the user a plain explanation.
const scratchQuotaMessage = "conversation scratch quota exceeded"

// scratchQuotaNote is added to the next prompt when the directory was emptied between turns.
const scratchQuotaNote = "Note from Tomako: this conversation's temporary directory grew past the cloud limit, " +
	"so its processes were stopped and the directory was emptied. Cloud conversations cannot install large " +
	"runtimes such as machine-learning frameworks or model weights; say what capability is missing instead.\n\n"

var errScratchUsageOverLimit = errors.New("scratch usage over limit")

// scratchQuotaBytes reads the quota from the environment; 0 means no quota.
func scratchQuotaBytes(getenv func(string) string) int64 {
	raw := strings.TrimSpace(getenv(scratchQuotaEnv))
	if raw == "" {
		return defaultScratchQuotaBytes
	}
	mb, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || mb < 0 {
		slog.Warn("codex: invalid conversation scratch quota; using the default", "value", raw)
		return defaultScratchQuotaBytes
	}
	return mb << 20
}

// scratchUsage adds up the regular files under dir, stopping as soon as the
// total passes limit. Symlinks are not followed.
func scratchUsage(dir string, limit int64) (int64, bool) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		if limit > 0 && total > limit {
			return errScratchUsageOverLimit
		}
		return nil
	})
	return total, errors.Is(err, errScratchUsageOverLimit)
}

// emptyScratchDir removes everything inside dir and keeps dir itself.
func emptyScratchDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var failed error
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}

// startScratchQuota watches a cloud conversation's scratch directory for the
// life of the session.
func (s *appServerSession) startScratchQuota(dir string, limit int64) {
	if dir == "" || limit <= 0 || s.ctx == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(scratchQuotaInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if size, over := scratchUsage(dir, limit); over {
					s.enforceScratchQuota(dir, size, limit)
				}
			}
		}
	}()
}

// enforceScratchQuota stops the turn, the processes working in dir and empties it.
func (s *appServerSession) enforceScratchQuota(dir string, size, limit int64) {
	s.stateMu.Lock()
	turnID := s.currentTurn
	s.stateMu.Unlock()
	running := turnID != "" && turnID != finalReplyPendingTurn

	s.scratchQuotaMu.Lock()
	if running {
		s.scratchQuotaErr = fmt.Errorf("%s: %s passed the %d MiB limit", scratchQuotaMessage, dir, limit>>20)
	} else {
		s.scratchQuotaNotice = true
	}
	s.scratchQuotaMu.Unlock()

	slog.Warn("codex: conversation scratch over quota; stopping its work and emptying it",
		"dir", dir, "at_least_bytes", size, "limit_bytes", limit, "turn", turnID)
	if running {
		params := map[string]any{"threadId": s.CurrentSessionID(), "turnId": turnID}
		if err := s.requestWithTimeout("turn/interrupt", params, nil, 10*time.Second); err != nil {
			slog.Warn("codex: interrupt turn over scratch quota", "error", err)
		}
	}
	keep := map[int]bool{os.Getpid(): true}
	s.procMu.Lock()
	if s.cmd != nil && s.cmd.Process != nil {
		keep[s.cmd.Process.Pid] = true
	}
	s.procMu.Unlock()
	if killed := killProcessesInDir(dir, keep); killed > 0 {
		slog.Warn("codex: killed processes working in an over-quota scratch dir", "dir", dir, "count", killed)
	}
	if err := emptyScratchDir(dir); err != nil {
		slog.Warn("codex: empty over-quota scratch dir", "dir", dir, "error", err)
	}
}

// takeScratchQuotaError returns, once, why the watcher stopped the current turn.
func (s *appServerSession) takeScratchQuotaError() error {
	s.scratchQuotaMu.Lock()
	defer s.scratchQuotaMu.Unlock()
	err := s.scratchQuotaErr
	s.scratchQuotaErr = nil
	return err
}

// takeScratchQuotaNote returns the note for the next prompt when the directory
// was emptied without a turn to report it, or when the turn finished before
// the interrupt landed.
func (s *appServerSession) takeScratchQuotaNote() string {
	s.scratchQuotaMu.Lock()
	defer s.scratchQuotaMu.Unlock()
	pending := s.scratchQuotaNotice || s.scratchQuotaErr != nil
	s.scratchQuotaNotice = false
	s.scratchQuotaErr = nil
	if !pending {
		return ""
	}
	return scratchQuotaNote
}

// pathWithin reports whether path is root or inside it.
func pathWithin(root, path string) bool {
	path = strings.TrimSuffix(path, " (deleted)")
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
