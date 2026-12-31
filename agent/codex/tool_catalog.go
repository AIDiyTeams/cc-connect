package codex

import (
	"encoding/json"
	"fmt"
)

// Codex and the Claude adapter both send item/tool/call. Neither selects an
// executor: the top-level wire name is bound by this bridge.
type dynamicToolRequest struct {
	ThreadID  string         `json:"threadId"`
	TurnID    string         `json:"turnId"`
	CallID    string         `json:"callId"`
	Namespace string         `json:"namespace"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
	// Not supplied by item/tool/call. Never accept a conflicting binding.
	Target   string `json:"target"`
	Provider string `json:"provider"`
}

type sessionToolHandler func(*appServerSession, json.RawMessage, dynamicToolRequest)

func interactiveToolHandler(run func(*appServerSession, json.RawMessage, string, map[string]any)) sessionToolHandler {
	return func(s *appServerSession, rawID json.RawMessage, call dynamicToolRequest) {
		run(s, rawID, call.CallID, call.Arguments)
	}
}

// The binding stays inside the bridge. Only the provider's original function
// schema goes on the wire, including any per-session limits and descriptions.
type sessionTool struct {
	version     int
	provider    string
	id          string
	target      string
	wireName    string
	mode        string
	available   func(*appServerSession) bool
	unavailable string
	schema      func(*appServerSession) map[string]any
	handle      sessionToolHandler
}

// Preserve the declaration order for thread history and prompt caching.
// Indexing by name lets a call recheck just that tool, without loading any
// schemas, unrelated scripts, or search configuration.
type sessionToolCatalog struct {
	ordered []sessionTool
	byName  map[string]int
}

func newSessionToolCatalog(entries ...sessionTool) (sessionToolCatalog, error) {
	c := sessionToolCatalog{byName: make(map[string]int, len(entries))}
	bindings := make(map[[2]string]bool, len(entries))
	for _, entry := range entries {
		if entry.version != 0 && entry.version != 1 || entry.provider != "" && entry.provider != "dynamic" {
			return sessionToolCatalog{}, fmt.Errorf("codex: unsupported dynamic tool binding %q", entry.wireName)
		}
		if entry.id == "" || entry.target == "" || entry.wireName == "" || entry.available == nil ||
			entry.schema == nil || entry.handle == nil || entry.unavailable == "" ||
			(entry.mode != "sync" && entry.mode != "async" && entry.mode != "interactive") {
			return sessionToolCatalog{}, fmt.Errorf("codex: incomplete dynamic tool %q", entry.wireName)
		}
		key := [2]string{entry.id, entry.target}
		if _, exists := c.byName[entry.wireName]; exists || bindings[key] {
			return sessionToolCatalog{}, fmt.Errorf("codex: duplicate dynamic tool binding %q", entry.wireName)
		}
		entry.version, entry.provider = 1, "dynamic"
		bindings[key] = true
		c.byName[entry.wireName] = len(c.ordered)
		c.ordered = append(c.ordered, entry)
	}
	return c, nil
}

// The official desktop Codex supports deferred functions inside a namespace.
// Keep coordination top-level: resume and the method catalog inspect its schema.
const desktopToolNamespace = "tomako"

func (s *appServerSession) supportsDeferredTools() bool {
	return s.subscription && s.localMachine != nil && s.claudePlan == ""
}

func (c sessionToolCatalog) schemas(s *appServerSession) []map[string]any {
	var tools []map[string]any
	for _, entry := range c.ordered {
		if entry.available(s) {
			tools = append(tools, entry.schema(s))
		}
	}
	return tools
}

// Method projections also use sessionToolCatalog. Only group the built-ins,
// so each thread sends a single namespace and methods retain their routes.
func (s *appServerSession) conversationToolSchemas() []map[string]any {
	all := conversationTools.schemas(s)
	if !s.supportsDeferredTools() {
		return all
	}
	var tools, deferred []map[string]any
	for _, schema := range all {
		if schema["name"] == teamCoordinationToolName {
			tools = append(tools, schema)
		} else {
			schema["deferLoading"] = true
			deferred = append(deferred, schema)
		}
	}
	if len(deferred) != 0 {
		tools = append(tools, map[string]any{
			"type": "namespace", "name": desktopToolNamespace, "tools": deferred,
			"description": "Tomako conversation tools. Discover the matching tool before use, including images, web research, browser control, forms and user assistance.",
		})
	}
	return tools
}

// Only the conversation catalog can accept the desktop namespace. Never strip
// a namespace from an unknown function and pass it to another dispatcher.
func (c sessionToolCatalog) desktopCall(s *appServerSession, call dynamicToolRequest) bool {
	_, known := c.byName[call.Tool]
	return known && call.Tool != teamCoordinationToolName &&
		call.Namespace == desktopToolNamespace && s.supportsDeferredTools() &&
		!s.publicResearch() && !s.githubProject()
}

// A recognized but currently unavailable tool is terminal. It must never
// fall through to a different provider or to a specialized workflow.
func (c sessionToolCatalog) dispatch(s *appServerSession, rawID json.RawMessage, call dynamicToolRequest) bool {
	idx, found := c.byName[call.Tool]
	if !found {
		return false
	}
	entry := c.ordered[idx]
	if call.Namespace != "" || call.Target != "" && call.Target != entry.target || call.Provider != "" && call.Provider != entry.provider {
		s.writeDynamicToolResponse(rawID, false, "tool not available for this task")
		return true
	}
	if s.isBrandAnalysisRuntime() || s.isUserVoiceArchiveRuntime() || s.isUserVoiceJudgmentRuntime() || !entry.available(s) {
		s.writeDynamicToolResponse(rawID, false, entry.unavailable)
		return true
	}
	entry.handle(s, rawID, call)
	return true
}

// Only these fixed, built-in bindings can fail at program initialization.
// Per-turn additions must validate separately and leave the built-ins intact.
var conversationTools = func() sessionToolCatalog {
	c, err := newSessionToolCatalog(
		imageSessionTool("image.generate", "tomako_generate_image", "async", 0),
		imageSessionTool("image.status", "tomako_image_status", "sync", 1),
		sessionTool{
			id: "user.form", target: "conversation", wireName: formToolName, mode: "interactive",
			available: (*appServerSession).formToolAvailable, unavailable: "forms are only available in a conversation",
			schema: func(*appServerSession) map[string]any { return formDynamicTool() },
			handle: interactiveToolHandler((*appServerSession).handleFormToolCall),
		},
		sessionTool{
			id: "browser.help", target: "conversation", wireName: browserHelpToolName, mode: "interactive",
			available: (*appServerSession).browserHelpToolAvailable, unavailable: "browser help is only available in a conversation",
			schema: func(*appServerSession) map[string]any { return browserHelpDynamicTool() },
			handle: interactiveToolHandler((*appServerSession).handleBrowserHelpToolCall),
		},
		sessionTool{
			id: "user.action", target: "conversation", wireName: userActionToolName, mode: "interactive",
			available: (*appServerSession).browserHelpToolAvailable, unavailable: "user steps require an attended conversation",
			schema: func(s *appServerSession) map[string]any { return userActionDynamicTool(s.localMachine != nil) },
			handle: interactiveToolHandler((*appServerSession).handleUserAction),
		},
		sessionTool{
			id: "team.coordinate", target: "cloud", wireName: teamCoordinationToolName, mode: "async",
			available: (*appServerSession).teamCoordinationToolAvailable, unavailable: "team coordination is not available for this turn; state that blocker instead of retrying",
			schema: func(*appServerSession) map[string]any { return teamCoordinationDynamicTool() },
			handle: teamToolHandler(""),
		},
		sessionTool{
			// Keep the selected local-chrome or cloud path in the existing
			// browser protocol. This is not the desktop pane's MCP server.
			id: "browser.step", target: "managed-browser", wireName: browserToolName, mode: "sync",
			available: (*appServerSession).browserToolAvailable, unavailable: "the browser tool is not available for this turn; say so instead of retrying",
			schema: func(*appServerSession) map[string]any { return browserDynamicTool() },
			handle: interactiveToolHandler((*appServerSession).handleBrowserToolCall),
		},
		sessionTool{
			id: "web.read", target: "runtime", wireName: webReadToolName, mode: "sync",
			available: (*appServerSession).webReadToolAvailable, unavailable: "web page reading is not available for this task",
			schema: (*appServerSession).webReadThreadTool,
			handle: textToolHandler((*appServerSession).readWebPage),
		},
		sessionTool{
			id: "web.inventory", target: "runtime", wireName: webInventoryToolName, mode: "sync",
			available: (*appServerSession).webInventoryToolAvailable, unavailable: "web inventory is not available for this task",
			schema: func(*appServerSession) map[string]any { return webInventoryDynamicTool() },
			handle: textToolHandler((*appServerSession).readWebInventory),
		},
		sessionTool{
			id: "web.search", target: "cloud", wireName: webSearchToolName, mode: "sync",
			available: (*appServerSession).webSearchToolAvailable, unavailable: "web search is not available for this task",
			schema: (*appServerSession).webSearchDynamicTool,
			handle: textToolHandler((*appServerSession).searchWeb),
		},
	)
	if err != nil {
		panic(err)
	}
	return c
}()

func (s *appServerSession) writeToolResult(rawID json.RawMessage, result string, err error) {
	if err != nil {
		s.writeDynamicToolResponse(rawID, false, err.Error())
		return
	}
	s.writeDynamicToolResponse(rawID, true, result)
}

func textToolHandler(run func(*appServerSession, map[string]any) (string, error)) sessionToolHandler {
	return func(s *appServerSession, rawID json.RawMessage, call dynamicToolRequest) {
		go func() {
			result, err := run(s, call.Arguments)
			s.writeToolResult(rawID, result, err)
		}()
	}
}

func imageSessionTool(id, name, mode string, index int) sessionTool {
	return sessionTool{
		id: id, target: "cloud", wireName: name, mode: mode,
		available: (*appServerSession).imageToolsAvailable, unavailable: "image tool unavailable for this task",
		schema: func(*appServerSession) map[string]any { return imageDynamicTools()[index] },
		handle: func(s *appServerSession, rawID json.RawMessage, call dynamicToolRequest) {
			// Snapshot authority and references before a later turn can rotate them.
			cmd, cancel, cleanup, err := s.prepareImageTool(name, call.Arguments)
			if err != nil {
				s.writeDynamicToolResponse(rawID, false, err.Error())
				return
			}
			go func() {
				defer cancel()
				defer cleanup()
				result, err := runImageToolCommand(cmd)
				s.writeToolResult(rawID, result, err)
			}()
		},
	}
}
