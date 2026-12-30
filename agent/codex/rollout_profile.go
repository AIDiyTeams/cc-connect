package codex

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
)

const rolloutSessionMetaLimit = 8 * 1024 * 1024

// Only the immutable first record is needed to restore the thread's tool
// shape. Read it once per resume and never cache it across conversations.
// These declarations do not grant permissions. Portal still authorizes use.
type rolloutProfile struct {
	valid     bool
	base      string
	teamTool  bool
	functions []string
}

func readRolloutProfile(path string) rolloutProfile {
	if path == "" {
		return rolloutProfile{}
	}
	file, err := os.Open(path)
	if err != nil {
		return rolloutProfile{}
	}
	defer file.Close()
	line, err := bufio.NewReader(io.LimitReader(file, rolloutSessionMetaLimit+1)).ReadBytes('\n')
	if len(line) > rolloutSessionMetaLimit || (err != nil && !errors.Is(err, io.EOF)) {
		return rolloutProfile{}
	}
	var entry struct {
		Type    string
		Payload struct {
			BaseInstructions struct{ Text string } `json:"base_instructions"`
			DynamicTools     []struct {
				Type, Name, Namespace string
				InputSchema           json.RawMessage
			} `json:"dynamic_tools"`
		}
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "session_meta" {
		return rolloutProfile{}
	}
	profile := rolloutProfile{valid: true, base: entry.Payload.BaseInstructions.Text}
	for _, tool := range entry.Payload.DynamicTools {
		// Older flat functions have no type. A namespaced function cannot
		// stand in for a Tomako tool, even if the function name matches.
		if tool.Namespace != "" || (tool.Type != "" && tool.Type != "function") {
			continue
		}
		profile.functions = append(profile.functions, tool.Name)
		if tool.Name == teamCoordinationToolName {
			var schema struct {
				Properties struct {
					MethodAction struct{ Enum []string }
				}
			}
			// Older tools lack the continue operation and need the helper.
			profile.teamTool = json.Unmarshal(tool.InputSchema, &schema) == nil &&
				slices.Contains(schema.Properties.MethodAction.Enum, "continue")
		}
	}
	return profile
}

// Codex restores dynamic tools from session metadata. thread/resume cannot
// replace those declarations, so a scope change requires a fresh thread.
func (s *appServerSession) resumedToolProfileChanged(profile rolloutProfile) bool {
	if s.githubProject() {
		// Always rebind the current product and inspect live receipts on a fresh process.
		return true
	}
	if !profile.valid {
		return s.publicResearch()
	}
	base := profile.base
	if strings.HasPrefix(base, githubProjectMarker) {
		return true
	}
	// Fenced application threads end their base instructions with the static
	// sandbox note (shareFencedPromptPrefix). The profile markers precede it;
	// read them without it, or every resume after a restart looks like a profile
	// change and starts an empty thread (Test 2026-12-08: a first-visit repair
	// lost its research and returned no cards).
	base = strings.TrimSuffix(strings.TrimRight(base, "\n"), "\n\n"+fencedSandboxNote)
	// The first shipped profile had no marker. Accept its exact pinned text so
	// existing Test threads can also return to the ordinary execution tools.
	legacyBase := strings.TrimPrefix(publicResearchBaseInstructions, publicResearchProfileMarker+"\n")
	wasResearch := strings.HasPrefix(base, publicResearchProfileMarker+"\n") || base == legacyBase
	hadExternalData := strings.HasSuffix(base, "\n"+researchExternalDataMarker)
	base = strings.TrimSuffix(base, "\n"+researchExternalDataMarker)
	return wasResearch != s.publicResearch() || hadExternalData != s.researchExternalData() || strings.HasSuffix(base, "\n"+firstVisitSearchMarker) != s.firstVisitSearch() ||
		strings.HasSuffix(base, "\n"+researchSupplementMarker) != s.researchSearchSupplement()
}
