package core

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// resumingPlatform is an adapter that takes cut turns back for re-delivery.
type resumingPlatform struct{ shutdownCapturePlatform }

func (p *resumingPlatform) SupportsTurnResume(any) bool { return true }

// resumeOn runs the engine's two steps: the thread recorded before the agent
// starts, then the thread the agent actually opened.
func resumeOn(session *Session, msg *Message, liveThread string) bool {
	return prepareResumedTurn(msg, resumableThread(session, msg), liveThread)
}

func TestPrepareResumedTurn_ContinuesOnlyATurnTheThreadAccepted(t *testing.T) {
	session := &Session{AgentSessionID: "thread-1"}
	session.MarkSubmittedTurn("cmsg-2")

	fresh := &Message{MessageID: "cmsg-2", Content: "write the plan"}
	if resumeOn(session, fresh, "thread-1") || fresh.Content != "write the plan" {
		t.Fatalf("a first delivery must run as delivered, got %q", fresh.Content)
	}

	resumed := &Message{MessageID: "cmsg-2", Content: "write the plan", Images: []ImageAttachment{{FileName: "a.png"}},
		Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}
	if !resumeOn(session, resumed, "thread-1") {
		t.Fatal("a resumed delivery of the accepted turn must continue the thread")
	}
	if resumed.Content != turnContinuationPrompt || resumed.Images != nil {
		t.Fatalf("continuation must replace the prompt and its attachments, got %q, %d images", resumed.Content, len(resumed.Images))
	}

	neverReached := &Message{MessageID: "cmsg-3", Content: "next request", Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}
	if resumeOn(session, neverReached, "thread-1") || neverReached.Content != "next request" {
		t.Fatal("a turn the thread never accepted must send its prompt again")
	}

	noThread := &Session{}
	noThread.MarkSubmittedTurn("cmsg-2")
	again := &Message{MessageID: "cmsg-2", Content: "write the plan", Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}
	if resumeOn(noThread, again, "") {
		t.Fatal("without a thread there is nothing to continue")
	}
}

// Regression: the agent could not reopen the recorded thread (stale id, or a
// changed tool profile) and started a fresh one, which never saw the prompt.
// Sending it only the continuation notice would lose the person's request.
func TestPrepareResumedTurn_FreshThreadGetsTheOriginalPrompt(t *testing.T) {
	session := &Session{AgentSessionID: "thread-1"}
	session.MarkSubmittedTurn("cmsg-2")
	msg := &Message{MessageID: "cmsg-2", Content: "write the plan", Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}
	if resumeOn(session, msg, "thread-fresh") || msg.Content != "write the plan" {
		t.Fatalf("a fresh thread must receive the original prompt, got %q", msg.Content)
	}
}

func TestPrepareResumedTurn_SealedSessionTrustsOnlyItsSealedCopy(t *testing.T) {
	session := &Session{AgentSessionID: "thread-1"}
	session.MarkSubmittedTurn("llm-round-2")
	msg := func() *Message {
		return &Message{MessageID: "llm-round-2", Content: "material", Runtime: SessionRuntime{Sealed: true, Resume: &TurnResume{Attempt: 2}}}
	}
	// Submitted but not yet sealed: a crash left only the previous round's copy,
	// which does not hold this prompt, so the prompt goes again.
	if m := msg(); resumeOn(session, m, "thread-1") {
		t.Fatal("a sealed copy taken before the turn was submitted must not be continued")
	}
	session.RecordSealedTurn()
	if m := msg(); !resumeOn(session, m, "thread-1") || m.Content != turnContinuationPrompt {
		t.Fatal("a sealed copy that holds the turn must be continued")
	}
}

func TestSendTurnToAgent_MarksOnlyAcceptedPrompts(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	sessions := NewSessionManager(store)
	session := sessions.GetOrCreateActive("bridge:user")

	failing := &resumeTestAgentSession{err: errors.New("turn/start refused")}
	if err := sendTurnToAgent(failing, "codex", session, sessions, "cmsg-1", SessionRuntime{}, "hi", nil, nil); err == nil {
		t.Fatal("expected the send error")
	}
	if session.SubmittedTurn != "" {
		t.Fatalf("a refused prompt must not count as accepted, got %q", session.SubmittedTurn)
	}

	if err := sendTurnToAgent(&resumeTestAgentSession{}, "codex", session, sessions, "cmsg-1", SessionRuntime{}, "hi", nil, nil); err != nil {
		t.Fatal(err)
	}
	reloaded := NewSessionManager(store).GetOrCreateActive("bridge:user")
	if reloaded.SubmittedTurn != "cmsg-1" {
		t.Fatalf("the accepted turn must survive a restart, got %q", reloaded.SubmittedTurn)
	}
	// A new session's first turn: the thread it just opened is stored with the
	// turn, so a restart before the turn ends still continues that thread.
	if reloaded.GetAgentSessionID() != "stub-session" {
		t.Fatalf("the thread that accepted the turn must survive a restart, got %q", reloaded.GetAgentSessionID())
	}
	if !reloaded.continuesThread("cmsg-1", false) {
		t.Fatal("a first turn cut midway must continue its thread")
	}
}

