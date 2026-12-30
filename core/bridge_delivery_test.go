package core

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type blockingSessionListAgent struct {
	stubAgent
	calls atomic.Int32
}

func (a *blockingSessionListAgent) ListSessions(ctx context.Context) ([]AgentSessionInfo, error) {
	a.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestBridgeFinalReplyNeverEnumeratesSessions(t *testing.T) {
	for _, tc := range []struct {
		name, reply, title, wantTitle string
		stream, isolated              bool
	}{
		{"plain", "cmsg-1", "", "", false, false},
		{"stream", "cmsg-1", "", "", true, false},
		{"renamed", "cmsg-1", "new title", "new title", false, false},
		{"renamed stream", "cmsg-1", "new title", "new title", true, false},
		{"isolated session", "llm-1", "private", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs, url := startTestBridge(t, "")
			p := bs.NewPlatform("proj")
			agent := &blockingSessionListAgent{}
			e := NewEngine("proj", agent, []Platform{p}, "", LangEnglish)
			defer e.cancel()
			bs.RegisterEngine("proj", e, p)
			incoming := make(chan *Message, 1)
			p.handler = func(_ Platform, m *Message) { incoming <- m }
			conn := dialWS(t, url, nil)
			caps := []string{"text"}
			if tc.stream {
				caps = append(caps, "preview", "token_stream")
			}
			register(t, conn, "portal", caps)
			runtime := SessionRuntime{TurnNo: 7}
			if tc.isolated {
				runtime.IsolationKey = strings.Repeat("a", 64)
			}
			const key = "portal:session"
			mustWriteJSON(t, conn, map[string]any{
				"type": "message", "session_key": key, "user_id": "test", "content": "hello",
				"msg_id": "m-1", "reply_ctx": tc.reply, "runtime": runtime,
			})
			var msg *Message
			select {
			case msg = <-incoming:
			case <-time.After(2 * time.Second):
				t.Fatal("bridge did not accept message")
			}
			session := e.sessions.GetOrCreateActive(key)
			worker := newControllableSession("thread")
			if tc.title != "" {
				e.sessions.SetSessionName("thread", tc.title)
			}
			state := &interactiveState{agentSession: worker, platform: p, replyCtx: msg.ReplyCtx}
			e.interactiveStates[key] = state
			worker.events <- Event{Type: EventResult, Done: true, Content: "answer", InputTokens: 12, OutputTokens: 4}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				e.processInteractiveEvents(state, session, e.sessions, key, msg.MessageID, time.Now(), nil, nil, msg.ReplyCtx)
			}()
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatalf("terminal delivery blocked, list calls = %d", agent.calls.Load())
			}
			if got := agent.calls.Load(); got != 0 {
				t.Fatalf("ListSessions called %d times", got)
			}
			frame := readMsg(t, conn)
			if tc.stream {
				if frame["type"] != "reply_stream" || frame["full_text"] != "answer" || frame["done"] != true {
					t.Fatalf("bad stream final: %#v", frame)
				}
			} else if frame["type"] != "reply" || frame["content"] != "answer" {
				t.Fatalf("bad reply: %#v", frame)
			}
			usage, _ := frame["usage"].(map[string]any)
			if frame["reply_ctx"] != tc.reply || frame["turn_no"] != float64(7) || usage["total_tokens"] != float64(16) {
				t.Fatalf("lost routing or usage: %#v", frame)
			}
			status, _ := frame["status"].(map[string]any)
			if name, ok := status["session_name"].(string); ok != (tc.wantTitle != "") || name != tc.wantTitle {
				t.Fatalf("unexpected title for %q: %#v", tc.name, status)
			}
		})
	}
}

