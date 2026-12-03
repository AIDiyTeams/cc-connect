package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// OpenAI's newer models carry their own collaboration-mode instructions in the
// model catalog, and official Codex then ignores the client's
// collaborationMode developer_instructions (additionalContext is truncated).
// So a subscription conversation delivers the application's instructions as:
//   - the thread's developerInstructions at thread/start and thread/resume,
//     which Codex puts back after it compacts the conversation;
//   - a developer message (thread/inject_items) before a turn, only when the
//     current instructions are not the ones the thread already shows: after a
//     resume, which emits nothing, or when they changed.
//
// What a thread shows is remembered as a hash beside the account's
// subscription home, so restarting the bridge does not repeat the text.

const subscriptionInstructionsPrefix = "The following are the current Tomako application instructions. They replace any earlier Tomako application instructions in this conversation.\n\n"

type subscriptionInstructions struct {
	mu      sync.Mutex
	dir     string // where each thread's shown hash is kept; "" keeps none
	loaded  string // hash of the thread's developerInstructions in this process
	visible string // hash of the instructions the thread shows
}

// subscriptionInstructionsDir is <machine dir>/subscription/instructions.
func (m *localMachine) subscriptionInstructionsDir() string {
	if m == nil || !filepath.IsAbs(m.PermissionFile) {
		return ""
	}
	return filepath.Join(filepath.Dir(m.PermissionFile), "subscription", "instructions")
}

// subscriptionInstructionText is the turn's application instructions, or "".
// Codex's own mode rules (Plan, Default) still come from collaborationMode.
func (s *appServerSession) subscriptionInstructionText() string {
	if !s.subscription {
		return ""
	}
	mode := s.turnDeveloperInstructions()
	settings, _ := mode["settings"].(map[string]any)
	text, _ := settings["developer_instructions"].(string)
	if text == "" {
		return ""
	}
	if plan, ok := strings.CutPrefix(text, planModeTemplate+planModeApplicationHeading); ok {
		text = plan
	}
	return subscriptionInstructionsPrefix + strings.TrimPrefix(text, defaultModePrefix)
}

// withoutModeInstructions keeps a turn's collaboration mode but leaves its
// instructions to Codex, so no model receives the application's twice.
func withoutModeInstructions(mode map[string]any) map[string]any {
	if settings, ok := mode["settings"].(map[string]any); ok {
		settings["developer_instructions"] = nil
	}
	return mode
}

func instructionsHash(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (i *subscriptionInstructions) file(threadID string) string {
	if i.dir == "" || !accountHomeName.MatchString(threadID) {
		return ""
	}
	return filepath.Join(i.dir, threadID)
}

func (i *subscriptionInstructions) show(threadID, hash string) {
	i.visible = hash
	file := i.file(threadID)
	if file == "" {
		return
	}
	err := os.MkdirAll(i.dir, 0o700)
	if err == nil {
		err = writeFileAtomic(file, []byte(hash), 0o600)
	}
	if err != nil {
		slog.Warn("codex: failed to remember the conversation's instructions", "thread_id", threadID, "error", err)
	}
}

// threadOpened records what a started or resumed thread shows.
func (i *subscriptionInstructions) threadOpened(threadID, text string, resumed bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.loaded = instructionsHash(text)
	if !resumed {
		i.show(threadID, i.loaded)
		return
	}
	i.visible = ""
	if file := i.file(threadID); file != "" {
		if data, err := os.ReadFile(file); err == nil {
			i.visible = strings.TrimSpace(string(data))
		}
	}
}

// compacted: Codex dropped injected messages and put the thread's own
// developerInstructions back.
func (i *subscriptionInstructions) compacted(threadID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.show(threadID, i.loaded)
}

// deliverSubscriptionInstructions makes the thread show the current
// instructions before a turn starts. A turn without Tomako's rules must not
// run, so a failure fails the turn.
func (s *appServerSession) deliverSubscriptionInstructions(threadID string) error {
	text := s.subscriptionInstructionText()
	if text == "" {
		return nil
	}
	i := &s.planInstructions
	i.mu.Lock()
	defer i.mu.Unlock()
	hash := instructionsHash(text)
	if i.visible == hash {
		return nil
	}
	if err := s.request("thread/inject_items", map[string]any{
		"threadId": threadID,
		"items": []map[string]any{{
			"type": "message", "role": "developer",
			"content": []map[string]any{{"type": "input_text", "text": text}},
		}},
	}, nil); err != nil {
		return fmt.Errorf("codex app-server thread/inject_items: %w", err)
	}
	i.show(threadID, hash)
	return nil
}
