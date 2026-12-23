// Package claudeplan runs a conversation on the person's own Claude plan behind
// the Codex app-server protocol the bridge already speaks (agent/codex).
//
// `cc-connect claude-app-server --claude <bin>` reads app-server JSON-RPC on
// stdin and answers on stdout, while it drives Anthropic's unmodified `claude`
// in stream-json mode underneath. The codex session that started it therefore
// keeps everything it does for ChatGPT plans: Tomako's tools, approvals, rules
// and events (docs/architecture/bring-your-own-subscription.md, section 5.4).
//
//   - Tomako's tools (the thread's dynamicTools) reach claude as an in-process
//     MCP server "tomako" over claude's own control channel; each call goes back
//     to the bridge as item/tool/call, so the tools are implemented once.
//   - The application's instructions go in with --append-system-prompt-file;
//     ones that change later (thread/inject_items) lead the next user message.
//   - claude's permission prompts become the app-server approval requests.
//
// The sign-in is claude's own: CLAUDE_CONFIG_DIR points at the Tomako home the
// bridge passes as CODEX_HOME, or is left unset (--own) for the person's
// ~/.claude. Nothing here reads or writes claude's credentials.
package claudeplan

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// ServerName is the MCP server claude sees Tomako's tools under.
const ServerName = "tomako"

// Tools claude would otherwise use for things Tomako does itself (its own
// questions card, schedules and agents), or that need a terminal.
var disallowedTools = []string{
	"AskUserQuestion", "CronCreate", "CronDelete", "CronList", "ScheduleWakeup",
	"RemoteTrigger", "Workflow", "ListAgents", "SendMessage",
}

type options struct {
	claude string
	own    bool
	mcp    map[string]map[string]any // from `-c mcp_servers.<name>.<key>=<toml>`
	model  string
	effort string // claude --effort: one of the levels its model list offers; empty = claude's default
	limits string // file the plan's latest usage readings go to (limits.go)
}

// Serve runs the adapter on stdin/stdout until stdin closes.
func Serve(args []string) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}
	s := newServer(opts, os.Stdout)
	defer s.shutdown()
	return s.readClient(os.Stdin)
}

func parseArgs(args []string) (options, error) {
	opts := options{mcp: map[string]map[string]any{}}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--claude":
			if i+1 < len(args) {
				i++
				opts.claude = args[i]
			}
		case "--own":
			opts.own = true
		case "--limits":
			if i+1 < len(args) {
				i++
				opts.limits = args[i]
			}
		case "-c":
			if i+1 < len(args) {
				i++
				opts.applyOverride(args[i])
			}
		}
	}
	if !filepath.IsAbs(opts.claude) {
		return opts, errors.New("claude-app-server: --claude must be the absolute path of Anthropic's claude")
	}
	return opts, nil
}

// applyOverride keeps the overrides that mean something to claude: the model,
// its effort and the MCP servers the desktop app declares (mcp_servers.<name>.<key>).
func (o *options) applyOverride(kv string) {
	key, raw, ok := strings.Cut(kv, "=")
	if !ok {
		return
	}
	value, ok := tomlValue(raw)
	if !ok {
		return
	}
	if key == "model" {
		o.model, _ = value.(string)
		return
	}
	if key == "model_reasoning_effort" {
		o.effort, _ = value.(string)
		return
	}
	rest, found := strings.CutPrefix(key, "mcp_servers.")
	if !found {
		return
	}
	name, field, ok := strings.Cut(rest, ".")
	if !ok || name == "" || name == ServerName {
		return
	}
	server := o.mcp[name]
	if server == nil {
		server = map[string]any{}
		o.mcp[name] = server
	}
	if env, found := strings.CutPrefix(field, "env."); found {
		envs, _ := server["env"].(map[string]any)
		if envs == nil {
			envs = map[string]any{}
			server["env"] = envs
		}
		envs[env] = value
		return
	}
	server[field] = value
}

