package core

import (
	"errors"
	"fmt"
	"testing"
)

func TestTurnFailureCodeNamesOnlyThePlanLimit(t *testing.T) {
	if got := turnFailureCode(fmt.Errorf("%w: You've hit your limit", ErrSubscriptionLimitReached)); got != TurnFailureSubscriptionLimit {
		t.Fatalf("plan limit reported as %q", got)
	}
	if got := turnFailureCode(errors.New("codex app-server turn failed: usage limit")); got != "AGENT_RUNTIME_ERROR" {
		t.Fatalf("an ordinary failure, whatever its words, reported as %q", got)
	}
}
