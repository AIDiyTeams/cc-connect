package codex

import "strings"

// Competitor discovery (scene brand_competitor_discovery) runs unattended after a
// product analysis, so it has no conversation. Its model setting asks for a built-in
// web search the DeepSeek route cannot execute, and without a search tool the Agent
// improvises: blocked search-engine pages, then paid SERP calls. The task gets the
// platform search (research scenario) instead and keeps the reasoning effort Portal
// sends. The 2026-12-03 controlled runs on Test chose this: platform search raised
// selection precision from about 68% to 95% with no fabricated "opened" evidence,
// and lowering effort to high narrowed the list, so effort stays as sent.
const competitorDiscoveryScene = "brand_competitor_discovery"

func (s *appServerSession) isCompetitorDiscoveryRuntime() bool {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return strings.EqualFold(strings.TrimSpace(s.runtime.Scene), competitorDiscoveryScene)
}

// Industry news runs without a chat session. Its evidence includes an event
// date, publication date and a quote, so search alone cannot fulfill the task.
func (s *appServerSession) isIndustryNewsRuntime() bool {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return strings.EqualFold(strings.TrimSpace(s.runtime.Scene), "industry_news")
}
