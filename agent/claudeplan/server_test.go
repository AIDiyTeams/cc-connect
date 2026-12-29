package claudeplan

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestMain lets this test binary stand in for claude: with FAKE_CLAUDE set it
// plays one scripted conversation on stdin/stdout (fakeClaude).
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_CLAUDE") != "" {
		fakeClaude()
		return
	}
	os.Exit(m.Run())
}

// fakeClaude answers like claude 2.1.334 in stream-json mode: it asks the host's
// "tomako" MCP server for its tools, calls one, asks permission for a command,
// then answers and reports usage.
func fakeClaude() {
	record, _ := os.Create(os.Getenv("FAKE_CLAUDE"))
	defer record.Close()
	_, _ = record.WriteString(strings.Join(os.Args[1:], "\x00") + "\n" + "CLAUDE_CONFIG_DIR=" + os.Getenv("CLAUDE_CONFIG_DIR") + "\n")
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	out := json.NewEncoder(os.Stdout)
	var backlog []map[string]any
	next := func() map[string]any {
		if len(backlog) > 0 {
			msg := backlog[0]
			backlog = backlog[1:]
			return msg
		}
		for in.Scan() {
			var msg map[string]any
			if json.Unmarshal(in.Bytes(), &msg) == nil {
				return msg
			}
		}
		os.Exit(0)
		return nil
	}
	ask := func(id string, request map[string]any) map[string]any {
		_ = out.Encode(map[string]any{"type": "control_request", "request_id": id, "request": request})
		var later []map[string]any
		for {
			msg := next()
			if msg["type"] == "control_response" {
				resp, _ := msg["response"].(map[string]any)
				if resp["request_id"] == id {
					inner, _ := resp["response"].(map[string]any)
					backlog = append(later, backlog...)
					return inner
				}
				continue
			}
			later = append(later, msg)
		}
	}
	for msg := next(); msg["type"] != "control_request"; msg = next() {
	}
	_ = out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": "init"}})
	list := ask("m1", map[string]any{"subtype": "mcp_message", "server_name": "tomako",
		"message": map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}})
	_, _ = record.WriteString("TOOLS " + mustJSON(list) + "\n")
	for {
		user := next()
		if user["type"] == "control_request" {
			_, _ = record.WriteString("CONTROL " + mustJSON(user["request"]) + "\n")
			continue
		}
		if user["type"] != "user" {
			continue
		}
		_, _ = record.WriteString("USER " + mustJSON(user["message"]) + "\n")
		_ = out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "Looking it up."},
			map[string]any{"type": "tool_use", "id": "tu1", "name": "mcp__tomako__tomako_web_search", "input": map[string]any{"query": "x"}},
		}}})
		called := ask("m2", map[string]any{"subtype": "mcp_message", "server_name": "tomako",
			"message": map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
				"params": map[string]any{"name": "tomako_web_search", "arguments": map[string]any{"query": "x"}}}})
		_, _ = record.WriteString("CALLED " + mustJSON(called) + "\n")
		_ = out.Encode(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "pong"}}}})
		_ = out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "tu2", "name": "Bash", "input": map[string]any{"command": "ls"}}}}})
		permission := ask("p1", map[string]any{"subtype": "can_use_tool", "tool_name": "Bash",
			"input": map[string]any{"command": "ls"}, "tool_use_id": "tu2"})
		_, _ = record.WriteString("PERMISSION " + mustJSON(permission) + "\n")
		_ = out.Encode(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu2", "content": "a.txt"}}}})
		_ = out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "Found a.txt."}}}})
		_ = out.Encode(map[string]any{"type": "result", "subtype": "success", "is_error": false,
			"usage":      map[string]any{"input_tokens": 10, "cache_read_input_tokens": 90, "output_tokens": 5},
			"modelUsage": map[string]any{"claude-opus": map[string]any{"contextWindow": 200000}}})
	}
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

type bridge struct {
	t     *testing.T
	in    io.WriteCloser
	lines chan map[string]any
}

func (b *bridge) send(msg map[string]any) {
	data, _ := json.Marshal(msg)
	_, _ = b.in.Write(append(data, '\n'))
}

