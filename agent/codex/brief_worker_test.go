package codex

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestBriefWorker_OnlyDedicatedBackendRepliesCanRelease(t *testing.T) {
	const schema = `{"type":"object","properties":{"tomako_daily_brief":{"type":"object"}},"required":["tomako_daily_brief"],"additionalProperties":false}`
	s := &appServerSession{}
	var scoped core.ReplyScopedSession = s
	r := core.SessionRuntime{ChatSessionID: "chat", TaskID: "task", OutputSchema: json.RawMessage(schema)}
	if !scoped.ReleaseAfterReply(r) {
		t.Fatal("a complete structured brief would retain its process")
	}
	for name, edit := range map[string]func(*core.SessionRuntime){
		"chat":               func(x *core.SessionRuntime) { x.OutputSchema = nil; x.DeveloperInstructions = schema },
		"static tool":        func(x *core.SessionRuntime) { x.TaskID = "" },
		"not a conversation": func(x *core.SessionRuntime) { x.ChatSessionID = "" },
		"sealed":             func(x *core.SessionRuntime) { x.Sealed = true },
		"isolated":           func(x *core.SessionRuntime) { x.IsolationKey = "scope" },
		"resume":             func(x *core.SessionRuntime) { x.Resume = &core.TurnResume{} },
		"invalid":            func(x *core.SessionRuntime) { x.OutputSchema = json.RawMessage("{") },
		"different": func(x *core.SessionRuntime) {
			x.OutputSchema = json.RawMessage(strings.ReplaceAll(schema, "tomako_daily_brief", "other"))
		},
		"mixed": func(x *core.SessionRuntime) {
			x.OutputSchema = json.RawMessage(strings.Replace(schema, "\"properties\":{", "\"properties\":{\"extra\":{},", 1))
		},
		"optional": func(x *core.SessionRuntime) {
			x.OutputSchema = json.RawMessage(strings.Replace(schema, "[\"tomako_daily_brief\"]", "[]", 1))
		},
		"open": func(x *core.SessionRuntime) {
			x.OutputSchema = json.RawMessage(strings.Replace(schema, "false", "true", 1))
		},
	} {
		x := r
		edit(&x)
		if scoped.ReleaseAfterReply(x) {
			t.Errorf("%s cannot retire a worker", name)
		}
	}
}
