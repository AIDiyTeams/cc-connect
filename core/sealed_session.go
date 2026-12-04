package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// A sealed session is an isolated session that exists in plain text only while
// one of its turns runs. Before a turn its workspace is restored from
// <workspace>.sealed; after the turn, however it ended, the agent's processes
// are ended, the workspace is encrypted again and the plain copy is deleted.
// The key arrives with every turn and is never stored. Losing any part of this
// fails the turn (SESSION_MATERIAL_UNAVAILABLE); it never starts over silently.
const (
	sealedSuffix        = ".sealed"
	sealedTempInfix     = ".sealed.tmp-"
	sealedStagingSuffix = ".unsealing"
	// sealedMarkerSuffix names the empty file that says a workspace belongs to a
	// sealed session and, by its modification time, when that was last used.
	sealedMarkerSuffix = ".session"

	// sealedRetention is how long a sealed session lives after its last use.
	sealedRetention     = 7 * 24 * time.Hour
	sealedSweepInterval = time.Hour

	// sealedReleaseTimeout bounds ending a turn's processes; sealedStopTimeout
	// bounds how long shutdown waits for running turns to be sealed.
	sealedReleaseTimeout = 45 * time.Second
	sealedStopTimeout    = 60 * time.Second

	// maxSealedWaiting bounds the messages waiting behind one session's turn.
	maxSealedWaiting = 16

	turnFailureMaterialUnavailable = "SESSION_MATERIAL_UNAVAILABLE"
	turnFailureAgentStart          = "AGENT_START_FAILED"
	turnFailureAgentExited         = "AGENT_EXITED"
)

// ValidateSealedRuntime rejects a runtime that asks for sealing without being
// able to have it. Such a turn must never run as an ordinary one.
func ValidateSealedRuntime(runtime SessionRuntime) error {
	if runtime.SealKey == "" {
		if runtime.SealResume {
			return errors.New("seal_resume without seal_key")
		}
		return nil
	}
	if runtime.IsolationKey == "" {
		return errors.New("seal_key without isolation_key")
	}
	_, err := runtime.SealKey.bytes()
	return err
}

// normalizeSkillAllowlist keeps usable entries only: a dropped entry hides
// more, never less. Nil (no allowlist) and empty (nothing allowed) stay apart.
func normalizeSkillAllowlist(entries []string) []string {
	if entries == nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" || len(entry) > 512 || len(out) >= 512 || strings.ContainsAny(entry, "\x00\r\n\\") || path.IsAbs(entry) {
			continue
		}
		if entry = path.Clean(entry); entry == "." || !fs.ValidPath(entry) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// sealedGates serialises everything that touches one sealed session: turns
// (from unsealing to the plain copy's deletion), purges and sweeps. It is shared
// by the process, because engines may share a base directory.
var sealedGates = &sealedGateSet{gates: make(map[string]*sealedGate)}

type sealedGateSet struct {
	mu    sync.Mutex
	gates map[string]*sealedGate
}

type sealedGate struct {
	// queue[0] holds the gate; the rest wait in order of arrival.
	queue []*sealedTicket
	purge uint64
}

type sealedTicket struct {
	set    *sealedGateSet
	key    string
	turn   chan struct{}
	purge  uint64
	closed bool
}

// enqueue takes the next place for key. limit bounds the queue (0: none).
func (s *sealedGateSet) enqueue(key string, limit int) *sealedTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	gate := s.gates[key]
	if gate == nil {
		gate = &sealedGate{}
		s.gates[key] = gate
	}
	if limit > 0 && len(gate.queue) > limit {
		return nil
	}
	return s.appendLocked(gate, key)
}

func (s *sealedGateSet) appendLocked(gate *sealedGate, key string) *sealedTicket {
	ticket := &sealedTicket{set: s, key: key, turn: make(chan struct{}), purge: gate.purge}
	gate.queue = append(gate.queue, ticket)
	if len(gate.queue) == 1 {
		close(ticket.turn)
	}
	return ticket
}