// tomlValue reads the TOML literals the bridge writes: strings, booleans,
// numbers, string arrays and inline tables of strings.
func tomlValue(raw string) (any, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) == nil {
		return v, true
	}
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		table := map[string]any{}
		body := strings.TrimSpace(raw[1 : len(raw)-1])
		for _, part := range splitTopLevel(body) {
			k, val, ok := strings.Cut(part, "=")
			if !ok {
				return nil, false
			}
			parsed, ok := tomlValue(val)
			if !ok {
				return nil, false
			}
			table[strings.Trim(strings.TrimSpace(k), `"`)] = parsed
		}
		return table, true
	}
	if strings.HasPrefix(raw, "'") && strings.HasSuffix(raw, "'") && len(raw) >= 2 {
		return raw[1 : len(raw)-1], true
	}
	return nil, false
}

func splitTopLevel(s string) []string {
	var parts []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && quoted:
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == '[' || c == '{'):
			depth++
		case !quoted && (c == ']' || c == '}'):
			depth--
		case !quoted && depth == 0 && c == ',':
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	if strings.TrimSpace(s[start:]) != "" {
		parts = append(parts, s[start:])
	}
	return parts
}

type tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema any    `json:"inputSchema"`
}

type server struct {
	opts options

	outMu sync.Mutex
	out   io.Writer

	nextID  atomic.Int64
	waitMu  sync.Mutex
	waiting map[int64]chan json.RawMessage

	mu           sync.Mutex
	proc         *exec.Cmd
	claudeIn     io.WriteCloser
	claudeOut    sync.Mutex
	thread       string
	cwd          string
	model        string
	effort       string
	mode         string
	scratch      string // the conversation's own temporary directory, "" without one
	sandbox      string // the sandbox settings claude last got, as JSON
	tools        []tool
	promptFile   string
	pendingNotes []string
	turn         string
	turnSeq      int
	interrupted  bool
	limitHit     bool // claude said this turn hit the plan's usage limit
	heldText     *heldMessage
	msgSeq       int
	toolItems    map[string]map[string]any // tool_use id → started item
	calledTools  map[string]bool           // tool_use ids already handed to the bridge
	usage        tokenUsage
}

type heldMessage struct{ id, text string }

type tokenUsage struct {
	InputTokens           int `json:"inputTokens"`
	CachedInputTokens     int `json:"cachedInputTokens"`
	OutputTokens          int `json:"outputTokens"`
	ReasoningOutputTokens int `json:"reasoningOutputTokens"`
	TotalTokens           int `json:"totalTokens"`
}

func newServer(opts options, out io.Writer) *server {
	return &server{opts: opts, out: out, waiting: map[int64]chan json.RawMessage{}, toolItems: map[string]map[string]any{}, calledTools: map[string]bool{}, model: opts.model, effort: opts.effort}
}

// ── client side (the bridge, speaking app-server JSON-RPC) ──────────────────

func (s *server) send(msg map[string]any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, _ = s.out.Write(append(data, '\n'))
}

func (s *server) notify(method string, params map[string]any) {
	s.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (s *server) reply(id json.RawMessage, result any) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *server) fail(id json.RawMessage, code int, message string) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// ask sends a request to the bridge and waits for its result.
func (s *server) ask(method string, params map[string]any) (json.RawMessage, error) {
	id := s.nextID.Add(1)
	ch := make(chan json.RawMessage, 1)
	s.waitMu.Lock()
	s.waiting[id] = ch
	s.waitMu.Unlock()
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	result, ok := <-ch
	if !ok {
		return nil, errors.New("the bridge closed")
	}
	return result, nil
}

func (s *server) readClient(in io.Reader) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			s.handleRequest(msg.ID, msg.Method, msg.Params)
		case msg.Method == "" && len(msg.ID) > 0:
			var id int64
			if json.Unmarshal(msg.ID, &id) != nil {
				continue
			}
			s.waitMu.Lock()
			ch := s.waiting[id]
			delete(s.waiting, id)
			s.waitMu.Unlock()
			if ch != nil {
				if len(msg.Error) > 0 && string(msg.Error) != "null" {
					ch <- nil
				} else {
					ch <- msg.Result
				}
			}
		}
	}
	return scanner.Err()
}