func TestSendTurnToAgent_KeepsAThreadAlreadyStored(t *testing.T) {
	sessions := NewSessionManager(filepath.Join(t.TempDir(), "sessions.json"))
	session := sessions.GetOrCreateActive("bridge:user")
	session.SetAgentSessionID("thread-earlier", "codex")
	if err := sendTurnToAgent(&resumeTestAgentSession{}, "codex", session, sessions, "cmsg-2", SessionRuntime{}, "hi", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := session.GetAgentSessionID(); got != "thread-earlier" {
		t.Fatalf("a stored thread is replaced only by the end-of-turn bookkeeping, got %q", got)
	}
}

func TestDrainEngines_SuspendsCutTurnsForAnAdapterThatResumes(t *testing.T) {
	p := &resumingPlatform{}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	running := e.trackActiveTurn(p, "llm-method")
	defer running()
	paused := e.trackActiveTurn(p, "cmsg-asking")
	defer paused()
	e.interactiveStates["bridge:asking"] = &interactiveState{
		platform:        p,
		replyCtx:        "cmsg-asking",
		pending:         &pendingPermission{},
		pendingMessages: []queuedMessage{{platform: p, replyCtx: "cmsg-behind-question"}},
	}

	if n := DrainEngines(context.Background(), []*Engine{e}, 30*time.Millisecond, 10*time.Millisecond); n != 3 {
		t.Fatalf("reported %d turns, want 3", n)
	}
	failures := p.failed()
	if got := failures["llm-method"].Code; got != TurnSuspendedCode {
		t.Fatalf("running turn reported %q, want %q", got, TurnSuspendedCode)
	}
	for _, ctx := range []string{"cmsg-asking", "cmsg-behind-question"} {
		if got := failures[ctx].Code; got != TurnInterruptedByShutdown {
			t.Fatalf("%s reported %q: a question stays open across the restart", ctx, got)
		}
	}
}

func TestHandBackWhileDraining(t *testing.T) {
	p := &resumingPlatform{}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	msg := &Message{MessageID: "cmsg-new", ReplyCtx: "cmsg-new", Content: "hello"}
	if e.handBackWhileDraining(p, msg) {
		t.Fatal("a running process takes new turns")
	}
	e.draining.Store(true)
	if !e.handBackWhileDraining(p, msg) {
		t.Fatal("a draining process must hand new turns back")
	}
	if got := p.failed()["cmsg-new"].Code; got != TurnSuspendedCode {
		t.Fatalf("handed-back turn reported %q", got)
	}

	legacy := &shutdownCapturePlatform{}
	if e.handBackWhileDraining(legacy, &Message{MessageID: "cmsg-old", ReplyCtx: "cmsg-old"}) {
		t.Fatal("an adapter that cannot resume keeps its turns running while the process drains")
	}
}

func TestNormalizeSessionRuntime_DropsInvalidResume(t *testing.T) {
	if got := normalizeSessionRuntime(SessionRuntime{Resume: &TurnResume{Attempt: 1}}); got.Resume != nil {
		t.Fatal("attempt 1 is a first delivery, not a resumption")
	}
	if got := normalizeSessionRuntime(SessionRuntime{Resume: &TurnResume{Attempt: 2}}); got.Resume == nil {
		t.Fatal("attempt 2 is the first resumption")
	}
}

func TestBridgeRegisterAckAnnouncesTurnResume(t *testing.T) {
	_, wsURL := startTestBridge(t, "tok")
	conn := dialWS(t, wsURL, http.Header{"Authorization": []string{"Bearer tok"}})
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "resume-probe", "capabilities": []string{"text"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)
	caps, _ := ack["runtime_capabilities"].([]any)
	for _, c := range caps {
		if c == turnResumeRuntimeCapability {
			return
		}
	}
	t.Fatalf("register_ack runtime_capabilities = %v, missing %s", caps, turnResumeRuntimeCapability)
}

func TestBridgeOutbox_HoldsTurnResultsUntilTheAdapterReturns(t *testing.T) {
	bs, wsURL := startTestBridge(t, "tok")
	headers := http.Header{"Authorization": []string{"Bearer tok"}}
	departAdapter(bs, "portal", "turn_resume", "usage_receipt", "image", "token_stream")

	// The adapter that declared turn_resume went away: the control plane is restarting.
	if err := bs.sendToAdapter("portal", map[string]any{"type": "reply_stream", "reply_ctx": "cmsg-1", "full_text": "par", "done": false}); err == nil {
		t.Fatal("a partial stream is not worth holding")
	}
	if err := bs.sendToAdapter("portal", map[string]any{"type": "reply_stream", "reply_ctx": "cmsg-1", "full_text": "partial answer", "done": true}); err != nil {
		t.Fatalf("final reply must be held: %v", err)
	}
	bp := bs.NewPlatform("project")
	rc := &bridgeReplyCtx{Platform: "portal", SessionKey: "s", ReplyCtx: "cmsg-1"}
	if err := bp.ReportUsageReceipt(context.Background(), rc, map[string]any{"kind": "web_search"}); err != nil {
		t.Fatalf("usage receipt must be held: %v", err)
	}
	if err := bs.sendToAdapter("portal", map[string]any{"type": "typing_start", "reply_ctx": "cmsg-1"}); err == nil {
		t.Fatal("typing is not worth holding")
	}

	conn := dialWS(t, wsURL, headers)
	defer conn.Close()
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text", "turn_resume"}})
	var ack, first, second map[string]any
	mustReadJSON(t, conn, &ack)
	mustReadJSON(t, conn, &first)
	mustReadJSON(t, conn, &second)
	if first["type"] != "reply_stream" || first["full_text"] != "partial answer" || second["type"] != "usage_receipt" {
		t.Fatalf("held events arrived as %v then %v", first, second)
	}
	if left := bs.outbox.take("portal"); len(left) != 0 {
		t.Fatalf("delivered events must leave the outbox, %d left", len(left))
	}
}

// departAdapter records platform as an adapter that registered with caps and
// went away, as the bridge does when its connection ends.
func departAdapter(bs *BridgeServer, platform string, caps ...string) {
	declared := map[string]bool{"text": true}
	for _, c := range caps {
		declared[c] = true
	}
	bs.mu.Lock()
	bs.departed[platform] = &bridgeAdapter{platform: platform, capabilities: declared, server: bs}
	bs.mu.Unlock()
}

// Regression: the outbox held events for any adapter, so an adapter that never
// declared turn_resume lost the send errors its fallbacks rely on.
func TestBridgeOutbox_OnlyForAdaptersThatResume(t *testing.T) {
	bs, _ := startTestBridge(t, "")
	reply := map[string]any{"type": "reply", "reply_ctx": "cmsg-1", "content": "done"}
	if err := bs.sendToAdapter("legacy", reply); err == nil {
		t.Fatal("an adapter that never registered must still see the send fail")
	}
	departAdapter(bs, "legacy", "card")
	if err := bs.sendToAdapter("legacy", reply); err == nil {
		t.Fatal("an adapter without turn_resume must still see the send fail")
	}
	if held := bs.outbox.take("legacy"); len(held) != 0 {
		t.Fatalf("nothing may be held for it, got %d", len(held))
	}
}

// Regression: senders checked for a connected adapter before the outbox, so
// media, questions and usage receipts were dropped while the control plane
// was away. They now go by the departed adapter's capabilities.
func TestBridgeOutbox_SendersHoldWhileAway(t *testing.T) {
	bs, _ := startTestBridge(t, "")
	departAdapter(bs, "portal", "turn_resume", "image", "interactions")
	bp := bs.NewPlatform("project")
	rc := &bridgeReplyCtx{Platform: "portal", SessionKey: "s", ReplyCtx: "cmsg-1"}
	if err := bp.SendImage(context.Background(), rc, ImageAttachment{FileName: "a.png", MimeType: "image/png", Data: []byte("x")}); err != nil {
		t.Fatalf("image must be held: %v", err)
	}
	if !bp.SupportsTurnResume(rc) {
		t.Fatal("a cut turn of a departed resuming adapter must still be suspended, not failed")
	}
	held := bs.outbox.take("portal")
	if len(held) != 1 || held[0]["type"] != "image" {
		t.Fatalf("held %v", held)
	}
}

// Regression: live events written while held ones were being flushed could
// reach the adapter before them.
func TestBridgeOutbox_LiveEventsQueueBehindTheFlush(t *testing.T) {
	o := newBridgeOutbox()
	o.keep("portal", map[string]any{"type": "reply", "n": 1})
	o.beginFlush("portal")
	if !o.keepBehindFlush("portal", map[string]any{"type": "reply", "n": 2}) {
		t.Fatal("a kept event must queue behind an unfinished flush")
	}
	first := o.takeItems("portal")
	if len(first) != 2 || first[0].payload["n"] != 1 || first[1].payload["n"] != 2 {
		t.Fatalf("order lost: %v", first)
	}
	if rest := o.takeItems("portal"); len(rest) != 0 {
		t.Fatalf("nothing more was held, got %d", len(rest))
	}
	if o.keepBehindFlush("portal", map[string]any{"type": "reply", "n": 3}) {
		t.Fatal("once the outbox is empty the flush is over and events go live")
	}
	// The adapter left mid-flush: what was not written goes back in front, with its age.
	o.beginFlush("portal")
	o.keep("portal", map[string]any{"type": "reply", "n": 4})
	o.putBack("portal", first[1:])
	if o.keepBehindFlush("portal", map[string]any{"type": "reply", "n": 5}) {
		t.Fatal("a failed flush must end")
	}
	rest := o.take("portal")
	if len(rest) != 2 || rest[0]["n"] != 2 || rest[1]["n"] != 4 {
		t.Fatalf("put-back order wrong: %v", rest)
	}
}

func TestBridgeOutbox_Bounds(t *testing.T) {
	o := newBridgeOutbox()
	now := time.Unix(1000, 0)
	o.now = func() time.Time { return now }
	for i := 0; i < bridgeOutboxMaxItems+5; i++ {
		o.keep("portal", map[string]any{"type": "reply", "n": i})
	}
	held := o.take("portal")
	if len(held) != bridgeOutboxMaxItems || held[0]["n"] != 5 {
		t.Fatalf("outbox kept %d items starting at %v; the oldest must go first", len(held), held[0]["n"])
	}

	o.keep("portal", map[string]any{"type": "reply", "n": "old"})
	now = now.Add(bridgeOutboxMaxAge + time.Second)
	o.keep("portal", map[string]any{"type": "reply", "n": "new"})
	held = o.take("portal")
	if len(held) != 1 || held[0]["n"] != "new" {
		t.Fatalf("expired events must be dropped, got %v", held)
	}
}

type resumeTestAgentSession struct {
	stubAgentSession
	err error
}

func (s *resumeTestAgentSession) Send(string, []ImageAttachment, []FileAttachment) error {
	return s.err
}

func TestResumesFromSealedCopy_FirstRoundCutWithItsThread(t *testing.T) {
	dir := t.TempDir()
	sealed := filepath.Join(dir, "conv.sealed")
	store := filepath.Join(dir, "store.json")
	resumed := &Message{SessionKey: "bridge:method", Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}

	if resumesFromSealedCopy(resumed, sealed, store) {
		t.Fatal("no sealed copy: the turn starts anew")
	}
	if err := os.WriteFile(sealed, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resumesFromSealedCopy(resumed, sealed, store) {
		t.Fatal("a copy without a recorded thread cannot be continued")
	}
	sessions := NewSessionManager(store)
	sessions.GetOrCreateActive("bridge:method").SetAgentSessionID("thread-1", "codex")
	sessions.Save()
	if !resumesFromSealedCopy(resumed, sealed, store) {
		t.Fatal("a cut first round with its sealed thread must be resumed from the copy")
	}
	if resumesFromSealedCopy(&Message{SessionKey: "bridge:method"}, sealed, store) {
		t.Fatal("only a resumed delivery may reuse the copy of a first round")
	}
}

func TestDrainEngines_HandsBackNewTurnsOnlyDuringAShortDrain(t *testing.T) {
	long := NewEngine("test", &stubAgent{}, []Platform{&resumingPlatform{}}, "", LangEnglish)
	DrainEngines(context.Background(), []*Engine{long}, 10*time.Minute, time.Millisecond)
	if long.draining.Load() {
		t.Fatal("a long drain replaces the process late: new turns must keep running")
	}
	short := NewEngine("test", &stubAgent{}, []Platform{&resumingPlatform{}}, "", LangEnglish)
	DrainEngines(context.Background(), []*Engine{short}, 30*time.Second, time.Millisecond)
	if !short.draining.Load() {
		t.Fatal("a short drain hands new turns to the next process")
	}
}

// Regression: a resumed delivery that queued behind another turn was sent with
// its original prompt, so the thread received the request twice.
func TestContinueQueuedResume(t *testing.T) {
	session := &Session{AgentSessionID: "stub-session"}
	session.MarkSubmittedTurn("cmsg-2")
	resumed := &Message{MessageID: "cmsg-2", Content: "write the plan", Images: []ImageAttachment{{FileName: "a.png"}},
		Runtime: SessionRuntime{Resume: &TurnResume{Attempt: 2}}}
	q := queuedMessage{messageID: "cmsg-2", content: resumed.Content, images: resumed.Images, message: resumed}
	if !continueQueuedResume(session, &stubAgentSession{}, &q) || q.content != turnContinuationPrompt || q.images != nil {
		t.Fatalf("queued resumption must continue the thread, got %q", q.content)
	}
	plain := &Message{MessageID: "cmsg-3", Content: "next"}
	q2 := queuedMessage{messageID: "cmsg-3", content: "next", message: plain}
	if continueQueuedResume(session, &stubAgentSession{}, &q2) || q2.content != "next" {
		t.Fatal("an ordinary queued message must be sent as is")
	}
}
