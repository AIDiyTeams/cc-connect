package core

import (
	"encoding/json"
	"log/slog"
	"strings"
)

const desktopTurnSync = "desktop_turn_sync_v1"

type desktopTurn struct {
	SessionKey    string `json:"session_key"`
	ReplyCtx      string `json:"reply_ctx"`
	InteractionID string `json:"interaction_id,omitempty"`
}

func (t desktopTurn) matches(platform string, ctx any) bool {
	rc, ok := ctx.(*bridgeReplyCtx)
	return ok && rc.Platform == platform && t.SessionKey == rc.SessionKey && t.ReplyCtx == rc.ReplyCtx
}

// Only identities cross the wire. The server owns the saved answer and the
// terminal decision. A pending question is not evidence of work in progress.
func (a *bridgeAdapter) syncDesktopTurns(includeRunning bool) {
	if !a.capabilities[desktopTurnSync] {
		return
	}
	var turns []desktopTurn
	for _, ref := range a.server.engineRefs() {
		e := ref.engine
		e.interactiveMu.Lock()
		for _, s := range e.interactiveStates {
			if s == nil {
				continue
			}
			s.mu.Lock()
			rc, ok := s.replyCtx.(*bridgeReplyCtx)
			if ok && rc.Platform == a.platform && strings.HasPrefix(rc.ReplyCtx, "cmsg-") && !s.stopped && s.remoteEnd != nil && (includeRunning || s.pending != nil) {
				t := desktopTurn{SessionKey: rc.SessionKey, ReplyCtx: rc.ReplyCtx}
				if s.pending != nil {
					t.InteractionID = s.pending.InteractionID
				}
				turns = append(turns, t)
			}
			s.mu.Unlock()
		}
		e.interactiveMu.Unlock()
	}
	for _, turn := range turns {
		if err := writeJSON(a.conn, &a.writeMu, struct {
			Type string `json:"type"`
			desktopTurn
		}{"turn_sync", turn}); err != nil {
			slog.Warn("bridge: desktop turn sync failed", "reply_ctx", turn.ReplyCtx, "error", err)
			return
		}
	}
}

// A late timeout is never a session-wide stop. The owning event loop closes
// its own agent and transfers any successors to a fresh one.
func (a *bridgeAdapter) endDesktopTurn(raw json.RawMessage) {
	var t desktopTurn
	if !a.capabilities[desktopTurnSync] || json.Unmarshal(raw, &t) != nil || t.SessionKey == "" || !strings.HasPrefix(t.ReplyCtx, "cmsg-") {
		return
	}
	for _, ref := range a.server.engineRefs() {
		e := ref.engine
		e.interactiveMu.Lock()
		for _, s := range e.interactiveStates {
			if s == nil {
				continue
			}
			s.mu.Lock()
			if t.matches(a.platform, s.replyCtx) && s.remoteEnd != nil {
				select {
				case <-s.remoteEnd:
				default:
					close(s.remoteEnd)
				}
			}
			for j := len(s.pendingMessages) - 1; j >= 0; j-- {
				if t.matches(a.platform, s.pendingMessages[j].replyCtx) {
					s.pendingMessages = append(s.pendingMessages[:j], s.pendingMessages[j+1:]...)
				}
			}
			s.mu.Unlock()
		}
		e.interactiveMu.Unlock()
	}
}

// A desktop keeps its own turns on a lost socket. Hold their questions and
// final replies for reconnect without enabling cloud process handback.
func (a *bridgeAdapter) holdsEvents() bool {
	return a != nil && (a.capabilities["turn_resume"] || a.capabilities[desktopTurnSync])
}

func (r *receivedTurns) contains(platform, key string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.seen[platform+"\x00"+key]
	return ok
}
