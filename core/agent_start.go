package core

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"
)

// ErrAgentStartInterrupted marks a start whose agent process ended before it
// finished its startup handshake. Such a failure is usually transient (for
// example several agents of one workspace opening the same local databases at
// once), so the engine tries the same start once more before giving up.
var ErrAgentStartInterrupted = errors.New("agent process ended during startup")

// agentStartRetryDelay spreads a retried start away from the siblings that
// were starting at the same moment.
var agentStartRetryDelay = func() time.Duration {
	return time.Second + rand.N(2*time.Second)
}

// startSessionRetryingInterrupted starts the session and, when the agent
// process ended during startup, waits briefly and starts it once more with the
// same session ID, so a transient failure neither loses the turn nor drops a
// resumable thread.
func startSessionRetryingInterrupted(ctx context.Context, sessionKey string, start func() (AgentSession, error)) (AgentSession, error) {
	session, err := start()
	if err == nil || !errors.Is(err, ErrAgentStartInterrupted) || ctx.Err() != nil {
		return session, err
	}
	delay := agentStartRetryDelay()
	slog.Warn("agent ended during startup; retrying once", "session_key", sessionKey, "error", err, "delay", delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, err
	case <-timer.C:
	}
	return start()
}

// reportTurnEndedWithoutReply sends a typed terminal failure to a platform that
// tracks turns (the bridge), so its owner closes the turn instead of waiting
// for a reply that will never come. Other platforms get fallback, if any.
func (e *Engine) reportTurnEndedWithoutReply(p Platform, replyCtx any, code, content string, fallback func()) {
	if reporter, ok := p.(TurnFailureReporter); ok {
		err := reporter.ReportTurnFailure(e.ctx, replyCtx, TurnFailure{Code: code, Message: content})
		if err == nil {
			return
		}
		if !errors.Is(err, ErrNotSupported) {
			slog.Warn("typed turn failure delivery failed", "platform", p.Name(), "code", code, "error", err)
		}
	}
	if fallback != nil {
		fallback()
	}
}
