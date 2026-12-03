package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// A desktop machine holds no search credential. Its conversations search
// through the cloud Agent host instead, so the platform search keeps one
// entry, one configuration and one ledger (docs/architecture/web-search.md):
//
//	desktop runWebSearch -> Portal /api/local-machine/tools/v1/web-search
//	  (machine credential + the turn's signed grant)
//	-> cloud cc-connect /api/v1/web-search (management token)
//	-> RelayWebSearch -> searchProviders (provider chain, cache, slots, alerts)
//
// The cloud answer carries one receipt per provider attempt, attributed to
// the turn identity Portal took from the verified grant; Portal records them.
// The desktop therefore records nothing itself.

const (
	webSearchRelayURLEnv  = "TOMAKO_WEB_SEARCH_RELAY_URL"
	machineTokenEnv       = "TOMAKO_MACHINE_TOKEN"
	routeGrantHeader      = "x-bf-tomako-route-grant"
	webSearchRelayTimeout = webSearchQueueWait + 4*webSearchAttemptTimeout
)

func init() {
	core.RegisterWebSearchRelay(RelayWebSearch)
}

// webSearchRelayURL is set by the desktop app; cloud hosts leave it empty.
func webSearchRelayURL() string {
	return strings.TrimSpace(os.Getenv(webSearchRelayURLEnv))
}

type webSearchRelayRequest struct {
	Entry string `json:"entry"`
	Query string `json:"query"`
	Limit int    `json:"limit"`
	// The turn identity, filled by Portal from the verified grant.
	WorkspaceID   string `json:"workspace_id"`
	BrandID       string `json:"brand_id"`
	UserID        string `json:"user_id"`
	ChatSessionID string `json:"chat_session_id"`
	TaskID        string `json:"task_id"`
	TurnNo        int    `json:"turn_no"`
}

type webSearchRelayAnswer struct {
	Provider   string           `json:"provider,omitempty"`
	Cached     bool             `json:"cached,omitempty"`
	AgeSeconds int64            `json:"age_seconds,omitempty"`
	Items      []webSearchItem  `json:"items"`
	Error      string           `json:"error,omitempty"`
	Receipts   []map[string]any `json:"receipts"`
}

// RelayWebSearch runs one conversation search for a desktop turn on this host.
// Desktop conversations use the conversation scenario; first-visit and
// research workflows run in the cloud and never reach this path.
func RelayWebSearch(ctx context.Context, body []byte) (int, any) {
	var input webSearchRelayRequest
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	query := ""
	if d.Decode(&input) == nil {
		query = strings.Join(strings.Fields(input.Query), " ")
	}
	if query == "" || len([]rune(query)) > webSearchMaxQueryRunes || input.Limit < 1 || input.Limit > webSearchMaxLimit ||
		(input.Entry != webSearchEntryTool && input.Entry != webSearchEntryBroker) ||
		strings.TrimSpace(input.WorkspaceID) == "" || strings.TrimSpace(input.ChatSessionID) == "" {
		return http.StatusBadRequest, map[string]string{"error": "invalid web search request"}
	}
	session := &appServerSession{ctx: ctx, events: make(chan core.Event, 32)}
	session.runtime = core.SessionRuntime{
		WorkspaceID: input.WorkspaceID, BrandID: input.BrandID, UserID: input.UserID,
		ChatSessionID: input.ChatSessionID, TaskID: input.TaskID, TurnNo: input.TurnNo,
	}
	result, err := session.searchProviders(input.Entry, query, input.Limit, false)
	answer := webSearchRelayAnswer{Items: []webSearchItem{}, Receipts: []map[string]any{}}
	close(session.events)
	for event := range session.events {
		if receipt, ok := event.Metadata["receipt"].(map[string]any); ok && event.Type == core.EventUsageReceipt {
			answer.Receipts = append(answer.Receipts, receipt)
		}
	}
	if err != nil {
		answer.Error = err.Error()
	} else if result.response != nil {
		answer.Provider, answer.Cached, answer.AgeSeconds = result.provider, result.cached, int64(result.age.Seconds())
		answer.Items = result.response.Items
	}
	return http.StatusOK, answer
}

// relayWebSearch is runWebSearch on a desktop machine: the cloud host runs it.
func (s *appServerSession) relayWebSearch(relayURL, entry, query string, limit int) (webSearchLookup, error) {
	s.runtimeMu.RLock()
	grant := s.runtime.RouteGrant
	s.runtimeMu.RUnlock()
	token := strings.TrimSpace(os.Getenv(machineTokenEnv))
	if grant == "" || token == "" {
		slog.Warn("codex: desktop web search has no turn grant or machine credential")
		return webSearchLookup{}, errors.New("web search is not available right now")
	}
	payload, _ := json.Marshal(map[string]any{"entry": entry, "query": query, "limit": limit})
	ctx, cancel := context.WithTimeout(s.ctx, webSearchRelayTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, relayURL, bytes.NewReader(payload))
	if err != nil {
		return webSearchLookup{}, fmt.Errorf("codex: web search relay: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(routeGrantHeader, grant)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		if s.ctx.Err() != nil {
			return webSearchLookup{}, s.ctx.Err()
		}
		slog.Warn("codex: web search relay unreachable", "error", err)
		return webSearchLookup{}, errors.New("web search is not available right now")
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, webSearchResponseLimit))
	var answer webSearchRelayAnswer
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &answer) != nil {
		body := limitRunes(string(raw), 300)
		if s.sealed {
			body = ""
		}
		slog.Warn("codex: web search relay refused", "status", response.StatusCode, "body", body)
		return webSearchLookup{}, errors.New("web search is not available right now")
	}
	if answer.Error != "" {
		return webSearchLookup{}, errors.New(answer.Error)
	}
	if len(answer.Items) == 0 {
		return webSearchLookup{}, nil
	}
	return webSearchLookup{
		response: &webSearchResponse{Items: answer.Items}, provider: answer.Provider,
		cached: answer.Cached, age: time.Duration(answer.AgeSeconds) * time.Second,
	}, nil
}
