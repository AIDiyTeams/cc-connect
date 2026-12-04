package core

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// withdrawableAgentSession is an agent that can stop waiting on a request by itself.
type withdrawableAgentSession struct {
	*bridgeInteractionAgentSession
	mu   sync.Mutex
	gone map[string]chan struct{}
}

func newWithdrawableAgentSession(id string) *withdrawableAgentSession {
	return &withdrawableAgentSession{bridgeInteractionAgentSession: newBridgeInteractionAgentSession(id), gone: map[string]chan struct{}{}}
}

func (s *withdrawableAgentSession) PermissionWithdrawn(requestID string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone[requestID] == nil {
		s.gone[requestID] = make(chan struct{})
	}
	return s.gone[requestID]
}

func (s *withdrawableAgentSession) withdraw(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone[requestID] == nil {
		s.gone[requestID] = make(chan struct{})
	}
	close(s.gone[requestID])
}

func (s *withdrawableAgentSession) RespondPermission(requestID string, result PermissionResult) error {
	s.mu.Lock()
	gone := s.gone[requestID]
	s.mu.Unlock()
	select {
	case <-gone:
		return fmt.Errorf("no pending approval for request %s", requestID)
	default:
	}
	return s.bridgeInteractionAgentSession.RespondPermission(requestID, result)
}

func startApprovalTurn(t *testing.T, sess AgentSession, started <-chan struct{}) (*Engine, func() map[string]any, func(map[string]any)) {
	t.Helper()
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &controllableAgent{nextSession: sess}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "bridge", []string{"text", "interactions", "interaction_status"})
	mustWriteJSON(t, conn, map[string]any{
		"type": "message", "msg_id": "m-approval-1", "session_key": "bridge:room-1:user-1",
		"user_id": "user-1", "content": "Submit the summary", "reply_ctx": "cmsg-approval-1",
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("agent prompt did not start")
	}
	read := func() map[string]any {
		for {
			msg := readMsg(t, conn)
			if msg["type"] == "interaction_requested" || msg["type"] == "interaction_response_status" {
				return msg
			}
		}
	}
	answer := func(fields map[string]any) {
		payload := map[string]any{"type": "respond_interaction", "session_key": "bridge:room-1:user-1", "reply_ctx": "cmsg-approval-1"}
		for key, value := range fields {
			payload[key] = value
		}
		mustWriteJSON(t, conn, payload)
	}
	return e, read, answer
}

// An approval has no later turn that could pick it up, so it is not released
// the way an unanswered question is: the user's answer continues the same turn.
func TestBridge_AnApprovalIsHeldPastThePausedTurnLimit(t *testing.T) {
	sess := newBridgeInteractionAgentSession("codex-approval-held")
	e, read, answer := startApprovalTurn(t, sess, sess.sendStarted)
	e.SetPausedTurnRelease(30 * time.Millisecond)

	sess.events <- Event{Type: EventPermissionRequest, RequestID: `0`, ToolName: "Bash", ToolInput: "node submit.mjs"}
	request := read()
	if request["type"] != "interaction_requested" || request["kind"] != "approval" {
		t.Fatalf("request = %#v", request)
	}
	time.Sleep(200 * time.Millisecond)
	answer(map[string]any{"interaction_id": request["interaction_id"], "decision": "allow"})
	if status := read(); status["state"] != "accepted" {
		t.Fatalf("a late approval was not accepted: %#v", status)
	}
	select {
	case response := <-sess.responses:
		if response.requestID != `0` || response.result.Behavior != "allow" {
			t.Fatalf("response = %+v", response)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the paused turn never received the approval")
	}
	close(sess.unblock)
	sess.events <- Event{Type: EventResult, Content: "done", Done: true}
}

// Regression: an approval the agent gave up kept the turn parked on its card, so
// later approvals of the same turn never appeared and answering the old card
// failed the whole turn. The old card is retired and the next one is shown.
func TestBridge_WithdrawnApprovalRetiresItsCardAndTheNextApprovalIsShown(t *testing.T) {
	sess := newWithdrawableAgentSession("codex-approval-withdrawn")
	_, read, answer := startApprovalTurn(t, sess, sess.sendStarted)

	sess.events <- Event{Type: EventPermissionRequest, RequestID: `0`, ToolName: "Bash", ToolInput: "node submit.mjs"}
	first := read()
	if first["type"] != "interaction_requested" {
		t.Fatalf("first = %#v", first)
	}
	sess.withdraw(`0`)
	retired := read()
	if retired["type"] != "interaction_response_status" || retired["state"] != "withdrawn" ||
		retired["interaction_id"] != first["interaction_id"] || retired["code"] != "INTERACTION_WITHDRAWN" {
		t.Fatalf("the old card was not retired: %#v", retired)
	}

	sess.events <- Event{Type: EventPermissionRequest, RequestID: `1`, ToolName: "Bash", ToolInput: "node submit.mjs --retry"}
	second := read()
	if second["type"] != "interaction_requested" || second["interaction_id"] == first["interaction_id"] ||
		second["input_preview"] != "node submit.mjs --retry" {
		t.Fatalf("the second approval of the turn got no card of its own: %#v", second)
	}
	answer(map[string]any{"interaction_id": second["interaction_id"], "decision": "allow"})
	if status := read(); status["state"] != "accepted" || status["interaction_id"] != second["interaction_id"] {
		t.Fatalf("status = %#v", status)
	}
	select {
	case response := <-sess.responses:
		if response.requestID != `1` || response.result.Behavior != "allow" {
			t.Fatalf("response = %+v", response)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second approval never reached the agent")
	}
	close(sess.unblock)
	sess.events <- Event{Type: EventResult, Content: "done", Done: true}
}
