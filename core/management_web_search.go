package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// The web search relay runs a platform web search for a desktop machine's
// conversation. Desktop machines hold no search credential, so the search runs
// here, through the same single entry as cloud turns:
//
//	desktop cc-connect -> Portal (machine credential + turn grant check)
//	                   -> this relay (management token) -> provider chain
//
// The answer carries the ledger receipts of every provider attempt; Portal
// records them, as it does for receipts that arrive over the bridge.

const (
	webSearchRelayPath     = "/api/v1/web-search"
	webSearchRelayMaxBytes = 64 << 10
)

// WebSearchRelay runs one search from a request body and returns the HTTP
// status and the JSON answer.
type WebSearchRelay func(ctx context.Context, body []byte) (int, any)

var webSearchRelay struct {
	sync.RWMutex
	run WebSearchRelay
}

// RegisterWebSearchRelay is called by the agent that owns the platform search
// (Codex) from its init; a build without it leaves /api/v1/web-search off.
func RegisterWebSearchRelay(relay WebSearchRelay) {
	webSearchRelay.Lock()
	defer webSearchRelay.Unlock()
	webSearchRelay.run = relay
}

func (m *ManagementServer) handleWebSearchRelay(w http.ResponseWriter, r *http.Request) {
	webSearchRelay.RLock()
	run := webSearchRelay.run
	webSearchRelay.RUnlock()
	if run == nil {
		mgmtError(w, http.StatusNotFound, "web search relay is not enabled")
		return
	}
	if r.Method != http.MethodPost {
		mgmtError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, webSearchRelayMaxBytes+1))
	if err != nil || len(body) > webSearchRelayMaxBytes {
		mgmtError(w, http.StatusBadRequest, "cannot read request")
		return
	}
	status, answer := run(r.Context(), body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer)
}
