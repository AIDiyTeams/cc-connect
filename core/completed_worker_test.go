package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// A backend job may keep its conversation without retaining its worker process.
type completedWorker struct {
	*resultAgentSession
	closed  atomic.Int32
	release bool
}

func (s *completedWorker) ReleaseAfterReply(SessionRuntime) bool { return s.release }
func (s *completedWorker) Close() error {
	s.closed.Add(1)
	return nil
}
func (s *completedWorker) Alive() bool { return s.closed.Load() == 0 }

func TestCompletedWorker_ReleasesProcessAfterDeliveryWithoutResettingConversation(t *testing.T) {
	for _, release := range []bool{true, false} {
		p := &stubMachineChannelPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
		worker := &completedWorker{resultAgentSession: newResultAgentSession("checked response"), release: release}
		a := &resultAgent{session: worker}
		e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
		t.Cleanup(func() { e.Stop() })
		key := "machine:work"
		m := &Message{Platform: p.Name(), SessionKey: key, MessageID: "message-1", ReplyCtx: "job", Content: "review these facts"}
		logical := e.sessions.GetOrCreateActive(key)
		launch := e.tryLockSessionWithQueueState(logical, key, p, m.ReplyCtx, m.MessageID)
		if launch == nil {
			t.Fatal("launch blocked")
		}
		e.processInteractiveTurn(p, m, logical, a, e.sessions, key, "", key, launch)
		p.mu.Lock()
		delivered := len(p.replies) == 1 && p.replies[0] == "checked response"
		p.mu.Unlock()
		if !delivered {
			t.Fatalf("terminal response did not reach the backend: %v", p.replies)
		}
		if logical.Busy() || e.sessions.GetOrCreateActive(key) != logical {
			t.Fatal("job lost its conversation")
		}
		e.interactiveMu.Lock()
		live := e.interactiveStates[key]
		e.interactiveMu.Unlock()
		if release {
			if live != nil || worker.closed.Load() != 1 {
				t.Errorf("finished job still owns a worker, closed %d times", worker.closed.Load())
			}
		} else if live == nil || worker.closed.Load() != 0 {
			t.Error("a reusable worker was closed")
		}
	}
}

// Codex sends the final answer in EventText and uses EventResult only as the end marker.
type streamedBriefWorker struct {
	*completedWorker
}

func (s *streamedBriefWorker) Send(string, []ImageAttachment, []FileAttachment) error {
	s.sendOnce.Do(func() {
		if s.result != "" {
			s.events <- Event{Type: EventText, Content: s.result, ResponseSource: "native_final"}
		}
		s.events <- Event{Type: EventResult, Done: true}
	})
	return nil
}

type checkedReplyPlatform struct {
	*stubMachineChannelPlatform
	fail bool
}

func (p *checkedReplyPlatform) Reply(ctx context.Context, rc any, body string) error {
	if p.fail {
		return errors.New("reply transport failed")
	}
	return p.stubMachineChannelPlatform.Reply(ctx, rc, body)
}

func (p *checkedReplyPlatform) Send(ctx context.Context, rc any, body string) error {
	return p.Reply(ctx, rc, body)
}

func TestCompletedWorker_CodexTextFollowedByEndMarker(t *testing.T) {
	for _, tc := range []struct {
		name, body    string
		fail, release bool
	}{
		{"delivered", `{"tomako_daily_brief":{"items":[]}}`, false, true},
		{"transport failure", "not delivered", true, false},
		{"empty result", "", false, false},
		{"blank output", "  ", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &checkedReplyPlatform{stubMachineChannelPlatform: &stubMachineChannelPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}, fail: tc.fail}
			worker := &streamedBriefWorker{&completedWorker{resultAgentSession: newResultAgentSession(tc.body), release: true}}
			a := &resultAgent{session: worker}
			e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
			t.Cleanup(func() { e.Stop() })
			key := "machine:brief"
			msg := &Message{Platform: p.Name(), SessionKey: key, MessageID: "cmsg-brief", ReplyCtx: "job", Content: "read"}
			logical := e.sessions.GetOrCreateActive(key)
			launch := e.tryLockSessionWithQueueState(logical, key, p, msg.ReplyCtx, msg.MessageID)
			if launch == nil {
				t.Fatal("launch blocked")
			}
			e.processInteractiveTurn(p, msg, logical, a, e.sessions, key, "", key, launch)
			if logical.Busy() || e.sessions.GetOrCreateActive(key) != logical {
				t.Fatal("logical session or foreground lock lost")
			}
			p.mu.Lock()
			sent := len(p.replies) == 1 && p.replies[0] == tc.body
			p.mu.Unlock()
			if tc.release && !sent {
				t.Fatal("buffered answer did not reach the platform")
			}
			e.interactiveMu.Lock()
			state := e.interactiveStates[key]
			e.interactiveMu.Unlock()
			if tc.release {
				if state != nil || worker.closed.Load() != 1 {
					t.Errorf("successful buffered reply left its worker behind, closes=%d", worker.closed.Load())
				}
			} else if worker.closed.Load() != 0 || (state != nil && state.workerRetired) {
				t.Fatal("failed turn recorded as successful delivery")
			}
		})
	}
}

