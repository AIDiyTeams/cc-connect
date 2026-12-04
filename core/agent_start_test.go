package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

func withoutAgentStartRetryDelay(t *testing.T) {
	t.Helper()
	previous := agentStartRetryDelay
	agentStartRetryDelay = func() time.Duration { return 0 }
	t.Cleanup(func() { agentStartRetryDelay = previous })
}

// Regression: on 2026-12-04 a first-visit review's codex app-server exited
// during its startup handshake while its siblings were starting in the same
// workspace; the turn was lost instead of being started again.
func TestStartSessionRetryingInterrupted_RetriesAStartupExitOnce(t *testing.T) {
	withoutAgentStartRetryDelay(t)
	want := newControllableSession("second")
	var ids []string
	got, err := startSessionRetryingInterrupted(context.Background(), "k", func() (AgentSession, error) {
		ids = append(ids, "attempt")
		if len(ids) == 1 {
			return nil, fmt.Errorf("%w: codex app-server initialize: %w", ErrAgentStartInterrupted, io.EOF)
		}
		return want, nil
	})
	if err != nil || got != want || len(ids) != 2 {
		t.Fatalf("got %v, %v after %d attempts; want the second start", got, err, len(ids))
	}
}

func TestStartSessionRetryingInterrupted_RetriesOnlyOnce(t *testing.T) {
	withoutAgentStartRetryDelay(t)
	attempts := 0
	_, err := startSessionRetryingInterrupted(context.Background(), "k", func() (AgentSession, error) {
		attempts++
		return nil, ErrAgentStartInterrupted
	})
	if !errors.Is(err, ErrAgentStartInterrupted) || attempts != 2 {
		t.Fatalf("err %v after %d attempts; want the interruption after two", err, attempts)
	}
}

func TestStartSessionRetryingInterrupted_OtherFailuresAreNotRetried(t *testing.T) {
	withoutAgentStartRetryDelay(t)
	attempts := 0
	_, err := startSessionRetryingInterrupted(context.Background(), "k", func() (AgentSession, error) {
		attempts++
		return nil, errors.New("external conversation isolation unavailable")
	})
	if err == nil || attempts != 1 {
		t.Fatalf("err %v after %d attempts; a deterministic failure must not be retried", err, attempts)
	}
}

// Regression: a start failure was sent to the bridge as a plain reply, so
// Portal completed the turn as if the agent had answered, with no model cost
// behind it, and the first-visit cost gate waited 30 minutes for that cost.
func TestStartFailure_OnTurnTrackingPlatform_IsATypedFailure(t *testing.T) {
	withoutAgentStartRetryDelay(t)
	p := &turnFailureCapturePlatform{}
	agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
		return nil, fmt.Errorf("%w: codex app-server initialize: read |0: file already closed", ErrAgentStartInterrupted)
	}}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	sessionKey := "bridge:review"
	session := e.sessions.GetOrCreateActive(sessionKey)
	if !session.TryLock() {
		t.Fatal("expected session lock")
	}
	e.processInteractiveMessageWith(p, &Message{SessionKey: sessionKey, UserID: "u", Content: "review",
		ReplyCtx: "cmsg-review"}, session, e.agent, e.sessions, sessionKey, "", sessionKey)

	if p.failure == nil || p.failure.Code != turnFailureAgentStart {
		t.Fatalf("failure = %+v, want %s", p.failure, turnFailureAgentStart)
	}
}

// Regression: an agent process that ended mid-turn before any text left the
// bridge turn open until Portal's own timeout.
func TestProcessInteractiveEvents_AgentExitWithoutTextIsTypedFailure(t *testing.T) {
	p := &turnFailureCapturePlatform{}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	sessionKey := "bridge:exited"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := &exitedAgentSession{controllableAgentSession: newControllableSession("s-exited")}
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "cmsg-exited"}
	e.interactiveStates[sessionKey] = state

	close(agentSession.events)
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "cmsg-exited", time.Now(), nil, nil, state.replyCtx)

	if p.failure == nil || p.failure.Code != turnFailureAgentExited {
		t.Fatalf("failure = %+v, want %s", p.failure, turnFailureAgentExited)
	}
}

// exitedAgentSession's event stream is already closed by its process; Close
// must not close it again.
type exitedAgentSession struct{ *controllableAgentSession }

func (s *exitedAgentSession) Close() error { s.alive = false; return nil }
