package codex

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestOnlyASubscriptionTurnAtItsUsageLimitIsReportedAsThePlanLimit(t *testing.T) {
	limit := json.RawMessage(`"usageLimitExceeded"`)
	cases := []struct {
		name         string
		subscription bool
		info         json.RawMessage
		want         bool
	}{
		{"subscription at its limit", true, limit, true},
		{"Tomako-funded turn at a gateway limit", false, limit, false},
		{"subscription, other failure", true, json.RawMessage(`"serverOverloaded"`), false},
		{"subscription, structured failure", true, json.RawMessage(`{"httpConnectionFailed":{"httpStatusCode":429}}`), false},
		{"subscription, no kind", true, nil, false},
	}
	for _, tc := range cases {
		s := &appServerSession{subscription: tc.subscription}
		err := s.turnFailure("codex app-server turn failed", "limit", tc.info)
		if got := errors.Is(err, core.ErrSubscriptionLimitReached); got != tc.want {
			t.Errorf("%s: plan limit = %v, want %v (%v)", tc.name, got, tc.want, err)
		}
	}
}
