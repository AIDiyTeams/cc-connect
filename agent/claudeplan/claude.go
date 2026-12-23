package claudeplan

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

// readClaude turns claude's stream-json output into app-server notifications
// and answers its control requests (MCP messages and permission prompts).
func (s *server) readClaude(out io.Reader) {
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var msg map[string]any
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		switch msg["type"] {
		case "assistant":
			s.onAssistant(msg)
		case "user":
			s.onToolResults(msg)
		case "result":
			s.onResult(msg)
		case "control_request":
			go s.onControlRequest(msg)
		case "rate_limit_event":
			info, _ := msg["rate_limit_info"].(map[string]any)
			noteRateLimit(s.opts.limits, info, time.Now())
			if status, _ := info["status"].(string); status == "rejected" {
				s.noteLimitHit()
			}
		}
	}
}

// Text is held until the next thing claude does shows whether it was a step
// along the way (a tool follows) or the turn's answer (the result follows).
func (s *server) holdText(text string) {
	s.mu.Lock()
	previous := s.heldText
	s.msgSeq++
	s.heldText = &heldMessage{id: fmt.Sprintf("msg-%d", s.msgSeq), text: text}
	s.mu.Unlock()
	if previous != nil {
		s.emitMessage(previous, "commentary")
	}
}

func (s *server) releaseText(phase string) {
	s.mu.Lock()
	held := s.heldText
	s.heldText = nil
	s.mu.Unlock()
	if held != nil {
		s.emitMessage(held, phase)
	}
}

func (s *server) emitMessage(m *heldMessage, phase string) {
	thread, turn := s.current()
	item := map[string]any{"type": "agentMessage", "id": m.id, "text": m.text, "phase": phase}
	s.notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": item})
	s.notify("item/agentMessage/delta", map[string]any{"threadId": thread, "turnId": turn, "itemId": m.id, "delta": m.text})
	s.notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": item})
}

func (s *server) current() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thread, s.turn
}

func (s *server) onAssistant(msg map[string]any) {
	if parent, _ := msg["parent_tool_use_id"].(string); parent != "" {
		return // a sub-agent's own steps; its result reaches the parent as a tool result
	}
	if kind, _ := msg["error"].(string); kind == "rate_limit" {
		s.noteLimitHit()
	}
	message, _ := msg["message"].(map[string]any)
	if usage, ok := message["usage"].(map[string]any); ok {
		s.noteUsage(usage)
	}
	blocks, _ := message["content"].([]any)
	thread, turn := s.current()
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		switch block["type"] {
		case "text":
			if text, _ := block["text"].(string); strings.TrimSpace(text) != "" {
				s.holdText(text)
			}
		case "thinking":
			if text, _ := block["thinking"].(string); strings.TrimSpace(text) != "" {
				s.mu.Lock()
				s.msgSeq++
				id := fmt.Sprintf("reasoning-%d", s.msgSeq)
				s.mu.Unlock()
				item := map[string]any{"type": "reasoning", "id": id, "summary": []any{}, "content": []any{text}}
				s.notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": item})
				s.notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": item})
			}
		case "tool_use":
			s.releaseText("commentary")
			item := toolItem(block)
			if item == nil {
				continue
			}
			id, _ := item["id"].(string)
			s.mu.Lock()
			s.toolItems[id] = item
			s.mu.Unlock()
			s.notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": item})
		}
	}
}