func TestCompletedWorker_PreservesOutstandingTurnsAndStopsOnlyItsOwnWorker(t *testing.T) {
	for _, tc := range []string{"pending", "detached", "queued", "successor", "stopped", "resync", "no receipt", "different reply", "sealed", "reader"} {
		t.Run(tc, func(t *testing.T) {
			worker := &completedWorker{resultAgentSession: newResultAgentSession("output"), release: true}
			e := newTestEngine()
			t.Cleanup(func() { e.Stop() })
			s := e.sessions.GetOrCreateActive("k")
			if !s.TryLock() {
				t.Fatal("test session busy")
			}
			state := &interactiveState{agentSession: worker, currentMessageID: "m", deliveredMessageID: "m"}
			e.interactiveStates["k"] = state
			msg := &Message{MessageID: "m"}
			switch tc {
			case "pending":
				state.pending = &pendingPermission{Resolved: make(chan struct{})}
			case "detached":
				state.detached = map[string]*pendingPermission{"q": {Resolved: make(chan struct{})}}
			case "queued":
				state.pendingMessages = []queuedMessage{{messageID: "next"}}
			case "successor":
				e.interactiveStates["k"] = &interactiveState{agentSession: &stubAgentSession{}}
			case "stopped":
				state.markStopped()
			case "resync":
				state.eventsNeedResync = true
			case "no receipt":
				state.deliveredMessageID = ""
			case "different reply":
				state.currentMessageID = "next"
				state.deliveredMessageID = "next"
			case "sealed":
				msg.Runtime.Sealed = true
			case "reader":
				state.unsolicitedCancel = func() {}
			}
			if e.releaseCompletedWorker("k", s, state, msg) || worker.closed.Load() != 0 || !s.Busy() {
				t.Fatal("interrupted another owner")
			}
			s.Unlock()
			delete(e.interactiveStates, "k")
		})
	}
}

func TestCompletedWorker_QueueAdmissionAndRetirementHaveOneOwner(t *testing.T) {
	e := newTestEngine()
	t.Cleanup(func() { e.Stop() })
	p := &stubMachineChannelPlatform{stubPlatformEngine: stubPlatformEngine{n: "machine"}, withReporter: true}
	s := e.sessions.GetOrCreateActive("k")
	for i := 0; i < 100; i++ {
		worker := &completedWorker{resultAgentSession: newResultAgentSession("output"), release: true}
		state := &interactiveState{agentSession: worker, currentMessageID: "m", deliveredMessageID: "m"}
		e.interactiveStates["k"] = state
		if !s.TryLock() {
			t.Fatal("session remained locked")
		}
		results := make(chan bool, 1)
		go func() {
			results <- e.queueMessageForBusySession(p, &Message{MessageID: "next", ReplyCtx: "backend"}, "k")
		}()
		released := e.releaseCompletedWorker("k", s, state, &Message{MessageID: "m"})
		queued := <-results
		if queued == released {
			t.Fatalf("queued %v, released %v", queued, released)
		}
		if queued {
			if !s.Busy() || len(state.pendingMessages) != 1 || worker.closed.Load() != 0 {
				t.Fatal("queued work abandoned")
			}
			delete(e.interactiveStates, "k")
			s.Unlock()
		} else if s.Busy() || worker.closed.Load() != 1 || !state.workerRetired {
			t.Fatal("retired worker did not relinquish its lock")
		}
	}
}