func (s *server) handleRequest(id json.RawMessage, method string, raw json.RawMessage) {
	var params map[string]any
	_ = json.Unmarshal(raw, &params)
	switch method {
	case "initialize":
		s.reply(id, map[string]any{"userAgent": "tomako-claude-plan"})
	case "thread/start", "thread/resume":
		thread, err := s.startThread(method == "thread/resume", params)
		if err != nil {
			s.fail(id, -32000, err.Error())
			return
		}
		s.mu.Lock()
		model, effort := s.model, s.effort
		s.mu.Unlock()
		reply := map[string]any{"thread": map[string]any{"id": thread}, "model": model, "reasoningEffort": nil}
		if effort != "" {
			reply["reasoningEffort"] = effort
		}
		s.reply(id, reply)
		s.notify("thread/started", map[string]any{"thread": map[string]any{"id": thread}})
	case "thread/inject_items":
		s.injectItems(params)
		s.reply(id, map[string]any{})
	case "turn/start":
		turn, err := s.startTurn(params)
		if err != nil {
			s.fail(id, -32000, err.Error())
			return
		}
		s.reply(id, map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}})
	case "turn/steer":
		turn, err := s.steer(params)
		if err != nil {
			s.fail(id, -32000, err.Error())
			return
		}
		s.reply(id, map[string]any{"turnId": turn})
	case "turn/interrupt":
		s.interrupt()
		s.reply(id, map[string]any{})
	case "account/rateLimits/read":
		// claude offers no structured plan limits; nothing is shown.
		s.reply(id, map[string]any{"rateLimits": map[string]any{}})
	case "model/list":
		s.reply(id, map[string]any{"data": []any{}})
	case "thread/unsubscribe", "thread/compact/start":
		s.reply(id, map[string]any{})
	default:
		s.fail(id, -32601, "not supported on a Claude plan: "+method)
	}
}

// ── claude process ───────────────────────────────────────────────────────────

func (s *server) startThread(resume bool, params map[string]any) (string, error) {
	thread, err := s.launch(resume, params)
	if err != nil {
		return "", err
	}
	s.toClaude(map[string]any{"type": "control_request", "request_id": "init", "request": map[string]any{
		"subtype": "initialize", "sdkMcpServers": []string{ServerName}}})
	return thread, nil
}

func (s *server) launch(resume bool, params map[string]any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc != nil {
		return "", errors.New("this process already runs a conversation")
	}
	thread, _ := params["threadId"].(string)
	if resume && thread == "" {
		return "", errors.New("thread/resume needs a threadId")
	}
	if !resume {
		thread = newUUID()
	}
	if cwd, _ := params["cwd"].(string); cwd != "" {
		s.cwd = cwd
	}
	if model, _ := params["model"].(string); model != "" {
		s.model = model
	}
	if config, _ := params["config"].(map[string]any); config != nil {
		s.scratch, _ = config["shell_environment_policy.set.TMPDIR"].(string)
		if effort, _ := config["model_reasoning_effort"].(string); effort != "" {
			s.effort = effort
		}
	}
	s.tools = parseTools(params["dynamicTools"])
	s.mode = permissionMode(params["approvalPolicy"], params["sandbox"], params["approvalsReviewer"])
	instructions, _ := params["developerInstructions"].(string)
	if base, _ := params["baseInstructions"].(string); strings.TrimSpace(base) != "" {
		instructions = strings.TrimSpace(base + "\n\n" + instructions)
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-prompt-tool", "stdio", "--strict-mcp-config", "--mcp-config", s.mcpConfig(),
		"--disallowedTools", strings.Join(disallowedTools, ",")}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if s.effort != "" {
		args = append(args, "--effort", s.effort)
	}
	if s.mode != "" {
		args = append(args, "--permission-mode", s.mode)
	}
	if s.mode == "auto" {
		s.sandbox = sandboxJSON(s.mode, s.scratchRoots())
		args = append(args, "--settings", s.sandbox)
	}
	if strings.TrimSpace(instructions) != "" {
		file, err := writePromptFile(instructions)
		if err != nil {
			return "", err
		}
		s.promptFile = file
		args = append(args, "--append-system-prompt-file", file)
	}
	if resume {
		args = append(args, "--resume", thread)
	} else {
		args = append(args, "--session-id", thread)
	}
	cmd := exec.Command(s.opts.claude, args...)
	cmd.Dir = s.cwd
	cmd.Env = withScratch(claudeEnv(os.Environ(), s.opts.own), s.scratch)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start Anthropic's claude: %w", err)
	}
	s.proc, s.claudeIn, s.thread = cmd, in, thread
	go s.readClaude(out)
	go func() {
		err := cmd.Wait()
		s.claudeExited(err)
	}()
	return thread, nil
}