// enqueuePurge marks every ticket taken so far as purged and takes the next place.
func (s *sealedGateSet) enqueuePurge(key string) *sealedTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	gate := s.gates[key]
	if gate == nil {
		gate = &sealedGate{}
		s.gates[key] = gate
	}
	gate.purge++
	return s.appendLocked(gate, key)
}

// tryEnqueue takes the gate only if nobody holds it.
func (s *sealedGateSet) tryEnqueue(key string) *sealedTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gates[key] != nil {
		return nil
	}
	gate := &sealedGate{}
	s.gates[key] = gate
	return s.appendLocked(gate, key)
}

func (t *sealedTicket) wait(ctx context.Context) error {
	select {
	case <-t.turn:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// purged reports whether the session was purged after this ticket was taken.
func (t *sealedTicket) purged() bool {
	t.set.mu.Lock()
	defer t.set.mu.Unlock()
	gate := t.set.gates[t.key]
	return gate != nil && gate.purge != t.purge
}

// release gives the gate, or the place in the queue, back.
func (t *sealedTicket) release() {
	t.set.mu.Lock()
	defer t.set.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	gate := t.set.gates[t.key]
	for i, queued := range gate.queue {
		if queued != t {
			continue
		}
		gate.queue = append(gate.queue[:i], gate.queue[i+1:]...)
		if i == 0 && len(gate.queue) > 0 {
			close(gate.queue[0].turn)
		}
		break
	}
	if len(gate.queue) == 0 {
		delete(t.set.gates, t.key)
	}
}

// held reports whether a turn, a purge or a sweep of key is at work or waiting.
func (s *sealedGateSet) held(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gates[key] != nil
}

// beginSealedWork registers work Stop waits for; false once the engine stops.
func (e *Engine) beginSealedWork() bool {
	e.sealedMu.Lock()
	defer e.sealedMu.Unlock()
	if e.sealedClosed || e.ctx.Err() != nil {
		return false
	}
	e.sealedWork.Add(1)
	return true
}

// stopSealedWork waits until running sealed turns have been sealed again.
func (e *Engine) stopSealedWork() {
	e.sealedMu.Lock()
	e.sealedClosed = true
	e.sealedMu.Unlock()
	done := make(chan struct{})
	go func() {
		e.sealedWork.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(sealedStopTimeout):
		slog.Error("shutdown did not wait for every sealed session; the next start removes what is left")
	}
}

// handleSealedMessage runs one turn of a sealed session. It returns at once: a
// platform's read loop must not wait for another turn to be sealed.
func (e *Engine) handleSealedMessage(p Platform, msg *Message) {
	key := msg.Runtime.SealKey
	msg.Runtime.SealKey = ""
	msg.Runtime.Sealed = true
	// Speech recognition leaves the workspace; these sessions are text and files.
	msg.Audio = nil

	runtime := msg.Runtime
	runtime.SealKey = key
	workspace, err := e.isolatedWorkspacePath(runtime.IsolationKey)
	agent, sealable := e.agent.(SealedSessionAgent)
	if err == nil {
		err = ValidateSealedRuntime(runtime)
	}
	if err == nil && !sealable {
		err = errors.New("the agent cannot run sealed sessions")
	}
	if err != nil {
		slog.Warn("sealed session refused", "error", err)
		e.failTurn(p, msg.ReplyCtx, turnFailureAgentStart, e.i18n.T(MsgIsolationUnavailable))
		return
	}
	slog.Info("message received",
		"platform", msg.Platform, "msg_id", msg.MessageID, "session", msg.SessionKey, "sealed", true,
		"content_len", len(msg.Content), "has_images", len(msg.Images) > 0, "has_files", len(msg.Files) > 0,
	)
	e.hooks.Emit(HookEvent{
		Event: HookEventMessageReceived, SessionKey: msg.SessionKey, Platform: msg.Platform,
		UserID: msg.UserID, UserName: msg.UserName,
	})
	content := strings.TrimSpace(msg.Content)
	if content == "" && msg.ExtraContent == "" && len(msg.Images) == 0 && len(msg.Files) == 0 {
		return
	}
	msg.Content = content
	if msg.ExtraContent != "" {
		msg.Content = strings.TrimSuffix(msg.ExtraContent+"\n"+content, "\n")
	}
	if !e.checkRateLimit(msg) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRateLimited))
		return
	}
	if !e.beginSealedWork() {
		return
	}
	ticket := sealedGates.enqueue(workspace, maxSealedWaiting)
	if ticket == nil {
		e.sealedWork.Done()
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgPreviousProcessing))
		return
	}
	// A stop must reach a turn that is still waiting or being unsealed.
	interactiveKey := workspace + ":" + msg.SessionKey
	launch := e.registerTurnLaunch(interactiveKey, msg.MessageID)
	go func() {
		defer e.sealedWork.Done()
		defer ticket.release()
		defer e.releaseTurnLaunch(interactiveKey, launch)
		if ticket.wait(e.ctx) != nil {
			return
		}
		if e.turnLaunchCancelled(launch) {
			e.logTurnStoppedBeforeAgent(interactiveKey, msg.MessageID, "before_unseal")
			return
		}
		if ticket.purged() {
			e.failSealedTurn(p, msg)
			return
		}
		e.runSealedTurn(p, msg, agent, workspace, interactiveKey, key, ticket, launch)
	}()
}

