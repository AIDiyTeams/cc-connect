package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// The child deliberately sends completion before acknowledging turn/start.
// This uses the real stdio framing with no user home, network or model calls.
func TestResearchWorkerProcess(t *testing.T) {
	if os.Getenv("RESEARCH_FIXTURE") != "1" {
		return
	}
	defer os.Exit(0)
	dec, enc := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	count := 0
	for {
		var f runtimeFrame
		if dec.Decode(&f) != nil {
			return
		}
		var params struct {
			Thread string `json:"threadId"`
		}
		_ = json.Unmarshal(f.Params, &params)
		thread := params.Thread
		turn := "turn-" + thread
		result := map[string]any{}
		switch f.Method {
		case "initialize":
			if os.Getenv("INIT_FAIL") != "" {
				return
			}
		case "initialized":
			continue
		case "thread/start":
			if os.Getenv("THREAD_FAIL") != "" {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": f.ID, "error": map[string]any{"code": -32000, "message": "synthetic failure"}})
				continue
			}
			count++
			if strings.Contains(string(f.Params), "TOMAKO_TASK_ENV_FILE") {
				return
			}
			result["thread"] = map[string]string{"id": fmt.Sprintf("thread-%d", count)}
		case "turn/start":
			result["turn"] = map[string]string{"id": turn}
			emit := func(method string, body map[string]any) {
				body["threadId"] = thread
				_ = enc.Encode(map[string]any{"method": method, "params": body})
			}
			emit("item/completed", map[string]any{"turnId": "stale", "item": map[string]any{"type": "agentMessage", "id": "old", "text": "wrong", "phase": "final_answer"}})
			emit("thread/tokenUsage/updated", map[string]any{"turnId": turn, "tokenUsage": map[string]any{
				"last": map[string]any{"inputTokens": int(thread[len(thread)-1] - '0')}, "modelContextWindow": 8192}})
			if os.Getenv("HOLD") == "" {
				emit("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"type": "agentMessage", "id": "item", "text": "reply-" + thread, "phase": "final_answer"}})
				emit("turn/completed", map[string]any{"turn": map[string]string{"id": turn, "status": "completed"}})
			}
		case "turn/interrupt":
		case "thread/unsubscribe":
			result["status"] = "unsubscribed"
		default:
			return
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": f.ID, "result": result})
	}
}

func researchFixture(t *testing.T, extra ...string) (*runtimePool, *runtimePlan) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	session := researchWorkspace(t, binary)
	plan, why := session.researchPlan(session.runtime)
	if plan == nil {
		t.Fatal(why)
	}
	dir := plan.dir
	plan.args = []string{"-test.run=^TestResearchWorkerProcess$", "--"}
	plan.env = append([]string{"RESEARCH_FIXTURE=1", "GORACE=atexit_sleep_ms=0"}, extra...)
	pool := newRuntimePool(512)
	t.Cleanup(func() {
		pool.drain(dir)
		deadline := time.After(5 * time.Second)
		for {
			pool.mu.Lock()
			n, changed := len(pool.workers), pool.changed
			pool.mu.Unlock()
			if n == 0 {
				return
			}
			select {
			case <-deadline:
				t.Fatalf("leaked %d research workers", n)
			case <-changed:
			}
		}
	})
	return pool, plan
}

func researchRuntime(task string) core.SessionRuntime {
	return core.SessionRuntime{ToolProfile: core.ToolProfilePublicResearch, WorkspaceID: "tenant", BrandID: "brand", UserID: "user",
		GatewayModel: "tomako/deepseek-v4-flash", RoutePolicyID: "policy", RoutePolicyVersion: 1, RouteGrant: "grant-" + task,
		TaskID: task, ChatSessionID: "chat-" + task, DeveloperInstructions: "synthetic", SchedulingClass: "background",
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"tomako_daily_brief":{"type":"object"}},"required":["tomako_daily_brief"],"additionalProperties":false}`)}
}

func researchSession(t *testing.T, p *runtimePool, plan *runtimePlan, task string) *appServerSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	r := researchRuntime(task)
	s := &appServerSession{lease: newThreadLease(p, plan), ctx: ctx, cancel: cancel, runtime: r, model: r.GatewayModel, modelCatalogKind: modelCatalogFor(r),
		events: make(chan core.Event, 128), workDir: plan.dir, permissionsProfile: "brand"}
	t.Cleanup(func() { _ = s.Close() })
	s.alive.Store(true)
	return s
}

func TestRuntimePoolConcurrentAndWarm(t *testing.T) {
	p, plan := researchFixture(t)
	a, b := researchSession(t, p, plan, "one"), researchSession(t, p, plan, "two")
	if !a.SupportsSessionRuntime(a.runtime) || a.SupportsSessionRuntime(b.runtime) {
		t.Fatal("lease scope")
	}
	done := make(chan error, 2)
	for _, s := range []*appServerSession{a, b} {
		go func() { done <- s.Send("synthetic", nil, nil) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	w := a.lease.worker
	if w != b.lease.worker || a.CurrentSessionID() == b.CurrentSessionID() {
		t.Fatal("expected two distinct threads in one process")
	}
	check := func(s *appServerSession) {
		t.Helper()
		answer, _ := waitForResult(t, s)
		if u := s.GetContextUsage(); u == nil || fmt.Sprintf("thread-%d", u.InputTokens) != s.CurrentSessionID() {
			t.Fatal("cross-thread token report")
		}
		if answer != "reply-"+s.CurrentSessionID() {
			t.Fatalf("cross-thread answer %q", answer)
		}
		_ = s.Close()
	}
	check(a)
	check(b)
	c := researchSession(t, p, plan, "three")
	if err := c.Send("warm", nil, nil); err != nil {
		t.Fatal(err)
	}
	if c.lease.worker != w || c.CurrentSessionID() != "thread-3" {
		t.Fatal("missed warm process")
	}
	check(c)
	if w.transport.discarded.Load() != 3 {
		t.Fatal("late events not counted")
	}
}

func TestRuntimePoolCrashResolvesAllLeases(t *testing.T) {
	p, plan := researchFixture(t, "HOLD=1")
	a, b := researchSession(t, p, plan, "one"), researchSession(t, p, plan, "two")
	for _, s := range []*appServerSession{a, b} {
		if err := s.Send("hold", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.lease.request(a.ctx, "turn/interrupt", map[string]any{"threadId": b.CurrentSessionID(), "turnId": b.currentTurn}, nil); err == nil {
		t.Fatal("interrupt crossed threads")
	}
	if err := a.Send("overlap", nil, nil); err == nil {
		t.Fatal("overlapping turn accepted")
	}
	a.lease.worker.transport.stop()
	for _, s := range []*appServerSession{a, b} {
		for {
			select {
			case <-time.After(3 * time.Second):
				t.Fatal("no error after process exit")
			case ev := <-s.events:
				if ev.Type != core.EventError {
					continue
				}
			}
			break
		}
	}
}

func TestRuntimePoolAdmissionAndDrain(t *testing.T) {
	p, plan := researchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var workers []*runtimeWorker
	for range maxWorkers * maxConcurrentThreads {
		w, err := p.acquire(ctx, plan)
		if err != nil {
			t.Fatal(err)
		}
		workers = append(workers, w)
		defer w.release(false)
	}
	if workers[0] != workers[1] || workers[1] == workers[2] {
		t.Fatal("invalid packing")
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := p.acquire(short, plan); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("capacity limit: %v", err)
	}
	p.drain(plan.dir)
	for _, w := range workers {
		if !w.draining || w.ctx.Err() != nil {
			t.Fatal("draining interrupted an active lease")
		}
	}
}

func TestRuntimePoolFailedStart(t *testing.T) {
	p, plan := researchFixture(t, "INIT_FAIL=1")
	if _, err := p.acquire(context.Background(), plan); err == nil {
		t.Fatal("failed startup accepted")
	}
	if _, err := p.acquire(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "cooling") {
		t.Fatalf("missing retry backoff: %v", err)
	}
}

func TestRuntimePoolIdleExpiry(t *testing.T) {
	p, plan := researchFixture(t)
	p.idle = 10 * time.Millisecond
	w, err := p.acquire(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	w.release(false)
	select {
	case <-w.transport.done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle worker remained live")
	}
}

func TestThreadLeaseUnownedAndSlowConsumer(t *testing.T) {
	slow, other := newThreadLease(nil, nil), newThreadLease(nil, nil)
	tr := &runtimeTransport{threads: map[string]*threadLease{"slow": slow, "other": other}, writes: make(chan []byte, 1)}
	slow.turn, other.turn = &leaseTurn{id: "x"}, &leaseTurn{id: "y"}
	tr.route(runtimeFrame{ID: json.RawMessage("1"), Method: "item/tool/call", Params: json.RawMessage(`{"threadId":"alien","turnId":"x"}`)})
	if len(tr.writes) != 1 || !strings.Contains(string(<-tr.writes), "error") {
		t.Fatal("unbound reverse request accepted")
	}
	for i := 0; i <= cap(slow.events); i++ {
		tr.route(runtimeFrame{Method: "item/completed", Params: json.RawMessage(`{"threadId":"slow","turnId":"x"}`)})
	}
	tr.route(runtimeFrame{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"other","turn":{"id":"y"}}`)})
	select {
	case <-slow.failed:
	default:
		t.Fatal("queue overflow hidden")
	}
	if len(other.events) != 1 {
		t.Fatal("slow consumer blocked another thread")
	}
}

