package core

import (
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

// The bridge outbox keeps the events that settle or deliver a turn while their
// adapter is away, for example while the control plane restarts, and sends
// them once it registers again. Running turns keep going through such a gap;
// without the outbox their results would be written to no one.
//
// Only what a reconnecting adapter cannot rebuild is kept: final replies,
// failures, turn status, usage receipts, questions and delivered media. Progress
// that the next event supersedes (stream deltas, typing, traces, liveness) is
// not. The outbox is bounded in count, size and age; it is not a durable log.
const (
	bridgeOutboxMaxItems = 512
	bridgeOutboxMaxBytes = 8 << 20
	bridgeOutboxMaxAge   = 15 * time.Minute
)

type bridgeOutboxItem struct {
	payload map[string]any
	size    int
	at      time.Time
}

type bridgeOutbox struct {
	mu    sync.Mutex
	items map[string][]bridgeOutboxItem
	bytes map[string]int
	// flushing marks a platform whose returned adapter is still being sent
	// its held events: newer kept events queue behind them to keep the order.
	flushing map[string]bool
	now      func() time.Time
}

func newBridgeOutbox() *bridgeOutbox {
	return &bridgeOutbox{
		items:    make(map[string][]bridgeOutboxItem),
		bytes:    make(map[string]int),
		flushing: make(map[string]bool),
		now:      time.Now,
	}
}

// bridgeOutboxKeeps reports whether an event is worth delivering late.
func bridgeOutboxKeeps(payload map[string]any) bool {
	switch payload["type"] {
	case "reply", "error", "turn_status", "usage_receipt",
		"interaction_requested", "interaction_response_status",
		"card", "buttons", "update_message",
		"image", "file", "audio", "video":
		return true
	case "reply_stream":
		done, _ := payload["done"].(bool)
		return done
	default:
		return false
	}
}

// keep holds payload for platform. It reports false when the event is not kept.
func (o *bridgeOutbox) keep(platform string, payload map[string]any) bool {
	if o == nil || !bridgeOutboxKeeps(payload) {
		return false
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > bridgeOutboxMaxBytes {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.appendLocked(platform, bridgeOutboxItem{payload: payload, size: len(raw), at: o.now()})
	return true
}

// keepBehindFlush holds payload when platform's returned adapter is still
// being sent older held events, so the newer event is not delivered first.
func (o *bridgeOutbox) keepBehindFlush(platform string, payload map[string]any) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	flushing := o.flushing[platform]
	o.mu.Unlock()
	return flushing && o.keep(platform, payload)
}

// appendLocked adds item and enforces the bounds. Every platform's expired
// events go too, so a platform that never returns does not keep memory.
func (o *bridgeOutbox) appendLocked(platform string, item bridgeOutboxItem) {
	for name := range o.items {
		o.expireLocked(name)
	}
	items := append(o.items[platform], item)
	total := o.bytes[platform] + item.size
	dropped := 0
	for len(items) > bridgeOutboxMaxItems || total > bridgeOutboxMaxBytes {
		total -= items[0].size
		items = items[1:]
		dropped++
	}
	if dropped > 0 {
		slog.Warn("bridge outbox full: oldest events dropped", "platform", platform, "dropped", dropped)
	}
	o.items[platform] = items
	o.bytes[platform] = total
}

func (o *bridgeOutbox) expireLocked(platform string) {
	items := o.items[platform]
	cutoff := o.now().Add(-bridgeOutboxMaxAge)
	n := 0
	for n < len(items) && items[n].at.Before(cutoff) {
		o.bytes[platform] -= items[n].size
		n++
	}
	if n > 0 {
		slog.Warn("bridge outbox: events expired before the adapter returned", "platform", platform, "expired", n)
		o.items[platform] = items[n:]
	}
	if len(o.items[platform]) == 0 {
		delete(o.items, platform)
		delete(o.bytes, platform)
	}
}

// beginFlush marks platform as being flushed when it has held events. Called
// as its adapter registers, before any live event can reach the adapter.
func (o *bridgeOutbox) beginFlush(platform string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.items[platform]) > 0 {
		o.flushing[platform] = true
	}
}

// take removes and returns what is held for platform, oldest first.
func (o *bridgeOutbox) take(platform string) []map[string]any {
	items := o.takeItems(platform)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		out = append(out, item.payload)
	}
	return out
}

func (o *bridgeOutbox) takeItems(platform string) []bridgeOutboxItem {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expireLocked(platform)
	items := o.items[platform]
	delete(o.items, platform)
	delete(o.bytes, platform)
	if len(items) == 0 {
		delete(o.flushing, platform)
	}
	return items
}

// putBack returns undelivered events to the front, ahead of newer ones, with
// their original age, and ends the flush: the adapter went away again.
func (o *bridgeOutbox) putBack(platform string, items []bridgeOutboxItem) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.flushing, platform)
	if len(items) == 0 {
		return
	}
	newer := o.items[platform]
	delete(o.items, platform)
	delete(o.bytes, platform)
	for _, item := range append(append([]bridgeOutboxItem(nil), items...), newer...) {
		o.appendLocked(platform, item)
	}
}

// flushOutbox sends what was held for a newly registered adapter, in order,
// including events kept behind the flush while it runs.
func (bs *BridgeServer) flushOutbox(a *bridgeAdapter) {
	delivered := 0
	for {
		held := bs.outbox.takeItems(a.platform)
		if len(held) == 0 {
			if delivered > 0 {
				slog.Info("bridge outbox: held events delivered", "platform", a.platform, "events", delivered)
			}
			return
		}
		for i, item := range held {
			if err := writeJSON(a.conn, &a.writeMu, forAdapter(a, item.payload)); err != nil {
				bs.outbox.putBack(a.platform, held[i:])
				slog.Warn("bridge outbox: adapter went away during flush", "platform", a.platform, "remaining", len(held)-i, "error", err)
				return
			}
			delivered++
		}
	}
}
