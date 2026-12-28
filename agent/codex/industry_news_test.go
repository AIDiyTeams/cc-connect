package codex

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIndustryNewsHasResearchSearchAndReaderWithoutChat(t *testing.T) {
	s := webReadTestSession(t, "")
	writeWebSearchConfig(t, "DEEPSEEK_API_KEY=ds-test\n")
	if err := os.WriteFile(filepath.Join(s.workDir, "web-inventory.mjs"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.runtime.ChatSessionID = ""
	s.runtime.Scene = "industry_news"
	if !advertisesWebSearch(s) || !advertisesWebRead(s) || s.webSearchScenario(false) != webSearchScenarioResearch {
		t.Fatal("industry news cannot search and check original articles on the research route")
	}
	if s.webInventoryToolAvailable() {
		t.Fatal("industry news should not have the inventory tool")
	}
	s.runtime.Scene = "brand_competitor_discovery"
	if !advertisesWebSearch(s) || advertisesWebRead(s) {
		t.Fatal("competitor discovery tool set changed")
	}
	s.runtime.Scene = "competitor_deep_research"
	if advertisesWebSearch(s) || advertisesWebRead(s) {
		t.Fatal("the dedicated monitor runner should keep its existing tools")
	}
}
