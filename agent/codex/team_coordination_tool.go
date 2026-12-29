package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/chenhg5/cc-connect/core"
)

// A conversation hands work to the product's AI employees through Portal's CMO
// API. The Agent decides whether, to whom and what; this tool only validates the
// structured arguments and runs the Skills-OL helper outside the Agent sandbox
// with the turn's own authority, which never passes through model arguments.
const teamCoordinationToolName = "tomako_team_coordination"

// The helper bounds its Portal request to 30 seconds; this also covers Node startup.
var teamCoordinationTimeout = 45 * time.Second

const (
	teamCoordinationOutputLimit = 256 * 1024
	teamCoordinationErrorLimit  = 16 * 1024
	// Codex writes the base instructions and every dynamic tool schema into
	// the first rollout line; a larger line is treated as unreadable.
	rolloutSessionMetaLimit = 8 * 1024 * 1024
)

var (
	// The same shapes the helper and Portal accept.
	teamCoordinationIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	teamCoordinationPlanPattern = regexp.MustCompile(`^wp-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// Portal writes the CMO API with raw scope IDs and the helper compares them
	// URI-encoded, so only IDs that need no encoding can match on both sides.
	teamCoordinationScopePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	teamCoordinationRunPattern   = regexp.MustCompile(`^mr-[0-9a-f]{32}$`)
)

// Cloud method actions and the arguments each takes; see method_tool.go. The helper enforces what may leave the computer.
var teamCoordinationMethodActions = map[string][]string{
	"catalog":  {},
	"run":      {"methodId", "requestId", "methodInput"},
	"continue": {"runId", "requestId", "methodInput"},
	"status":   {"runId"},
	"stop":     {"runId"},
	"clear":    {"runId"},
	"download": {"runId", "deliverableIndex"},
}

// The fields each operation carries to the helper; every other schema field
// must be absent or empty for that operation.
var teamCoordinationOperationFields = map[string]map[string]bool{
	"context": {},
	"handoff": {"sourceMessageId": true, "contextMessageIds": true, "employeeId": true, "executionKind": true, "title": true,
		"brief": true, "deliverables": true, "authorized": true},
	"status":  {"planId": true},
	"message": {"planId": true, "sourceMessageId": true, "note": true},
	"outcome": {"planId": true, "outcomeId": true},
	"review":  {"planId": true, "verdict": true, "delivered": true, "note": true},
	"report":  {"sourceMessageId": true, "asks": true, "closing": true},
	"task":    {"title": true, "taskState": true, "ask": true, "taskGoal": true, "taskNow": true},
	"hire":    {"sourceMessageId": true, "kindId": true, "reason": true, "title": true, "brief": true},
	"method": {"methodAction": true, "methodId": true, "runId": true, "requestId": true, "methodInput": true,
		"deliverableIndex": true},
}

var teamCoordinationSchemaFields = map[string]bool{
	"employeeId": true, "planId": true, "executionKind": true, "title": true, "brief": true,
	"sourceMessageId": true, "contextMessageIds": true, "note": true, "outcomeId": true,
	"deliverables": true, "authorized": true, "verdict": true, "delivered": true, "asks": true, "closing": true,
	"methodAction": true, "methodId": true, "runId": true, "requestId": true, "methodInput": true,
	"deliverableIndex": true, "taskState": true, "ask": true, "taskGoal": true, "taskNow": true,
	"kindId": true, "reason": true,
}

// Portal's bounds for what the team card shows; the same numbers as CmoHandoff,
// TeamReview and TeamRequestReport.
const (
	teamCoordinationMaxDeliverables = 8
	teamCoordinationMaxAsks         = 3
)

// A thread keeps the dynamic tools it started with: Codex restores them from the
// thread's session metadata on resume and ignores new ones. A conversation that
// began before this tool existed reaches the same operations through the helper
// the tool wraps, and is told so only while that can be the case.
func teamCoordinationHelperFallback(ownComputer bool) string {
	methods := "method catalog|method run|method continue <runId>|method status <runId>|method stop <runId>|method clear <runId>. " +
		"method run takes {requestId,methodId,input} and method continue takes {requestId,input} on stdin; from your shell they carry " +
		"key points and file names only, never whole files. "
	if ownComputer {
		// Sending the user's material needs the app's own records, which only
		// the tool has; the local broker refuses it.
		methods = "method catalog|method status <runId>|method stop <runId>|method clear <runId>. " +
			"Starting or continuing a method, and downloading its files, is only possible with the tool: without operation=method " +
			"and methodAction=continue on it, tell the user to open a new conversation for that. "
	}
	return "Team coordination fallback: if " + teamCoordinationToolName +
		" is not among your tools in this conversation (a conversation keeps the tools it started with), " +
		"perform the same CMO operations with the Skills-OL helper instead: " +
		"CMO_API='<trusted [CMO_API=...] value of this turn>' node \"${SKILLS_OL_DIR:?}/cmo-handoff.mjs\" " +
		"context|handoff|status <planId>|message <planId>|outcome <planId> <outcomeId>|review <planId>|report|task|hire|" + methods +
		"Use it the same way for methods when the tool has no operation=method or its methodAction has no continue. The helper attaches " +
		"current authority: never read, print or pass tokens or nonces, or hand-write HTTP. handoff takes {sourceMessageId," +
		"contextMessageIds,employeeId,executionKind,title,brief,deliverables,authorized}, message takes {note,sourceMessageId} (either or both), " +
		"review takes {verdict,delivered,note}, report takes {sourceMessageId,asks,closing}, task takes {title,state,ask} (state WORKING, NEEDS_YOU or DONE), hire takes {sourceMessageId,kindId,reason,title,brief}, each as one JSON object on stdin, built with a " +
		"JSON library or quoted heredoc; never shell-interpolate user text. Exit 0 prints the receipt; otherwise " +
		"stderr gives the HTTP status, code and reason."
}

func teamCoordinationDynamicTool() map[string]any {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	return map[string]any{
		"type": "function", "name": teamCoordinationToolName, "deferLoading": false,
		"description": "Coordinate this product's AI employees from this conversation. operation=context returns the hired team " +
			"(each employee's id, kind, title and capabilities), the user source message ids and current handoff receipts. " +
			"operation=handoff submits one task to the employee who does it best (WHO DOES IT: your call, no need to ask) or the one the user named, and returns a receipt " +
			"(accepted means queued, not started or finished). operation=status reads a handoff by planId; " +
			"operation=message sends that handoff's employee the coordinator's own words (note), a later user message (sourceMessageId), or both. " +
			"operation=outcome reads one outcome that handoff's employee saved (outcomeId as listed for that work) with its readable text, " +
			"so a delivery is judged by what was delivered. " +
			"operation=review records your check of a handoff's delivery, shown to the user: verdict, how many deliverables are usable " +
			"(delivered) and note (required when returned). operation=report puts, for the user request the work serves (sourceMessageId), " +
			"the decisions only the user can make (asks) and the closing sentence on the team card. " +
			"operation=task keeps this conversation as a task the user follows from their task list and from a card under your reply. " +
			"Whether a piece of work is a task is decided by the TASKS section of your instructions, not by this description; " +
			"with no such section, do not record. Record it with title and taskState=working. " +
			"Do not ask whether to record it: carry on with the work " +
			"and say in one short sentence that you recorded it as a task. The title names the action and the business result, in the " +
			"user's language; taskGoal says what it is for and taskNow where it stands. Work started from a growth opportunity is a task too. " +
			"Your plan's steps are the task's progress, so keep them current and complete a step only when its result is really done. " +
			"Report again with a new taskNow whenever an output is made or changed, the user settles something, it waits on the user " +
			"(taskState=needs_you with ask; the user sees \"waiting on you\" and the ask next to taskNow, so taskNow then ends at what is done or still running and never mentions waiting, choosing or confirming) or it is delivered (taskState=done; keep needs_you if the user must still act). " +
			"One task per conversation; later calls update it. " +
			"If the receipt says the user does not want it tracked, do not record it again. " +
			"operation=hire puts a card under your reply that lets the user hire a platform employee from context.kinds with hired=false, " +
			"when that employee's own working method would clearly do this kind of work better than you can. It never blocks the work, " +
			"and you weigh how demanding the request is and how closely it matches that employee's job. " +
			"A basic request: do it yourself first, then call hire with sourceMessageId, kindId and reason only, and add one short sentence " +
			"that this employee would do such work better from now on. A demanding request that sits squarely in that employee's job: " +
			"call hire with title and brief (the complete job for the new employee) before doing it, tell the user in a sentence why " +
			"and that the job starts by itself once they hire, and end the turn; if the user says to go ahead without hiring, do it yourself. " +
			"One card per reply, none for an employee already on the team, never for a custom role, and not again for a kind the user declined in this conversation. " +
			"operation=method calls a Tomako cloud method listed in context.methods (methodAction=catalog lists them): " +
			"Use start_<methodId> when offered, otherwise methodAction=run with methodId. Both take a requestId you keep for retries and methodInput. " +
			"Never start the same work twice. The method runs in the cloud and its " +
			"result or the list of what it is missing comes back to this conversation as a new turn, so end your turn after run. " +
			"methodAction=continue answers a run's missing list, and also asks for changes to what this conversation's method delivered " +
			"(always that run, by its runId); status reads a run; stop stops it when the user asks; clear removes the run's cloud copy of " +
			"the user's material when the user wants that (results stay); download (runId, deliverableIndex) saves a delivered file to a " +
			"local path you then move where the user wants, under the usual approvals. " +
			"When the user's request matches a listed method, use it instead of doing that work from memory. The method works from the " +
			"user's own documents, as you would: the local documents the request relies on are sent whole without asking, both those in " +
			"methodInput.files and those named by path in methodInput.sources; add in keyPoints what is not in those files (what the user " +
			"said, what you checked) with each source's local path and position, so the app can send them again later; only base names " +
			"leave. This is the current contract even if an earlier run or your memory says files were declined. A document that is too " +
			"large, over the outbound limit or not a supported type keeps its key points by itself. Set methodInput.keyPointsOnly only " +
			"when the user asked to share only a summary of their documents. Omit files then. Summary-only stays in effect for this run. " +
			"If asked to resupply expired material in that mode, continue with complete=true and the full summary. " +
			"Never put in folders, archives, source code, Git content, environment, key or configuration files, or secrets. " +
			"The app shows the user what was sent; sending never needs the user's agreement, whatever the number of documents, so do not ask. " +
			"A result with needsSources or next says what to do now: follow it, and keep the same requestId unless it says otherwise. " +
			"Tell the user what was sent (the receipt's sent). " +
			"Credentials and request signing are handled by the platform.",
		"inputSchema": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"operation"},
			"properties": map[string]any{
				"operation": map[string]any{"type": "string",
					"enum": []string{"context", "handoff", "status", "message", "outcome", "review", "report", "task", "hire", "method"}},
				"methodAction": map[string]any{"type": "string", "enum": []string{"catalog", "run", "continue", "status", "stop", "clear", "download"}},
				"methodId":     text("method run: the methodId from context.methods."),
				"runId":        text("method continue, status, stop, clear and download: the mr-... runId from a method receipt."),
				"requestId":    text("method run and continue: an id you choose for this call (letters, digits, . _ : -); reuse it on retry."),
				"deliverableIndex": map[string]any{"type": "integer", "minimum": 0, "maximum": 99,
					"description": "method download: position in the receipt's outcome.deliverables, from 0."},
				"methodInput": map[string]any{"type": "object", "additionalProperties": false,
					"description": "method run and continue: what the method needs.",
					"properties": map[string]any{
						"request":   text("The user's request in their words or a faithful summary, up to 4000 characters."),
						"keyPoints": text("Key points and figures from the user's material, each noting its file, up to 20000 characters."),
						"sources": map[string]any{"type": "array", "maxItems": 30,
							"description": "Files the key points came from: the local path (a name only when there is no local file) and position.",
							"items": map[string]any{"type": "object", "additionalProperties": false,
								"properties": map[string]any{
									"path":      text("Local path. The file itself is sent by default, with its base name and no directory."),
									"name":      text("File or page name, when there is no local path."),
									"position":  text("Where in the file: pages, sheets, sections; up to 300 characters. Not sent."),
									"note":      text("What was taken from it, up to 300 characters."),
									"keyPoints": text("Key points of this file alone; required for a file listed in needsSources."),
									"replaces":  text("The old name or path, when this file takes the place of one sent before."),
								}}},
						"files": map[string]any{"type": "array", "maxItems": 20,
							"description": "The local documents the request relies on, sent whole by default " +
								"(pdf, docx, xlsx, pptx, csv, md, images; 20 MB each, 20 per run).",
							"items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"path"},
								"properties": map[string]any{
									"path":     text("Local path."),
									"replaces": text("The old name or path, when this file takes the place of one sent before."),
								}}},
						"keyPointsOnly": map[string]any{"type": "boolean",
							"description": "When the user asked to share only a summary, set true and omit files. Sources remain key points for this run."},
						"locale": text("The user's language, e.g. zh or en."),
						"complete": map[string]any{"type": "boolean",
							"description": "continue only, after METHOD_MATERIAL_EXPIRED or METHOD_KEY_POINTS_ONLY: provide all needed material again, summary only if requested."},
					}},
				"employeeId":      text("handoff: the employee id from operation=context."),
				"planId":          text("status, message, outcome and review: the wp-<uuid> planId from a receipt."),
				"outcomeId":       text("outcome: the id of an outcome listed for that work in TEAM IN THIS CONVERSATION."),
				"executionKind":   map[string]any{"type": "string", "enum": []string{"conversation", "content", "kol_discovery"}},
				"title":           text("handoff: short task title. task: action and business result, up to 120 characters; required the first time."),
				"kindId":          text("hire: kindId of a context.kinds entry with hired=false."),
				"reason":          text("hire: what this employee would do better for this kind of work, one sentence in the user's language, up to 300 characters."),
				"taskState":       map[string]any{"type": "string", "enum": []string{"working", "needs_you", "done"}, "description": "task: where the work stands; working when omitted."},
				"ask":             text("task with taskState=needs_you: the one thing only the user can do or decide, up to 300 characters."),
				"taskGoal":        text("task: what the work is for, the result the user wants, one sentence up to 200 characters; kept when omitted."),
				"taskNow":         text("task: where the work stands, one sentence up to 300 characters; on done, what was delivered and anything left for the user; on needs_you, only what is ready, done or still running, with no clause about waiting for the user or what they must choose or confirm: taskState and ask already show that right beside it; kept when omitted."),
				"brief":           text("Complete task brief in the conversation language"),
				"sourceMessageId": text("handoff and message: the user source message id. report: the user request the work serves."),
				"note": text("message: your own words to the employee about this work, up to 4000 characters. " +
					"review: why it was returned or what the user should know, up to 500 characters in the user's language."),
				"deliverables": map[string]any{"type": "array", "maxItems": teamCoordinationMaxDeliverables,
					"items":       map[string]any{"type": "string"},
					"description": "handoff: up to 8 things the work hands back, each a short phrase in the user's language."},
				"authorized": map[string]any{"type": "array", "maxItems": 1,
					"items": map[string]any{"type": "string", "enum": []string{"publish"}},
					"description": "handoff: [\"publish\"] only when the user's own request in this conversation asks for this content " +
						"to be published or scheduled; the employee then publishes it without asking again. Omit otherwise. " +
						"The receipt's publishAuthorized says whether it was kept."},
				"verdict": map[string]any{"type": "string", "enum": []string{"accepted", "returned"}},
				"delivered": map[string]any{"type": "integer", "minimum": 0, "maximum": teamCoordinationMaxDeliverables,
					"description": "review: how many of the deliverables named at handoff are usable."},
				"asks": map[string]any{"type": "array", "maxItems": teamCoordinationMaxAsks,
					"description": "report: decisions only the user can make, each asked once.",
					"items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"question", "options"},
						"properties": map[string]any{
							"question": text("Up to 300 characters."),
							"options": map[string]any{"type": "array", "minItems": 2, "maxItems": 4,
								"items": map[string]any{"type": "string"}, "description": "2 to 4 short choices, up to 80 characters each."},
						}}},
				"closing": text("report: one closing sentence once every work for the request is settled and checked, up to 300 characters."),
				"contextMessageIds": map[string]any{"type": "array", "maxItems": 30,
					"items": map[string]any{"type": "string"}, "description": "handoff: other relevant user source message ids."},
			},
		},
	}
}

// cmoCoordinationAuthorized: Portal sets the CMO API exactly where it issues the
// cmo.coordinate capability, so both must be present and agree with the task scope.
func cmoCoordinationAuthorized(runtime core.SessionRuntime) bool {
	return runtime.TaskID != "" && strings.TrimSpace(runtime.ImageCapabilityToken) != "" && cmoAPIMatchesScope(runtime)
}

func cmoAPIMatchesScope(runtime core.SessionRuntime) bool {
	return productAPIMatchesScope(runtime, runtime.CmoAPI, "/cmo")
}

// productAPIMatchesScope reports whether address is exactly path under the
// turn's own product, over https.
func productAPIMatchesScope(runtime core.SessionRuntime, address, path string) bool {
	if !teamCoordinationScopePattern.MatchString(runtime.WorkspaceID) || !teamCoordinationScopePattern.MatchString(runtime.BrandID) {
		return false
	}
	api, err := url.Parse(address)
	return err == nil && api.Scheme == "https" && api.Host != "" && api.User == nil && api.Opaque == "" &&
		api.RawQuery == "" && !api.ForceQuery && api.Fragment == "" && api.RawFragment == "" &&
		api.EscapedPath() == "/api/workspaces/"+runtime.WorkspaceID+"/products/"+runtime.BrandID+path
}

// teamCoordinationScript returns Skills-OL's CMO helper; without it the tool is not offered.
func (s *appServerSession) teamCoordinationScript() string {
	return s.webReaderScript("cmo-handoff.mjs")
}

// Dedicated analysis workflows keep exactly the tools they were designed with.
func (s *appServerSession) teamCoordinationToolAvailable() bool {
	// A scheduled run delivers its own task; coordinating the team is for conversations a person is in.
	if s.isBrandAnalysisRuntime() || s.isUserVoiceArchiveRuntime() || s.isUserVoiceJudgmentRuntime() || s.unattended() {
		return false
	}
	s.runtimeMu.RLock()
	authorized := cmoCoordinationAuthorized(s.runtime)
	s.runtimeMu.RUnlock()
	return authorized && s.teamCoordinationScript() != ""
}

func dynamicToolsInclude(params map[string]any, name string) bool {
	tools, _ := params["dynamicTools"].([]map[string]any)
	for _, tool := range tools {
		if tool["name"] == name {
			return true
		}
	}
	return false
}

func resumedThreadHasTeamTool(rolloutPath string) bool {
	return rolloutHasDynamicTool(rolloutPath, teamCoordinationToolName) && rolloutToolEnumIncludes(rolloutPath, teamCoordinationToolName, "methodAction", "continue")
}

// rolloutToolEnumIncludes reports whether the named tool, as the thread restores it, offers a value of one of its
// arguments. A thread keeps the schema it started with; one from before a value existed is told to use the helper.
func rolloutToolEnumIncludes(path, name, property, value string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	line, err := bufio.NewReader(io.LimitReader(file, rolloutSessionMetaLimit)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	var entry struct {
		Payload struct {
			DynamicTools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]struct {
						Enum []any `json:"enum"`
					} `json:"properties"`
				} `json:"inputSchema"`
			} `json:"dynamic_tools"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return false
	}
	for _, tool := range entry.Payload.DynamicTools {
		if tool.Name != name {
			continue
		}
		for _, offered := range tool.InputSchema.Properties[property].Enum {
			if offered == value {
				return true
			}
		}
	}
	return false
}

