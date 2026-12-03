package codex

import (
	"encoding/json"
	"fmt"

	"github.com/chenhg5/cc-connect/core"
)

// turnFailure is the error for a failed turn. On a subscription turn whose
// vendor program says the plan's usage limit is reached (codexErrorInfo
// usageLimitExceeded; the Claude adapter reports the same), it is
// core.ErrSubscriptionLimitReached, which Portal answers by continuing the
// conversation on Tomako credits. Nothing is read from the message text.
func (s *appServerSession) turnFailure(prefix, message string, info json.RawMessage) error {
	if s.subscription && usageLimitExceeded(info) {
		return fmt.Errorf("%w: %s", core.ErrSubscriptionLimitReached, message)
	}
	return fmt.Errorf("%s: %s", prefix, message)
}

// usageLimitExceeded reports whether an app-server codexErrorInfo is the
// usage-limit kind; other kinds are objects or other names.
func usageLimitExceeded(info json.RawMessage) bool {
	var kind string
	return json.Unmarshal(info, &kind) == nil && kind == "usageLimitExceeded"
}
