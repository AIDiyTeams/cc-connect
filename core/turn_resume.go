package core

import (
	"log/slog"
	"os"
)

// Turn resumption: a turn cut by a restart, a release or a crash is delivered
// again by the control plane under the same turn id, marked as a resumption.
// If the agent's thread had already accepted that turn's prompt, the turn
// continues the thread from its record instead of repeating the prompt.
// See docs/architecture/agent-turn-continuity.md in the workspace.

// TurnSuspendedCode tells an adapter that declared the turn_resume capability
// that a turn stopped only because this process is going away. The turn is not
// finished and not failed: the adapter delivers it again to the next process.
const TurnSuspendedCode = "TURN_SUSPENDED"

// turnResumeRuntimeCapability is what register_ack announces when this process
// can continue a resumed turn.
const turnResumeRuntimeCapability = "turn_resume_v1"

// TurnResume marks a delivery as the continuation of a turn already delivered
// to a process that went away. Set only by the authenticated control plane.
type TurnResume struct {
	// Attempt counts deliveries of this turn: 2 is the first resumption.
	Attempt int `json:"attempt"`
}

// TurnResumeReporter is a platform that can take a cut turn back for
// re-delivery instead of failing it.
type TurnResumeReporter interface {
	SupportsTurnResume(replyCtx any) bool
}

// turnContinuationPrompt replaces the prompt of a resumed turn whose prompt the
// thread already holds. It is platform policy, fixed text, never derived from
// what the person wrote.
const turnContinuationPrompt = "[Platform notice] This turn was interrupted by a service restart and has now been resumed. " +
	"Everything you did earlier in this turn is in the conversation above; a tool call whose result reads \"aborted\" did not finish and may be run again if it is still needed. " +
	"Continue the original request from where you stopped. Do not repeat actions that already succeeded, such as documents or versions already saved or messages already sent. " +
	"If you run an aborted call that writes something again, use exactly the same arguments, including any command or request id, so the platform recognises the repeat and keeps one copy. " +
	"The reply you were writing was not delivered, so end with the complete final reply in the language of the conversation."

// MarkSubmittedTurn records that the agent's thread accepted the prompt of turn.
func (s *Session) MarkSubmittedTurn(turn string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SubmittedTurn = turn
}

// RecordSealedTurn notes that the newest sealed copy holds the submitted turn.
func (s *Session) RecordSealedTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SealedTurn = s.SubmittedTurn
}

// continuesThread reports whether a resumed delivery of turn may continue the
// thread instead of sending the prompt again. A sealed session resumes from its
// sealed copy, so only a turn that copy contains counts.
func (s *Session) continuesThread(turn string, sealed bool) bool {
	if s == nil || turn == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AgentSessionID == "" {
		return false
	}
	if sealed {
		return s.SealedTurn == turn
	}
	return s.SubmittedTurn == turn
}

// resumableThread returns the agent thread a resumed delivery of msg may
// continue: the thread that already accepted its prompt. Empty when the turn
// has to run as delivered.
func resumableThread(session *Session, msg *Message) string {
	if msg == nil || msg.Runtime.Resume == nil || !session.continuesThread(msg.MessageID, msg.Runtime.Sealed) {
		return ""
	}
	return session.GetAgentSessionID()
}

// prepareResumedTurn turns a resumed delivery into the continuation of its
// thread, but only when the agent reopened that thread (liveThread): a fresh
// thread never saw the prompt, so the turn then runs as delivered. Reports
// whether it changed the message.
func prepareResumedTurn(msg *Message, recordedThread, liveThread string) bool {
	if msg == nil || msg.Runtime.Resume == nil || recordedThread == "" || liveThread != recordedThread {
		return false
	}
	msg.Content = turnContinuationPrompt
	msg.Images = nil
	msg.Files = nil
	msg.Audio = nil
	return true
}

// continueQueuedResume applies prepareResumedTurn to a resumed delivery that
// waited behind another turn on the same thread. Reports whether it continues.
func continueQueuedResume(session *Session, agent AgentSession, q *queuedMessage) bool {
	if q == nil || q.message == nil || agent == nil {
		return false
	}
	if !prepareResumedTurn(q.message, resumableThread(session, q.message), agent.CurrentSessionID()) {
		return false
	}
	q.content = q.message.Content
	q.images = nil
	q.files = nil
	slog.Info("queued resumed turn continues its thread", "msg_id", q.messageID)
	return true
}

// supportsTurnResume reports whether p takes cut turns back for re-delivery.
func supportsTurnResume(p Platform, replyCtx any) bool {
	r, ok := p.(TurnResumeReporter)
	return ok && r.SupportsTurnResume(replyCtx)
}

// cutTurnCode is the failure code for a turn this process has to cut.
func cutTurnCode(p Platform, replyCtx any) string {
	if supportsTurnResume(p, replyCtx) {
		return TurnSuspendedCode
	}
	return TurnInterruptedByShutdown
}

// sendTurnToAgent sends a turn's prompt and, once the agent's thread accepted
// it, records the turn so a later re-delivery continues instead of repeating.
// It also records the thread a new session just opened: otherwise the thread
// id is stored only when the turn ends, and a first turn cut midway would run
// again from the start instead of continuing.
func sendTurnToAgent(agent AgentSession, agentType string, session *Session, sessions *SessionManager, turn string, runtime SessionRuntime, prompt string, images []ImageAttachment, files []FileAttachment) error {
	err := sendWithSessionRuntime(agent, runtime, prompt, images, files)
	if err == nil && turn != "" && session != nil {
		session.CompareAndSetAgentSessionID(agent.CurrentSessionID(), agentType)
		session.MarkSubmittedTurn(turn)
		if sessions != nil {
			sessions.Save()
		}
	}
	return err
}

// resumesFromSealedCopy reports whether a resumed delivery of a sealed session's
// first turn finds that turn's sealed copy on this host: the cut turn was sealed
// with its thread, so the delivery continues it rather than starting anew.
func resumesFromSealedCopy(msg *Message, sealed, store string) bool {
	if msg == nil || msg.Runtime.Resume == nil || store == "" {
		return false
	}
	if _, err := os.Lstat(sealed); err != nil {
		return false
	}
	return NewSessionManager(store).GetOrCreateActive(msg.SessionKey).GetAgentSessionID() != ""
}