func (e *Engine) failSealedTurn(p Platform, msg *Message) {
	e.failTurn(p, msg.ReplyCtx, turnFailureMaterialUnavailable, e.i18n.T(MsgSealedSessionUnavailable))
}

// runSealedTurn holds the session's gate from unsealing to resealing.
func (e *Engine) runSealedTurn(p Platform, msg *Message, agent SealedSessionAgent, workspace, interactiveKey string, key SealKey, ticket *sealedTicket, launch *turnLaunch) {
	store := e.sealedStorePath(msg.Runtime.IsolationKey)
	session, sessions, wsAgent, err := e.openSealedSession(msg, agent, workspace, store, key)
	if err != nil {
		slog.Warn("sealed session could not be opened", "workspace", workspace, "error", err)
		e.dropWorkspaceAgent(workspace)
		if removeErr := e.removeSealedPlaintext(agent, workspace); removeErr != nil {
			slog.Error("sealed session: plain copy not removed", "workspace", workspace, "error", removeErr)
		}
		if errors.Is(err, ErrSessionMaterialUnavailable) {
			e.failSealedTurn(p, msg)
		} else {
			e.failTurn(p, msg.ReplyCtx, turnFailureAgentStart, e.i18n.T(MsgFailedToStartAgentSession))
		}
		return
	}
	defer e.closeSealedSession(agent, wsAgent, session, sessions, workspace, interactiveKey, msg.Runtime.IsolationKey, key, ticket)

	e.processInteractiveTurn(p, msg, session, wsAgent, sessions, interactiveKey, workspace, msg.SessionKey, launch)
}

// openSealedSession puts the session's workspace in place and locks its record.
func (e *Engine) openSealedSession(msg *Message, agent SealedSessionAgent, workspace, store string, key SealKey) (*Session, *SessionManager, Agent, error) {
	// Nothing of an earlier turn may be in the way: what counts is the sealed copy.
	e.dropWorkspaceAgent(workspace)
	if err := e.removeSealedPlaintext(agent, workspace); err != nil {
		return nil, nil, nil, err
	}
	sealed := workspace + sealedSuffix
	if msg.Runtime.SealResume || resumesFromSealedCopy(msg, sealed, store) {
		if _, err := os.Lstat(sealed); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: no sealed copy on this host", ErrSessionMaterialUnavailable)
		}
		if store == "" || NewSessionManager(store).GetOrCreateActive(msg.SessionKey).GetAgentSessionID() == "" {
			return nil, nil, nil, fmt.Errorf("%w: no session to resume on this host", ErrSessionMaterialUnavailable)
		}
		if err := unsealWorkspace(sealed, workspace, key, msg.Runtime.IsolationKey); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %w", ErrSessionMaterialUnavailable, err)
		}
	} else if err := removeSealedRecords(workspace, store); err != nil {
		return nil, nil, nil, err
	}
	if err := touchSealedMarker(workspace); err != nil {
		return nil, nil, nil, err
	}
	if err := makeRealDir(workspace); err != nil {
		return nil, nil, nil, err
	}
	// The same shared library, platform rules and private directories as any
	// other workspace; links out of the workspace are not part of the sealed copy.
	if err := e.initUserWorkspace(workspace); err != nil {
		return nil, nil, nil, err
	}
	wsAgent, sessions, err := e.workspaceAgentWithStore(workspace, store)
	if err != nil {
		return nil, nil, nil, err
	}
	session := sessions.GetOrCreateActive(msg.SessionKey)
	session.DisableHistory()
	if !session.TryLock() {
		return nil, nil, nil, errors.New("the session is already in use")
	}
	session.TouchUserActivity()
	return session, sessions, wsAgent, nil
}

