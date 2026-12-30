package codex

import (
	"context"
	"errors"
	"github.com/chenhg5/cc-connect/core"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAutomaticResearchBoundsParallelToolsAndReusesOnlyIdenticalPages(t *testing.T) {
	s := &appServerSession{ctx: context.Background()}
	if s.takeResearchSearch() != nil {
		t.Fatal("unmetered conversation")
	}
	s.runtime = core.SessionRuntime{TaskID: "t", WorkspaceID: "w", BrandID: "p", ResearchLimits: &core.ResearchLimits{Searches: 2, Reads: 2}}
	var calls, queries atomic.Int32
	fetch := func() (string, bool, error) { calls.Add(1); return "body", false, nil }
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.takeResearchSearch() == nil {
				queries.Add(1)
			}
			body, _, err := s.researchRead("https://example.com", nil, false, 100, fetch)
			if body != "body" || err != nil {
				t.Error("reused read", err)
			}
		}()
	}
	wg.Wait()
	if queries.Load() != 2 || calls.Load() != 1 {
		t.Fatal("lost an attempt", queries.Load(), calls.Load())
	}
	if _, _, err := s.researchRead("https://example.com", []string{"--start=10"}, false, 100, fetch); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.researchRead("https://example.org", nil, false, 100, fetch); err == nil {
		t.Fatal("limit")
	}
	s.runtime.BrandID = "q"
	if _, _, err := s.researchRead("https://example.com", nil, false, 100, fetch); err != nil || calls.Load() != 3 {
		t.Fatal("cross-product reuse")
	}
	s.runtime.TaskID = "next"
	bad := func() (string, bool, error) { return "", false, errors.New("timeout") }
	if _, _, err := s.researchRead("https://example.com", nil, false, 100, bad); err == nil {
		t.Fatal("cross-task reuse")
	}
	if _, _, err := s.researchRead("https://example.com", nil, false, 100, fetch); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.researchRead("https://other.org", nil, false, 100, fetch); err == nil {
		t.Fatal("failed attempts not counted")
	}
}

func TestAutomaticResearchLimitsShareProviderAndBrokerReceipts(t *testing.T) {
	useDeepSeekOnly(t)
	calls := fakeDeepSeekAPI(t, 200, `{"results":[{"url":"https://example.org/fresh","title":"Fresh evidence","snippet":"Press release"}]}`)
	s := webSearchTestSession(t)
	s.runtime.ResearchLimits = &core.ResearchLimits{Searches: 1, Reads: 1}
	query := "scoped research baseline narrow coverage"
	if _, err := s.runWebSearch(webSearchEntryTool, query, 5, false); err != nil {
		t.Fatal(err)
	}
	if result, err := s.runWebSearch(webSearchEntryBroker, query, 5, false); err != nil || !result.cached {
		t.Fatal("exact cache reuse", err)
	}
	if _, err := s.runWebSearch(webSearchEntryBroker, query+" another", 5, false); err == nil {
		t.Fatal("broker bypassed limit")
	}
	if s.researchRemaining() == "" {
		t.Fatal("model was not warned before the next request")
	}
	if len(*calls) != 1 || len(drainUsageReceipts(s)) != 1 {
		t.Fatal("attempt was charged twice")
	}
}
