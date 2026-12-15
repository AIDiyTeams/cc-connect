package core

import "sync"

// turnRedeliveryDedupeCapability tells the control plane this process drops a
// turn delivered again under a reply_ctx it already received. Only then may a
// turn whose first delivery went unconfirmed (a connection that stopped
// forwarding) be sent again: either this process never read the first copy and
// runs the second, or it read it and drops the second. Never both.
const turnRedeliveryDedupeCapability = "turn_redelivery_dedupe_v1"

// receivedTurnsLimit bounds the memory of received turns. A repeat follows its
// first delivery within minutes, far fewer turns than this apart.
const receivedTurnsLimit = 4096

// receivedTurns remembers which turns this process received, per platform. It
// belongs to the process, not a connection: a repeat arrives on the next one.
type receivedTurns struct {
	mu    sync.Mutex
	seen  map[string]struct{}
	order []string
}

func newReceivedTurns() *receivedTurns {
	return &receivedTurns{seen: make(map[string]struct{})}
}

// repeated records the turn and reports whether it is a repeat this process
// already received. Only a delivery marked as a repeat is ever dropped, so an
// ordinary message that reuses a reply_ctx keeps its old behaviour.
func (r *receivedTurns) repeated(platform, replyCtx string, redelivery bool) bool {
	if r == nil || replyCtx == "" {
		return false
	}
	key := platform + "\x00" + replyCtx
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.seen[key]; ok {
		return redelivery
	}
	r.seen[key] = struct{}{}
	r.order = append(r.order, key)
	if len(r.order) > receivedTurnsLimit {
		delete(r.seen, r.order[0])
		r.order = r.order[1:]
	}
	return false
}
