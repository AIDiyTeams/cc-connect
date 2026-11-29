package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func readTurnChanges(t *testing.T, path string) turnChangesRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record turnChangesRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

// The app shows what a reply changed and can take it back, so every diff Codex
// reports for a desktop turn is saved on the computer under that reply.
func TestDesktopTurnDiffIsSavedUnderItsReply(t *testing.T) {
	state := t.TempDir()
	project, _ := filepath.EvalSymlinks(t.TempDir())
	s := &appServerSession{
		workDir:          t.TempDir(),
		localMachine:     &localMachine{Name: "MacBook-Pro", PermissionFile: filepath.Join(state, "folders.json")},
		localProjectDirs: []string{project},
		runtime:          core.SessionRuntime{ChatSessionID: "csess-1", TaskID: "cmsg-9", WorkingDir: project},
	}
	diff := "diff --git a/index.html b/index.html\nindex 1..2\n--- a/index.html\n+++ b/index.html\n@@ -1 +1 @@\n-old\n+new\n"

	s.handleNotification("turn/diff/updated", json.RawMessage(`{"threadId":"","turnId":"turn-1","diff":"partial"}`))
	payload, _ := json.Marshal(map[string]any{"turnId": "turn-1", "diff": diff})
	s.handleNotification("turn/diff/updated", payload)
	// A reply that was steered mid-way continues in a second Codex turn.
	s.handleNotification("turn/diff/updated", json.RawMessage(`{"turnId":"turn-2","diff":"second"}`))

	record := readTurnChanges(t, filepath.Join(state, "turn-changes", "csess-1", "cmsg-9.json"))
	if record.SessionID != "csess-1" || record.ResponseID != "cmsg-9" || len(record.Turns) != 2 {
		t.Fatalf("record = %+v", record)
	}
	if record.Turns[0].TurnID != "turn-1" || record.Turns[0].Diff != diff || record.Turns[0].Cwd != project {
		t.Fatalf("first turn = %+v", record.Turns[0])
	}
	if record.Turns[1].Diff != "second" {
		t.Fatalf("second turn = %+v", record.Turns[1])
	}
}

// A cloud host has no desktop app to read the changes, and identifiers that
// are not one safe path segment never become a file name.
func TestTurnDiffIsNotSavedWithoutADesktopOrASafeReply(t *testing.T) {
	cloud := &appServerSession{workDir: t.TempDir(), runtime: core.SessionRuntime{ChatSessionID: "csess-1", TaskID: "cmsg-9"}}
	cloud.handleNotification("turn/diff/updated", json.RawMessage(`{"turnId":"turn-1","diff":"x"}`))

	state := t.TempDir()
	for _, id := range []string{"", "..", "../escape", "a/b", strings.Repeat("x", 200)} {
		if err := writeTurnChanges(state, "csess-1", id, turnChanges{TurnID: "t", Diff: "x"}); err != nil {
			t.Fatal(err)
		}
		if err := writeTurnChanges(state, id, "cmsg-1", turnChanges{TurnID: "t", Diff: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(state)
	if len(entries) != 0 {
		t.Fatalf("unsafe identifiers wrote %d entries", len(entries))
	}
}

func TestOversizedTurnDiffIsRecordedWithoutItsText(t *testing.T) {
	state := t.TempDir()
	if err := writeTurnChanges(state, "csess-1", "cmsg-1", turnChanges{TurnID: "t", Diff: strings.Repeat("x", maxTurnDiffBytes+1)}); err != nil {
		t.Fatal(err)
	}
	record := readTurnChanges(t, filepath.Join(state, "csess-1", "cmsg-1.json"))
	if len(record.Turns) != 1 || !record.Turns[0].TooLarge || record.Turns[0].Diff != "" {
		t.Fatalf("record = %+v", record.Turns)
	}
}
