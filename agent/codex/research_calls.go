package codex

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Protected by stateMu. A capability-broker search and a model tool share the same counter.
// Keep exact page slices only for the current scoped task, never globally or across products.
type researchCalls struct {
	workspace, product, task string
	searches, reads          int
	pages                    map[string]*researchPage
}

type researchPage struct {
	done      chan struct{}
	body      string
	truncated bool
	err       error
}

func (s *appServerSession) researchScopeLocked() *researchCalls {
	r := s.runtime
	if r.ResearchLimits == nil {
		return nil
	}
	c := &s.researchCalls
	if c.task != r.TaskID || c.workspace != r.WorkspaceID || c.product != r.BrandID {
		*c = researchCalls{workspace: r.WorkspaceID, product: r.BrandID, task: r.TaskID}
	}
	return c
}

// This note is returned only to the research model, outside the fetched text.
func (s *appServerSession) researchRemaining() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	c := s.researchScopeLocked()
	if c == nil {
		return ""
	}
	searches, reads := s.runtime.ResearchLimits.Searches-c.searches, s.runtime.ResearchLimits.Reads-c.reads
	if searches > 2 && reads > 2 {
		return ""
	}
	return fmt.Sprintf("\n[Research resources remaining: %d search attempts, %d page reads. Finish with verified evidence, mark gaps, and submit now if sufficient.]", max(0, searches), max(0, reads))
}

func (s *appServerSession) takeResearchSearch() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if c := s.researchScopeLocked(); c != nil {
		if c.task == "" || c.searches >= s.runtime.ResearchLimits.Searches {
			return errors.New("research search limit reached; submit verified results and mark remaining coverage incomplete")
		}
		c.searches++
	}
	return nil
}

func (s *appServerSession) readPage(script, address string, extra []string, render bool, limit int) (string, bool, error) {
	return s.researchRead(address, extra, render, limit, func() (string, bool, error) {
		return s.fetchPage(script, address, extra, render, limit)
	})
}

func (s *appServerSession) researchRead(address string, extra []string, render bool, limit int, fetch func() (string, bool, error)) (string, bool, error) {
	s.stateMu.Lock()
	c := s.researchScopeLocked()
	if c == nil {
		s.stateMu.Unlock()
		return fetch()
	}
	raw, _ := json.Marshal([]any{address, extra, render, limit})
	key := string(raw)
	if p := c.pages[key]; p != nil {
		s.stateMu.Unlock()
		select {
		case <-p.done:
			return p.body, p.truncated, p.err
		case <-s.ctx.Done():
			return "", false, s.ctx.Err()
		}
	}
	if c.task == "" || c.reads >= s.runtime.ResearchLimits.Reads {
		s.stateMu.Unlock()
		return "", false, errors.New("research page limit reached; finish with existing evidence and mark unverified sources")
	}
	c.reads++
	if c.pages == nil {
		c.pages = make(map[string]*researchPage)
	}
	p := &researchPage{done: make(chan struct{})}
	c.pages[key] = p
	s.stateMu.Unlock()
	p.body, p.truncated, p.err = fetch()
	close(p.done)
	if p.err != nil {
		s.stateMu.Lock()
		if c.pages[key] == p {
			delete(c.pages, key)
		}
		s.stateMu.Unlock()
	}
	return p.body, p.truncated, p.err
}
