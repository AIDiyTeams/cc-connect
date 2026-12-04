package core

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// A turn cut by a restart is handed back to whichever control-plane instance is
// connected when it is cut. That instance may not be the one that sent it: a
// control plane that replaced itself (blue/green) holds no copy of turns sent by
// its predecessor. So, for adapters that declared turn_resume, this process keeps
// each turn's delivery as received, in memory only and only while the turn runs,
// and returns it with TURN_SUSPENDED. Nothing is written to disk.

// turnHandBackCapability is declared by a control plane that takes a handed-back
// delivery and keeps it out of its listeners, logs and storage.
const turnHandBackCapability = "turn_handback"

const (
	// handBackMaxDelivery bounds one kept delivery; larger ones are not kept and
	// such a turn is settled by its sender as before.
	handBackMaxDelivery = 8 << 20
	// handBackBudget bounds all kept deliveries; the oldest go first.
	handBackBudget = 64 << 20
	// handBackRetention drops a delivery whose turn never reported an end.
	handBackRetention = 12 * time.Hour
)

type heldDelivery struct {
	fields map[string]json.RawMessage
	size   int
	at     time.Time
}

type turnHandBack struct {
	mu    sync.Mutex
	held  map[string]*heldDelivery
	bytes int
	now   func() time.Time
}

func newTurnHandBack() *turnHandBack {
	return &turnHandBack{held: make(map[string]*heldDelivery), now: time.Now}
}

func handBackKey(platform, replyCtx string) string { return platform + "\x00" + replyCtx }

// keep records a turn's delivery as it arrived.
func (h *turnHandBack) keep(platform, replyCtx string, raw []byte) {
	replyCtx = strings.TrimSpace(replyCtx)
	if h == nil || replyCtx == "" || len(raw) == 0 || len(raw) > handBackMaxDelivery {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropLocked(handBackKey(platform, replyCtx))
	h.expireLocked()
	for h.bytes+len(raw) > handBackBudget && h.dropOldestLocked() {
	}
	h.held[handBackKey(platform, replyCtx)] = &heldDelivery{fields: fields, size: len(raw), at: h.now()}
	h.bytes += len(raw)
}

// refreshRuntime merges renewed credentials into a kept delivery, so a turn
// handed back carries live ones. The seal key never changes on renewal.
func (h *turnHandBack) refreshRuntime(platform, replyCtx string, runtime json.RawMessage) {
	if h == nil || len(runtime) == 0 {
		return
	}
	var renewed map[string]json.RawMessage
	if json.Unmarshal(runtime, &renewed) != nil || len(renewed) == 0 {
		return
	}
	delete(renewed, "seal_key")
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.held[handBackKey(platform, strings.TrimSpace(replyCtx))]
	if d == nil {
		return
	}
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(d.fields["runtime"], &merged)
	if merged == nil {
		merged = make(map[string]json.RawMessage)
	}
	for key, value := range renewed {
		merged[key] = value
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return
	}
	d.size += len(encoded) - len(d.fields["runtime"])
	h.bytes += len(encoded) - len(d.fields["runtime"])
	d.fields["runtime"] = encoded
	if d.size > handBackMaxDelivery {
		h.dropLocked(handBackKey(platform, strings.TrimSpace(replyCtx)))
	}
	for h.bytes > handBackBudget && h.dropOldestLocked() {
	}
}

// forget drops a turn's delivery, as when the person stopped the turn.
func (h *turnHandBack) forget(platform, replyCtx string) {
	if h == nil || strings.TrimSpace(replyCtx) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropLocked(handBackKey(platform, strings.TrimSpace(replyCtx)))
}

// forAdapter removes a handed-back delivery from an event bound for an adapter
// that did not declare turn_handback. Checked when the event is written, since a
// held event may reach a different adapter than the one it was built for.
func forAdapter(a *bridgeAdapter, msg map[string]any) map[string]any {
	if _, carries := msg["delivery"]; !carries || a.capabilities[turnHandBackCapability] {
		return msg
	}
	stripped := make(map[string]any, len(msg))
	for key, value := range msg {
		if key != "delivery" {
			stripped[key] = value
		}
	}
	return stripped
}

// delivery returns the kept delivery of a turn, or nil.
func (h *turnHandBack) delivery(platform, replyCtx string) json.RawMessage {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.held[handBackKey(platform, strings.TrimSpace(replyCtx))]
	if d == nil {
		return nil
	}
	encoded, err := json.Marshal(d.fields)
	if err != nil {
		return nil
	}
	return encoded
}

// ended forgets the delivery of a turn whose end event goes to its adapter.
func (h *turnHandBack) ended(platform string, event map[string]any) {
	if h == nil || !turnEndEvent(event) {
		return
	}
	replyCtx, _ := event["reply_ctx"].(string)
	if strings.TrimSpace(replyCtx) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropLocked(handBackKey(platform, strings.TrimSpace(replyCtx)))
}

func (h *turnHandBack) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.held)
}

func (h *turnHandBack) dropLocked(key string) {
	if d := h.held[key]; d != nil {
		h.bytes -= d.size
		delete(h.held, key)
	}
}

func (h *turnHandBack) expireLocked() {
	cutoff := h.now().Add(-handBackRetention)
	for key, d := range h.held {
		if d.at.Before(cutoff) {
			h.dropLocked(key)
		}
	}
}

func (h *turnHandBack) dropOldestLocked() bool {
	oldest := ""
	var at time.Time
	for key, d := range h.held {
		if oldest == "" || d.at.Before(at) {
			oldest, at = key, d.at
		}
	}
	if oldest == "" {
		return false
	}
	h.dropLocked(oldest)
	return true
}

// turnEndEvent mirrors the control plane's view of a terminal turn event.
func turnEndEvent(event map[string]any) bool {
	switch event["type"] {
	case "reply", "error":
		return true
	case "reply_stream":
		done, _ := event["done"].(bool)
		return done
	case "turn_status", "interaction_response_status":
		return event["state"] == "rejected"
	}
	return false
}

// refreshHandedBackRuntime applies credentials renewed for a running turn
// (rotate_authority, or an answer that carries runtime) to its kept delivery.
func (bs *BridgeServer) refreshHandedBackRuntime(platform string, raw []byte) {
	var renewal struct {
		ReplyCtx string          `json:"reply_ctx"`
		Runtime  json.RawMessage `json:"runtime"`
	}
	if json.Unmarshal(raw, &renewal) != nil || renewal.ReplyCtx == "" || len(renewal.Runtime) == 0 {
		return
	}
	bs.handBack.refreshRuntime(platform, renewal.ReplyCtx, renewal.Runtime)
}
