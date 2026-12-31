package codex

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/chenhg5/cc-connect/core"
)

// The browser help tool asks the user to do a browser step only they can do
// (sign in or sign up with their own account on one or more sites, connect their
// own Chrome, take over the browser). Requesting it was previously possible only
// through the generic question tool, which every instruction layer asks the Agent
// to avoid unless blocked, so the Agent narrowed requests to what it could reach
// alone. A question also paused the whole turn, so the Agent asked only after
// everything else was done, one site at a time. The card now does not pause the
// turn: the tool returns at once, and the answer is steered into the turn still
// running (or continues in a new turn when it has ended). The card carries the
// step so the app can offer the matching one-click action.

const browserHelpToolName = "tomako_request_browser_help"

const (
	browserHelpDoneID    = "browser_help-done"
	browserHelpDeclineID = "browser_help-decline"
)

var browserHelpKinds = map[string]bool{"sign_in": true, "connect_local_chrome": true, "take_over": true}
var browserHelpPaths = map[string]bool{"local-chrome": true, "cloud": true}

const browserHelpMaxSites = 10

func browserHelpDynamicTool() map[string]any {
	text := func(max int, description string) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max, "description": description}
	}
	return map[string]any{"type": "function", "name": browserHelpToolName, "deferLoading": false,
		"description": "Ask the user for a browser step they alone can do. For a local page, login or unfinished draft, use tomako_browser status directly. If that path is needed and NOT_PAIRED, call this tool immediately with kind=connect_local_chrome, browser=local-chrome. A cloud login cannot access an unsaved local draft. Respect the selected path and identity; use available public sources or an equivalent authorized session when sufficient. For sign_in, confirm login is missing and list all sites once; local cards prepare their HTTPS pages and show opening receipts, not proof of login. For private inputs, CAPTCHA, accepting terms or complex controls use take_over; for ordinary missing fields use tomako_request_form. Confirm control(human=true) before cloud handoff. Ask directly in the user's language, stating what this step unlocks. The card stays open without pausing other work. After handback reclaim cloud control and verify the page before continuing. If declined, deliver what you can and identify the missing part. Ask if sign-in identity is unclear. Never claim an opened page without a receipt.",
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "browser", "message"},
			"properties": map[string]any{
				"kind": map[string]any{"type": "string", "enum": []string{"sign_in", "connect_local_chrome", "take_over"}},
				"sites": map[string]any{"type": "array", "minItems": 1, "maxItems": browserHelpMaxSites, "items": text(120, "A website or service, e.g. its domain."),
					"description": "Required for sign_in or take_over. Omit for connect_local_chrome, which pairs the browser itself."},
				"browser": map[string]any{"type": "string", "enum": []string{"local-chrome", "cloud"}, "description": "Where the user does the step; respect their selected path and keep this conversation's browser."},
				"message": text(300, "One short sentence in the user's language. State the step and, only if needed, what it unlocks. Omit greetings, alternatives and instructions for pressing the button. Do not claim pages are already opened or accounts are signed in: the system opens local sign-in sites and the card displays each actual page receipt separately."),
			}},
	}
}

// browserHelpRequest validates the call and provides the receipt for the single guided step.
func browserHelpRequest(arguments map[string]any) (core.InteractionUserAction, core.UserQuestion, error) {
	action := core.InteractionUserAction{
		Kind:    strings.TrimSpace(stringArg(arguments["kind"])),
		Browser: strings.TrimSpace(stringArg(arguments["browser"])),
	}
	// "site" is the one-site form an older thread may still send.
	raw, _ := arguments["sites"].([]any)
	if single := strings.TrimSpace(stringArg(arguments["site"])); single != "" {
		raw = append([]any{single}, raw...)
	}
	// Pairing applies to Chrome itself. Older Web clients require a non-empty
	// display target on every card, including ones without a website.
	if action.Kind == "connect_local_chrome" {
		raw = []any{"Chrome"}
	}
	seen := map[string]bool{}
	for _, value := range raw {
		site := strings.TrimSpace(stringArg(value))
		if site == "" || len([]rune(site)) > 120 {
			return action, core.UserQuestion{}, fmt.Errorf("each site is required and must be at most 120 characters")
		}
		if providerConsole(site) {
			return action, core.UserQuestion{}, errProviderConsole
		}
		if !seen[strings.ToLower(site)] {
			seen[strings.ToLower(site)] = true
			action.Sites = append(action.Sites, site)
		}
	}
	if len(action.Sites) > browserHelpMaxSites {
		return action, core.UserQuestion{}, fmt.Errorf("at most %d sites in one request", browserHelpMaxSites)
	}
	if len(action.Sites) > 0 {
		action.Site = action.Sites[0]
	}
	if len(action.Sites) == 1 {
		action.Sites = nil
	}
	if !browserHelpKinds[action.Kind] {
		return action, core.UserQuestion{}, fmt.Errorf("kind must be sign_in, connect_local_chrome or take_over")
	}
	if !browserHelpPaths[action.Browser] {
		return action, core.UserQuestion{}, fmt.Errorf("browser must be local-chrome or cloud")
	}
	if action.Kind == "connect_local_chrome" && action.Browser != "local-chrome" {
		return action, core.UserQuestion{}, fmt.Errorf("connect_local_chrome is done in local-chrome")
	}
	if action.Site == "" {
		return action, core.UserQuestion{}, fmt.Errorf("sites needs at least one website or service")
	}
	message := strings.TrimSpace(stringArg(arguments["message"]))
	if message == "" || len([]rune(message)) > 300 {
		return action, core.UserQuestion{}, fmt.Errorf("message is required and must be at most 300 characters")
	}
	done, header := "Done, continue", "Browser"
	if containsHan(message) {
		done, header = "已完成，请继续", "需要你操作"
	}
	question := core.UserQuestion{
		ID:       "browser_help",
		Header:   header,
		Question: message,
		Options: []core.UserQuestionOption{
			{ID: browserHelpDoneID, Label: done},
		},
	}
	return action, question, nil
}

