package codex

import (
	"github.com/chenhg5/cc-connect/core"
	"testing"
)

func TestGitHubSetupDisablesLocalTools(t *testing.T) {
	s := &appServerSession{runtime: core.SessionRuntime{ToolProfile: "github_project", ChatSessionID: "csess-test", DeveloperInstructions: "Run setup"}}
	params := s.threadRequestParams()
	config := params["config"].(map[string]any)
	for _, k := range []string{"features.shell_tool", "features.unified_exec", "skills.include_instructions", "features.multi_agent", "features.view_image"} {
		if config[k] != false {
			t.Errorf("%s not disabled", k)
		}
	}
	tools, _ := params["dynamicTools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["name"] != "tomako_github_project" {
		t.Fatalf("unexpected tools: %v", tools)
	}
	if !s.resumedToolProfileChanged(rolloutProfile{}) {
		t.Fatal("must not inherit unknown tools")
	}
}
