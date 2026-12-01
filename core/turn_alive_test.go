package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type livenessPlatform struct {
	*stubMediaPlatform
	reports atomic.Int32
}

func (p *livenessPlatform) ReportTurnAlive(context.Context, any) error {
	p.reports.Add(1)
	return nil
}

// Regression for csess-596a28f947154fa1 (2026-12-02): one code-mode call ran for 17 minutes with
// no event and no model call, and the backend ended the turn as dead while its agent was working.
func TestProcessInteractiveEvents_ReportsALiveTurnWhileItsAgentRuns(t *testing.T) {
	saved := turnAliveInterval
	turnAliveInterval = 10 * time.Millisecond
	defer func() { turnAliveInterval = saved }()
	for _, alive := range []bool{true, false} {
		p := &livenessPlatform{stubMediaPlatform: &stubMediaPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
		e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
		sessionKey := "test:user1"
		session := e.sessions.GetOrCreateActive(sessionKey)
		agentSession := newControllableSession("thread-1")
		agentSession.alive = alive
		state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx-1"}
		e.interactiveStates[sessionKey] = state
		go func() {
			time.Sleep(80 * time.Millisecond)
			agentSession.events <- Event{Type: EventResult, Content: "done", Done: true}
		}()
		e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m1", time.Now(), nil, nil, nil)
		if got := p.reports.Load(); alive && got == 0 {
			t.Fatal("a running turn with a live agent was never reported alive")
		} else if !alive && got != 0 {
			t.Fatalf("a turn whose agent is gone was reported alive %d times", got)
		}
	}
}

func TestBridgeReportsTurnAliveOnlyForChatTurnsOfAdaptersThatAccept(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_alive"})
	platform := bs.NewPlatform("proj")
	adapter := bs.getAdapter("java-backend")

	if err := platform.ReportTurnAlive(context.Background(), newBridgeReplyCtx(adapter, "session", "llm-task")); err != nil {
		t.Fatal(err)
	}
	rc := newBridgeReplyCtx(adapter, "session", "cmsg-long")
	rc.TurnNo = 3
	if err := platform.ReportTurnAlive(context.Background(), rc); err != nil {
		t.Fatal(err)
	}
	frame := readMsg(t, conn)
	if frame["type"] != "turn_alive" || frame["reply_ctx"] != "cmsg-long" || frame["turn_no"] != float64(3) {
		t.Fatalf("frame = %#v, want only the chat turn's liveness report", frame)
	}

	// An older backend that does not declare turn_alive receives nothing.
	oldConn := dialWS(t, wsURL, nil)
	register(t, oldConn, "old-backend", []string{"text"})
	if err := platform.ReportTurnAlive(context.Background(), newBridgeReplyCtx(bs.getAdapter("old-backend"), "session", "cmsg-old")); err != nil {
		t.Fatal(err)
	}
	if err := oldConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var unexpected map[string]any
	if err := oldConn.ReadJSON(&unexpected); err == nil {
		t.Fatalf("an adapter without turn_alive received %#v", unexpected)
	}
}
