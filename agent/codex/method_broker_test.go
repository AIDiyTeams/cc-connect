package codex

import (
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// On a person's computer a command cannot send material to a cloud method around
// the team tool; it may still read, stop and clear.
func TestCommandsCannotSendToACloudMethod(t *testing.T) {
	runtime := core.SessionRuntime{WorkspaceID: "ws-a", BrandID: "prod-a"}
	base := "/api/workspaces/ws-a/products/prod-a/cmo/methods"
	run := "/runs/mr-0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		method, path string
		sends        bool
	}{
		{"POST", base + "/runs", true},
		{"POST", base + run + "/continue", true},
		{"POST", base + "/files", true},
		{"PUT", base + run, true},
		{"GET", base, false},
		{"GET", base + run, false},
		{"POST", base + run + "/stop", false},
		{"POST", base + run + "/clear", false},
		{"POST", base + "x/runs", false},
		{"POST", "/api/workspaces/ws-b/products/prod-a/cmo/methods/runs", false},
	} {
		if got := sendsToMethod(c.method, c.path, runtime); got != c.sends {
			t.Errorf("%s %s: sends=%v, want %v", c.method, c.path, got, c.sends)
		}
	}
}
