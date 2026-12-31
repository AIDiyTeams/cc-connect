package core

import (
	"context"
	"errors"
	"strings"
)

// The inbox sends the entire conversation context and a fresh scope on every draft.
// A desktop need not support persistent external workspaces to run this one-shot job.
type ContactSubscriptionAgent interface {
	SupportsContactSubscription() bool
	StartContactSubscription(context.Context, SessionRuntime) (AgentSession, error)
}

var ErrContactPlanUnavailable = errors.New("contact drafting subscription unavailable")

// Capabilities belong to the connection. Never promise the worker for a different engine.
func (bs *BridgeServer) contactCapabilities(caps []string) []string {
	bs.enginesMu.RLock()
	defer bs.enginesMu.RUnlock()
	if len(bs.engines) == 0 {
		return caps
	}
	for _, ref := range bs.engines {
		if ref.engine == nil {
			return caps
		}
		worker, ok := ref.engine.agent.(ContactSubscriptionAgent)
		if !ok || !worker.SupportsContactSubscription() {
			return caps
		}
	}
	return append(caps, "isolated_contact_subscription_v1")
}

// Use the normal cancellation, time budget, deduplication and reply path, but no
// command interpreter, brand workspace, personal tools or persisted local transcript.
func (e *Engine) handleContactSubscription(p Platform, msg *Message) {
	r := msg.Runtime
	if ValidateIsolationKey(r.IsolationKey) != nil || r.IsolationKey == "" ||
		r.Sealed || r.SealResume || r.WorkingDir != "" || r.UserID == "" ||
		strings.TrimSpace(msg.Content) == "" || msg.Audio != nil || len(msg.Images)+len(msg.Files) != 0 {
		e.failTurn(p, msg.ReplyCtx, turnFailureAgentStart, e.i18n.T(MsgIsolationUnavailable))
		return
	}
	if !e.checkRateLimit(msg) {
		e.reply(p, msg.ReplyCtx, e.i18n.T(MsgRateLimited))
		return
	}
	key := "contact:" + r.IsolationKey + ":" + msg.SessionKey
	sessions := NewSessionManager("")
	session := sessions.GetOrCreateActive(msg.SessionKey)
	session.DisableHistory()
	// Each attempt owns a new in-memory Session, so its own lock alone cannot
	// exclude a concurrent redelivery with the same contact scope.
	e.interactiveMu.Lock()
	if _, busy := e.interactiveStates[key]; busy || !session.TryLock() {
		e.interactiveMu.Unlock()
		e.failTurn(p, msg.ReplyCtx, "TURN_QUEUE_FULL", e.i18n.T(MsgPreviousProcessing))
		return
	}
	e.ensureQueueStateLocked(key, p, msg.ReplyCtx)
	launch := e.registerTurnLaunch(key, msg.MessageID)
	e.interactiveMu.Unlock()
	go func() {
		defer e.cleanupInteractiveState(key)
		e.processInteractiveTurn(p, msg, session, e.agent, sessions, key, "", msg.SessionKey, launch)
	}()
}