// claudeEnv is the bridge's environment for claude: its sign-in home comes from
// CODEX_HOME unless the person's own ~/.claude is used. Anthropic API keys and
// provider overrides are dropped so the turn can only run on the plan.
func claudeEnv(env []string, own bool) []string {
	out := make([]string, 0, len(env)+1)
	home := ""
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		switch {
		case key == "CODEX_HOME":
			home = value
			continue
		case key == "CLAUDE_CONFIG_DIR", key == "CLAUDECODE",
			strings.HasPrefix(key, "ANTHROPIC_"), strings.HasPrefix(key, "CLAUDE_CODE_USE_"),
			key == "CLAUDE_CODE_OAUTH_TOKEN", key == "OPENAI_API_KEY":
			continue
		}
		out = append(out, kv)
	}
	if !own && home != "" {
		out = append(out, "CLAUDE_CONFIG_DIR="+home)
	}
	return append(out, "DISABLE_AUTOUPDATER=1")
}

// scratchRoots are the folders claude's sandbox must let commands write for their temporary files.
func (s *server) scratchRoots() []string {
	if !filepath.IsAbs(s.scratch) {
		return nil
	}
	return []string{s.scratch}
}

// withScratch gives claude and its commands the conversation's own temporary directory, which Codex gets through
// its shell environment policy. Sandboxed commands get their TMPDIR from CLAUDE_CODE_TMPDIR instead.
func withScratch(env []string, scratch string) []string {
	if !filepath.IsAbs(scratch) {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "TMPDIR=") && !strings.HasPrefix(kv, "CLAUDE_CODE_TMPDIR=") {
			out = append(out, kv)
		}
	}
	return append(out, "TMPDIR="+scratch, "CLAUDE_CODE_TMPDIR="+scratch)
}

func (s *server) mcpConfig() string {
	servers := map[string]any{ServerName: map[string]any{"type": "sdk", "name": ServerName}}
	for name, server := range s.opts.mcp {
		if command, _ := server["command"].(string); command != "" {
			entry := map[string]any{"type": "stdio", "command": command}
			if args, ok := server["args"].([]any); ok {
				entry["args"] = args
			}
			if env, ok := server["env"].(map[string]any); ok {
				entry["env"] = env
			}
			servers[name] = entry
		} else if url, _ := server["url"].(string); url != "" {
			servers[name] = map[string]any{"type": "http", "url": url}
		}
	}
	data, _ := json.Marshal(map[string]any{"mcpServers": servers})
	return string(data)
}

func writePromptFile(text string) (string, error) {
	file, err := os.CreateTemp("", "tomako-claude-rules-*.md")
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err := file.WriteString(text); err != nil {
		return "", err
	}
	return file.Name(), nil
}

func (s *server) toClaude(msg map[string]any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.mu.Lock()
	in := s.claudeIn
	s.mu.Unlock()
	if in == nil {
		return
	}
	s.claudeOut.Lock()
	defer s.claudeOut.Unlock()
	_, _ = in.Write(append(data, '\n'))
}

func (s *server) shutdown() {
	s.mu.Lock()
	in, proc, file := s.claudeIn, s.proc, s.promptFile
	s.mu.Unlock()
	if in != nil {
		_ = in.Close()
	}
	if proc != nil && proc.Process != nil {
		_ = proc.Process.Kill()
	}
	if file != "" {
		_ = os.Remove(file)
	}
}

