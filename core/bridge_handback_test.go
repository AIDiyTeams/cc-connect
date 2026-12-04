package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func waitHandBack(t *testing.T, bs *BridgeServer, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for bs.handBack.count() != want {
		if time.Now().After(deadline) {
			t.Fatalf("kept deliveries = %d, want %d", bs.handBack.count(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Regression: a control plane that replaced itself (blue/green) held no copy of
// a turn its predecessor sent, so when cc-connect then restarted and suspended
// that turn, the new control plane could only fail it. The suspended event now
// carries the turn's delivery, with credentials renewed since it was sent.
func TestTurnHandBack_SuspendedTurnCarriesItsDelivery(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume", "turn_handback"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)

	// As handleMessage keeps it once an engine took the turn.
	bs.handBack.keep("portal", "llm-1", []byte(`{"type":"message","msg_id":"llm-1","reply_ctx":"llm-1",`+
		`"session_key":"portal:ws:1:task:llm-1","user_id":"7","content":"the request",`+
		`"runtime":{"seal_key":"k1","image_capability_token":"old"}}`))
	mustWriteJSON(t, conn, map[string]any{
		"type": "rotate_authority", "session_key": "portal:ws:1:task:llm-1", "reply_ctx": "llm-1",
		"runtime": map[string]any{"image_capability_token": "new", "seal_key": "forged"},
	})
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(string(bs.handBack.delivery("portal", "llm-1")), `"new"`) {
		if time.Now().After(deadline) {
			t.Fatal("renewed credentials never reached the kept delivery")
		}
		time.Sleep(10 * time.Millisecond)
	}

	bp := bs.NewPlatform("project")
	rc := &bridgeReplyCtx{Platform: "portal", SessionKey: "portal:ws:1:task:llm-1", ReplyCtx: "llm-1"}
	if err := bp.ReportTurnFailure(context.Background(), rc, TurnFailure{Code: TurnSuspendedCode, Message: "restarting"}); err != nil {
		t.Fatal(err)
	}
	var suspended struct {
		Code     string `json:"code"`
		Delivery struct {
			Type     string            `json:"type"`
			MsgID    string            `json:"msg_id"`
			ReplyCtx string            `json:"reply_ctx"`
			Content  string            `json:"content"`
			Runtime  map[string]string `json:"runtime"`
		} `json:"delivery"`
	}
	mustReadJSON(t, conn, &suspended)
	d := suspended.Delivery
	if suspended.Code != TurnSuspendedCode || d.Type != "message" || d.MsgID != "llm-1" || d.ReplyCtx != "llm-1" || d.Content != "the request" {
		t.Fatalf("suspended event = %+v", suspended)
	}
	if d.Runtime["image_capability_token"] != "new" || d.Runtime["seal_key"] != "k1" {
		t.Fatalf("runtime handed back = %v, want renewed credentials and the original seal key", d.Runtime)
	}
	if bs.handBack.count() != 0 {
		t.Fatal("a turn's delivery must be forgotten once its end goes out")
	}
}

func TestTurnHandBack_OnlyForAdaptersThatResume(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "desktop", "capabilities": []string{"text", "turn_status"}})
	var ack, rejected map[string]any
	mustReadJSON(t, conn, &ack)
	mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "cmsg-1", "reply_ctx": "cmsg-1", "session_key": "s", "user_id": "7", "content": "hi"})
	mustReadJSON(t, conn, &rejected) // no engine: the turn is rejected, which proves the message was read
	if bs.handBack.count() != 0 {
		t.Fatal("nothing is kept for an adapter that does not take turns back")
	}
}

func TestTurnHandBack_EndsAndBounds(t *testing.T) {
	h := newTurnHandBack()
	now := time.Unix(1000, 0)
	h.now = func() time.Time { return now }
	h.keep("p", "a", []byte(`{"type":"message","reply_ctx":"a"}`))
	h.ended("p", map[string]any{"type": "reply_stream", "reply_ctx": "a", "done": false})
	if h.count() != 1 {
		t.Fatal("a partial stream does not end the turn")
	}
	h.ended("p", map[string]any{"type": "reply_stream", "reply_ctx": "a", "done": true})
	if h.count() != 0 {
		t.Fatal("the final stream ends the turn")
	}
	h.keep("p", "b", []byte(`{"type":"message"}`))
	now = now.Add(handBackRetention + time.Minute)
	h.keep("p", "c", []byte(`{"type":"message"}`))
	if h.delivery("p", "b") != nil || h.delivery("p", "c") == nil {
		t.Fatal("a delivery past its retention must go")
	}
	big := `{"content":"` + strings.Repeat("x", handBackMaxDelivery) + `"}`
	h.keep("p", "d", []byte(big))
	if h.delivery("p", "d") != nil {
		t.Fatal("an oversized delivery is not kept")
	}
	h.keep("p", "e", []byte(`not json`))
	if h.delivery("p", "e") != nil {
		t.Fatal("an unreadable delivery is not kept")
	}
	var fields map[string]any
	if json.Unmarshal(h.delivery("p", "c"), &fields) != nil {
		t.Fatal("a kept delivery must be handed back as JSON")
	}
}

// A control plane that did not declare turn_handback would pass the delivery to
// its listeners as part of the event, so it never gets one.
func TestTurnHandBack_OnlyToControlPlanesThatStripIt(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	bs.handBack.keep("portal", "llm-1", []byte(`{"type":"message","reply_ctx":"llm-1","content":"secret"}`))
	bp := bs.NewPlatform("project")
	rc := &bridgeReplyCtx{Platform: "portal", SessionKey: "s", ReplyCtx: "llm-1"}
	if err := bp.ReportTurnFailure(context.Background(), rc, TurnFailure{Code: TurnSuspendedCode, Message: "restarting"}); err != nil {
		t.Fatal(err)
	}
	var suspended map[string]any
	mustReadJSON(t, conn, &suspended)
	if _, carried := suspended["delivery"]; carried || suspended["code"] != TurnSuspendedCode {
		t.Fatalf("suspended event = %v, want no delivery", suspended)
	}
}

// Regression (review): a suspension held while the control plane was away was
// flushed to whichever one registered next, also one that does not strip it.
func TestTurnHandBack_HeldSuspensionIsStrippedForAnOlderControlPlane(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	departAdapter(bs, "portal", "turn_resume", "turn_handback")
	bs.handBack.keep("portal", "llm-1", []byte(`{"type":"message","reply_ctx":"llm-1","content":"secret"}`))
	bp := bs.NewPlatform("project")
	rc := &bridgeReplyCtx{Platform: "portal", SessionKey: "s", ReplyCtx: "llm-1"}
	if err := bp.ReportTurnFailure(context.Background(), rc, TurnFailure{Code: TurnSuspendedCode, Message: "restarting"}); err != nil {
		t.Fatalf("the suspension must be held: %v", err)
	}
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume"}})
	var ack, suspended map[string]any
	mustReadJSON(t, conn, &ack)
	mustReadJSON(t, conn, &suspended)
	if _, carried := suspended["delivery"]; carried || suspended["code"] != TurnSuspendedCode {
		t.Fatalf("flushed suspension = %v, want it without the delivery", suspended)
	}
}

// Regression (review): a turn stopped after it was kept could still be handed
// back and run again on the next process.
func TestTurnHandBack_StoppedTurnIsNotHandedBack(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume", "turn_handback"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	bs.handBack.keep("portal", "llm-1", []byte(`{"type":"message","reply_ctx":"llm-1"}`))
	mustWriteJSON(t, conn, map[string]any{"type": "card_action", "session_key": "s", "action": "act:/stop", "reply_ctx": "llm-1"})
	waitHandBack(t, bs, 0)
}

// Regression (review): a nil runtime in a kept delivery made a credential
// renewal write into a nil map and crash the process.
func TestTurnHandBack_RenewalOfADeliveryWithoutRuntime(t *testing.T) {
	h := newTurnHandBack()
	h.keep("p", "a", []byte(`{"type":"message","runtime":null}`))
	h.refreshRuntime("p", "a", json.RawMessage(`{"image_capability_token":"t"}`))
	if !strings.Contains(string(h.delivery("p", "a")), `"t"`) {
		t.Fatal("renewed credentials must be kept")
	}
}

// A turn an engine took is kept on receipt; a second resumed copy of a turn that
// already runs here (two overlapping control-plane instances) is dropped.
func TestTurnHandBack_KeptOnReceiptAndDuplicateResumeDropped(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume", "turn_handback"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)

	resumed := map[string]any{"attempt": 2}
	mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "llm-1", "reply_ctx": "llm-1", "session_key": "portal:s",
		"user_id": "7", "content": "first copy", "runtime": map[string]any{"resume": resumed}})
	waitHandBack(t, bs, 1)
	mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "llm-1", "reply_ctx": "llm-1", "session_key": "portal:s",
		"user_id": "7", "content": "second copy", "runtime": map[string]any{"resume": resumed}})
	time.Sleep(200 * time.Millisecond)
	if got := string(bs.handBack.delivery("portal", "llm-1")); !strings.Contains(got, "first copy") {
		t.Fatalf("kept delivery = %s, want the first copy", got)
	}
}