// rolloutHasDynamicTool reports whether the thread's session metadata, which a
// resume restores, holds the named top-level function. Unreadable means no.
func rolloutHasDynamicTool(path, name string) bool {
	return slices.Contains(rolloutFunctionNames(path), name)
}

func rolloutFunctionNames(path string) []string {
	if path == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	line, err := bufio.NewReader(io.LimitReader(file, rolloutSessionMetaLimit)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	var entry struct {
		Type    string `json:"type"`
		Payload struct {
			DynamicTools []struct {
				Type      string `json:"type"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"dynamic_tools"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "session_meta" {
		return nil
	}
	var names []string
	for _, tool := range entry.Payload.DynamicTools {
		// Canonical specs say "function"; legacy flat specs have no type and no namespace.
		if tool.Namespace == "" && (tool.Type == "function" || tool.Type == "") {
			names = append(names, tool.Name)
		}
	}
	return names
}

type teamCoordinationHandoff struct {
	SourceMessageID   string   `json:"sourceMessageId"`
	ContextMessageIDs []string `json:"contextMessageIds"`
	EmployeeID        string   `json:"employeeId"`
	ExecutionKind     string   `json:"executionKind"`
	Title             string   `json:"title"`
	Brief             string   `json:"brief"`
	Deliverables      []string `json:"deliverables,omitempty"`
	Authorized        []string `json:"authorized,omitempty"`
}

// teamCoordinationRequest maps validated arguments onto the helper's command
// line and stdin. It checks structure only; Portal owns authorization.
func teamCoordinationRequest(arguments map[string]any) (operation string, args []string, stdin []byte, err error) {
	operation, _ = arguments["operation"].(string)
	fields, known := teamCoordinationOperationFields[operation]
	if !known {
		return "", nil, nil, fmt.Errorf("operation must be context, handoff, status, message, outcome, review, report, task, hire or method")
	}
	for key, value := range arguments {
		if key == "operation" {
			continue
		}
		if !teamCoordinationSchemaFields[key] {
			return "", nil, nil, fmt.Errorf("unsupported argument: %s", key)
		}
		if !fields[key] && !emptyToolArgument(value) {
			// Recording a task is a side note to the work: another operation's field carried over from the
			// shared schema means nothing here, and failing on it would lose the task.
			if operation == "task" {
				continue
			}
			return "", nil, nil, fmt.Errorf("%s is not used by operation=%s", key, operation)
		}
	}
	switch operation {
	case "context":
		return operation, nil, nil, nil
	case "status":
		plan, err := teamCoordinationPlanID(arguments["planId"])
		return operation, []string{plan}, nil, err
	case "outcome":
		plan, err := teamCoordinationPlanID(arguments["planId"])
		if err != nil {
			return "", nil, nil, err
		}
		outcome, err := teamCoordinationID(arguments["outcomeId"], "outcomeId")
		if err != nil {
			return "", nil, nil, err
		}
		return operation, []string{plan, outcome}, nil, nil
	case "message":
		plan, err := teamCoordinationPlanID(arguments["planId"])
		if err != nil {
			return "", nil, nil, err
		}
		body := map[string]string{}
		if !emptyToolArgument(arguments["sourceMessageId"]) {
			source, err := teamCoordinationID(arguments["sourceMessageId"], "sourceMessageId")
			if err != nil {
				return "", nil, nil, err
			}
			body["sourceMessageId"] = source
		}
		if !emptyToolArgument(arguments["note"]) {
			note, err := teamCoordinationText(arguments["note"], "note", 4_000)
			if err != nil {
				return "", nil, nil, err
			}
			body["note"] = note
		}
		if len(body) == 0 {
			return "", nil, nil, fmt.Errorf("message needs note, sourceMessageId or both")
		}
		stdin, _ = json.Marshal(body)
		return operation, []string{plan}, stdin, nil
	case "review":
		plan, err := teamCoordinationPlanID(arguments["planId"])
		if err != nil {
			return "", nil, nil, err
		}
		stdin, err = teamCoordinationReview(arguments)
		return operation, []string{plan}, stdin, err
	case "report":
		stdin, err = teamCoordinationReport(arguments)
		return operation, nil, stdin, err
	case "task":
		stdin, err = teamCoordinationTask(arguments)
		return operation, nil, stdin, err
	case "hire":
		stdin, err = teamCoordinationHire(arguments)
		return operation, nil, stdin, err
	case "method":
		args, stdin, err = teamCoordinationMethod(arguments)
		return operation, args, stdin, err
	}
	var handoff teamCoordinationHandoff
	if handoff.SourceMessageID, err = teamCoordinationID(arguments["sourceMessageId"], "sourceMessageId"); err != nil {
		return "", nil, nil, err
	}
	if handoff.EmployeeID, err = teamCoordinationID(arguments["employeeId"], "employeeId"); err != nil {
		return "", nil, nil, err
	}
	handoff.ExecutionKind, _ = arguments["executionKind"].(string)
	if handoff.ExecutionKind != "conversation" && handoff.ExecutionKind != "content" && handoff.ExecutionKind != "kol_discovery" {
		return "", nil, nil, fmt.Errorf("executionKind must be conversation, content or kol_discovery")
	}
	if handoff.Title, err = teamCoordinationText(arguments["title"], "title", 200); err != nil {
		return "", nil, nil, err
	}
	if handoff.Brief, err = teamCoordinationText(arguments["brief"], "brief", 32_000); err != nil {
		return "", nil, nil, err
	}
	handoff.ContextMessageIDs = []string{}
	if value := arguments["contextMessageIds"]; value != nil {
		ids, ok := value.([]any)
		if !ok || len(ids) > 30 {
			return "", nil, nil, fmt.Errorf("contextMessageIds must be an array of at most 30 IDs")
		}
		for _, raw := range ids {
			id, err := teamCoordinationID(raw, "contextMessageIds[]")
			if err != nil {
				return "", nil, nil, err
			}
			handoff.ContextMessageIDs = append(handoff.ContextMessageIDs, id)
		}
	}
	if handoff.Deliverables, err = teamCoordinationTexts(arguments["deliverables"], "deliverables", teamCoordinationMaxDeliverables, 0, 120); err != nil {
		return "", nil, nil, err
	}
	if handoff.Authorized, err = teamCoordinationTexts(arguments["authorized"], "authorized", 1, 0, 20); err != nil {
		return "", nil, nil, err
	}
	for _, item := range handoff.Authorized {
		if item != "publish" {
			return "", nil, nil, fmt.Errorf("authorized accepts only publish")
		}
	}
	stdin, _ = json.Marshal(handoff)
	return operation, nil, stdin, nil
}

// teamCoordinationHire carries the coordinator's hire advice; when to give it, and whether the work waits, is the Agent's call.
func teamCoordinationHire(arguments map[string]any) ([]byte, error) {
	body := map[string]any{}
	for field, limit := range map[string]int{"sourceMessageId": 64, "kindId": 64, "reason": 300} {
		value, err := teamCoordinationText(arguments[field], field, limit)
		if err != nil {
			return nil, err
		}
		body[field] = strings.TrimSpace(value)
	}
	held := !emptyToolArgument(arguments["brief"])
	if held {
		brief, err := teamCoordinationText(arguments["brief"], "brief", 8000)
		if err != nil {
			return nil, err
		}
		body["brief"] = brief
	}
	if held || !emptyToolArgument(arguments["title"]) {
		title, err := teamCoordinationText(arguments["title"], "title", 120)
		if err != nil {
			return nil, err
		}
		body["title"] = strings.TrimSpace(title)
	}
	return json.Marshal(body)
}

// teamCoordinationTask carries where this conversation's work stands; whether it is a task at all is the Agent's call.
func teamCoordinationTask(arguments map[string]any) ([]byte, error) {
	body := map[string]any{}
	if !emptyToolArgument(arguments["title"]) {
		title, err := teamCoordinationText(arguments["title"], "title", 120)
		if err != nil {
			return nil, err
		}
		body["title"] = strings.TrimSpace(title)
	}
	state, _ := arguments["taskState"].(string)
	if state == "" {
		state = "working"
	}
	if state != "working" && state != "needs_you" && state != "done" {
		return nil, fmt.Errorf("taskState must be working, needs_you or done")
	}
	body["state"] = strings.ToUpper(state)
	if !emptyToolArgument(arguments["ask"]) {
		if state != "needs_you" {
			return nil, fmt.Errorf("ask is only for taskState=needs_you")
		}
		ask, err := teamCoordinationText(arguments["ask"], "ask", 300)
		if err != nil {
			return nil, err
		}
		body["ask"] = strings.TrimSpace(ask)
	}
	for field, limit := range map[string]int{"taskGoal": 200, "taskNow": 300} {
		if emptyToolArgument(arguments[field]) {
			continue
		}
		value, err := teamCoordinationText(arguments[field], field, limit)
		if err != nil {
			return nil, err
		}
		body[strings.ToLower(strings.TrimPrefix(field, "task"))] = strings.TrimSpace(value)
	}
	return json.Marshal(body)
}

// teamCoordinationMethod maps a method action onto the helper's arguments; the helper checks the input itself.
func teamCoordinationMethod(arguments map[string]any) ([]string, []byte, error) {
	action, _ := arguments["methodAction"].(string)
	takes, known := teamCoordinationMethodActions[action]
	if !known {
		return nil, nil, fmt.Errorf("methodAction must be catalog, run, continue, status, stop, clear or download")
	}
	for _, field := range []string{"methodId", "runId", "requestId", "methodInput", "deliverableIndex"} {
		if !slices.Contains(takes, field) && !emptyToolArgument(arguments[field]) {
			return nil, nil, fmt.Errorf("%s is not used by methodAction=%s", field, action)
		}
	}
	args := []string{action}
	body := map[string]any{}
	if slices.Contains(takes, "methodId") {
		methodID, err := teamCoordinationID(arguments["methodId"], "methodId")
		if err != nil {
			return nil, nil, err
		}
		body["methodId"] = methodID
	}
	if slices.Contains(takes, "runId") {
		run, _ := arguments["runId"].(string)
		if run = strings.TrimSpace(run); !teamCoordinationRunPattern.MatchString(run) {
			return nil, nil, fmt.Errorf("runId must be a method receipt runId (mr-...)")
		}
		args = append(args, run)
	}
	if slices.Contains(takes, "deliverableIndex") {
		index, ok := arguments["deliverableIndex"].(float64)
		if !ok || index != float64(int(index)) || index < 0 || index > 99 {
			return nil, nil, fmt.Errorf("deliverableIndex must be the position of the deliverable in outcome.deliverables, from 0")
		}
		args = append(args, strconv.Itoa(int(index)))
	}
	if !slices.Contains(takes, "methodInput") {
		return args, nil, nil
	}
	request, input, err := teamCoordinationMethodCall(arguments)
	if err != nil {
		return nil, nil, err
	}
	body["requestId"], body["input"] = request, input
	stdin, err := json.Marshal(body)
	return args, stdin, err
}

func teamCoordinationMethodCall(arguments map[string]any) (string, map[string]any, error) {
	request, err := teamCoordinationID(arguments["requestId"], "requestId")
	if err != nil {
		return "", nil, err
	}
	input, ok := arguments["methodInput"].(map[string]any)
	if !ok || len(input) == 0 {
		return "", nil, fmt.Errorf("methodInput must be an object with request or keyPoints")
	}
	if only, present := input["keyPointsOnly"]; present {
		summary, ok := only.(bool)
		if !ok {
			return "", nil, fmt.Errorf("methodInput.keyPointsOnly must be true or false")
		}
		if files, ok := input["files"].([]any); summary && input["files"] != nil && (!ok || len(files) > 0) {
			return "", nil, fmt.Errorf("omit methodInput.files when keyPointsOnly is true; nothing was sent")
		}
	}
	if complete, present := input["complete"]; present && complete != nil {
		if _, ok := complete.(bool); !ok {
			return "", nil, fmt.Errorf("methodInput.complete must be true or false")
		}
		if complete == true && arguments["methodAction"] != "continue" {
			return "", nil, fmt.Errorf("methodInput.complete applies to methodAction=continue")
		}
	}
	return request, input, nil
}

func teamCoordinationReview(arguments map[string]any) ([]byte, error) {
	body := map[string]any{}
	verdict, _ := arguments["verdict"].(string)
	if verdict != "accepted" && verdict != "returned" {
		return nil, fmt.Errorf("verdict must be accepted or returned")
	}
	body["verdict"] = verdict
	if value := arguments["delivered"]; value != nil {
		count, ok := value.(float64)
		if !ok || count != float64(int(count)) || count < 0 || count > teamCoordinationMaxDeliverables {
			return nil, fmt.Errorf("delivered must count the deliverables named at handoff (0 to %d)", teamCoordinationMaxDeliverables)
		}
		body["delivered"] = int(count)
	}
	if !emptyToolArgument(arguments["note"]) {
		note, err := teamCoordinationText(arguments["note"], "note", 500)
		if err != nil {
			return nil, err
		}
		body["note"] = note
	} else if verdict == "returned" {
		return nil, fmt.Errorf("a returned delivery needs the reason in note")
	}
	stdin, _ := json.Marshal(body)
	return stdin, nil
}

type teamCoordinationAsk struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

func teamCoordinationReport(arguments map[string]any) ([]byte, error) {
	var report struct {
		SourceMessageID string                `json:"sourceMessageId"`
		Asks            []teamCoordinationAsk `json:"asks"`
		Closing         string                `json:"closing,omitempty"`
	}
	var err error
	if report.SourceMessageID, err = teamCoordinationID(arguments["sourceMessageId"], "sourceMessageId"); err != nil {
		return nil, err
	}
	report.Asks = []teamCoordinationAsk{}
	if value := arguments["asks"]; value != nil {
		asks, ok := value.([]any)
		if !ok || len(asks) > teamCoordinationMaxAsks {
			return nil, fmt.Errorf("asks must be an array of at most %d decisions", teamCoordinationMaxAsks)
		}
		for _, raw := range asks {
			ask, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("each ask is {question, options}")
			}
			for key := range ask {
				if key != "question" && key != "options" {
					return nil, fmt.Errorf("unsupported ask field: %s", key)
				}
			}
			question, err := teamCoordinationText(ask["question"], "asks[].question", 300)
			if err != nil {
				return nil, err
			}
			options, err := teamCoordinationTexts(ask["options"], "asks[].options", 4, 2, 80)
			if err != nil {
				return nil, err
			}
			report.Asks = append(report.Asks, teamCoordinationAsk{Question: question, Options: options})
		}
	}
	if !emptyToolArgument(arguments["closing"]) {
		if report.Closing, err = teamCoordinationText(arguments["closing"], "closing", 300); err != nil {
			return nil, err
		}
	}
	stdin, _ := json.Marshal(report)
	return stdin, nil
}

// teamCoordinationTexts reads an optional list of short texts; nil when absent and min is 0.
func teamCoordinationTexts(value any, field string, max, min, chars int) ([]string, error) {
	if value == nil && min == 0 {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok || len(items) > max || len(items) < min {
		return nil, fmt.Errorf("%s must be an array of %d to %d texts", field, min, max)
	}
	var result []string
	for _, raw := range items {
		text, err := teamCoordinationText(raw, field+"[]", chars)
		if err != nil {
			return nil, err
		}
		result = append(result, strings.TrimSpace(text))
	}
	return result, nil
}

func emptyToolArgument(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	}
	return false
}

func teamCoordinationID(value any, field string) (string, error) {
	id, _ := value.(string)
	id = strings.TrimSpace(id)
	if !teamCoordinationIDPattern.MatchString(id) {
		return "", fmt.Errorf("%s must be an ID from operation=context or this turn", field)
	}
	return id, nil
}

func teamCoordinationPlanID(value any) (string, error) {
	plan, _ := value.(string)
	plan = strings.TrimSpace(plan)
	if !teamCoordinationPlanPattern.MatchString(plan) {
		return "", fmt.Errorf("planId must be a receipt planId (wp-<uuid>)")
	}
	return plan, nil
}

// Same bound as the helper: JavaScript string length, i.e. UTF-16 code units.
func teamCoordinationText(value any, field string, max int) (string, error) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" || len(utf16.Encode([]rune(text))) > max {
		return "", fmt.Errorf("%s must be non-empty text up to %d characters", field, max)
	}
	return text, nil
}

type teamCoordinationCall struct {
	cmd       *exec.Cmd
	ctx       context.Context
	cancel    context.CancelFunc
	cleanup   func()
	operation string
	script    string
	args      []string
	stdin     []byte
	secrets   []string
}

// setRequest replaces the helper's arguments and stdin before the call runs.
func (c *teamCoordinationCall) setRequest(args []string, stdin []byte) {
	c.args, c.stdin = args, stdin
	c.cmd.Args = append([]string{c.cmd.Args[0], c.script, c.operation}, args...)
	c.cmd.Stdin = bytes.NewReader(stdin)
}

// discard releases a call that will not run.
func (c *teamCoordinationCall) discard() {
	c.cancel()
	c.cleanup()
}

// prepareTeamCoordination snapshots the turn's authority before any work starts:
// a later turn may rotate the session file but never changes this call's owner.
func (s *appServerSession) prepareTeamCoordination(arguments map[string]any) (*teamCoordinationCall, error) {
	return s.prepareTeamCall(arguments, nil, 0)
}

func (s *appServerSession) prepareTeamCall(arguments map[string]any, owner *methodTurn, budget time.Duration) (*teamCoordinationCall, error) {
	unavailable := fmt.Errorf("team coordination is not available for this turn; state that blocker instead of retrying")
	if !s.teamCoordinationToolAvailable() {
		return nil, unavailable
	}
	operation, args, stdin, err := teamCoordinationRequest(arguments)
	if err != nil {
		return nil, err
	}
	script := s.teamCoordinationScript()
	s.runtimeMu.RLock()
	runtime := s.runtime
	s.runtimeMu.RUnlock()
	if owner != nil && *owner != s.methodTurnFor(runtime) {
		return nil, fmt.Errorf("the turn that asked has ended; nothing was sent")
	}
	if script == "" || !cmoCoordinationAuthorized(runtime) {
		return nil, unavailable
	}
	path, err := updateTaskRuntimeEnv("", runtime)
	if err != nil || path == "" {
		return nil, fmt.Errorf("current team coordination authority is unavailable")
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	timeout, files := teamCoordinationTimeout, 0
	if operation == "method" {
		if input, ok := arguments["methodInput"].(map[string]any); ok {
			list, _ := input["files"].([]any)
			files = len(list)
			// Documents named by path in sources are uploaded whole too, unless the user asked for key points only.
			if only, _ := input["keyPointsOnly"].(bool); !only {
				sources, _ := input["sources"].([]any)
				for _, source := range sources {
					if item, ok := source.(map[string]any); ok && item["path"] != nil && item["path"] != "" {
						files++
					}
				}
			}
			files = min(files, 5)
		}
		timeout = methodTimeout(args[0], files)
	}
	if budget > 0 {
		timeout = min(timeout, budget)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	cmd := exec.CommandContext(ctx, toolNode(), append([]string{script, operation}, args...)...)
	// The helper's own trusted directory, never a workspace the Agent can write.
	cmd.Dir = filepath.Dir(script)
	cmd.Env = core.MergeEnv(os.Environ(), append(append([]string(nil), s.extraEnv...),
		append([]string{"TOMAKO_TASK_ENV_FILE=" + path, "CMO_API=" + runtime.CmoAPI},
			s.methodEnv(runtime, isMethodSend(arguments))...)...))
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = 2 * time.Second
	var secrets []string
	for _, value := range []string{runtime.MachineCapabilityToken, runtime.ImageCapabilityToken, runtime.DocumentCapabilityToken,
		runtime.EmployeeCommandCapabilityToken, runtime.ProductUpdateCapabilityToken, runtime.TaskAuthorityEnvelopeB64} {
		if value = strings.TrimSpace(value); len(value) >= 8 {
			secrets = append(secrets, value)
		}
	}
	return &teamCoordinationCall{cmd: cmd, ctx: ctx, cancel: cancel, cleanup: func() { removeTaskRuntimeEnv(path) },
		operation: operation, script: script, args: args, stdin: stdin, secrets: secrets}, nil
}

// run returns the helper's JSON receipt, or a concise error with Portal's HTTP
// status, code and reason. Neither ever carries the turn's credentials.
func (c *teamCoordinationCall) run() (string, error) {
	defer c.cancel()
	defer c.cleanup()
	stdout := &limitedBuffer{limit: teamCoordinationOutputLimit}
	stderr := &limitedBuffer{limit: teamCoordinationErrorLimit}
	c.cmd.Stdout = stdout
	c.cmd.Stderr = stderr
	if err := c.cmd.Run(); err != nil {
		if errors.Is(c.ctx.Err(), context.DeadlineExceeded) {
			if c.operation == "method" {
				return "", fmt.Errorf("the method call timed out before an answer arrived. Reads can be repeated; " +
					"a run or continue may already be accepted, so retry it with the same requestId and content")
			}
			return "", fmt.Errorf("team coordination %s timed out before Portal answered. Reads can be repeated; "+
				"a handoff or message may already be accepted, so read status or retry it once with the same IDs "+
				"(Portal returns the same plan)", c.operation)
		}
		if c.ctx.Err() != nil {
			return "", fmt.Errorf("team coordination %s was interrupted before a receipt arrived", c.operation)
		}
		return "", c.failure(stderr.Bytes())
	}
	if stdout.truncated {
		return "", fmt.Errorf("team coordination %s receipt exceeds the tool output limit", c.operation)
	}
	receipt := lastJSONLine(stdout.Bytes())
	if receipt == nil {
		return "", fmt.Errorf("team coordination %s returned no receipt; treat it as not done", c.operation)
	}
	return c.redact(string(receipt)), nil
}

func (c *teamCoordinationCall) failure(stderr []byte) error {
	var receipt struct {
		Status  any    `json:"status"`
		Code    any    `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data"`
	}
	line := lastJSONLine(stderr)
	if line == nil || json.Unmarshal(line, &receipt) != nil || strings.TrimSpace(receipt.Message) == "" {
		return fmt.Errorf("team coordination %s failed without a receipt; treat it as not done and state the blocker", c.operation)
	}
	var facts []string
	if receipt.Status != nil {
		facts = append(facts, fmt.Sprintf("HTTP %v", receipt.Status))
	}
	if receipt.Code != nil {
		facts = append(facts, fmt.Sprintf("code %v", receipt.Code))
	}
	message := limitRunes(c.redact(strings.Join(strings.Fields(receipt.Message), " ")), 500)
	if receipt.Data != nil && c.operation == "method" {
		if data, err := json.Marshal(receipt.Data); err == nil && len(data) <= 2000 {
			message += " " + c.redact(string(data))
		}
	}
	if len(facts) == 0 {
		return fmt.Errorf("team coordination %s failed: %s", c.operation, message)
	}
	return fmt.Errorf("team coordination %s failed (%s): %s", c.operation, c.redact(strings.Join(facts, ", ")), message)
}

func (c *teamCoordinationCall) redact(text string) string {
	for _, secret := range c.secrets {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	return text
}

func lastJSONLine(output []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(output), []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		if line := bytes.TrimSpace(lines[i]); len(line) > 0 && json.Valid(line) {
			return line
		}
	}
	return nil
}
