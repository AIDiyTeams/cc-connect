package main

import (
	"fmt"
	"os"

	"github.com/chenhg5/cc-connect/agent/claudeplan"
)

// runClaudeAppServer serves a conversation on the person's own Claude plan to
// the codex agent, which starts this subcommand in place of OpenAI's Codex
// (agent/claudeplan).
func runClaudeAppServer(args []string) {
	if err := claudeplan.Serve(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
