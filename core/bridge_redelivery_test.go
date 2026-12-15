package core

import (
	"sync"
	"testing"
	"time"
)

func TestRepeatedDeliveryOfAReceivedTurnIsDropped(t *testing.T) {
	r := newReceivedTurns()
	if r.repeated("desktop", "cmsg-1", false) {
		t.Fatal("a first delivery runs")
	}
	if !r.repeated("desktop", "cmsg-1", true) {
		t.Fatal("a repeat of a received turn must be dropped")
	}
	if r.repeated("desktop", "cmsg-2", true) {
		t.Fatal("a repeat whose first copy never arrived runs")
	}
	if !r.repeated("desktop", "cmsg-2", true) {
		t.Fatal("only one copy of a repeated turn runs")
	}
	if r.repeated("other", "cmsg-1", true) {
		t.Fatal("turns are remembered per platform")
	}
	if r.repeated("desktop", "cmsg-1", false) {
		t.Fatal("an unmarked delivery keeps its old behaviour")
	}
}

func TestReceivedTurnsStayBounded(t *testing.T) {
	r := newReceivedTurns()
	for i := 0; i < receivedTurnsLimit+10; i++ {
		r.repeated("desktop", "cmsg-"+string(rune('a'+i%26))+string(rune(i)), false)
	}
	if len(r.seen) != receivedTurnsLimit || len(r.order) != receivedTurnsLimit {
		t.Fatalf("seen=%d order=%d, want %d", len(r.seen), len(r.order), receivedTurnsLimit)
	}
	var nilTurns *receivedTurns
	if nilTurns.repeated("desktop", "cmsg-1", true) {
		t.Fatal("a server without the record drops nothing")
	}
}

func TestBridgeServerRemembersReceivedTurns(t *testing.T) {
	bs := NewBridgeServer(0, "token", "", nil)
	if bs.received == nil {
		t.Fatal("the server remembers received turns")
	}
}

func TestBridge_RepeatedTurnRunsOnceAcrossAReconnect(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	var mu sync.Mutex
	var got []string
	bp.handler = func(p Platform, msg *Message) {
		mu.Lock()
		got = append(got, msg.ReplyCtx.(*bridgeReplyCtx).ReplyCtx)
		mu.Unlock()
	}
	turn := func(replyCtx string, redelivery bool) map[string]any {
		return map[string]any{"type": "message", "msg_id": replyCtx, "session_key": "mychat:user1:user1",
			"user_id": "user1", "content": "hello", "reply_ctx": replyCtx, "redelivery": redelivery}
	}

	first := dialWS(t, wsURL, nil)
	register(t, first, "mychat", []string{"text"})
	mustWriteJSON(t, first, turn("cmsg-read", false))
	time.Sleep(100 * time.Millisecond)
	first.Close()

	second := dialWS(t, wsURL, nil)
	register(t, second, "mychat", []string{"text"})
	// Its first copy arrived: the repeat is dropped. This one's never did: it runs.
	mustWriteJSON(t, second, turn("cmsg-read", true))
	mustWriteJSON(t, second, turn("cmsg-unread", true))
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "cmsg-read" || got[1] != "cmsg-unread" {
		t.Fatalf("turns run = %v, want [cmsg-read cmsg-unread]", got)
	}
}
