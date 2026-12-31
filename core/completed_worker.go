package core

// releaseCompletedWorker also releases the foreground lock on success. New
// arrivals must see either the old live queue or an unlocked logical session.
// A permission request or a queued follow-up keeps the normal drain path.
func (e *Engine) releaseCompletedWorker(key string, session *Session, state *interactiveState, msg *Message) bool {
	if msg.Runtime.Sealed || msg.MessageID == "" {
		return false
	}
	e.interactiveMu.Lock()
	if e.interactiveStates[key] != state {
		e.interactiveMu.Unlock()
		return false
	}
	state.mu.Lock()
	worker := state.agentSession
	policy, scoped := worker.(ReplyScopedSession)
	if !scoped || state.stopped || state.eventsNeedResync || state.pending != nil ||
		len(state.pendingMessages) != 0 || len(state.detached) != 0 || state.unsolicitedCancel != nil ||
		state.currentMessageID != msg.MessageID || state.deliveredMessageID != msg.MessageID ||
		!policy.ReleaseAfterReply(msg.Runtime) {
		state.mu.Unlock()
		e.interactiveMu.Unlock()
		return false
	}
	delete(e.interactiveStates, key)
	state.workerRetired = true
	state.markStoppedLocked()
	session.Unlock()
	state.mu.Unlock()
	e.interactiveMu.Unlock()

	// Nothing owns the worker now. Closing can block, so never do it under a
	// state or engine lock. Do not clear the session or purge its workspace.
	state.closeAgentSessionWithTimeout(key, worker)
	return true
}