// closeSealedSession ends the turn's processes, seals the workspace and deletes
// the plain copy. Whatever goes wrong, no plain copy and no outdated sealed copy
// stays behind: the next turn then fails instead of losing part of the session.
func (e *Engine) closeSealedSession(agent SealedSessionAgent, wsAgent Agent, session *Session, sessions *SessionManager, workspace, interactiveKey, isolationKey string, key SealKey, ticket *sealedTicket) {
	e.cleanupInteractiveState(interactiveKey)
	ctx, cancel := context.WithTimeout(context.Background(), sealedReleaseTimeout)
	defer cancel()
	releaser, ok := wsAgent.(SealedSessionAgent)
	if !ok {
		releaser = agent
	}
	threadID, err := releaser.ReleaseSealedWorkspace(ctx, workspace)
	e.dropWorkspaceAgent(workspace)
	store := sessions.StorePath()
	sealed := workspace + sealedSuffix
	switch {
	case ticket.purged():
		// The purge waiting behind this turn deletes the rest.
		err = removeSealedRecords(workspace, store)
	case err == nil:
		if threadID != "" && session.GetAgentSessionID() == "" {
			session.SetAgentSessionID(threadID, e.agent.Name())
		}
		sessions.Save()
		skip, scratch := agent.SealedWorkspaceContents()
		err = sealWorkspace(workspace, sealed, key, isolationKey, sealedContents{skip: skip, scratch: scratch})
		if err == nil {
			// Recorded only once the copy is in place: a resumed turn may skip its
			// prompt only when the copy it resumes from holds that prompt.
			session.RecordSealedTurn()
			sessions.Save()
		}
	}
	if err != nil {
		slog.Error("sealed session could not be kept; its copies are removed", "workspace", workspace, "error", err)
		if removeErr := removeSealedRecords(workspace, store); removeErr != nil {
			slog.Error("sealed session: sealed copy not removed", "workspace", workspace, "error", removeErr)
		}
	}
	if err := removeSealedTree(workspace); err != nil {
		slog.Error("sealed session: plain copy not removed", "workspace", workspace, "error", err)
	}
	if !ticket.purged() {
		if err := touchSealedMarker(workspace); err != nil {
			slog.Warn("sealed session: last use not recorded", "workspace", workspace, "error", err)
		}
	}
}

// sealedStorePath is the session's own record: which agent session to resume.
func (e *Engine) sealedStorePath(isolationKey string) string {
	store := e.sessions.StorePath()
	if store == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(store), e.sealedStorePrefix()+isolationKey+".json")
}

func (e *Engine) sealedStorePrefix() string { return e.name + "_iso_" }

func touchSealedMarker(workspace string) error {
	marker := workspace + sealedMarkerSuffix
	file, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(marker, now, now)
}

// removeSealedPlaintext ends leftover processes of the session and deletes
// every plain or half-written copy. The sealed copy stays.
func (e *Engine) removeSealedPlaintext(agent SealedSessionAgent, workspace string) error {
	if _, err := os.Lstat(workspace); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), sealedReleaseTimeout)
		defer cancel()
		if _, err := agent.ReleaseSealedWorkspace(ctx, workspace); err != nil {
			slog.Warn("sealed session: leftover processes", "workspace", workspace, "error", err)
		}
	}
	errs := []error{removeSealedTree(workspace), removeSealedTree(workspace + sealedStagingSuffix)}
	temps, _ := filepath.Glob(globEscape(workspace) + sealedTempInfix + "*")
	for _, temp := range temps {
		errs = append(errs, removeFile(temp))
	}
	return errors.Join(errs...)
}

