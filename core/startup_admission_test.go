package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestStartupAdmissionReservesCapacityAndSkipsBusyAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newStartupAdmission(2)
		end, err := a.acquire(t.Context(), "a", backgroundClass)
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan string, 3)
		for _, r := range []struct{ key, class string }{
			{"b", backgroundClass}, {"a", "interactive"}, {"c", "interactive"},
		} {
			go func() {
				release, err := a.acquire(t.Context(), r.key, r.class)
				if err != nil {
					t.Error(err)
					return
				}
				started <- r.key
				release()
				release()
			}()
			synctest.Wait()
		}
		if len(started) != 1 || <-started != "c" {
			t.Fatal("a waiting background task or busy agent consumed the reserved slot")
		}
		end()
		synctest.Wait()
		if len(started) != 2 || a.active != 0 || a.background != 0 || len(a.waiting) != 0 || len(a.busy) != 0 {
			t.Fatal("admission did not drain cleanly")
		}
	})
}

func TestStartupAdmissionPriorityCancellationAndAging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newStartupAdmission(1)
		end, err := a.acquire(t.Context(), nil, "interactive")
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan string, 4)
		queue := func(ctx context.Context, name, class string) {
			go func() {
				release, err := a.acquire(ctx, nil, class)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
					return
				}
				order <- name
				release()
			}()
			synctest.Wait()
		}
		ctx, cancel := context.WithCancel(t.Context())
		queue(ctx, "canceled", "interactive")
		queue(t.Context(), "old", backgroundClass)
		time.Sleep(time.Minute)
		queue(t.Context(), "new", backgroundClass)
		queue(t.Context(), "due", deadlineClass)
		queue(t.Context(), "user", "interactive")
		cancel()
		synctest.Wait()
		if len(a.waiting) != 4 {
			t.Fatal("canceled waiter still queued")
		}
		end()
		synctest.Wait()
		for _, want := range []string{"user", "old", "due", "new"} {
			if got := <-order; got != want {
				t.Fatalf("started %q, want %q", got, want)
			}
		}
	})
}

func TestStartupAdmissionBoundedBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newStartupAdmission(1)
		release, err := a.acquire(t.Context(), nil, backgroundClass)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		for range maxWaitingStarts - 1 {
			go func() {
				if _, err := a.acquire(ctx, nil, backgroundClass); !errors.Is(err, context.Canceled) {
					t.Errorf("cancellation: %v", err)
				}
			}()
		}
		synctest.Wait()
		if _, err := a.acquire(ctx, nil, backgroundClass); !errors.Is(err, errStartupQueueFull) {
			t.Fatalf("unbounded queue: %v", err)
		}
		cancel()
		synctest.Wait()
		release()
		if len(a.waiting) != 0 || a.active != 0 {
			t.Fatal("waiters leaked after cancellation")
		}
	})
}

type waitingStartupAgent struct {
	stubAgent
	started chan string
}

func (a *waitingStartupAgent) StartSession(ctx context.Context, id string) (AgentSession, error) {
	a.started <- id
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAgentStartupResetCancelsResumeWithoutStartingFresh(t *testing.T) {
	a := &waitingStartupAgent{started: make(chan string, 2)}
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	key := "test:cancel-resume"
	session := e.sessions.GetOrCreateActive(key)
	session.SetAgentSessionID("existing", a.Name())
	result := make(chan *interactiveState, 1)
	go func() {
		result <- e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "")
	}()
	select {
	case id := <-a.started:
		if id != "existing" {
			t.Fatalf("unexpected resume ID %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup never began")
	}
	e.cleanupInteractiveState(key)
	select {
	case state := <-result:
		if !state.isStopped() || session.GetAgentSessionID() != "existing" || len(a.started) != 0 {
			t.Fatal("canceled resume was published, retried or unbound")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reset did not interrupt StartSession")
	}
}

func TestAgentStartupBudgetIncludesQueueAndProcess(t *testing.T) {
	for _, queued := range []bool{false, true} {
		a := &waitingStartupAgent{started: make(chan string, 2)}
		p := &stubPlatformEngine{n: "test"}
		e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
		defer e.Stop()
		key := "test:deadline"
		session := e.sessions.GetOrCreateActive(key)
		if queued {
			release, err := bridgeStarts.acquire(t.Context(), startupKey(a), "interactive")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		r := SessionRuntime{TurnDeadline: time.Now().Add(100 * time.Millisecond)}
		state := e.getOrCreateInteractiveStateWith(key, p, "ctx", session, e.sessions, nil, "", r)
		if !errors.Is(state.startErr, context.DeadlineExceeded) || (len(a.started) == 0) != queued {
			t.Fatalf("queued=%v starts=%d error=%v", queued, len(a.started), state.startErr)
		}
		if !errors.Is(sendWithSessionRuntime(&stubAgentSession{}, r, "task", nil, nil), context.DeadlineExceeded) {
			t.Fatal("expired turn still sent to the model")
		}
	}
}

// Switching from unattended work to a manual reply changes priority, not the
// conversation. A compatible live session must skip the process queue.
func TestStartupAdmissionWarmEmployeeSessionBypassesBusyAgent(t *testing.T) {
	const key = "test:employee"
	p := &stubPlatformEngine{n: "test"}
	a := &startupRuntimeAgent{session: newControllableSession("employee-session")}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	s := e.sessions.GetOrCreateActive(key)
	r := SessionRuntime{SchedulingClass: deadlineClass, ExecutionProfile: ExecutionProfileUnattended,
		EmployeeID: "employee", ModelFunding: ModelFundingUserSubscription, SubscriptionHarness: SubscriptionHarnessClaude}
	state := e.getOrCreateInteractiveStateWith(key, p, "first", s, e.sessions, nil, "", r)
	if state.startErr != nil || state.agentSession != a.session {
		t.Fatalf("employee session startup failed: %v", state.startErr)
	}
	release, err := bridgeStarts.acquire(t.Context(), startupKey(a), backgroundClass)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	r.SchedulingClass = "interactive"
	r.TurnDeadline = time.Now().Add(time.Second)
	next := e.getOrCreateInteractiveStateWith(key, p, "follow-up", s, e.sessions, nil, "", r)
	if next != state || len(a.runtimes) != 1 || next.startErr != nil {
		t.Fatalf("warm conversation waited for startup or restarted: %v", next.startErr)
	}
}

func TestStartupAdmissionResearchBudgetSurvivesWireWithoutLocalDeadline(t *testing.T) {
	var r SessionRuntime
	if err := json.Unmarshal([]byte(`{"scheduling_class":"background","tool_profile":"public_research",
		"research_limits":{"searches":3,"reads":2},"turn_budget_seconds":30,
		"turn_deadline":"2000-01-01T00:00:00Z","TurnDeadline":"2000-01-01T00:00:00Z"}`), &r); err != nil {
		t.Fatal(err)
	}
	r = normalizeSessionRuntime(r)
	if !r.TurnDeadline.IsZero() || r.TurnBudgetSeconds != 30 || r.SchedulingClass != backgroundClass ||
		r.ToolProfile != ToolProfilePublicResearch || r.ResearchLimits == nil ||
		*r.ResearchLimits != (ResearchLimits{Searches: 3, Reads: 2}) {
		t.Fatalf("priority changed limits or accepted a remote clock: %+v", r)
	}
}