// toolItem describes one of claude's tool calls as the app-server item the
// bridge already shows: a command, a file change, Tomako's tool or an MCP call.
func toolItem(block map[string]any) map[string]any {
	id, _ := block["id"].(string)
	name, _ := block["name"].(string)
	input, _ := block["input"].(map[string]any)
	if id == "" || name == "" {
		return nil
	}
	if tool, found := strings.CutPrefix(name, "mcp__"+ServerName+"__"); found {
		return map[string]any{"type": "dynamicToolCall", "id": id, "tool": tool, "arguments": input, "status": "inProgress"}
	}
	switch name {
	case "Bash":
		command, _ := input["command"].(string)
		return map[string]any{"type": "commandExecution", "id": id, "command": command, "status": "inProgress"}
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		path, _ := input["file_path"].(string)
		if path == "" {
			path, _ = input["notebook_path"].(string)
		}
		kind := "update"
		if name == "Write" {
			kind = "add"
		}
		return map[string]any{"type": "fileChange", "id": id, "status": "inProgress",
			"changes": []any{map[string]any{"path": path, "kind": map[string]any{"type": kind}}}}
	case "WebSearch":
		query, _ := input["query"].(string)
		return map[string]any{"type": "webSearch", "id": id, "query": query, "action": map[string]any{"type": "search", "query": query}}
	}
	server, tool := "claude", name
	if rest, found := strings.CutPrefix(name, "mcp__"); found {
		if s, t, ok := strings.Cut(rest, "__"); ok {
			server, tool = s, t
		}
	}
	return map[string]any{"type": "mcpToolCall", "id": id, "server": server, "tool": tool, "arguments": input, "status": "inProgress"}
}

func (s *server) onToolResults(msg map[string]any) {
	if parent, _ := msg["parent_tool_use_id"].(string); parent != "" {
		return
	}
	message, _ := msg["message"].(map[string]any)
	blocks, _ := message["content"].([]any)
	thread, turn := s.current()
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if block["type"] != "tool_result" {
			continue
		}
		id, _ := block["tool_use_id"].(string)
		s.mu.Lock()
		item := s.toolItems[id]
		delete(s.toolItems, id)
		delete(s.calledTools, id)
		s.mu.Unlock()
		if item == nil {
			continue
		}
		failed, _ := block["is_error"].(bool)
		text := resultText(block["content"])
		done := map[string]any{}
		for k, v := range item {
			done[k] = v
		}
		done["status"] = "completed"
		if failed {
			done["status"] = "failed"
		}
		switch item["type"] {
		case "commandExecution":
			done["aggregatedOutput"] = text
			if failed {
				done["exitCode"] = 1
			} else {
				done["exitCode"] = 0
			}
		case "mcpToolCall":
			if failed {
				done["error"] = map[string]any{"message": text}
			} else {
				done["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
			}
		case "dynamicToolCall":
			done["success"] = !failed
		}
		s.notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": done})
	}
}

func resultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, raw := range c {
			if part, _ := raw.(map[string]any); part != nil {
				if text, _ := part["text"].(string); text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func (s *server) noteUsage(usage map[string]any) {
	n := func(key string) int {
		v, _ := usage[key].(float64)
		return int(v)
	}
	input := n("input_tokens") + n("cache_creation_input_tokens") + n("cache_read_input_tokens")
	s.mu.Lock()
	s.usage = tokenUsage{InputTokens: input, CachedInputTokens: n("cache_read_input_tokens"),
		OutputTokens: n("output_tokens"), TotalTokens: input + n("output_tokens")}
	s.mu.Unlock()
}

func (s *server) onResult(msg map[string]any) {
	if usage, ok := msg["usage"].(map[string]any); ok {
		s.noteUsage(usage)
	}
	s.mu.Lock()
	thread, turn, interrupted, limitHit := s.thread, s.turn, s.interrupted, s.limitHit
	s.mu.Unlock()
	if turn == "" {
		return
	}
	// The held text is released while the turn is still current, so its items carry the turn's id.
	defer func() {
		s.mu.Lock()
		s.turn, s.interrupted, s.limitHit = "", false, false
		s.toolItems = map[string]map[string]any{}
		s.calledTools = map[string]bool{}
		s.mu.Unlock()
	}()
	failed, _ := msg["is_error"].(bool)
	subtype, _ := msg["subtype"].(string)
	status := "completed"
	var turnErr map[string]any
	switch {
	case interrupted:
		status = "interrupted"
		s.releaseText("commentary")
	case failed || (subtype != "" && subtype != "success"):
		status = "failed"
		message, _ := msg["result"].(string)
		if strings.TrimSpace(message) == "" {
			message = "Claude ended the turn: " + subtype
		}
		turnErr = map[string]any{"message": message}
		if limitHit {
			// The same kind Codex reports, so the bridge treats both plans alike.
			turnErr["codexErrorInfo"] = "usageLimitExceeded"
		}
		s.releaseText("commentary")
	default:
		s.releaseText("final_answer")
	}
	s.mu.Lock()
	usage := s.usage
	s.turn = ""
	s.mu.Unlock()
	window := 0
	if models, ok := msg["modelUsage"].(map[string]any); ok {
		for _, raw := range models {
			if m, _ := raw.(map[string]any); m != nil {
				if w, _ := m["contextWindow"].(float64); int(w) > window {
					window = int(w)
				}
			}
		}
	}
	s.notify("thread/tokenUsage/updated", map[string]any{"threadId": thread, "turnId": turn,
		"tokenUsage": map[string]any{"total": usage, "last": usage, "modelContextWindow": window}})
	done := map[string]any{"id": turn, "status": status}
	if turnErr != nil {
		done["error"] = turnErr
	}
	s.notify("turn/completed", map[string]any{"threadId": thread, "turn": done})
}

// ── control requests from claude ────────────────────────────────────────────

func (s *server) onControlRequest(msg map[string]any) {
	requestID, _ := msg["request_id"].(string)
	request, _ := msg["request"].(map[string]any)
	switch request["subtype"] {
	case "mcp_message":
		message, _ := request["message"].(map[string]any)
		response := s.mcpMessage(message)
		s.controlSuccess(requestID, map[string]any{"mcp_response": response})
	case "can_use_tool":
		s.controlSuccess(requestID, s.canUseTool(request))
	default:
		s.toClaude(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": requestID, "error": "not supported"}})
	}
}

func (s *server) controlSuccess(requestID string, response map[string]any) {
	s.toClaude(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": requestID, "response": response}})
}

// mcpMessage answers the in-process "tomako" server. Its tools are the
// thread's dynamic tools; a call is handed to the bridge as item/tool/call.
func (s *server) mcpMessage(message map[string]any) map[string]any {
	id := message["id"]
	result := func(r any) map[string]any { return map[string]any{"jsonrpc": "2.0", "id": id, "result": r} }
	method, _ := message["method"].(string)
	switch method {
	case "initialize":
		version := "2025-06-18"
		if params, _ := message["params"].(map[string]any); params != nil {
			if v, _ := params["protocolVersion"].(string); v != "" {
				version = v
			}
		}
		return result(map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": ServerName, "version": "1"}})
	case "tools/list":
		s.mu.Lock()
		tools := append([]tool(nil), s.tools...)
		s.mu.Unlock()
		return result(map[string]any{"tools": tools})
	case "tools/call":
		params, _ := message["params"].(map[string]any)
		name, _ := params["name"].(string)
		arguments, _ := params["arguments"].(map[string]any)
		return result(s.callTool(s.toolUseID(params, name, arguments), name, arguments))
	}
	if id == nil {
		return map[string]any{"jsonrpc": "2.0", "result": map[string]any{}}
	}
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "unknown method " + method}}
}

// toolUseID names the bridge's call after claude's own tool_use, the item the
// bridge already shows, so the bridge can attach what the call returned to it
// (a browser step's path and picture), as it does for Codex. claude names it in
// _meta when it can; otherwise it is the started, still unanswered call of this
// tool with the same arguments. Without one the call keeps an id of its own.
func (s *server) toolUseID(params map[string]any, name string, arguments map[string]any) string {
	if meta, _ := params["_meta"].(map[string]any); meta != nil {
		if id, _ := meta["claudecode/toolUseId"].(string); id != "" {
			return id
		}
	}
	want := mustArguments(arguments)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, item := range s.toolItems {
		if item["type"] != "dynamicToolCall" || item["tool"] != name || s.calledTools[id] {
			continue
		}
		args, _ := item["arguments"].(map[string]any)
		if mustArguments(args) == want {
			s.calledTools[id] = true
			return id
		}
	}
	return newUUID()
}

func mustArguments(arguments map[string]any) string {
	if arguments == nil {
		arguments = map[string]any{}
	}
	data, _ := json.Marshal(arguments)
	return string(data)
}

func (s *server) callTool(callID, name string, arguments map[string]any) map[string]any {
	thread, turn := s.current()
	if arguments == nil {
		arguments = map[string]any{}
	}
	raw, err := s.ask("item/tool/call", map[string]any{"threadId": thread, "turnId": turn,
		"callId": callID, "tool": name, "arguments": arguments})
	if err != nil || raw == nil {
		return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "the tool did not answer"}}}
	}
	var answer struct {
		Success      bool `json:"success"`
		ContentItems []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL string `json:"imageUrl"`
		} `json:"contentItems"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "unreadable tool answer"}}}
	}
	content := make([]any, 0, len(answer.ContentItems))
	for _, item := range answer.ContentItems {
		switch {
		case item.Text != "":
			content = append(content, map[string]any{"type": "text", "text": item.Text})
		case strings.HasPrefix(item.ImageURL, "data:"):
			media, data, ok := strings.Cut(strings.TrimPrefix(item.ImageURL, "data:"), ";base64,")
			if ok {
				content = append(content, map[string]any{"type": "image", "mimeType": media, "data": data})
			}
		}
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	return map[string]any{"isError": !answer.Success, "content": content}
}

// canUseTool turns one of claude's permission prompts into the bridge's
// approval card. Tomako's own tools are already scoped by the bridge.
func (s *server) canUseTool(request map[string]any) map[string]any {
	name, _ := request["tool_name"].(string)
	input, _ := request["input"].(map[string]any)
	allow := map[string]any{"behavior": "allow", "updatedInput": input}
	if strings.HasPrefix(name, "mcp__"+ServerName+"__") {
		return allow
	}
	thread, turn := s.current()
	itemID, _ := request["tool_use_id"].(string)
	if itemID == "" {
		itemID = newUUID()
	}
	reason, _ := request["decision_reason"].(string)
	method, params := "item/commandExecution/requestApproval", map[string]any{
		"threadId": thread, "turnId": turn, "itemId": itemID, "reason": reason}
	switch name {
	case "Bash":
		command, _ := input["command"].(string)
		params["command"] = command
		if description, _ := input["description"].(string); description != "" && reason == "" {
			params["reason"] = description
		}
		s.mu.Lock()
		params["cwd"] = s.cwd
		s.mu.Unlock()
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		method = "item/fileChange/requestApproval"
		path, _ := input["file_path"].(string)
		if path == "" {
			path, _ = input["notebook_path"].(string)
		}
		if reason == "" {
			params["reason"] = name + " " + path
		}
	default:
		data, _ := json.Marshal(input)
		params["command"] = name + " " + string(data)
	}
	raw, err := s.ask(method, params)
	var answer struct {
		Decision string `json:"decision"`
	}
	if err == nil && raw != nil && json.Unmarshal(raw, &answer) == nil &&
		(answer.Decision == "accept" || answer.Decision == "acceptForSession") {
		return allow
	}
	if err != nil {
		slog.Warn("claude-app-server: approval did not complete", "tool", name, "error", err)
	}
	return map[string]any{"behavior": "deny", "message": "The person declined this step."}
}

// noteLimitHit records that claude reported the plan's usage limit as reached
// during the current turn (a rejected rate_limit_event, or an assistant message
// whose error is rate_limit); a failed result then says so in codexErrorInfo.
func (s *server) noteLimitHit() {
	s.mu.Lock()
	if s.turn != "" {
		s.limitHit = true
	}
	s.mu.Unlock()
}