// removeSealedRecords deletes the sealed copy and the session's record.
func removeSealedRecords(workspace, store string) error {
	errs := []error{removeFile(workspace + sealedSuffix)}
	if store != "" {
		errs = append(errs, removeFile(store))
	}
	return errors.Join(errs...)
}

func removeFile(name string) error {
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func globEscape(name string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(name)
}

// dropWorkspaceAgent forgets the workspace's agent, so nothing of a sealed
// session stays in memory between turns.
func (e *Engine) dropWorkspaceAgent(workspace string) {
	if e.workspacePool == nil {
		return
	}
	if ws := e.workspacePool.take(workspace); ws != nil {
		ws.mu.Lock()
		agent := ws.agent
		ws.agent, ws.sessions = nil, nil
		ws.mu.Unlock()
		if agent != nil {
			if err := agent.Stop(); err != nil {
				slog.Warn("sealed session: workspace agent stop failed", "error", err)
			}
		}
	}
}

// PurgeSession removes everything this engine's host keeps of an isolated
// session, stopping its running turn. It is idempotent: nothing to remove is
// success. After wait it returns an error while the removal goes on.
func (e *Engine) PurgeSession(isolationKey string, wait time.Duration) error {
	if isolationKey == "" {
		return errors.New("missing isolation key")
	}
	if err := ValidateIsolationKey(isolationKey); err != nil {
		return err
	}
	agent, ok := e.agent.(SealedSessionAgent)
	if !ok || !agent.SupportsIsolatedSessions() || !e.multiWorkspace || !filepath.IsAbs(e.baseDir) {
		return nil // this host runs no such session
	}
	workspace, err := e.isolatedWorkspacePath(isolationKey)
	if err != nil {
		return err
	}
	ticket := sealedGates.enqueuePurge(workspace)
	e.stopWorkspaceTurns(workspace)

	done := make(chan error, 1)
	go func() {
		defer ticket.release()
		_ = ticket.wait(context.Background())
		// A turn may have passed the stop above while its agent was starting.
		e.stopWorkspaceTurns(workspace)
		e.dropWorkspaceAgent(workspace)
		done <- errors.Join(
			e.removeSealedPlaintext(agent, workspace),
			removeSealedRecords(workspace, e.sealedStorePath(isolationKey)),
			removeFile(workspace+sealedMarkerSuffix),
		)
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("the session is still being removed")
	}
}

// stopWorkspaceTurns stops every turn of the workspace, waiting ones included.
func (e *Engine) stopWorkspaceTurns(workspace string) {
	for _, key := range e.liveKeys(func(key string) bool { return strings.HasPrefix(key, workspace+":") }) {
		e.stopInteractiveSessionSilently(key)
	}
}

// liveKeys returns the keys of running, starting and waiting turns that match.
func (e *Engine) liveKeys(match func(string) bool) []string {
	keys := make(map[string]struct{})
	add := func(key string) {
		if match(key) {
			keys[key] = struct{}{}
		}
	}
	e.interactiveMu.Lock()
	for key := range e.interactiveStates {
		add(key)
	}
	for _, key := range e.interactiveStartups {
		add(key)
	}
	e.interactiveMu.Unlock()
	e.launchMu.Lock()
	for key := range e.turnLaunches {
		add(key)
	}
	e.launchMu.Unlock()
	return slices.Collect(maps.Keys(keys))
}

// stopSealedTurns stops the sealed turns of a session key, waiting ones
// included, and reports whether there were any. The turn is sealed as always.
func (e *Engine) stopSealedTurns(sessionKey string) bool {
	if sessionKey == "" || !e.multiWorkspace {
		return false
	}
	keys := e.liveKeys(func(key string) bool {
		workspace, ok := strings.CutSuffix(key, ":"+sessionKey)
		return ok && sealedGates.held(workspace)
	})
	stopped := false
	for _, key := range keys {
		stopped = e.stopInteractiveTurn(key, nil, nil) || stopped
	}
	return stopped || len(keys) > 0
}

// knowsSession reports whether this process has a turn or a loaded record of a
// session key, without making one.
func (e *Engine) knowsSession(sessionKey string) bool {
	if e.findInteractiveKeyForSession(sessionKey) != "" || len(e.sessions.ListSessions(sessionKey)) > 0 {
		return true
	}
	if e.workspacePool == nil {
		return false
	}
	for _, ws := range e.workspacePool.All() {
		ws.mu.Lock()
		sessions := ws.sessions
		ws.mu.Unlock()
		if sessions != nil && len(sessions.ListSessions(sessionKey)) > 0 {
			return true
		}
	}
	return false
}

// runSealedSweeper removes what a crash left behind and what is past its time.
func (e *Engine) runSealedSweeper() {
	e.sweepSealedSessions(time.Now())
	ticker := time.NewTicker(sealedSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.sweepSealedSessions(time.Now())
		}
	}
}