func TestBridgeCachedReplyTitleSkipsBusyStore(t *testing.T) {
	sm := NewSessionManager("")
	s := sm.GetOrCreateActive("key")
	s.SetAgentSessionID("id", "stub")
	sm.SetSessionName("id", "title")
	sm.mu.Lock()
	defer sm.mu.Unlock()
	done := make(chan string, 1)
	go func() { done <- sm.cachedReplyTitle(s) }()
	select {
	case title := <-done:
		if title != "" {
			t.Fatal("read busy store")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked on session manager")
	}
}

func TestBridgePreviewMetadataIsFrozenPerFrame(t *testing.T) {
	rc := newBridgeReplyCtx(nil, "session", "cmsg-1")
	rc.TurnNo = 5
	preview := cloneBridgeReplyCtx(rc)
	preview.lastStreamText = "part"
	preview.PreviewHandle = "preview"
	rc.ObserveResponseSource("native_final")
	rc.ObserveFinalResponseItem("answer")
	rc.setResult(time.Now(), 3, 7, "title")
	preview.setFooter("model · high")
	frame := replyStreamPayload(preview, "partial", true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			rc.setResult(time.Now(), 5, 10, "later")
			rc.ObserveFinalResponseItem("another")
			rc.ObserveResponseSource("")
			rc.setFooter("other")
		}
	}()
	for i := 0; i < 100; i++ {
		update := replyStreamPayload(preview, "partial", false)
		if update["usage"] != nil || update["status"] != nil {
			t.Fatal("nonterminal usage or title")
		}
		final := replyStreamPayload(preview, "partial", true)
		status := final["status"].(map[string]any)
		total := final["usage"].(map[string]any)["total_tokens"]
		if (status["session_name"] == "title" && total != 10) || (status["session_name"] == "later" && total != 15) {
			t.Fatal("mixed metadata versions")
		}
	}
	<-done
	status := frame["status"].(map[string]any)
	if status["session_name"] != "title" || status["model"] != "model" || frame["usage"].(map[string]any)["total_tokens"] != 10 ||
		frame["response_source"] != "native_final" || len(frame["finalized_item_ids"].([]string)) != 1 ||
		frame["delta"] != "ial" || frame["turn_no"] != 5 || frame["reply_ctx"] != "cmsg-1" || frame["preview_handle"] != "preview" {
		t.Fatalf("terminal snapshot changed: %#v", frame)
	}
}

func TestBridgeFinalStreamBusyWriterThenOutbox(t *testing.T) {
	bs := NewBridgeServerInsecure(0, "", "", nil)
	a := &bridgeAdapter{
		platform: "portal", server: bs,
		capabilities: map[string]bool{"turn_resume": true, "token_stream": true},
	}
	bs.adapters[a.platform] = a
	rc := newBridgeReplyCtx(a, "s", "llm-1")
	rc.setResult(time.Now(), 5, 7, "first")
	payload := replyStreamPayload(rc, "answer", true)
	d := rc.startDelivery()
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	err := bs.sendFinalToAdapter(context.Background(), a.platform, payload, &d)
	if err != errBridgeWriterBusy || d.written || len(bs.outbox.take(a.platform)) != 0 {
		t.Fatalf("busy socket must not settle the frame: err=%v written=%t", err, d.written)
	}

	// A resumed adapter is draining existing events when the same frame retries.
	bs.outbox.keep(a.platform, map[string]any{"type": "usage_receipt"})
	bs.outbox.beginFlush(a.platform)
	rc.setResult(time.Now(), 9, 12, "later")
	if err := bs.sendFinalToAdapter(context.Background(), a.platform, payload, &d); err != nil || d.written {
		t.Fatalf("queued frame miscounted: err=%v written=%t", err, d.written)
	}
	held := bs.outbox.take(a.platform)
	if len(held) != 2 || held[0]["type"] != "usage_receipt" || held[1]["done"] != true ||
		held[1]["full_text"] != "answer" || held[1]["status"].(map[string]any)["session_name"] != "first" ||
		held[1]["usage"].(map[string]any)["total_tokens"] != 12 || len(bs.outbox.take(a.platform)) != 0 {
		t.Fatalf("expected one intact final behind earlier events: %#v", held)
	}
}

func TestBridgeCompleteStreamDisconnected(t *testing.T) {
	bp := &BridgePlatform{server: NewBridgeServerInsecure(0, "", "", nil)}
	if err := bp.CompleteStream(t.Context(), &bridgeReplyCtx{Platform: "gone"}, "answer"); err == nil {
		t.Fatal("missing adapter acknowledged a terminal frame")
	}
}

func BenchmarkBridgeCachedReplyTitle(b *testing.B) {
	sm := NewSessionManager("")
	s := sm.GetOrCreateActive("key")
	s.SetAgentSessionID("id", "stub")
	b.ReportAllocs()
	for b.Loop() {
		_ = sm.cachedReplyTitle(s)
	}
}