// until reads the adapter's output, answering its requests with answer, until
// stop matches; it returns every message read.
func (b *bridge) until(stop func(map[string]any) bool, answer func(map[string]any) any) []map[string]any {
	var seen []map[string]any
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg := <-b.lines:
			seen = append(seen, msg)
			if msg["method"] != nil && msg["id"] != nil && answer != nil {
				b.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": answer(msg)})
			}
			if stop(msg) {
				return seen
			}
		case <-deadline:
			b.t.Fatalf("timed out; read %s", mustJSON(seen))
		}
	}
}

func TestClaudePlanMCPConfigAcceptsOwnHomeArgs(t *testing.T) {
	// ownHomeArgs serializes each desktop server as one inline TOML table,
	// including paths with spaces and a nested environment table.
	opts, err := parseArgs([]string{"--claude", "/app/claude",
		"-c", `mcp_servers.tomako_desktop_browser={args = ["/app/browser-mcp.mjs"], command = "/Applications/Tomako Dev.app/Contents/MacOS/Tomako", default_tools_approval_mode = "approve", env = {ELECTRON_RUN_AS_NODE = "1", TOMAKO_BROWSER_SOCKET = "/tmp/Browser, Dev/socket=a"}, startup_timeout_sec = 20, tool_timeout_sec = 90}`,
		"-c", `mcp_servers.tomako_desktop_computer={args = ["/app/computer-mcp.mjs"], command = "/app/node", enabled = true, env = {ELECTRON_RUN_AS_NODE = "1"}}`,
		"-c", `mcp_servers.tomako_desktop_computer.env.TOMAKO_STEP_SHOTS_DIR="/tmp/step shots"`,
		"-c", `mcp_servers.legacy.url="https://example.org/mcp"`,
		"-c", `mcp_servers.tomako={command = "/invalid"}`,
		"-c", `mcp_servers.tomako.url="https://invalid.example"`,
		"-c", `mcp_servers.off={command = "/invalid", enabled = false}`,
		"-c", `mcp_servers.off.args=["--ignored"]`,
		"-c", `mcp_servers.disabled.url="https://invalid.example"`,
		"-c", `mcp_servers.disabled.enabled=false`,
		"-c", `mcp_servers.invalid={command = "/invalid", enabled = "false"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(newServer(opts, io.Discard).mcpConfig()), &cfg); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		ServerName: {"type": "sdk", "name": ServerName},
		"tomako_desktop_browser": {
			"type": "stdio", "command": "/Applications/Tomako Dev.app/Contents/MacOS/Tomako",
			"args": []any{"/app/browser-mcp.mjs"},
			"env":  map[string]any{"ELECTRON_RUN_AS_NODE": "1", "TOMAKO_BROWSER_SOCKET": "/tmp/Browser, Dev/socket=a"},
		},
		"tomako_desktop_computer": {
			"type": "stdio", "command": "/app/node", "args": []any{"/app/computer-mcp.mjs"},
			"env": map[string]any{"ELECTRON_RUN_AS_NODE": "1", "TOMAKO_STEP_SHOTS_DIR": "/tmp/step shots"},
		},
		"legacy": {"type": "http", "url": "https://example.org/mcp"},
	}
	if !reflect.DeepEqual(cfg.Servers, want) {
		t.Fatalf("Claude MCP servers = %#v, want %#v", cfg.Servers, want)
	}
}

func TestClaudePlanTurnUsesTomakoToolsApprovalsAndFinalAnswer(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "claude.log")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CLAUDE", record)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "home"))
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-claude")
	opts, err := parseArgs([]string{"--claude", self, "-c", `model="opus"`, "-c", `model_reasoning_effort="high"`,
		"-c", `mcp_servers.tomako_desktop_browser.command="/app/node"`,
		"-c", `mcp_servers.tomako_desktop_browser.args=["browser-mcp.mjs"]`,
		"-c", `model_provider="openai"`})
	if err != nil {
		t.Fatal(err)
	}
	clientIn, serverIn := io.Pipe()
	serverOut, clientOut := io.Pipe()
	s := newServer(opts, clientOut)
	defer s.shutdown()
	go func() { _ = s.readClient(clientIn) }()
	b := &bridge{t: t, in: serverIn, lines: make(chan map[string]any, 64)}
	go func() {
		scanner := bufio.NewScanner(serverOut)
		scanner.Buffer(make([]byte, 1<<20), 1<<24)
		for scanner.Scan() {
			var msg map[string]any
			if json.Unmarshal(scanner.Bytes(), &msg) == nil {
				b.lines <- msg
			}
		}
	}()

	b.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "thread/start", "params": map[string]any{
		"cwd": dir, "developerInstructions": "Tomako rules", "approvalPolicy": "on-request",
		"dynamicTools": []any{map[string]any{"name": "tomako_web_search", "description": "search",
			"inputSchema": map[string]any{"type": "object"}}}}})
	started := b.until(func(m map[string]any) bool { return m["id"] == float64(1) }, nil)
	startedResult := started[len(started)-1]["result"].(map[string]any)
	thread := startedResult["thread"].(map[string]any)["id"].(string)
	if thread == "" {
		t.Fatal("no thread id")
	}
	if startedResult["reasoningEffort"] != "high" {
		t.Fatalf("thread effort = %v", startedResult["reasoningEffort"])
	}
	b.send(map[string]any{"jsonrpc": "2.0", "method": "thread/inject_items", "id": 2, "params": map[string]any{
		"threadId": thread, "items": []any{map[string]any{"type": "message", "role": "developer",
			"content": []any{map[string]any{"type": "input_text", "text": "changed rules"}}}}}})
	b.send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "turn/start", "params": map[string]any{
		"threadId": thread, "effort": "max", "input": []any{map[string]any{"type": "text", "text": "find files"}}}})

	var toolCall, approval map[string]any
	seen := b.until(func(m map[string]any) bool { return m["method"] == "turn/completed" }, func(m map[string]any) any {
		params := m["params"].(map[string]any)
		switch m["method"] {
		case "item/tool/call":
			toolCall = params
			return map[string]any{"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": "pong"}}}
		case "item/commandExecution/requestApproval":
			approval = params
			return map[string]any{"decision": "accept"}
		}
		return map[string]any{}
	})

	// The bridge's call carries claude's tool_use id, so the step it shows gets the call's result.
	if toolCall["tool"] != "tomako_web_search" || toolCall["threadId"] != thread || toolCall["callId"] != "tu1" {
		t.Fatalf("tool call = %v", toolCall)
	}
	if approval["command"] != "ls" {
		t.Fatalf("approval = %v", approval)
	}
	var final, commentary, dynamicStarted, usage, completed map[string]any
	for _, m := range seen {
		params, _ := m["params"].(map[string]any)
		item, _ := params["item"].(map[string]any)
		switch {
		case m["method"] == "item/completed" && item["type"] == "agentMessage" && item["phase"] == "final_answer":
			final = item
		case m["method"] == "item/completed" && item["type"] == "agentMessage" && item["phase"] == "commentary":
			commentary = item
		case m["method"] == "item/started" && item["type"] == "dynamicToolCall":
			dynamicStarted = item
		case m["method"] == "thread/tokenUsage/updated":
			usage = params
		case m["method"] == "turn/completed":
			completed = params
		}
	}
	if final["text"] != "Found a.txt." || commentary["text"] != "Looking it up." {
		t.Fatalf("final = %v, commentary = %v", final, commentary)
	}
	for _, m := range seen {
		if params, _ := m["params"].(map[string]any); m["method"] == "item/completed" && params["turnId"] != "turn-1" {
			t.Fatalf("an item without its turn: %v", m)
		}
	}
	if final == nil {
		t.Fatalf("final = %v, commentary = %v", final, commentary)
	}
	if dynamicStarted["tool"] != "tomako_web_search" {
		t.Fatalf("dynamic tool item = %v", dynamicStarted)
	}
	if got := completed["turn"].(map[string]any)["status"]; got != "completed" {
		t.Fatalf("turn status = %v", got)
	}
	last := usage["tokenUsage"].(map[string]any)["last"].(map[string]any)
	if last["inputTokens"] != float64(100) || last["cachedInputTokens"] != float64(90) || last["outputTokens"] != float64(5) {
		t.Fatalf("usage = %v", usage)
	}

	s.shutdown()
	time.Sleep(100 * time.Millisecond)
	data, _ := os.ReadFile(record)
	log := string(data)
	for _, want := range []string{"--append-system-prompt-file", "--strict-mcp-config", "--session-id\x00" + thread,
		"--model\x00opus", "--effort\x00high", `CONTROL {"settings":{"effortLevel":"max"},"subtype":"apply_flag_settings"}`, "--permission-mode\x00default", `"tomako_desktop_browser"`, `"browser-mcp.mjs"`,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(dir, "home"), `"name":"tomako_web_search"`,
		`\u003ctomako-instructions\u003e\nchanged rules\n\u003c/tomako-instructions\u003e`, `"text":"find files"`,
		`"isError":false`, `"text":"pong"`, `"behavior":"allow"`} {
		if !strings.Contains(log, want) {
			t.Errorf("claude did not get %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "must-not-reach-claude") || strings.Contains(log, "model_provider") {
		t.Errorf("claude got an API key or a Codex override:\n%s", log)
	}
}

func TestClaudePlanOwnSignInLeavesClaudeHomeUnset(t *testing.T) {
	env := claudeEnv([]string{"CODEX_HOME=/x/home", "PATH=/bin", "ANTHROPIC_API_KEY=k", "CLAUDE_CONFIG_DIR=/y"}, true)
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "CLAUDE_CONFIG_DIR") || strings.Contains(joined, "ANTHROPIC_API_KEY") || !strings.Contains(joined, "PATH=/bin") {
		t.Fatalf("env = %v", env)
	}
	env = claudeEnv([]string{"CODEX_HOME=/x/home"}, false)
	if !strings.Contains(strings.Join(env, "\n"), "CLAUDE_CONFIG_DIR=/x/home") {
		t.Fatalf("env = %v", env)
	}
}

func TestClaudePlanCommandsUseTheConversationsOwnScratch(t *testing.T) {
	env := withScratch([]string{"PATH=/bin", "TMPDIR=/T/", "CLAUDE_CODE_TMPDIR=/old"}, "/T/tomako/a1")
	if got := strings.Join(env, " "); got != "PATH=/bin TMPDIR=/T/tomako/a1 CLAUDE_CODE_TMPDIR=/T/tomako/a1" {
		t.Fatalf("env = %q", got)
	}
	if got := withScratch([]string{"TMPDIR=/T/"}, ""); len(got) != 1 || got[0] != "TMPDIR=/T/" {
		t.Fatalf("without a scratch the environment stays: %v", got)
	}
	if box := sandboxJSON("auto", (&server{scratch: "/T/tomako/a1"}).scratchRoots()); !strings.Contains(box, `"/T/tomako/a1"`) {
		t.Fatalf("the sandbox must let commands write it: %s", box)
	}
}

func TestClaudePlanSandboxOnlyWhenAutoModeDecidesAlone(t *testing.T) {
	for mode, want := range map[string]bool{"auto": true, "default": false, "bypassPermissions": false} {
		box := sandboxSettings(mode, nil)["sandbox"].(map[string]any)
		if box["enabled"] != want || box["autoAllowBashIfSandboxed"] != true {
			t.Errorf("sandboxSettings(%q) = %v", mode, box)
		}
	}
	roots := writableRoots(map[string]any{"type": "workspaceWrite", "writableRoots": []any{"/Users/a/Project", ""}})
	got := sandboxJSON("auto", roots)
	for _, want := range []string{`"allowWrite":["/tmp","/private/tmp","/Users/a/Project"]`, `"allowLocalBinding":true`, `"enabled":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("sandbox settings %s lack %s", got, want)
		}
	}
}

func TestClaudePlanPermissionMode(t *testing.T) {
	cases := []struct {
		approval, sandbox, reviewer, want string
	}{
		{"never", "danger-full-access", "user", "bypassPermissions"},
		{"never", "workspace-write", "user", "auto"},
		{"on-request", "workspace-write", "auto_review", "auto"},
		{"on-request", "read-only", "user", "default"},
		{"", "", "", ""},
	}
	for _, c := range cases {
		if got := permissionMode(c.approval, c.sandbox, c.reviewer); got != c.want {
			t.Errorf("permissionMode(%q, %q) = %q, want %q", c.approval, c.sandbox, got, c.want)
		}
	}
}
