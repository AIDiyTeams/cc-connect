package core

import (
	"fmt"
	"unicode/utf8"
)

// MaxDeveloperInstructionsBytes bounds the application policy a turn may carry. Portal sends a conversation's
// fixed rules here once instead of repeating them in every user turn (Portal ConversationRuntimeRules uses the
// same bound), so the policy is larger than the turn text it replaced; it is still sent only when it changes.
const MaxDeveloperInstructionsBytes = 96 * 1024

// Reject malformed policy instead of truncating it or falling back to user prose.
func ValidateDeveloperInstructions(instructions string) error {
	if len(instructions) > MaxDeveloperInstructionsBytes || !utf8.ValidString(instructions) {
		return fmt.Errorf("invalid runtime developer instructions: expected UTF-8 up to 96 KiB")
	}
	return nil
}