func (s *server) claudeExited(err error) {
	s.mu.Lock()
	turn, thread := s.turn, s.thread
	s.turn, s.proc, s.claudeIn = "", nil, nil
	s.mu.Unlock()
	message := "Anthropic's claude stopped"
	if err != nil {
		message += ": " + err.Error()
	}
	if turn != "" {
		s.notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{
			"id": turn, "status": "failed", "error": map[string]any{"message": message}}})
	} else {
		s.notify("error", map[string]any{"threadId": thread, "error": map[string]any{"message": message}})
	}
}

// ── turns ────────────────────────────────────────────────────────────────────

func (s *server) injectItems(params map[string]any) {
	items, _ := params["items"].([]any)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		content, _ := item["content"].([]any)
		for _, part := range content {
			if p, _ := part.(map[string]any); p != nil {
				if text, _ := p["text"].(string); strings.TrimSpace(text) != "" {
					s.pendingNotes = append(s.pendingNotes, text)
				}
			}
		}
	}
}

func (s *server) startTurn(params map[string]any) (string, error) {
	s.mu.Lock()
	if s.proc == nil {
		s.mu.Unlock()
		return "", errors.New("no conversation is running")
	}
	if s.turn != "" {
		s.mu.Unlock()
		return "", errors.New("a turn is already running")
	}
	s.turnSeq++
	turn := fmt.Sprintf("turn-%d", s.turnSeq)
	s.turn, s.interrupted, s.limitHit, s.heldText, s.usage = turn, false, false, nil, tokenUsage{}
	notes := s.pendingNotes
	s.pendingNotes = nil
	thread := s.thread
	mode := permissionMode(params["approvalPolicy"], sandboxType(params["sandboxPolicy"]), params["approvalsReviewer"])
	modeChanged := mode != "" && mode != s.mode
	if modeChanged {
		s.mode = mode
	}
	sandbox := ""
	if s.mode == "auto" || s.sandbox != "" {
		sandbox = sandboxJSON(s.mode, append(s.scratchRoots(), writableRoots(params["sandboxPolicy"])...))
	}
	sandboxChanged := sandbox != "" && sandbox != s.sandbox
	if sandboxChanged {
		s.sandbox = sandbox
	}
	model, _ := params["model"].(string)
	modelChanged := model != "" && model != s.model
	if modelChanged {
		s.model = model
	}
	effort, _ := params["effort"].(string)
	effortChanged := effort != "" && effort != s.effort
	if effortChanged {
		s.effort = effort
	}
	s.mu.Unlock()

	if modeChanged {
		s.toClaude(controlRequest("set_permission_mode", map[string]any{"mode": mode}))
	}
	if sandboxChanged {
		s.toClaude(controlRequest("apply_flag_settings", map[string]any{"settings": json.RawMessage(sandbox)}))
	}
	if modelChanged {
		s.toClaude(controlRequest("set_model", map[string]any{"model": model}))
	}
	if effortChanged {
		// claude's own setting for the session's effort (as its /effort sets it).
		s.toClaude(controlRequest("apply_flag_settings", map[string]any{"settings": map[string]any{"effortLevel": effort}}))
	}
	content := make([]any, 0, 2)
	if len(notes) > 0 {
		content = append(content, map[string]any{"type": "text", "text": "<tomako-instructions>\n" +
			strings.Join(notes, "\n\n") + "\n</tomako-instructions>"})
	}
	content = append(content, userContent(params["input"])...)
	s.notify("turn/started", map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "inProgress"}})
	s.toClaude(map[string]any{"type": "user", "session_id": thread,
		"message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil})
	return turn, nil
}

// steer adds the person's message to the running turn; claude reads it when
// its current step ends.
func (s *server) steer(params map[string]any) (string, error) {
	s.mu.Lock()
	turn, thread := s.turn, s.thread
	s.mu.Unlock()
	if expected, _ := params["expectedTurnId"].(string); turn == "" || expected != "" && expected != turn {
		return "", errors.New("no such turn is running")
	}
	content := userContent(params["input"])
	if len(content) == 0 {
		return "", errors.New("nothing to send")
	}
	s.toClaude(map[string]any{"type": "user", "session_id": thread,
		"message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil})
	return turn, nil
}

func userContent(raw any) []any {
	inputs, _ := raw.([]any)
	content := make([]any, 0, len(inputs))
	for _, item := range inputs {
		input, _ := item.(map[string]any)
		switch input["type"] {
		case "text":
			if text, _ := input["text"].(string); text != "" {
				content = append(content, map[string]any{"type": "text", "text": text})
			}
		case "localImage":
			if path, _ := input["path"].(string); path != "" {
				if block, ok := imageBlock(path); ok {
					content = append(content, block)
				}
			}
		}
	}
	return content
}

func (s *server) interrupt() {
	s.mu.Lock()
	running := s.turn != ""
	s.interrupted = running
	s.mu.Unlock()
	if running {
		s.toClaude(controlRequest("interrupt", nil))
	}
}

func controlRequest(subtype string, fields map[string]any) map[string]any {
	request := map[string]any{"subtype": subtype}
	for k, v := range fields {
		request[k] = v
	}
	return map[string]any{"type": "control_request", "request_id": newUUID(), "request": request}
}

func imageBlock(path string) (map[string]any, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 20<<20 {
		return nil, false
	}
	media := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	switch media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, false
	}
	return map[string]any{"type": "image", "source": map[string]any{
		"type": "base64", "media_type": media, "data": base64.StdEncoding.EncodeToString(data)}}, true
}

// permissionMode maps the thread's Codex approval policy and sandbox to
// claude's permission mode: "never" asks nobody (full access only when the
// sandbox is off, else claude's own auto mode); an automatic reviewer is that same
// auto mode; anything else asks the person.
func permissionMode(approval, sandbox, reviewer any) string {
	policy, _ := approval.(string)
	box, _ := sandbox.(string)
	switch policy {
	case "":
		return ""
	case "never":
		if box == "danger-full-access" || box == "dangerFullAccess" {
			return "bypassPermissions"
		}
		return "auto"
	}
	if reviewer == "auto_review" {
		return "auto"
	}
	return "default"
}

// sandboxSettings keeps claude's own sandbox on exactly when its auto mode decides alone. auto mode judges a command
// by what it says, so `bash report.sh` passes even when the script quietly uploads a key or deletes a file; inside the
// sandbox those steps fail (writes outside the working folder, unlisted hosts) and claude must ask to leave it, which
// auto mode then judges with that reason in view, as Codex's workspace sandbox and automatic review do. Sandboxed
// commands need no question. Asking every step and full access keep claude's behaviour without it. Like Codex's
// workspace sandbox it may also write the temporary folders and the folders granted on this computer, and serve a
// local preview.
func sandboxSettings(mode string, roots []string) map[string]any {
	write := append([]string{"/tmp", "/private/tmp"}, roots...)
	return map[string]any{"sandbox": map[string]any{
		"enabled":                  mode == "auto",
		"autoAllowBashIfSandboxed": true,
		"network":                  map[string]any{"allowLocalBinding": true},
		"filesystem":               map[string]any{"allowWrite": write},
	}}
}

func sandboxJSON(mode string, roots []string) string {
	data, _ := json.Marshal(sandboxSettings(mode, roots))
	return string(data)
}

// writableRoots are the extra folders a workspace-write turn may write (the folders granted on this computer).
func writableRoots(policy any) []string {
	p, _ := policy.(map[string]any)
	list, _ := p["writableRoots"].([]any)
	roots := make([]string, 0, len(list))
	for _, item := range list {
		if root, _ := item.(string); root != "" {
			roots = append(roots, root)
		}
	}
	return roots
}

func sandboxType(policy any) string {
	if p, ok := policy.(map[string]any); ok {
		kind, _ := p["type"].(string)
		return kind
	}
	kind, _ := policy.(string)
	return kind
}

func parseTools(raw any) []tool {
	list, _ := raw.([]any)
	tools := make([]tool, 0, len(list))
	for _, item := range list {
		t, _ := item.(map[string]any)
		name, _ := t["name"].(string)
		if name == "" {
			continue
		}
		description, _ := t["description"].(string)
		schema := t["inputSchema"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, tool{Name: name, Description: description, InputSchema: schema})
	}
	return tools
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
