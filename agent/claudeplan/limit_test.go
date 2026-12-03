package claudeplan

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// turnError runs one claude stream through the adapter during a turn and
// returns the turn/completed error it reported.
func turnError(t *testing.T, stream ...map[string]any) map[string]any {
	t.Helper()
	var out bytes.Buffer
	s := newServer(options{}, &out)
	s.thread, s.turn = "thread-1", "turn-1"
	var in strings.Builder
	for _, msg := range stream {
		data, _ := json.Marshal(msg)
		in.Write(append(data, '\n'))
	}
	s.readClaude(strings.NewReader(in.String()))
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil || msg["method"] != "turn/completed" {
			continue
		}
		turn := msg["params"].(map[string]any)["turn"].(map[string]any)
		errValue, _ := turn["error"].(map[string]any)
		return errValue
	}
	t.Fatalf("no turn/completed in %s", out.String())
	return nil
}

func TestClaudePlanReportsTheUsageLimitAsCodexDoes(t *testing.T) {
	failed := map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "You've hit your limit"}
	cases := map[string]struct {
		stream []map[string]any
		limit  bool
	}{
		"rejected rate limit event": {stream: []map[string]any{
			{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": "rejected", "rateLimitType": "five_hour"}}, failed}, limit: true},
		"assistant rate_limit error": {stream: []map[string]any{
			{"type": "assistant", "error": "rate_limit", "message": map[string]any{"content": []any{}}}, failed}, limit: true},
		"other failure": {stream: []map[string]any{
			{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": "allowed_warning"}}, failed}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := turnError(t, tc.stream...)
			if got == nil {
				t.Fatal("the turn did not fail")
			}
			if limit := got["codexErrorInfo"] == "usageLimitExceeded"; limit != tc.limit {
				t.Fatalf("codexErrorInfo = %v, want limit %v", got["codexErrorInfo"], tc.limit)
			}
		})
	}
}
