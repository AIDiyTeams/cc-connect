package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// Each process generation owns a single ordered writer, reader and RPC ID
// space. It knows nothing about the grants or output of a conversation.
type runtimeTransport struct {
	pid       int
	done      chan struct{}
	stop      context.CancelFunc
	writes    chan []byte
	next      atomic.Int64
	discarded atomic.Int64
	mu        sync.Mutex
	pending   map[int64]chan rpcResponseEnvelope
	threads   map[string]*threadLease
}

func startRuntimeTransport(start, lifetime context.Context, plan *runtimePlan) (*runtimeTransport, error) {
	dir, err := os.MkdirTemp(filepath.Join(plan.dir, ".tmp"), "research-")
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			os.RemoveAll(dir)
		}
	}()
	catalog := filepath.Join(dir, "models.json")
	if err := os.WriteFile(catalog, plan.catalog, 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(lifetime)
	args := append(append([]string(nil), plan.args...), "-c", fmt.Sprintf("model_catalog_json=%q", catalog))
	cmd := exec.CommandContext(ctx, plan.binary, args...)
	cmd.Env = append(append([]string(nil), plan.env...), "TMPDIR="+dir, "HOME="+dir)
	cmd.Dir = plan.dir
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	started = true
	t := &runtimeTransport{pid: cmd.Process.Pid, stop: cancel, done: make(chan struct{}), writes: make(chan []byte, 64),
		pending: make(map[int64]chan rpcResponseEnvelope), threads: make(map[string]*threadLease)}
	go func() {
		defer in.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-t.writes:
				if _, err := in.Write(b); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	// A launcher or descendant may keep stdout open after cancellation.
	closeReader := context.AfterFunc(ctx, func() { _ = out.Close() })
	go func() {
		defer closeReader()
		t.read(out)
		cancel()
		_ = cmd.Wait()
		os.RemoveAll(dir)
		close(t.done)
	}()
	var resp initResponse
	if err := t.call(start, "initialize", initializeParams(), &resp); err != nil {
		cancel()
		return nil, fmt.Errorf("codex research initialize: %w", err)
	}
	if err := t.send(map[string]any{"jsonrpc": "2.0", "method": "initialized"}); err != nil {
		cancel()
		return nil, err
	}
	return t, nil
}

func (t *runtimeTransport) send(frame any) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	select {
	case <-t.done:
		return io.EOF
	case t.writes <- append(b, '\n'):
		return nil
	default:
		// A wedged writer cannot safely be used to report tool results.
		t.stop()
		return errors.New("codex research writer unavailable")
	}
}

func (t *runtimeTransport) call(ctx context.Context, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := t.next.Add(1)
	ch := make(chan rpcResponseEnvelope, 1)
	t.mu.Lock()
	t.pending[id] = ch
	t.mu.Unlock()
	defer func() { t.mu.Lock(); delete(t.pending, id); t.mu.Unlock() }()
	if err := t.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
		return io.EOF
	case response := <-ch:
		return decodeRPCResult(method, response, out)
	}
}

type runtimeFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (t *runtimeTransport) read(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 10<<20)
	for scanner.Scan() {
		var f runtimeFrame
		if json.Unmarshal(scanner.Bytes(), &f) != nil {
			return
		}
		if f.Method == "" {
			var id int64
			var resp rpcResponseEnvelope
			if json.Unmarshal(f.ID, &id) != nil || json.Unmarshal(scanner.Bytes(), &resp) != nil {
				return
			}
			t.mu.Lock()
			reply := t.pending[id]
			delete(t.pending, id)
			t.mu.Unlock()
			if reply != nil {
				reply <- resp
			} else {
				t.discarded.Add(1)
			}
			continue
		}
		t.route(f)
	}
}

func (t *runtimeTransport) reject(id json.RawMessage) {
	if len(id) > 0 {
		_ = t.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "request outside the active research turn"}})
	}
}

// Never broadcast a partial or unowned notification. A fresh thread has no
// active turn until thread/start has returned and the lease has been bound.
func (t *runtimeTransport) route(f runtimeFrame) {
	var scope struct {
		Thread string `json:"threadId"`
		TurnID string `json:"turnId"`
		Turn   struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(f.Params, &scope) != nil || scope.Thread == "" || (len(f.ID) > 0 && f.Method != "item/tool/call") {
		t.reject(f.ID)
		return
	}
	if scope.TurnID != "" && scope.Turn.ID != "" && scope.Turn.ID != scope.TurnID {
		t.discarded.Add(1)
		t.reject(f.ID)
		return
	}
	if scope.TurnID == "" {
		scope.TurnID = scope.Turn.ID
	}
	t.mu.Lock()
	lease := t.threads[scope.Thread]
	if lease != nil && scope.TurnID != "" && lease.turn != nil {
		select {
		case lease.events <- threadEvent{f, scope.TurnID, lease.turn}:
			t.mu.Unlock()
			return
		default:
			// Isolate a stalled consumer without delaying reads for other leases.
			lease.fail()
		}
	}
	t.mu.Unlock()
	t.discarded.Add(1)
	t.reject(f.ID)
}
