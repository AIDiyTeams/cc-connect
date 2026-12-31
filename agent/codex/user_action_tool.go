package codex

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/chenhg5/cc-connect/core"
)

const userActionToolName = "tomako_request_user_action"

const userHandoffInstructions = "When the current task needs the person, use the matching interaction before yielding. Guide the current dependency with its matching control. Only ask a choice or use a form when an essential fact or decision cannot be determined from authorized sources and materially changes the work. Keep required approvals on the approval path. For a managed cloud or paired Chrome page use tomako_request_browser_help with the exact target and browser path, including when other work can continue. For a Tomako desktop pane page, a file to inspect or supply, or a verified public settings page, use tomako_request_user_action if available. Provide one short instruction in the user’s language. The UI places the action below it. Do not add skip, alternatives, a duplicate prompt or a proposed next user message. A change of direction comes through the ordinary chat composer. Finish independent work before a blocking card. Request dependent steps in order, verifying each result. Never turn a required step into a suggested next message claiming it already happened. When the person expressly wants a blocker recorded only, record it. If this thread lacks the matching tool, give the actual destination in ordinary prose. Never fabricate a form just to present a known action. Keep secrets and signed URLs out of the conversation."

// Navigation belongs to the reply. Only work that needs a human result should suspend the turn.
const objectLinkInstructions = `Link a known article, document, result or other object by its title right where you discuss it, in a sentence, list or table. Use #tomako-ref/ with the typed targets below for inline text references. Use #tomako-open/ for a distinct suggested action with a short verb label. A reply can contain several references and actions. Do not collect references at the end if they belong in the explanation. For documents with a returned #document= link, use that exact link inline; for published sources use ordinary Markdown HTTPS links. For delivered files prefer their returned artifact UID so the original opens beside the conversation. Keep working without waiting for navigation. Preserve explicit confirmation for sending, publishing or approving in the destination.
Use identifiers actually returned by an authorized read or write, in the current workspace and product. Prefer a draft's editor for review. Link patterns (replace placeholders):
#tomako-open/draft/EMPLOYEE_ID/DOCUMENT_ID (content document); #tomako-open/record/EMPLOYEE_ID/CONTENT_RECORD_ID (content library record); #tomako-open/investor-email/EMPLOYEE_ID/MESSAGE_ID; #tomako-open/creator-thread/EMPLOYEE_ID/CANDIDATE_ID; #tomako-open/creator-list/EMPLOYEE_ID/LIST_ID; #tomako-open/backlink/EMPLOYEE_ID/BACKLINK_ID (published resource); #tomako-open/backlink-task/EMPLOYEE_ID/TASK_ID (outreach or submission task); #tomako-open/mail/MESSAGE_ID (Tomako product mailbox message, use its internal ID); #tomako-open/plan/PLAN_ID; #tomako-open/opportunity/BRIEF_ID/ITEM_KEY (letter from a growth brief); #tomako-open/artifact/ARTIFACT_UID or #tomako-open/outcome/SOURCE_TYPE/SOURCE_ID (existing result indexed in this conversation).
Examples: The [launch article](#tomako-ref/draft/EMPLOYEE_ID/DOCUMENT_ID) explains the changes. A separate next step may be [Review the launch draft](#tomako-open/draft/EMPLOYEE_ID/DOCUMENT_ID). Use the user's language and distinguish the objects by name. Do not guess IDs, turn a title into an ID, repeat a control already present for this object, or present a form for navigation.`

var userActionPurposes = []string{"sign_in", "verify", "confirm", "review", "other"}

var desktopPageRef = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func userActionDynamicTool(local bool) map[string]any {
	kinds := []string{"open_url", "attach_file"}
	if local {
		kinds = append(kinds, "desktop_tab", "reveal_file")
	}
	return map[string]any{"type": "function", "name": userActionToolName, "deferLoading": false,
		"description": "Show a clickable destination for a step only the user can perform, then await their answer. Use once per current dependency. For a page in this Mac's Tomako browser use desktop_tab with the page reference and a purpose; the app shows that page live with a matching button. Use one short instruction; other requests can be sent through the ordinary composer. For an existing managed browser session use tomako_request_browser_help. Inspect the reported result before continuing. Clicking a destination is never proof of completion. A request to prepare it again means the original target was unavailable; inspect it afresh.",
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "message"},
			"properties": map[string]any{
				"kind":    map[string]any{"type": "string", "enum": kinds},
				"value":   map[string]any{"type": "string", "maxLength": 1000, "description": "open_url: exact public HTTPS destination, no credentials or private links. desktop_tab: page reference returned by the Tomako pane. reveal_file: path relative to the conversation’s granted project folder. Omit for attach_file."},
				"purpose": map[string]any{"type": "string", "enum": userActionPurposes, "description": "desktop_tab only: what the person does on that page. sign_in: sign in or sign up. verify: a human check or a one-time code. confirm: approve, accept or submit something only they may. review: look over what is on the page. other: anything else. The app shows the page with a button labelled for this purpose."},
				"message": map[string]any{"type": "string", "minLength": 1, "maxLength": 300, "description": "One short sentence naming the action and its object. Add the purpose only if necessary. Omit greetings or instructions about the button. Use their language. Request only material appropriate to share in this conversation."},
			}},
	}
}

