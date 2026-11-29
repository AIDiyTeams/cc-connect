package codex

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A desktop reply's file changes are kept on the person's computer, next to the
// app's own state, so the app can show what the reply changed and take it back.
// They are never sent to the cloud.

// maxTurnDiffBytes bounds one Codex turn's diff. A larger change is recorded
// without its diff, so the app can still say that files changed.
const maxTurnDiffBytes = 8 << 20

type turnChangesRecord struct {
	Version    int           `json:"version"`
	SessionID  string        `json:"sessionId"`
	ResponseID string        `json:"responseId"`
	Turns      []turnChanges `json:"turns"`
	UpdatedAt  string        `json:"updatedAt"`
}

// turnChanges is the net diff of one Codex turn, as Codex reports it. A reply
// that was steered mid-way spans several turns; they are kept in order.
type turnChanges struct {
	TurnID   string `json:"turnId"`
	Cwd      string `json:"cwd"`
	Diff     string `json:"diff"`
	TooLarge bool   `json:"tooLarge,omitempty"`
}

// turnChangesDir is where the desktop app reads a reply's changes.
func (m *localMachine) turnChangesDir() string {
	if m == nil || m.PermissionFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(m.PermissionFile), "turn-changes")
}

// turnChangesFileName accepts only identifiers that are safe as one path segment.
func turnChangesFileName(id string) (string, bool) {
	if id == "" || len(id) > 128 || strings.Trim(id, ".") == "" {
		return "", false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return "", false
		}
	}
	return id, true
}

// recordTurnChanges saves Codex's diff for the turn under the reply it belongs to.
func (s *appServerSession) recordTurnChanges(turnID, diff string) {
	dir := s.localMachine.turnChangesDir()
	if dir == "" || turnID == "" {
		return
	}
	s.runtimeMu.RLock()
	sessionID, responseID := s.runtime.ChatSessionID, s.runtime.TaskID
	s.runtimeMu.RUnlock()
	if err := writeTurnChanges(dir, sessionID, responseID, turnChanges{TurnID: turnID, Cwd: s.turnCwd(), Diff: diff}); err != nil {
		slog.Warn("codex: failed to record the turn's file changes", "error", err)
	}
}

func writeTurnChanges(dir, sessionID, responseID string, turn turnChanges) error {
	session, ok := turnChangesFileName(sessionID)
	response, okResponse := turnChangesFileName(responseID)
	if !ok || !okResponse {
		return nil // not a Tomako conversation reply; nothing to attach the changes to
	}
	if len(turn.Diff) > maxTurnDiffBytes {
		turn.Diff, turn.TooLarge = "", true
	}
	path := filepath.Join(dir, session, response+".json")
	record := turnChangesRecord{Version: 1, SessionID: sessionID, ResponseID: responseID}
	if data, err := os.ReadFile(path); err == nil {
		var saved turnChangesRecord
		if json.Unmarshal(data, &saved) == nil && saved.Version == 1 {
			record.Turns = saved.Turns
		}
	}
	replaced := false
	for i := range record.Turns {
		if record.Turns[i].TurnID == turn.TurnID {
			record.Turns[i], replaced = turn, true
		}
	}
	if !replaced {
		record.Turns = append(record.Turns, turn)
	}
	record.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".changes-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
