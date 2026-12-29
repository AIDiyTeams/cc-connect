package codex

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Only optional discovery is on the thread startup path. A slow or older
// helper leaves the original coordination tool and its catalog operation intact.
const methodDiscoveryBudget = 1500 * time.Millisecond

var methodNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,57}$`)

// Capture before scheduling a call. Never change the principal between
// discovery, the local plan and the invocation that can actually send files.
type methodTurn struct {
	task, thread, turn, user, chat, api, capability string
}

func (s *appServerSession) methodTurnFor(runtime core.SessionRuntime) methodTurn {
	return methodTurn{runtime.TaskID, s.CurrentSessionID(), s.SteeringTurnID(), runtime.UserID, runtime.ChatSessionID, runtime.CmoAPI, runtime.ImageCapabilityToken}
}

func (s *appServerSession) methodTurn() methodTurn {
	s.runtimeMu.RLock()
	runtime := s.runtime
	s.runtimeMu.RUnlock()
	return s.methodTurnFor(runtime)
}

// Both harnesses send the initiating thread and turn. Older clients omitted
// them. Never give another thread or an earlier turn this turn's authority.
func teamToolHandler(methodID string) sessionToolHandler {
	return func(s *appServerSession, rawID json.RawMessage, call dynamicToolRequest) {
		owner := s.methodTurn()
		if call.ThreadID != "" && call.ThreadID != owner.thread || call.TurnID != "" && call.TurnID != owner.turn {
			s.writeDynamicToolResponse(rawID, false, "tool not available for this turn")
			return
		}
		go func() {
			var output string
			var err error
			if methodID == "" {
				output, err = s.runTeamTool(call.Arguments, owner)
			} else {
				output, err = s.startNamedMethod(owner, methodID, call.CallID, call.Arguments)
			}
			s.writeToolResult(rawID, output, err)
		}()
	}
}

// Deliberately leave employee identities and any new private fields out.
type methodOffer struct {
	ID       string   `json:"methodId"`
	When     string   `json:"whenToUse"`
	Accepts  []string `json:"accepts"`
	Duration string   `json:"typicalDuration"`
	Delivers string   `json:"delivers"`
}

func (s *appServerSession) methodToolsAvailable() bool {
	return s.ownComputer && s.threadTeamTool.Load() && s.teamCoordinationToolAvailable()
}

func (s *appServerSession) discoverMethodTools(owner methodTurn, budget time.Duration) *sessionToolCatalog {
	if !s.methodToolsAvailable() {
		return nil
	}
	rows := s.readMethodOffers(owner, budget)
	for _, row := range rows {
		if strings.TrimSpace(row.When) == "" {
			return nil
		}
	}
	return methodCatalog(rows)
}

func (s *appServerSession) readMethodOffers(owner methodTurn, budget time.Duration) []methodOffer {
	call, err := s.prepareTeamCall(map[string]any{"operation": "method", "methodAction": "catalog"}, &owner, budget)
	if err != nil {
		return nil
	}
	body, err := call.run()
	var rows []methodOffer
	if err != nil || json.Unmarshal([]byte(body), &rows) != nil || owner != s.methodTurn() {
		return nil
	}
	return rows
}

// Continuations can resend earlier documents even if files is empty. Resolve
// the run against the current conversation before accessing any local source.
func (s *appServerSession) checkMethodSend(owner methodTurn, args map[string]any) error {
	methodID, _ := args["methodId"].(string)
	if args["methodAction"] == "continue" {
		runID, _ := args["runId"].(string)
		status, err := s.prepareTeamCall(map[string]any{"operation": "method", "methodAction": "status", "runId": runID}, &owner, 0)
		if err != nil {
			return err
		}
		body, err := status.run()
		var receipt struct {
			RunID    string `json:"runId"`
			MethodID string `json:"methodId"`
		}
		if err != nil || json.Unmarshal([]byte(body), &receipt) != nil || receipt.RunID != strings.TrimSpace(runID) || receipt.MethodID == "" {
			return fmt.Errorf("cannot verify this conversation's method run; nothing was sent")
		}
		methodID = receipt.MethodID
	}
	return s.checkMethodOffer(owner, strings.TrimSpace(methodID))
}

// Check the full catalog on both desktop entry points before resolving a local
// path. The inline projection's size limit must not restrict the legacy tool.
func (s *appServerSession) checkMethodOffer(owner methodTurn, methodID string) error {
	rows := s.readMethodOffers(owner, teamCoordinationTimeout)
	if rows == nil {
		return fmt.Errorf("current method catalog unavailable; nothing was sent")
	}
	matches := 0
	for _, row := range rows {
		if row.ID == methodID {
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("method unavailable for this turn; nothing was sent")
	}
	return nil
}

func (s *appServerSession) offerMethodTools(params map[string]any) {
	if !dynamicToolsInclude(params, teamCoordinationToolName) {
		return
	}
	methods := s.discoverMethodTools(s.methodTurn(), methodDiscoveryBudget)
	if methods == nil {
		return
	}
	tools := params["dynamicTools"].([]map[string]any)
	params["dynamicTools"] = append(tools, methods.schemas(s)...)
	s.methodTools.Store(methods)
}

// Codex restores the original declarations itself. Restore only the matching
// routes, never permissions or descriptions from a local transcript. On use,
// Portal's current catalog must still include the requested method.
func (s *appServerSession) restoreMethodTools(path string) {
	if !s.ownComputer || !s.threadTeamTool.Load() {
		return
	}
	var rows []methodOffer
	for _, name := range rolloutFunctionNames(path) {
		if id, ok := strings.CutPrefix(name, "start_"); ok && methodNamePattern.MatchString(id) {
			rows = append(rows, methodOffer{ID: id})
		}
	}
	s.methodTools.Store(methodCatalog(rows))
}

func methodCatalog(rows []methodOffer) *sessionToolCatalog {
	// Bound the extra model context. The full catalog remains reachable through
	// the original tool if the provider outgrows the inline projection.
	if len(rows) == 0 || len(rows) > 8 {
		return nil
	}
	entries := make([]sessionTool, 0, len(rows))
	for _, row := range rows {
		name := "start_" + row.ID
		if _, builtIn := conversationTools.byName[name]; builtIn || !methodNamePattern.MatchString(row.ID) {
			return nil
		}
		entries = append(entries, sessionTool{
			id: "method." + row.ID, target: "cloud", wireName: name, mode: "async",
			available: (*appServerSession).methodToolsAvailable, unavailable: "cloud method unavailable for this turn",
			schema: func(*appServerSession) map[string]any { return row.schema() },
			handle: teamToolHandler(row.ID),
		})
	}
	catalog, err := newSessionToolCatalog(entries...)
	if err != nil {
		return nil
	}
	return &catalog
}

func (row methodOffer) schema() map[string]any {
	// The coordination declaration returns a fresh schema on each call.
	props := teamCoordinationDynamicTool()["inputSchema"].(map[string]any)["properties"].(map[string]any)
	input := props["methodInput"].(map[string]any)
	delete(input["properties"].(map[string]any), "complete")
	if len(row.Accepts) > 0 {
		input["description"] = "Include the available details. " + limitRunes(strings.Join(row.Accepts, ". "), 700)
	}
	return map[string]any{
		"type": "function", "name": "start_" + row.ID, "deferLoading": false,
		"description": strings.TrimSpace(limitRunes(row.When, 400)+" "+limitRunes(row.Delivers, 400)+" "+limitRunes(row.Duration, 60)) +
			" Start once in Tomako cloud. Follow the team tool's material rules. Reuse requestId on retry. Report sent and end the turn on RUNNING. Use tomako_team_coordination operation=method with runId for follow-up.",
		"inputSchema": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"requestId", "methodInput"},
			"properties": map[string]any{"requestId": props["requestId"], "methodInput": input},
		},
	}
}

func (s *appServerSession) startNamedMethod(owner methodTurn, id, callID string, args map[string]any) (string, error) {
	if len(args) != 2 || args["requestId"] == nil || args["methodInput"] == nil {
		return "", fmt.Errorf("provide only requestId and methodInput")
	}
	request := map[string]any{"operation": "method", "methodAction": "run", "methodId": id, "requestId": args["requestId"], "methodInput": args["methodInput"]}
	if _, input, err := teamCoordinationMethodCall(request); err != nil {
		return "", err
	} else if _, present := input["complete"]; present {
		return "", fmt.Errorf("methodInput.complete is only for continue")
	}
	output, err := s.runTeamTool(request, owner)
	if err != nil {
		return "", err
	}
	return namedMethodReceipt(output, id, callID)
}

// Preserve the provider receipt, including sent/next, and add an explicit
// execution state. Success of the tool transport never means delivery.
func namedMethodReceipt(output, id, callID string) (string, error) {
	var receipt map[string]json.RawMessage
	var run, method, state string
	if json.Unmarshal([]byte(output), &receipt) != nil || json.Unmarshal(receipt["runId"], &run) != nil ||
		!teamCoordinationRunPattern.MatchString(run) || json.Unmarshal(receipt["methodId"], &method) != nil || method != id {
		return "", fmt.Errorf("unconfirmed method receipt; do not start another run, retry with the same requestId and content")
	}
	_ = json.Unmarshal(receipt["status"], &state)
	status := map[string]string{"RUNNING": "running", "WAITING_ANSWER": "needs_input", "DELIVERED": "completed", "STOPPED": "cancelled", "FAILED": "failed"}[state]
	if status == "" {
		status = "unknown"
	}
	receipt["toolReceipt"], _ = json.Marshal(map[string]string{"invocationId": callID, "status": status, "runId": run})
	encoded, err := json.Marshal(receipt)
	return string(encoded), err
}
