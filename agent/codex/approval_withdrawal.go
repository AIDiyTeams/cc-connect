package codex

import (
	"encoding/json"
	"log/slog"

	"github.com/chenhg5/cc-connect/core"
)

// A request for the user's answer has no time limit of its own: it stays open
// until the user answers, stops the turn, or the session closes. What can still
// happen is that Codex stops waiting first (the turn ended or was interrupted,
// or the process exited). The engine is told then, so the card is retired and
// the turn's remaining events are read instead of sitting behind it.

// PermissionWithdrawn implements core.PermissionWithdrawalNotifier. A request
// this session never held gets a channel that stays open.
func (s *appServerSession) PermissionWithdrawn(requestID string) <-chan struct{} {
	s.approvalsMu.Lock()
	defer s.approvalsMu.Unlock()
	if gone := s.approvalsGone[requestID]; gone != nil {
		return gone
	}
	if s.pendingApprovals[requestID] == nil {
		return nil
	}
	if s.approvalsGone == nil {
		s.approvalsGone = make(map[string]chan struct{})
	}
	gone := make(chan struct{})
	s.approvalsGone[requestID] = gone
	return gone
}

// markApprovalWithdrawnLocked records that the request is gone, also for an
// engine that asks only afterwards. The caller holds approvalsMu.
func (s *appServerSession) markApprovalWithdrawnLocked(requestID string) {
	if s.approvalsGone == nil {
		s.approvalsGone = make(map[string]chan struct{})
	}
	gone := s.approvalsGone[requestID]
	if gone == nil {
		gone = make(chan struct{})
		s.approvalsGone[requestID] = gone
	}
	select {
	case <-gone:
	default:
		close(gone)
	}
}

// forgetApprovalWithdrawal drops the notice for a request the user answered.
func (s *appServerSession) forgetApprovalWithdrawal(requestID string) {
	s.approvalsMu.Lock()
	delete(s.approvalsGone, requestID)
	s.approvalsMu.Unlock()
}

// handleServerRequestResolved takes Codex's notice that one of its requests is
// closed. Codex sends it after every answer too; only a request still open here
// was closed by Codex itself.
func (s *appServerSession) handleServerRequestResolved(paramsRaw json.RawMessage) {
	var params struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(paramsRaw, &params); err != nil || len(params.RequestID) == 0 {
		return
	}
	requestID := string(params.RequestID)
	s.approvalsMu.Lock()
	ch := s.pendingApprovals[requestID]
	if ch == nil {
		s.approvalsMu.Unlock()
		return
	}
	delete(s.pendingApprovals, requestID)
	s.markApprovalWithdrawnLocked(requestID)
	s.approvalsMu.Unlock()

	slog.Info("codex app-server withdrew a pending request", "request_id", requestID)
	// The waiting goroutine ends; Codex ignores a reply to a request it closed.
	select {
	case ch <- core.PermissionResult{Behavior: "deny"}:
	default:
	}
}
