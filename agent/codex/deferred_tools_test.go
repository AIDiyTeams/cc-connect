package codex

import (
	"github.com/chenhg5/cc-connect/core"
	"testing"
)

func TestDesktopDeferredToolScope(t *testing.T) {
	s := teamToolSession(t, "// available")
	s.runtime.ChatSessionID = "interactive"
	s.localMachine = &localMachine{}
	s.subscription = true
	params := s.threadRequestParams()
	if !dynamicToolsInclude(params, teamCoordinationToolName) || dynamicToolsInclude(params, formToolName) {
		t.Fatal("resume requires top-level coordination but not form")
	}
	var found bool
	for _, tool := range params["dynamicTools"].([]map[string]any) {
		if tool["type"] != "namespace" {
			continue
		}
		if tool["name"] != desktopToolNamespace {
			t.Fatal(tool["name"])
		}
		for _, child := range tool["tools"].([]map[string]any) {
			name := child["name"].(string)
			if child["deferLoading"] != true || child["type"] != "function" || !conversationTools.desktopCall(s, dynamicToolRequest{Namespace: desktopToolNamespace, Tool: name}) {
				t.Fatalf("bad binding %q", name)
			}
			if name == formToolName {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("missing deferred form")
	}
	for _, bad := range []dynamicToolRequest{{Namespace: "other", Tool: formToolName}, {Namespace: desktopToolNamespace, Tool: teamCoordinationToolName}, {Namespace: desktopToolNamespace, Tool: "unknown"}} {
		if conversationTools.desktopCall(s, bad) {
			t.Fatalf("unexpected tool %+v", bad)
		}
	}
	form := dynamicToolRequest{Namespace: desktopToolNamespace, Tool: formToolName}
	s.runtime.ToolProfile = core.ToolProfilePublicResearch
	if conversationTools.desktopCall(s, form) {
		t.Fatal("deferred call escaped research scope")
	}
	s.runtime.ToolProfile = ""
	s.claudePlan = "claude"
	if conversationTools.desktopCall(s, form) || !dynamicToolsInclude(s.threadRequestParams(), formToolName) {
		t.Fatal("Claude wire format changed")
	}
}

func TestDesktopDeferredCatalogWithNamedMethods(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	s.subscription = true
	s.runtime.ChatSessionID = "interactive"
	params := s.threadRequestParams()
	s.offerMethodTools(params)
	count := 0
	for _, tool := range params["dynamicTools"].([]map[string]any) {
		if tool["type"] == "namespace" {
			count++
		}
	}
	if count != 1 || !dynamicToolsInclude(params, "start_sample_method") {
		t.Fatalf("expected one namespace and a top-level method, got %v", toolNames(params))
	}
}
