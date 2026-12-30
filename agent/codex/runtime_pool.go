package codex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// The operator assigns a memory budget after reserving resources for chat,
// the bridge and dedicated workers. No budget, no pool.
var researchWorkers = newRuntimePool(researchBudgetMB())

func researchBudgetMB() int {
	n, err := strconv.Atoi(os.Getenv("TOMAKO_RESEARCH_POOL_MB"))
	if err != nil || n < 128 || n > 65536 {
		return 0
	}
	return n
}

type runtimePool struct {
	mu      sync.Mutex
	workers map[*runtimeWorker]struct{}
	window  researchWindow
	changed chan struct{}
	// Cap queued callers, including those joining initialization.
	waiting    chan struct{}
	retryAfter time.Time
	budgetMB   int
	idle       time.Duration
}

func newRuntimePool(mb int) *runtimePool {
	return &runtimePool{
		workers: make(map[*runtimeWorker]struct{}), changed: make(chan struct{}),
		budgetMB: mb, waiting: make(chan struct{}, 32), idle: time.Minute,
	}
}

type runtimeWorker struct {
	pool      *runtimePool
	plan      *runtimePlan
	ctx       context.Context
	stop      context.CancelFunc
	ready     chan struct{}
	transport *runtimeTransport // immutable after ready
	startErr  error
	// under pool.mu
	active, uses int
	idle         *time.Timer
	draining     bool
}

const (
	maxWorkers           = 2
	maxWorkerThreads     = 16
	maxConcurrentThreads = 2
	maxPoolWait          = 20 * time.Second
)

func (p *runtimePool) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// The worker lifetime is independent of the first requester. Waiting for a
// compatible worker never holds a startup slot or a per-Agent configuration lock.
func (p *runtimePool) acquire(ctx context.Context, plan *runtimePlan) (*runtimeWorker, error) {
	if p.budgetMB == 0 {
		return nil, errors.New("codex: research capacity not configured")
	}
	select {
	case p.waiting <- struct{}{}:
		defer func() { <-p.waiting }()
	default:
		return nil, errors.New("codex: research queue full")
	}
	ctx, cancel := context.WithTimeout(ctx, maxPoolWait)
	defer cancel()
	since := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		worker, mode := p.reserve(plan)
		changed := p.changed
		p.mu.Unlock()
		if mode == "backoff" {
			return nil, errors.New("codex: research startup cooling down")
		}
		if worker == nil {
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if mode == "cold" {
			go worker.run()
		}
		select {
		case <-ctx.Done():
			worker.release(false)
			return nil, ctx.Err()
		case <-worker.ready:
			if worker.startErr != nil {
				worker.release(true)
				return nil, worker.startErr
			}
			if ctx.Err() != nil || worker.ctx.Err() != nil {
				worker.release(false)
				return nil, errors.New("codex: runtime stopped during startup")
			}
			if !plan.current() {
				worker.release(true)
				return nil, errors.New("codex: research configuration changed during startup")
			}
			slog.Info("codex research worker acquired", "mode", mode, "wait", time.Since(since))
			return worker, nil
		}
	}
}

func (p *runtimePool) reserve(plan *runtimePlan) (*runtimeWorker, string) {
	var idle *runtimeWorker
	for w := range p.workers {
		if w.draining || w.ctx.Err() != nil {
			continue
		}
		if w.plan.compatible(plan) && w.active < maxConcurrentThreads && w.uses < maxWorkerThreads {
			if w.idle != nil {
				w.idle.Stop()
				w.idle = nil
			}
			w.active++
			w.uses++
			select {
			case <-w.ready:
				return w, "warm"
			default:
				return w, "joined"
			}
		}
		if w.active == 0 {
			idle = w
		}
	}
	if time.Now().Before(p.retryAfter) {
		return nil, "backoff"
	}
	if len(p.workers) >= maxWorkers {
		if idle != nil {
			idle.draining = true
			idle.stop()
		}
		return nil, ""
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &runtimeWorker{ctx: ctx, stop: cancel, ready: make(chan struct{}), plan: plan, pool: p, active: 1, uses: 1}
	p.workers[w] = struct{}{}
	return w, "cold"
}

func (w *runtimeWorker) run() {
	defer func() {
		w.stop()
		w.pool.mu.Lock()
		delete(w.pool.workers, w)
		if w.idle != nil {
			w.idle.Stop()
		}
		w.pool.signal()
		w.pool.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(w.ctx, maxPoolWait)
	release, err := core.AcquireThreadStartup(ctx, "background")
	if err == nil {
		if !w.plan.current() {
			err = errors.New("codex: research configuration changed before launch")
		} else {
			w.transport, err = startRuntimeTransport(ctx, w.ctx, w.plan)
		}
		release()
	}
	cancel()
	if err != nil && w.ctx.Err() == nil {
		w.pool.mu.Lock()
		w.pool.retryAfter = time.Now().Add(time.Second)
		w.pool.mu.Unlock()
	}
	w.startErr = err
	close(w.ready)
	if err != nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.transport.done:
			w.pool.mu.Lock()
			active, opened := w.active, w.uses
			if w.ctx.Err() == nil {
				w.pool.retryAfter = time.Now().Add(time.Second)
			}
			w.pool.mu.Unlock()
			slog.Info("codex research worker exited", "active", active, "reserved_threads", opened, "discarded_frames", w.transport.discarded.Load())
			return
		case <-ticker.C:
			mb, ok := workerRSS(w.transport.pid)
			w.checkMemory(mb, ok)
		}
	}
}

func (w *runtimeWorker) checkMemory(mb int, ok bool) {
	if ok && mb <= w.pool.budgetMB/maxWorkers {
		return
	}
	p := w.pool
	p.mu.Lock()
	if w.draining {
		p.mu.Unlock()
		return
	}
	w.draining = true
	if w.active == 0 {
		w.stop()
	}
	p.signal()
	p.mu.Unlock()
	slog.Info("codex research worker draining", "rss_available", ok, "rss_mb", mb)
}

func workerRSS(pid int) (int, bool) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(stat))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.Atoi(fields[1])
	return pages * os.Getpagesize() / (1 << 20), err == nil && pages > 0
}

func (w *runtimeWorker) release(drain bool) {
	p := w.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	w.active--
	w.draining = w.draining || drain || w.uses >= maxWorkerThreads
	if w.active == 0 {
		select {
		case <-w.ready:
		default:
			w.draining = true
		}
		if w.draining || w.ctx.Err() != nil {
			w.stop()
		} else {
			// An old timer that already fired must not evict a newly idle worker.
			var timer *time.Timer
			timer = time.AfterFunc(p.idle, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if w.active == 0 && w.idle == timer {
					w.stop()
				}
			})
			w.idle = timer
		}
	}
	p.signal()
}

func (p *runtimePool) drain(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for w := range p.workers {
		if w.plan.dir == dir {
			w.draining = true
			if w.active == 0 {
				w.stop()
			}
		}
	}
}