var isolationKeyPrefix = regexp.MustCompile(`^([0-9a-f]{64})(?:$|\.)`)

func (e *Engine) sweepSealedSessions(now time.Time) {
	agent, ok := e.agent.(SealedSessionAgent)
	if !ok || !e.multiWorkspace || !filepath.IsAbs(e.baseDir) {
		return
	}
	parent := filepath.Join(filepath.Clean(e.baseDir), isolatedWorkspacesDir)
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() {
		e.sweepSealedStores(parent, now)
		return
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		slog.Warn("sealed sessions: sweep failed", "error", err)
		return
	}
	keys := make(map[string]bool) // isolation key -> a sealed session
	for _, entry := range entries {
		match := isolationKeyPrefix.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		rest := entry.Name()[64:]
		keys[match[1]] = keys[match[1]] || rest == sealedSuffix || rest == sealedMarkerSuffix || rest == sealedStagingSuffix
	}
	for key, sealed := range keys {
		// An isolated workspace that was never sealed is not this sweep's business.
		if sealed {
			e.sweepSealedSession(agent, filepath.Join(parent, key), key, now)
		}
	}
	e.sweepSealedStores(parent, now)
}

func (e *Engine) sweepSealedSession(agent SealedSessionAgent, workspace, key string, now time.Time) {
	ticket := sealedGates.tryEnqueue(workspace)
	if ticket == nil {
		return // a turn or a purge is at work
	}
	defer ticket.release()
	var lastUse time.Time
	for _, suffix := range []string{sealedMarkerSuffix, sealedSuffix, sealedStagingSuffix} {
		if info, err := os.Lstat(workspace + suffix); err == nil && info.ModTime().After(lastUse) {
			lastUse = info.ModTime()
		}
	}
	// No turn holds the gate, so a plain copy is what a crash left behind. With
	// a sealed copy it is outdated, without one nothing could resume it.
	e.dropWorkspaceAgent(workspace)
	err := e.removeSealedPlaintext(agent, workspace)
	if now.Sub(lastUse) > sealedRetention {
		err = errors.Join(err, removeSealedRecords(workspace, e.sealedStorePath(key)), removeFile(workspace+sealedMarkerSuffix))
		slog.Info("sealed session removed after its retention", "workspace", workspace)
	}
	if err != nil {
		slog.Error("sealed session: sweep failed", "workspace", workspace, "error", err)
	}
}

// sweepSealedStores removes session records whose session is gone.
func (e *Engine) sweepSealedStores(parent string, now time.Time) {
	store := e.sessions.StorePath()
	if store == "" {
		return
	}
	entries, err := os.ReadDir(filepath.Dir(store))
	if err != nil {
		return
	}
	prefix := e.sealedStorePrefix()
	for _, entry := range entries {
		key, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		key, ok = strings.CutSuffix(key, ".json")
		if !ok || key == "" || ValidateIsolationKey(key) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) <= sealedRetention {
			continue
		}
		if _, err := os.Lstat(filepath.Join(parent, key) + sealedSuffix); err == nil {
			continue
		}
		if err := removeFile(filepath.Join(filepath.Dir(store), entry.Name())); err != nil {
			slog.Warn("sealed session: record not removed", "error", err)
		}
	}
}

