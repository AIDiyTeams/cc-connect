package core

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"
)

// One gate per bridge process. Both spawning and opening a deferred thread
// consume CPU. A running inference, a reply or a cancellation needs no slot.
var bridgeStarts = newStartupAdmission(runtime.GOMAXPROCS(0))

const (
	maxWaitingStarts = 128
	backgroundClass  = "background"
	deadlineClass    = "deadline"
)

var errStartupQueueFull = errors.New("agent startup queue full")

type startupAdmission struct {
	mu                           sync.Mutex
	capacity, active, background int
	// An Agent has mutable per-session environment and provider settings.
	// Only one caller may configure and publish it, regardless of priority.
	busy    map[any]bool
	waiting []*startupWaiter
}

type startupWaiter struct {
	key     any // nil for thread opens, which hold no shared agent settings
	class   string
	since   time.Time
	ready   chan struct{} // closed by dispatch under mu
	granted bool
}

func newStartupAdmission(cpus int) *startupAdmission {
	return &startupAdmission{capacity: max(1, min(6, cpus)), busy: make(map[any]bool)}
}

func startupKey(agent Agent) any {
	if agent == nil || !reflect.ValueOf(agent).Comparable() {
		return struct{}{}
	}
	return agent
}

// AcquireThreadStartup covers deferred thread/start or reload only. An eager
// resume already runs within the engine's process startup slot.
func AcquireThreadStartup(ctx context.Context, class string) (func(), error) {
	return bridgeStarts.acquire(ctx, nil, class)
}

func (a *startupAdmission) acquire(ctx context.Context, key any, class string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if class != backgroundClass && class != deadlineClass {
		class = "interactive"
	}
	w := &startupWaiter{key: key, class: class, since: time.Now(), ready: make(chan struct{})}
	a.mu.Lock()
	// Leave wait-list space for a person even during a background burst.
	if len(a.waiting) >= maxWaitingStarts || (class != "interactive" && len(a.waiting) >= maxWaitingStarts-a.capacity) {
		a.mu.Unlock()
		return nil, errStartupQueueFull
	}
	a.waiting = append(a.waiting, w)
	a.dispatch()
	a.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-w.ready:
	}
	if err := ctx.Err(); err != nil {
		a.remove(w)
		return nil, err
	}
	phase := "process"
	if key == nil {
		phase = "thread"
	}
	slog.Info("agent startup admitted", "phase", phase, "class", class, "wait", time.Since(w.since))
	return sync.OnceFunc(func() { a.remove(w) }), nil
}

func (a *startupAdmission) remove(w *startupWaiter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w.granted {
		a.active--
		if w.class != "interactive" {
			a.background--
		}
		delete(a.busy, w.key)
	} else {
		for i, pending := range a.waiting {
			if pending == w {
				a.dequeue(i)
				break
			}
		}
	}
	a.dispatch()
}

func (a *startupAdmission) dequeue(i int) *startupWaiter {
	w := a.waiting[i]
	a.waiting = slices.Delete(a.waiting, i, i+1)
	return w
}

// Prefer people, then time-sensitive work. A background request waiting a
// minute competes with time-sensitive work in FIFO order, never for the last
// interactive slot. Skip blocked Agents instead of occupying a slot to wait.
func (a *startupAdmission) dispatch() {
	for a.active < a.capacity {
		next, best := -1, 3
		for i, w := range a.waiting {
			if a.busy[w.key] {
				continue
			}
			rank := 0
			if w.class != "interactive" {
				if a.background >= max(1, a.capacity-1) {
					continue
				}
				rank = 1
				if w.class == backgroundClass && time.Since(w.since) < time.Minute {
					rank = 2
				}
			}
			if rank < best {
				next, best = i, rank
			}
			if best == 0 {
				break
			}
		}
		if next < 0 {
			return
		}
		w := a.dequeue(next)
		if w.key != nil {
			a.busy[w.key] = true
		}
		a.active++
		if w.class != "interactive" {
			a.background++
		}
		w.granted = true
		close(w.ready)
	}
}
