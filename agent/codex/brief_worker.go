package codex

import (
	"encoding/json"

	"github.com/chenhg5/cc-connect/core"
)

// The native brief envelope is the backend's one-shot research/review reply.
// A new brief uses its own turn. Holding a process for every completed reply
// until the entire workspace idles keeps all their file watchers running.
func (*appServerSession) ReleaseAfterReply(runtime core.SessionRuntime) bool {
	if runtime.ChatSessionID == "" || runtime.TaskID == "" || len(runtime.OutputSchema) == 0 ||
		runtime.Sealed || runtime.IsolationKey != "" || runtime.Resume != nil {
		return false
	}
	const field = "tomako_daily_brief"
	var envelope struct {
		Type                 string
		Required             []string
		Properties           map[string]json.RawMessage
		AdditionalProperties *bool
	}
	if json.Unmarshal(runtime.OutputSchema, &envelope) != nil || envelope.Type != "object" ||
		envelope.AdditionalProperties == nil || *envelope.AdditionalProperties ||
		len(envelope.Required) != 1 || envelope.Required[0] != field || len(envelope.Properties) != 1 {
		return false
	}
	_, ok := envelope.Properties[field]
	return ok
}