func TestRuntimePoolRejectsStaleWarmPlan(t *testing.T) {
	p, plan := researchFixture(t)
	w, err := p.acquire(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	w.release(false)
	if err := os.WriteFile(filepath.Join(plan.dir, ".codex", "config.toml"), []byte("default_permissions=\"other\""), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.acquire(t.Context(), plan); err == nil {
		t.Fatal("accepted changed provider or permissions")
	}
}

func TestRuntimePoolCancellationOnlyDrainsAfterSibling(t *testing.T) {
	p, plan := researchFixture(t, "HOLD=1")
	a, b := researchSession(t, p, plan, "one"), researchSession(t, p, plan, "two")
	for _, s := range []*appServerSession{a, b} {
		if err := s.Send("synthetic", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	w := a.lease.worker
	_ = a.Close()
	_ = a.Close()
	p.mu.Lock()
	active, draining := w.active, w.draining
	p.mu.Unlock()
	if active != 1 || !draining || !b.Alive() {
		t.Fatal("closing one thread lost its sibling")
	}
	if err := b.Interrupt(b.ctx); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	select {
	case <-w.transport.done:
	case <-time.After(3 * time.Second):
		t.Fatal("abandoned worker")
	}
}

func TestRuntimePoolEligibilityWindow(t *testing.T) {
	var w researchWindow
	now := time.Now()
	a, b := [32]byte{1}, [32]byte{2}
	if w.observe(a, now) || w.observe(b, now) || !w.observe(a, now.Add(time.Second)) || w.observe(a, now.Add(61*time.Second)) {
		t.Fatal("unexpected cross-scope or stale observation")
	}
}

func TestRuntimePoolResourceLimits(t *testing.T) {
	for _, name := range []string{"rss", "unreadable", "threads"} {
		t.Run(name, func(t *testing.T) {
			p, plan := researchFixture(t)
			w, err := p.acquire(t.Context(), plan)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "rss":
				w.checkMemory(p.budgetMB/maxWorkers+1, true)
			case "unreadable":
				w.checkMemory(0, false)
			case "threads":
				for i := 1; i < maxWorkerThreads; i++ {
					w.release(false)
					next, err := p.acquire(t.Context(), plan)
					if err != nil || next != w {
						t.Fatal("premature eviction", err)
					}
				}
			}
			if w.ctx.Err() != nil {
				t.Fatal("active thread interrupted")
			}
			w.release(false)
			select {
			case <-w.transport.done:
			case <-time.After(3 * time.Second):
				t.Fatal("over-budget worker stayed resident")
			}
		})
	}
}

func TestRuntimePoolThreadFailureReleasesWithoutReceipt(t *testing.T) {
	p, plan := researchFixture(t, "THREAD_FAIL=1")
	s := researchSession(t, p, plan, "one")
	if err := s.Send("synthetic", nil, nil); err == nil || s.Alive() {
		t.Fatal("failed thread retained a live lease")
	}
	select {
	case <-s.lease.worker.transport.done:
	case <-time.After(3 * time.Second):
		t.Fatal("failed startup held capacity without a receipt")
	}
}

func TestResearchLeasePinsPerTaskLimitsAndTools(t *testing.T) {
	pool, plan := researchFixture(t)
	a := researchSession(t, pool, plan, "first")
	b := researchSession(t, pool, plan, "second")
	a.runtime.ResearchLimits = &core.ResearchLimits{Searches: 1, Reads: 1}
	b.runtime.ResearchLimits = &core.ResearchLimits{Searches: 2, Reads: 1}
	for _, s := range []*appServerSession{a, b} {
		params := s.threadRequestParams()
		cfg := params["config"].(map[string]any)
		if cfg["include_permissions_instructions"] != false || cfg["features.shell_tool"] != false ||
			cfg["project_doc_max_bytes"] != 0 || params["instructionSources"] == nil || params["environments"] == nil {
			t.Fatal("shared research thread inherited workspace tools or instructions")
		}
		r := s.runtime
		limits := *r.ResearchLimits
		r.ResearchLimits = &limits
		if !s.SupportsSessionRuntime(r) {
			t.Fatal("equivalent budget rejected")
		}
		limits.Reads++
		if s.SupportsSessionRuntime(r) || s.SetSessionRuntime(r) == nil {
			t.Fatal("changed budget accepted")
		}
		r.ResearchLimits = nil
		if s.SupportsSessionRuntime(r) {
			t.Fatal("removed budget accepted")
		}
	}
	if a.takeResearchSearch() != nil || a.takeResearchSearch() == nil ||
		b.takeResearchSearch() != nil || b.takeResearchSearch() != nil || b.takeResearchSearch() == nil {
		t.Fatal("search counters crossed task boundaries")
	}
}