func containsHan(text string) bool {
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// browserHelpResult tells the Agent what the user chose without treating it as proof.
func browserHelpResult(question core.UserQuestion, result core.PermissionResult) (string, bool) {
	if text, ok := result.UpdatedInput["responseText"].(string); ok && text != "" {
		encoded, _ := json.Marshal(map[string]any{"status": "replied", "reply": text,
			"next": "The user replied in their own words, without selecting an option. Interpret in context and verify any claimed browser state before relying on it."})
		return string(encoded), true
	}
	if !strings.EqualFold(result.Behavior, "allow") {
		return `{"status":"cancelled","next":"The request was closed without an answer. Do not assume the step was done."}`, false
	}
	answers, _ := result.UpdatedInput["answers"].(map[string]any)
	values := appServerRequestUserInputAnswerValues(answers[question.ID])
	answer := ""
	if len(values) > 0 {
		answer = strings.TrimSpace(values[0])
	}
	payload := map[string]any{}
	switch {
	case answer == "" || answer == "__tomako_skipped__":
		payload["status"] = "skipped"
		payload["next"] = "The user skipped this. Continue without the step: deliver what you can and say which requirement is not met."
	case answer == browserHelpDoneID || (len(question.Options) > 0 && answer == question.Options[0].Label):
		payload["status"] = "user_reported_done"
		payload["next"] = "The user says the step is done. Verify before relying on it: check browser status and read the target page (signed in, connected, no longer under the user's control). If it is not, say what you saw and ask again only if the request still needs it."
	case answer == browserHelpDeclineID || (len(question.Options) > 1 && answer == question.Options[1].Label):
		payload["status"] = "declined"
		payload["next"] = "Continue without the step: deliver what you can and say which requirement is not met; do not present substitutes as meeting it."
	default:
		payload["status"] = "replied"
		payload["reply"] = answer
		payload["next"] = "The user answered in their own words. Follow it, and verify any step they say is done with browser status and the page."
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded), true
}

// handleBrowserHelpToolCall shows the step as a conversation card without pausing the
// turn and answers the tool call at once; the user's answer arrives through AnswerDetached.
func (s *appServerSession) handleBrowserHelpToolCall(rawID json.RawMessage, callID string, arguments map[string]any) {
	action, question, err := browserHelpRequest(arguments)
	if err != nil {
		s.writeDynamicToolResponse(rawID, false, err.Error())
		return
	}
	requestID := "browser-help-" + strings.TrimSpace(callID)
	if requestID == "browser-help-" {
		requestID = fmt.Sprintf("browser-help-%s", strings.Trim(string(rawID), `"`))
	}
	s.approvalsMu.Lock()
	if s.detachedHelp == nil {
		s.detachedHelp = map[string]browserHelpShown{}
	}
	s.detachedHelp[requestID] = browserHelpShown{question: question, action: action}
	s.approvalsMu.Unlock()

	questions := []core.UserQuestion{question}
	s.flushPendingAsThinking()
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     "AskUserQuestion",
		ToolInput:    question.Question,
		ToolInputRaw: map[string]any{"questions": questions, "userAction": action},
		Questions:    questions,
		UserAction:   &action,
		NonBlocking:  true,
	})
	s.writeDynamicToolResponse(rawID, true, `{"status":"shown","next":"The conversation already shows your instruction and one action button. Do not repeat either or suggest alternatives in your response. Keep working on independent tasks. The user's answer reaches you as a message when they finish; if this turn has ended by then, a new turn continues from it. Do not wait or poll for it: finish the other parts, and end the turn when there is no independent work left."}`)
}

type browserHelpShown struct {
	question core.UserQuestion
	action   core.InteractionUserAction
}

// AnswerDetached steers the user's answer to a browser help card into the running turn.
// Without a running turn it fails, and the control plane continues from the answer.
func (s *appServerSession) AnswerDetached(requestID string, result core.PermissionResult) error {
	s.approvalsMu.Lock()
	shown, ok := s.detachedHelp[requestID]
	delete(s.detachedHelp, requestID)
	s.approvalsMu.Unlock()
	if !ok {
		return fmt.Errorf("no open browser help request %q", requestID)
	}
	text, _ := browserHelpResult(shown.question, result)
	sites := shown.action.Sites
	if len(sites) == 0 {
		sites = []string{shown.action.Site}
	}
	return s.steer(fmt.Sprintf("Answer to your browser help request (%s on %s): %s", shown.action.Kind, strings.Join(sites, ", "), text))
}

// steer adds input to the turn still running; it fails when no turn is running.
func (s *appServerSession) steer(text string) error {
	if !s.alive.Load() {
		return fmt.Errorf("session is closed")
	}
	s.stateMu.Lock()
	turn := s.currentTurn
	s.stateMu.Unlock()
	threadID := s.CurrentSessionID()
	if turn == "" || threadID == "" {
		return fmt.Errorf("no running turn")
	}
	return s.request("turn/steer", map[string]any{
		"threadId":       threadID,
		"expectedTurnId": turn,
		"input":          []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}},
	}, nil)
}

// browserHelpToolAvailable: the step is answered by a person on a conversation card,
// with the same scope as forms; unattended runs and dedicated analysis workflows do not get it.
func (s *appServerSession) browserHelpToolAvailable() bool {
	return s.formToolAvailable() && !s.isBrandAnalysisRuntime() && !s.isUserVoiceArchiveRuntime() && !s.isUserVoiceJudgmentRuntime()
}