// ── Bridge messages ───────────────────────────────────────────

// purgeAckTimeout bounds the wait for a running turn to end; the control plane
// asks again when it gets no confirmation.
const purgeAckTimeout = 12 * time.Second

type bridgePurgeSession struct {
	RequestID    string `json:"request_id"`
	Project      string `json:"project"`
	SessionKey   string `json:"session_key"`
	IsolationKey string `json:"isolation_key"`
}

func (a *bridgeAdapter) handlePurgeSession(raw json.RawMessage) {
	var request bridgePurgeSession
	if err := json.Unmarshal(raw, &request); err != nil || request.RequestID == "" {
		slog.Debug("bridge: invalid purge_session payload", "error", err)
		return
	}
	err := a.server.purgeSession(request)
	if err != nil {
		slog.Warn("bridge: session purge not confirmed", "session_key", request.SessionKey, "error", err)
	}
	a.sendRemovalAck("purge_session_ack", request.RequestID, err)
}

// purgeSession asks every engine: the session may have run under any of them,
// and an engine that never had it has nothing to do.
func (bs *BridgeServer) purgeSession(request bridgePurgeSession) error {
	if request.IsolationKey == "" {
		return errors.New("missing isolation key")
	}
	if err := ValidateIsolationKey(request.IsolationKey); err != nil {
		return err
	}
	refs := bs.engineRefs()
	errs := make([]error, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ref.engine.PurgeSession(request.IsolationKey, purgeAckTimeout)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

type bridgeForgetConversation struct {
	RequestID     string `json:"request_id"`
	Project       string `json:"project"`
	ChatSessionID string `json:"chat_session_id"`
}

// chatSessionIDPattern is what may become a directory name.
var chatSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,95}$`)

// ValidChatSessionID reports whether id may name a directory of its own.
func ValidChatSessionID(id string) bool { return chatSessionIDPattern.MatchString(id) }

func (a *bridgeAdapter) handleForgetConversation(raw json.RawMessage) {
	var request bridgeForgetConversation
	if err := json.Unmarshal(raw, &request); err != nil || request.RequestID == "" {
		slog.Debug("bridge: invalid forget_conversation payload", "error", err)
		return
	}
	err := a.server.forgetConversation(request.ChatSessionID)
	if err != nil {
		slog.Warn("bridge: conversation records not removed", "error", err)
	}
	a.sendRemovalAck("forget_conversation_ack", request.RequestID, err)
}

func (bs *BridgeServer) forgetConversation(chatSessionID string) error {
	if !ValidChatSessionID(chatSessionID) {
		return errors.New("invalid conversation")
	}
	var errs []error
	for _, ref := range bs.engineRefs() {
		if agent, ok := ref.engine.agent.(ConversationForgetter); ok {
			errs = append(errs, agent.ForgetConversation(chatSessionID))
		}
	}
	return errors.Join(errs...)
}

func (bs *BridgeServer) engineRefs() []*bridgeEngineRef {
	bs.enginesMu.RLock()
	defer bs.enginesMu.RUnlock()
	refs := make([]*bridgeEngineRef, 0, len(bs.engines))
	for _, ref := range bs.engines {
		refs = append(refs, ref)
	}
	return refs
}

func (a *bridgeAdapter) sendRemovalAck(kind, requestID string, err error) {
	ack := map[string]any{"type": kind, "request_id": requestID, "ok": err == nil}
	if err != nil {
		ack["error"] = err.Error()
	}
	if err := writeJSON(a.conn, &a.writeMu, ack); err != nil {
		slog.Debug("bridge: removal ack delivery failed", "type", kind, "request_id", requestID, "error", err)
	}
}