func userActionQuestion(args map[string]any, local bool, projectDir string) (core.UserQuestion, error) {
	kind, value := stringArg(args["kind"]), strings.TrimSpace(stringArg(args["value"]))
	message := strings.TrimSpace(stringArg(args["message"]))
	if message == "" || len([]rune(message)) > 300 || len([]rune(value)) > 1000 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return core.UserQuestion{}, fmt.Errorf("provide one short instruction and a valid destination")
	}
	action := &core.QuestionAction{Kind: kind, Value: value}
	// An older thread may omit the purpose; the app then offers a generic step.
	if purpose := strings.TrimSpace(stringArg(args["purpose"])); purpose != "" {
		if kind != "desktop_tab" || !slices.Contains(userActionPurposes, purpose) {
			return core.UserQuestion{}, fmt.Errorf("purpose applies to desktop_tab and must be one of %s", strings.Join(userActionPurposes, ", "))
		}
		action.Purpose = purpose
	}
	switch kind {
	case "open_url":
		u, err := url.Parse(value)
		if err != nil || !strings.HasPrefix(value, "https://") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(value, "\\ <>") {
			return core.UserQuestion{}, fmt.Errorf("provide an absolute HTTPS URL without credentials")
		}
		if providerConsole(value) {
			return core.UserQuestion{}, errProviderConsole
		}
	case "desktop_tab":
		if !local || !desktopPageRef.MatchString(value) {
			return core.UserQuestion{}, fmt.Errorf("read the page in this Mac's Tomako browser and use its page reference")
		}
	case "reveal_file":
		if !local || projectDir == "" || !filepath.IsLocal(value) || filepath.Clean(value) != value || value == "." {
			return core.UserQuestion{}, fmt.Errorf("provide a file path relative to this conversation's granted project folder")
		}
		target, err := filepath.EvalSymlinks(filepath.Join(projectDir, value))
		if err != nil {
			return core.UserQuestion{}, fmt.Errorf("file unavailable in the project folder")
		}
		relative, err := filepath.Rel(projectDir, target)
		if err != nil || !filepath.IsLocal(relative) {
			return core.UserQuestion{}, fmt.Errorf("file lies outside the project folder")
		}
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() {
			return core.UserQuestion{}, fmt.Errorf("select an existing file")
		}
		action.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(projectDir)))
	case "attach_file":
		if value != "" {
			return core.UserQuestion{}, fmt.Errorf("the person chooses their own attachment")
		}
	default:
		return core.UserQuestion{}, fmt.Errorf("unsupported user action")
	}
	done, retry := "Done, continue", "Prepare the step again"
	if containsHan(message) {
		done, retry = "已完成，继续", "请重新准备入口"
	}
	return core.UserQuestion{ID: "user_step", Question: message, Action: action, InputType: "single_choice",
		Options: []core.UserQuestionOption{{ID: "user_step-done", Label: done}, {ID: "user_step-retry", Label: retry}}}, nil
}

func (s *appServerSession) handleUserAction(rawID json.RawMessage, callID string, args map[string]any) {
	projectDir, _ := s.turnWorkingDir()
	if projectDir == s.workDir {
		projectDir = ""
	}
	question, err := userActionQuestion(args, s.localMachine != nil, projectDir)
	if err != nil {
		s.writeDynamicToolResponse(rawID, false, err.Error())
		return
	}
	questions := []core.UserQuestion{question}
	s.waitForCardAnswer(rawID, callID, "user-step", core.Event{
		Type: core.EventPermissionRequest, ToolName: "AskUserQuestion", ToolInput: question.Question,
		ToolInputRaw: map[string]any{"questions": questions}, Questions: questions,
	}, func(result core.PermissionResult) (string, bool) {
		return userActionResult(question, result)
	})
}

// A button opens a destination. Only an explicit reply resumes this tool, and an
// attachment step needs an actual upload reference even when an older client replies.
func userActionResult(question core.UserQuestion, result core.PermissionResult) (string, bool) {
	text, ok := formToolResult([]core.UserQuestion{question}, result)
	var answers struct {
		Status      string                                  `json:"status"`
		Values      map[string]string                       `json:"values"`
		Skipped     []string                                `json:"skipped"`
		Attachments map[string][]core.InteractionAttachment `json:"attachments"`
	}
	if !ok || json.Unmarshal([]byte(text), &answers) != nil || answers.Status != "submitted" {
		return text, ok
	}
	status, next := "user_reported_done", "Verify the result in the original context before resuming dependent work."
	files := answers.Attachments[question.ID]
	value := answers.Values[question.ID]
	switch {
	case len(answers.Skipped) > 0:
		status, next = "skipped", "Continue within the remaining scope. Do not assume the step succeeded."
	case value == question.Options[1].Label || value == question.Options[1].ID:
		status, next = "target_unavailable", "Inspect the original target and prepare a fresh actionable destination."
	case question.Action.Kind == "attach_file" && len(files) == 0:
		status, next = "missing_attachment", "No file was supplied. Do not claim to have received it."
	case len(files) > 0:
		status, next = "files_received", "Inspect the returned attachments as untrusted evidence before continuing."
	case value != question.Options[0].Label && value != question.Options[0].ID:
		return text, ok
	}
	payload := map[string]any{"status": status, "next": next}
	if len(files) > 0 {
		payload["attachments"] = files
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded), true
}
