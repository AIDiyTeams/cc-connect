package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// A session holds exactly one lease. The process has no authority to choose
// its tools: only this Go session may answer the thread's dynamic tool calls.
type threadLease struct {
	sent   atomic.Bool
	plan   *runtimePlan
	pool   *runtimePool
	mu     sync.Mutex
	worker *runtimeWorker
	closed bool
	events chan threadEvent
	failed chan struct{}
	fail   func()
	// Under transport.mu once attached.
	thread string
	turn   *leaseTurn
	calls  map[string]*leaseTurn
}

type leaseTurn struct {
	ready chan struct{}
	id    string // published by closing ready after Send has initialized turn state
}

type threadEvent struct {
	frame runtimeFrame
	id    string
	turn  *leaseTurn
}

func newThreadLease(pool *runtimePool, plan *runtimePlan) *threadLease {
	l := &threadLease{calls: make(map[string]*leaseTurn), pool: pool, plan: plan, events: make(chan threadEvent, 64), failed: make(chan struct{})}
	l.fail = sync.OnceFunc(func() { close(l.failed) })
	return l
}

func (l *threadLease) open(ctx context.Context, s *appServerSession) error {
	w, err := l.pool.acquire(ctx, l.plan)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || ctx.Err() != nil || l.worker != nil {
		w.release(false)
		return errors.New("codex: research lease no longer available")
	}
	l.worker = w
	s.wg.Add(1)
	go l.consume(s, w.transport)
	return nil
}

func (l *threadLease) consume(s *appServerSession, t *runtimeTransport) {
	defer s.wg.Done()
	defer l.close()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.done:
			s.alive.Store(false)
			s.emitError(errors.New("codex: research process exited"))
			return
		case <-l.failed:
			s.alive.Store(false)
			s.emitError(errors.New("codex: research event queue full"))
			return
		case event := <-l.events:
			select {
			case <-s.ctx.Done():
				return
			case <-l.failed:
				continue
			case <-t.done:
				continue
			case <-event.turn.ready:
			}
			t.mu.Lock()
			owned := event.turn == l.turn && event.turn.id == event.id && t.threads[l.thread] == l
			if owned && len(event.frame.ID) > 0 {
				key := string(event.frame.ID)
				if l.calls[key] != nil || len(l.calls) >= cap(l.events) {
					owned = false
					l.fail()
				} else {
					l.calls[key] = event.turn
				}
			}
			if owned && event.frame.Method == "turn/completed" {
				l.turn = nil
			}
			t.mu.Unlock()
			if !owned {
				t.discarded.Add(1)
				t.reject(event.frame.ID)
				continue
			}
			if len(event.frame.ID) > 0 {
				s.handleDynamicToolCall(event.frame.ID, event.frame.Params)
			} else {
				s.handleNotification(event.frame.Method, event.frame.Params)
			}
		}
	}
}

func (l *threadLease) transport() *runtimeTransport {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.worker == nil {
		return nil
	}
	return l.worker.transport
}

// A tool response from a closed session must not enter a later generation.
func (l *threadLease) reply(v any) error {
	t := l.transport()
	if t == nil {
		return errors.New("codex: research session closed")
	}
	frame, _ := v.(map[string]any)
	id, _ := frame["id"].(json.RawMessage)
	t.mu.Lock()
	defer t.mu.Unlock()
	turn := l.calls[string(id)]
	delete(l.calls, string(id))
	if turn == nil || turn != l.turn || t.threads[l.thread] != l {
		return errors.New("codex: stale research tool reply")
	}
	return t.send(v)
}

func (l *threadLease) request(ctx context.Context, method string, params, out any) error {
	t := l.transport()
	if t == nil {
		return errors.New("codex: research process unavailable")
	}
	switch method {
	case "thread/start":
		result, ok := out.(*threadStartResponse)
		if !ok || result == nil {
			return errors.New("codex: invalid thread response target")
		}
		if err := t.call(ctx, method, params, result); err != nil {
			return err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.closed {
			return context.Canceled
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		id := result.Thread.ID
		if id == "" || l.thread != "" || t.threads[id] != nil {
			return errors.New("codex: invalid research thread assignment")
		}
		l.thread = id
		t.threads[id] = l
		return nil
	case "turn/start", "turn/interrupt":
		args, ok := params.(map[string]any)
		t.mu.Lock()
		if !ok || args["threadId"] != l.thread || t.threads[l.thread] != l {
			t.mu.Unlock()
			return errors.New("codex: thread is outside this lease")
		}
		if method == "turn/start" {
			if l.turn != nil {
				t.mu.Unlock()
				return errors.New("codex: research turn already active")
			}
			l.turn = &leaseTurn{ready: make(chan struct{})}
		} else if l.turn == nil || l.turn.id == "" || args["turnId"] != l.turn.id {
			t.mu.Unlock()
			return errors.New("codex: turn is outside this lease")
		}
		t.mu.Unlock()
		return t.call(ctx, method, params, out)
	default:
		return fmt.Errorf("codex: %s unavailable for this research lease", method)
	}
}

func (l *threadLease) activate(id string) {
	if l == nil {
		return
	}
	if t := l.transport(); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if l.turn != nil && id != "" && l.turn.id == "" && t.threads[l.thread] == l {
			l.turn.id = id
			close(l.turn.ready)
		}
	}
}

// Only a completed and successfully detached thread leaves a warm worker.
// A lease ending mid-turn is interrupted by ID and drains its generation.
func (l *threadLease) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	w := l.worker
	l.mu.Unlock()
	if w == nil {
		return
	}
	t := w.transport
	t.mu.Lock()
	thread := l.thread
	delete(t.threads, thread)
	drain := l.turn != nil || thread == "" || len(l.calls) != 0
	var turn string
	if l.turn != nil {
		turn = l.turn.id
	}
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if turn != "" {
		_ = t.call(ctx, "turn/interrupt", map[string]any{"threadId": thread, "turnId": turn}, nil)
	}
	if thread != "" {
		var result struct {
			Status string `json:"status"`
		}
		if err := t.call(ctx, "thread/unsubscribe", map[string]any{"threadId": thread}, &result); err != nil || result.Status != "unsubscribed" {
			drain = true
		}
	}
	w.release(drain)
}
