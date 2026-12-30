package codex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRolloutProfileKeepsTopLevelToolsAndBaseTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	for _, tc := range []struct {
		ns, operation string
		valid         bool
	}{
		{"", "continue", true}, {"external", "continue", false}, {"", "legacy", false},
	} {
		first := `{"type":"session_meta","payload":{"base_instructions":{"text":"hello"},"dynamic_tools":[{"name":"tomako_team_coordination","namespace":"` + tc.ns + `","inputSchema":{"properties":{"methodAction":{"enum":["` + tc.operation + `"]}}}},{"name":"start_example"}]}}`
		if err := os.WriteFile(path, []byte(first+"\n"+`{"type":"session_meta","payload":{}}`), 0600); err != nil {
			t.Fatal(err)
		}
		got := readRolloutProfile(path)
		if !got.valid || got.teamTool != tc.valid || got.base != "hello" || !slices.Contains(got.functions, "start_example") {
			t.Fatalf("unexpected tool profile: %+v", got)
		}
	}
}

func TestSessionLookupRejectsEmptyID(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-test.jsonl")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if findSessionFile("", home) != "" || findSessionFile("test", home) != path {
		t.Fatal("invalid transcript lookup")
	}
}
