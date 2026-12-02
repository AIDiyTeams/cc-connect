package codex

import "strings"

// Competitor discovery (scene brand_competitor_discovery) runs unattended after a
// product analysis, so it has no conversation. Its model setting asks for a built-in
// web search the DeepSeek route cannot execute, and without a search tool the Agent
// improvises: blocked search-engine pages, then paid SERP calls. The task gets the
// platform search instead, and its reasoning is held at high rather than max. Both
// are measured on Test against the unchanged task (2026-12-03) before either is kept.
const competitorDiscoveryScene = "brand_competitor_discovery"

func (s *appServerSession) isCompetitorDiscoveryRuntime() bool {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return strings.EqualFold(strings.TrimSpace(s.runtime.Scene), competitorDiscoveryScene)
}

// competitorDiscoveryEffort holds competitor discovery at high reasoning; every
// other scene keeps the effort Portal sent.
func competitorDiscoveryEffort(scene, effort string) string {
	if strings.EqualFold(strings.TrimSpace(scene), competitorDiscoveryScene) && strings.EqualFold(strings.TrimSpace(effort), "max") {
		return "high"
	}
	return effort
}
