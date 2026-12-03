package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sealedFake is an agent whose only memory is a file in its workspace, like an
// agent that keeps its thread under the workspace's own home.
type sealedFake struct {
	mu         sync.Mutex
	starts     []sealedStart
	released   int
	releaseErr error
	startErr   error
	hold       chan struct{} // a turn waits here before it answers
	running    chan string   // announces a turn that waits
	overlap    atomic.Bool
	active     atomic.Int32
}

type sealedStart struct {
	resume  string
	runtime SessionRuntime
	env     string
}

type sealedFakeAgent struct {
	*sealedFake
	name    string
	workDir string
}

func (a *sealedFakeAgent) Name() string                   { return a.name }
func (a *sealedFakeAgent) SupportsIsolatedSessions() bool { return true }
func (a *sealedFakeAgent) Stop() error                    { return nil }
func (a *sealedFakeAgent) ListSessions(context.Context) ([]AgentSessionInfo, error) {
	return nil, nil
}
func (a *sealedFakeAgent) StartSession(context.Context, string) (AgentSession, error) {
	return nil, errors.New("sealed sessions start with a runtime")
}

// A validator that knows nothing must not make a sealed session start over.
func (a *sealedFakeAgent) ValidateSessionID(context.Context, string) bool { return false }

func (a *sealedFakeAgent) StartSessionWithRuntime(_ context.Context, id string, runtime SessionRuntime) (AgentSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starts = append(a.starts, sealedStart{resume: id, runtime: runtime, env: strings.Join(os.Environ(), "\n")})
	if a.startErr != nil {
		return nil, a.startErr
	}
	if id != "" {
		if _, err := os.Stat(filepath.Join(a.workDir, ".codex", id)); err != nil {
			return nil, fmt.Errorf("%w: no record", ErrSessionMaterialUnavailable)
		}
	} else {
		id = "thread-1"
	}
	return &sealedFakeSession{agent: a, id: id, events: make(chan Event, 8)}, nil
}

func (a *sealedFakeAgent) SealedWorkspaceContents() (skip, scratch []string) {
	return []string{".codex/auth.json"}, []string{".tmp"}
}

func (a *sealedFakeAgent) ReleaseSealedWorkspace(context.Context, string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.released++
	return "", a.releaseErr
}

type sealedFakeSession struct {
	agent  *sealedFakeAgent
	id     string
	events chan Event
	closed atomic.Bool
	stop   sync.Once
}

func (s *sealedFakeSession) Send(prompt string, _ []ImageAttachment, _ []FileAttachment) error {
	go func() {
		if s.agent.active.Add(1) > 1 {
			s.agent.overlap.Store(true)
		}
		defer s.agent.active.Add(-1)
		record := filepath.Join(s.agent.workDir, ".codex", s.id)
		_ = os.MkdirAll(filepath.Dir(record), 0o700)
		_ = os.WriteFile(filepath.Join(s.agent.workDir, ".codex", "auth.json"), []byte("login"), 0o600)
		file, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(file, strings.ReplaceAll(prompt, "\n", " "))
			_ = file.Close()
		}
		s.agent.mu.Lock()
		hold, running := s.agent.hold, s.agent.running
		s.agent.mu.Unlock()
		if hold != nil {
			running <- prompt
			select {
			case <-hold:
			case <-s.waitClosed():
				return
			}
		}
		data, _ := os.ReadFile(record)
		reply := fmt.Sprintf("remembers %d: %s", strings.Count(string(data), "\n"), strings.TrimSpace(strings.ReplaceAll(string(data), "\n", "|")))
		if !s.closed.Load() {
			s.events <- Event{Type: EventResult, Content: reply, SessionID: s.id, Done: true}
		}
	}()
	return nil
}

func (s *sealedFakeSession) waitClosed() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		for !s.closed.Load() {
			time.Sleep(time.Millisecond)
		}
		close(ch)
	}()
	return ch
}

func (s *sealedFakeSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *sealedFakeSession) Events() <-chan Event                             { return s.events }
func (s *sealedFakeSession) CurrentSessionID() string                         { return s.id }
func (s *sealedFakeSession) Alive() bool                                      { return !s.closed.Load() }
func (s *sealedFakeSession) Close() error {
	s.stop.Do(func() { s.closed.Store(true); close(s.events) })
	return nil
}

type sealedPlatform struct {
	stubPlatformEngine
	failures []TurnFailure
}

func (p *sealedPlatform) ReportTurnFailure(_ context.Context, _ any, failure TurnFailure) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures = append(p.failures, failure)
	return nil
}

func (p *sealedPlatform) failureCodes() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var codes []string
	for _, failure := range p.failures {
		codes = append(codes, failure.Code)
	}
	return strings.Join(codes, ",")
}

type sealedEnv struct {
	t         *testing.T
	engine    *Engine
	plat      *sealedPlatform
	fake      *sealedFake
	base      string
	storeDir  string
	workspace string
	n         int
}

var sealedAgentSeq atomic.Int32

func newSealedEnv(t *testing.T) *sealedEnv {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := &sealedEnv{t: t, base: base, storeDir: t.TempDir(), fake: &sealedFake{running: make(chan string, 16)},
		plat: &sealedPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	env.workspace = filepath.Join(base, isolatedWorkspacesDir, testIsolationKey)
	env.engine = env.newEngine()
	return env
}

// newEngine is what a restart of the process gives.
func (env *sealedEnv) newEngine() *Engine {
	name := fmt.Sprintf("sealed-fake-%d", sealedAgentSeq.Add(1))
	RegisterAgent(name, func(opts map[string]any) (Agent, error) {
		dir, _ := opts["work_dir"].(string)
		return &sealedFakeAgent{sealedFake: env.fake, name: name, workDir: dir}, nil
	})
	e := NewEngine("proj", &sealedFakeAgent{sealedFake: env.fake, name: name}, []Platform{env.plat}, filepath.Join(env.storeDir, "sessions.json"), LangEnglish)
	e.SetMultiWorkspace(env.base, filepath.Join(env.storeDir, "bindings.json"))
	env.t.Cleanup(func() { _ = e.Stop() })
	return e
}

func (env *sealedEnv) send(content string, resume bool) {
	env.n++
	env.engine.handleMessage(env.plat, &Message{
		SessionKey: "java:ws:prod:task", Platform: "test", MessageID: fmt.Sprintf("m%d", env.n), UserID: "portal", UserName: "portal",
		Content: content, ReplyCtx: fmt.Sprintf("r%d", env.n),
		Runtime: SessionRuntime{TaskID: fmt.Sprintf("task-%d", env.n), IsolationKey: testIsolationKey, SealKey: testSealKey(1), SealResume: resume},
	})
}

func (env *sealedEnv) eventually(what string, ok func() bool) {
	env.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	env.t.Fatalf("not reached: %s (sent %q, failures %q)", what, env.plat.getSent(), env.plat.failureCodes())
}

// idle waits until no turn, seal or purge of the session is at work.
func (env *sealedEnv) idle() {
	env.t.Helper()
	env.eventually("idle", func() bool {
		sealedGates.mu.Lock()
		defer sealedGates.mu.Unlock()
		return sealedGates.gates[env.workspace] == nil
	})
}

func (env *sealedEnv) turn(content string, resume bool) {
	env.t.Helper()
	env.send(content, resume)
	env.idle()
}

func (env *sealedEnv) left() string {
	env.t.Helper()
	var names []string
	entries, _ := os.ReadDir(filepath.Dir(env.workspace))
	for _, entry := range entries {
		names = append(names, strings.Replace(entry.Name(), testIsolationKey, "K", 1))
	}
	return strings.Join(names, ",")
}

func (env *sealedEnv) store() string { return env.engine.sealedStorePath(testIsolationKey) }

func TestSealedSessionResumesAcrossTurnsAndRestarts(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("the first secret fact", false)
	if got := env.left(); got != "K.sealed,K.session" {
		t.Fatalf("after a turn the host holds %q (failures %q)", got, env.plat.failureCodes())
	}
	env.turn("second", true)
	_ = env.engine.Stop()
	env.engine = env.newEngine()
	env.turn("third", true)

	sent := strings.Join(env.plat.getSent(), "\n")
	if !strings.Contains(sent, "remembers 3: the first secret fact|second|third") {
		t.Fatalf("the thread was not carried: %q %q", sent, env.plat.failureCodes())
	}
	var resumes []string
	for _, start := range env.fake.starts {
		resumes = append(resumes, start.resume)
		if start.runtime.SealKey != "" || !start.runtime.Sealed || strings.Contains(start.env, string(testSealKey(1))) {
			t.Fatal("the key reached the agent, or the agent was not told the session is sealed")
		}
	}
	if strings.Join(resumes, ",") != ",thread-1,thread-1" {
		t.Fatalf("resumed %q", resumes)
	}
	if env.engine.workspacePool.take(env.workspace) != nil {
		t.Fatal("the workspace's agent stays in memory between turns")
	}
	// The store holds what resumes the thread and nothing of the conversation.
	data, err := os.ReadFile(env.store())
	if err != nil || !strings.Contains(string(data), "thread-1") {
		t.Fatalf("store: %s %v", data, err)
	}
	_ = filepath.WalkDir(env.storeDir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			data, _ := os.ReadFile(path)
			for _, secret := range []string{"secret fact", "remembers", string(testSealKey(1))} {
				if strings.Contains(string(data), secret) {
					t.Fatalf("%s holds %q", path, secret)
				}
			}
		}
		return nil
	})
}

func TestSealedSessionNeverStartsOverSilently(t *testing.T) {
	sealedFile := func(env *sealedEnv) string { return env.workspace + sealedSuffix }
	for name, damage := range map[string]func(env *sealedEnv){
		"sealed copy missing": func(env *sealedEnv) { _ = os.Remove(sealedFile(env)) },
		"record missing":      func(env *sealedEnv) { _ = os.Remove(env.store()) },
		"corrupted": func(env *sealedEnv) {
			data, _ := os.ReadFile(sealedFile(env))
			data[len(data)/2] ^= 1
			_ = os.WriteFile(sealedFile(env), data, 0o600)
		},
		"truncated": func(env *sealedEnv) {
			data, _ := os.ReadFile(sealedFile(env))
			_ = os.WriteFile(sealedFile(env), data[:len(data)-20], 0o600)
		},
		"another host": func(env *sealedEnv) {
			_ = os.Remove(sealedFile(env))
			_ = os.Remove(env.store())
			_ = os.Remove(env.workspace + sealedMarkerSuffix)
		},
		"thread gone from the workspace": func(env *sealedEnv) {
			_ = os.Remove(sealedFile(env))
			if err := os.Mkdir(env.workspace, 0o700); err != nil {
				env.t.Fatal(err)
			}
			if err := sealWorkspace(env.workspace, sealedFile(env), testSealKey(1), testIsolationKey, sealedContents{}); err != nil {
				env.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newSealedEnv(t)
			env.turn("first", false)
			damage(env)
			env.turn("second", true)
			if env.plat.failureCodes() != "SESSION_MATERIAL_UNAVAILABLE" {
				t.Fatalf("failures %q, sent %q", env.plat.failureCodes(), env.plat.getSent())
			}
			if !strings.Contains(env.plat.failures[0].Message, "SESSION_MATERIAL_UNAVAILABLE") {
				t.Fatal("the failure text must name the code")
			}
			for _, start := range env.fake.starts[1:] {
				if start.resume == "" {
					t.Fatal("an empty thread was started")
				}
			}
			if _, err := os.Lstat(env.workspace); !os.IsNotExist(err) {
				t.Fatal("a plain copy stays behind")
			}
		})
	}
}

func TestSealedSessionWrongKeyFailsTheTurn(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	env.engine.handleMessage(env.plat, &Message{SessionKey: "java:ws:prod:task", Platform: "test", MessageID: "x", Content: "second", ReplyCtx: "x",
		Runtime: SessionRuntime{IsolationKey: testIsolationKey, SealKey: testSealKey(9), SealResume: true}})
	env.idle()
	if env.plat.failureCodes() != "SESSION_MATERIAL_UNAVAILABLE" {
		t.Fatalf("failures %q", env.plat.failureCodes())
	}
}

func TestSealedSessionFirstMessageStartsClean(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("old attempt", false)
	env.turn("new attempt", false)
	if sent := strings.Join(env.plat.getSent(), "\n"); !strings.Contains(sent, "remembers 1: new attempt") {
		t.Fatalf("a new attempt saw the old one: %q", sent)
	}
}

// What cannot be sealed is not kept in plain text, and the next turn says so.
func TestSealedSessionThatCannotBeSealedIsRemoved(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	env.fake.mu.Lock()
	env.fake.releaseErr = errors.New("a process is still writing")
	env.fake.mu.Unlock()
	env.turn("second", true)
	if got := env.left(); got != "K.session" {
		t.Fatalf("left %q", got)
	}
	env.fake.mu.Lock()
	env.fake.releaseErr = nil
	env.fake.mu.Unlock()
	env.turn("third", true)
	if env.plat.failureCodes() != "SESSION_MATERIAL_UNAVAILABLE" {
		t.Fatalf("failures %q", env.plat.failureCodes())
	}
}

func TestSealedSessionStartFailureKeepsTheSealedCopy(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	env.fake.startErr = errors.New("provider unavailable")
	env.turn("second", true)
	if env.plat.failureCodes() != turnFailureAgentStart || env.left() != "K.sealed,K.session" {
		t.Fatalf("failures %q left %q", env.plat.failureCodes(), env.left())
	}
	env.fake.startErr = nil
	env.turn("third", true)
	if sent := strings.Join(env.plat.getSent(), "\n"); !strings.Contains(sent, "remembers 2: first|third") {
		t.Fatalf("the session was lost: %q %q", sent, env.plat.failureCodes())
	}
}

func TestSealedSessionTurnsNeverOverlap(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("0", false)
	for i := 1; i <= 5; i++ {
		env.send(fmt.Sprint(i), true)
	}
	env.idle()
	if env.fake.overlap.Load() {
		t.Fatal("two turns ran at once")
	}
	if sent := strings.Join(env.plat.getSent(), "\n"); !strings.Contains(sent, "remembers 6: 0|1|2|3|4|5") {
		t.Fatalf("turns were lost or reordered: %q %q", sent, env.plat.failureCodes())
	}
}

func TestSealedSessionRefusedWithoutAUsableKeyOrAgent(t *testing.T) {
	env := newSealedEnv(t)
	for _, runtime := range []SessionRuntime{
		{IsolationKey: testIsolationKey, SealKey: "short"},
		{SealKey: testSealKey(1)},
		{IsolationKey: "../x", SealKey: testSealKey(1)},
	} {
		env.engine.handleMessage(env.plat, &Message{SessionKey: "s", Platform: "test", MessageID: "m", Content: "x", ReplyCtx: "r", Runtime: runtime})
	}
	if len(env.fake.starts) != 0 || env.plat.failureCodes() != "AGENT_START_FAILED,AGENT_START_FAILED,AGENT_START_FAILED" {
		t.Fatalf("starts %d failures %q", len(env.fake.starts), env.plat.failureCodes())
	}
	plain := NewEngine("plain", &isolatedTestAgent{}, nil, filepath.Join(env.storeDir, "plain.json"), LangEnglish)
	plain.SetMultiWorkspace(env.base, filepath.Join(env.storeDir, "plain-bindings.json"))
	t.Cleanup(func() { _ = plain.Stop() })
	platform := &sealedPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	plain.handleMessage(platform, &Message{SessionKey: "s", Platform: "test", MessageID: "m", Content: "x", ReplyCtx: "r",
		Runtime: SessionRuntime{IsolationKey: testIsolationKey, SealKey: testSealKey(1)}})
	if platform.failureCodes() != turnFailureAgentStart {
		t.Fatal("an agent that cannot seal ran the turn")
	}
}

func TestSealedSessionKeyAndTextStayOutOfLogsAndHooks(t *testing.T) {
	var logged lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	env := newSealedEnv(t)
	out := filepath.Join(t.TempDir(), "hook.log")
	env.engine.SetHooks(NewHookManager("proj", []HookConfig{{Event: "*", Type: "command", Command: "env >> " + out}}, "sh", "-c", ""))
	env.turn("unmistakable-user-text", false)
	env.turn("unmistakable-user-text again", true)
	env.fake.mu.Lock()
	env.fake.startErr = errors.New("boom")
	env.fake.mu.Unlock()
	env.turn("unmistakable-user-text third", true)
	_ = env.engine.Stop()
	env.eventually("hook ran", func() bool { data, _ := os.ReadFile(out); return len(data) > 0 })
	hooked, _ := os.ReadFile(out)
	for name, text := range map[string]string{"log": logged.String(), "hook": string(hooked)} {
		for _, secret := range []string{string(testSealKey(1)), "unmistakable-user-text", "remembers"} {
			if strings.Contains(text, secret) {
				at := strings.Index(text, secret)
				t.Fatalf("%s holds %q: …%s…", name, secret, text[max(0, at-200):min(len(text), at+200)])
			}
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (env *sealedEnv) holdTurns() func() {
	hold := make(chan struct{})
	env.fake.mu.Lock()
	env.fake.hold = hold
	env.fake.mu.Unlock()
	return func() {
		env.fake.mu.Lock()
		env.fake.hold = nil
		env.fake.mu.Unlock()
		close(hold)
	}
}

func (env *sealedEnv) awaitRunning() {
	env.t.Helper()
	select {
	case <-env.fake.running:
	case <-time.After(10 * time.Second):
		env.t.Fatalf("no turn started (failures %q)", env.plat.failureCodes())
	}
}

func TestPurgeStopsARunningTurnAndRemovesEverything(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	release := env.holdTurns()
	defer release()
	env.send("running", true)
	env.awaitRunning()
	env.send("waiting behind it", true)
	if err := env.engine.PurgeSession(testIsolationKey, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	env.idle()
	if got := env.left(); got != "" {
		t.Fatalf("left %q", got)
	}
	if _, err := os.Lstat(env.store()); !os.IsNotExist(err) {
		t.Fatal("the session record stays")
	}
	if len(env.fake.starts) != 2 {
		t.Fatalf("a waiting turn ran after the purge: %d starts", len(env.fake.starts))
	}
	if sent := strings.Join(env.plat.getSent(), "\n"); strings.Contains(sent, "waiting behind it") {
		t.Fatal("purged work was answered")
	}
	// Idempotent, also for a session this host never had.
	for _, key := range []string{testIsolationKey, strings.Repeat("c", 64)} {
		started := time.Now()
		if err := env.engine.PurgeSession(key, time.Second); err != nil || time.Since(started) > 500*time.Millisecond {
			t.Fatalf("purge again: %v after %s", err, time.Since(started))
		}
	}
	if got := env.left(); got != "" {
		t.Fatalf("a purge of nothing left %q", got)
	}
	// A later first message of the same key is a new session.
	env.fake.mu.Lock()
	env.fake.hold = nil
	env.fake.mu.Unlock()
	env.turn("anew", true)
	if !strings.HasSuffix(env.plat.failureCodes(), "SESSION_MATERIAL_UNAVAILABLE") {
		t.Fatal("a purged session was resumed")
	}
}

func TestPurgeOfASealedSessionNobodyRuns(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	_ = os.WriteFile(env.workspace+sealedTempInfix+"123", []byte("x"), 0o600)
	_ = os.Mkdir(env.workspace+sealedStagingSuffix, 0o700)
	if err := env.engine.PurgeSession(testIsolationKey, time.Second); err != nil || env.left() != "" {
		t.Fatalf("%v left %q", err, env.left())
	}
	for _, key := range []string{"", "../x", strings.Repeat("A", 64)} {
		if env.engine.PurgeSession(key, time.Second) == nil {
			t.Fatalf("accepted %q", key)
		}
	}
}

func TestPurgeThatTakesTooLongSaysSoAndStillFinishes(t *testing.T) {
	env := newSealedEnv(t)
	ticket := sealedGates.enqueue(env.workspace, 0)
	if err := env.engine.PurgeSession(testIsolationKey, 20*time.Millisecond); err == nil {
		t.Fatal("confirmed a purge that has not happened")
	}
	_ = os.WriteFile(env.workspace+sealedSuffix, []byte("x"), 0o600)
	ticket.release()
	env.idle()
	if env.left() != "" {
		t.Fatalf("left %q", env.left())
	}
}

func TestStopReachesASealedTurn(t *testing.T) {
	env := newSealedEnv(t)
	release := env.holdTurns()
	defer release()
	env.send("running", false)
	env.awaitRunning()
	started := time.Now()
	env.engine.stopWorkspaceTurns(env.workspace)
	env.idle()
	if time.Since(started) > 5*time.Second || env.left() != "K.sealed,K.session" {
		t.Fatalf("a stopped turn must be sealed like any other: %q", env.left())
	}
}

func TestShutdownSealsRunningTurns(t *testing.T) {
	env := newSealedEnv(t)
	release := env.holdTurns()
	defer release()
	env.send("running", false)
	env.awaitRunning()
	_ = env.engine.Stop()
	if got := env.left(); got != "K.sealed,K.session" {
		t.Fatalf("after shutdown the host holds %q", got)
	}
}

func TestSealedSweeper(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	parent := filepath.Dir(env.workspace)
	plain := func(key string) string {
		dir := filepath.Join(parent, key)
		writeTree(t, dir, map[string]string{"f": "plain"})
		return dir
	}
	// A crash left a plain copy beside the sealed one, and half-written files.
	plain(testIsolationKey)
	_ = os.Mkdir(env.workspace+sealedStagingSuffix, 0o700)
	_ = os.WriteFile(env.workspace+sealedTempInfix+"1", nil, 0o600)
	// Another one before its first seal: only the marker says what it is.
	crashed := plain(strings.Repeat("d", 64))
	if err := touchSealedMarker(crashed); err != nil {
		t.Fatal(err)
	}
	// An ordinary isolated workspace, and things that are no workspace at all.
	ordinary := plain(strings.Repeat("e", 64))
	other := plain("notes.sealed")

	// A running turn is left alone.
	busy := plain(strings.Repeat("f", 64))
	_ = touchSealedMarker(busy)
	ticket := sealedGates.enqueue(busy, 0)

	env.engine.sweepSealedSessions(time.Now())
	ticket.release()
	for path, want := range map[string]bool{
		env.workspace: false, env.workspace + sealedStagingSuffix: false, env.workspace + sealedTempInfix + "1": false,
		env.workspace + sealedSuffix: true, env.store(): true, crashed: false, crashed + sealedMarkerSuffix: true,
		ordinary: true, other: true, busy: true,
	} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s: exists=%v", path, err == nil)
		}
	}
	// Still resumable afterwards.
	env.turn("second", true)
	if sent := strings.Join(env.plat.getSent(), "\n"); !strings.Contains(sent, "remembers 2: first|second") {
		t.Fatalf("the sweep cost the session: %q", sent)
	}

	env.engine.sweepSealedSessions(time.Now().Add(sealedRetention - time.Minute))
	if _, err := os.Lstat(env.workspace + sealedSuffix); err != nil {
		t.Fatal("removed before its time")
	}
	env.engine.sweepSealedSessions(time.Now().Add(sealedRetention + time.Minute))
	for _, path := range []string{env.workspace + sealedSuffix, env.workspace + sealedMarkerSuffix, env.store(), crashed + sealedMarkerSuffix} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s outlived its retention", path)
		}
	}
	if _, err := os.Lstat(ordinary); err != nil {
		t.Fatal("an ordinary isolated workspace was swept")
	}
}

func TestSealedSweeperRunsAtStartup(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	_ = env.engine.Stop()
	writeTree(t, env.workspace, map[string]string{"f": "left by a crash"})
	env.engine = env.newEngine()
	env.eventually("sweep", func() bool { return env.left() == "K.sealed,K.session" })
}

// ── Bridge ────────────────────────────────────────────────────

type forgettingAgent struct {
	cujAgent
	forgotten []string
	err       error
}

func (a *forgettingAgent) ForgetConversation(id string) error {
	a.forgotten = append(a.forgotten, id)
	return a.err
}

func TestBridgePurgeAndForgetAcks(t *testing.T) {
	env := newSealedEnv(t)
	env.turn("first", false)
	bs, wsURL := startTestBridge(t, "")
	bs.RegisterEngine("sealed", env.engine, bs.NewPlatform("sealed"))
	desktop := &forgettingAgent{}
	desktopEngine := NewEngine("desktop", desktop, nil, filepath.Join(t.TempDir(), "s.json"), LangEnglish)
	t.Cleanup(func() { _ = desktopEngine.Stop() })
	bs.RegisterEngine("desktop", desktopEngine, bs.NewPlatform("desktop"))
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text"})

	ask := func(message map[string]any) map[string]any {
		t.Helper()
		mustWriteJSON(t, conn, message)
		var ack map[string]any
		mustReadJSON(t, conn, &ack)
		if ack["type"] != message["type"].(string)+"_ack" || ack["request_id"] != message["request_id"] {
			t.Fatalf("ack %v for %v", ack, message)
		}
		return ack
	}
	// No project named: the session may have run under any of them.
	for i := 0; i < 2; i++ {
		if ack := ask(map[string]any{"type": "purge_session", "request_id": fmt.Sprint("p", i), "session_key": "java:ws:prod:task", "isolation_key": testIsolationKey}); ack["ok"] != true || ack["error"] != nil {
			t.Fatalf("purge %d: %v", i, ack)
		}
	}
	if env.left() != "" {
		t.Fatalf("left %q", env.left())
	}
	if ack := ask(map[string]any{"type": "purge_session", "request_id": "bad", "isolation_key": "../x"}); ack["ok"] != false || ack["error"] == "" {
		t.Fatalf("invalid key: %v", ack)
	}
	if ack := ask(map[string]any{"type": "purge_session", "request_id": "none"}); ack["ok"] != false {
		t.Fatalf("no key: %v", ack)
	}
	if ack := ask(map[string]any{"type": "forget_conversation", "request_id": "f1", "project": "desktop", "chat_session_id": "csess-1"}); ack["ok"] != true || len(desktop.forgotten) != 1 || desktop.forgotten[0] != "csess-1" {
		t.Fatalf("forget: %v %v", ack, desktop.forgotten)
	}
	for _, id := range []string{"", "../csess", "a/b", ".hidden", "a.b", "-x", "csess 1", strings.Repeat("a", 97)} {
		if ack := ask(map[string]any{"type": "forget_conversation", "request_id": "f2", "chat_session_id": id}); ack["ok"] != false {
			t.Fatalf("accepted %q", id)
		}
	}
	if len(desktop.forgotten) != 1 {
		t.Fatalf("an invalid id reached the agent: %v", desktop.forgotten)
	}
	desktop.err = errors.New("disk")
	if ack := ask(map[string]any{"type": "forget_conversation", "request_id": "f3", "chat_session_id": "csess-1"}); ack["ok"] != false {
		t.Fatalf("a failed removal was confirmed: %v", ack)
	}
}

func TestBridgeRefusesAnUnusableSealedScope(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	env := newSealedEnv(t)
	platform := bs.NewPlatform("sealed")
	bs.RegisterEngine("sealed", env.engine, platform)
	if err := platform.Start(func(Platform, *Message) { t.Error("an unusable sealed turn reached the engine") }); err != nil {
		t.Fatal(err)
	}
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})
	for _, runtime := range []map[string]any{
		{"seal_key": string(testSealKey(1))},
		{"isolation_key": testIsolationKey, "seal_key": "AAAA"},
		{"isolation_key": testIsolationKey, "seal_resume": true},
	} {
		mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "m", "session_key": "java:a:b:c", "user_id": "u", "content": "x", "reply_ctx": "r", "runtime": runtime})
		var status map[string]any
		mustReadJSON(t, conn, &status)
		if status["state"] != "rejected" || status["code"] != "INVALID_SEALED_SESSION" || strings.Contains(fmt.Sprint(status), string(testSealKey(1))) {
			t.Fatalf("%v", status)
		}
	}
}

// A sealed turn as the control plane sends it, through the bridge, once more.
func TestBridgeRunsASealedTurn(t *testing.T) {
	var logged lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	bs, wsURL := startTestBridge(t, "")
	env := newSealedEnv(t)
	platform := bs.NewPlatform("sealed")
	bs.RegisterEngine("sealed", env.engine, platform)
	if err := platform.Start(env.engine.handleMessage); err != nil {
		t.Fatal(err)
	}
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})
	for i, want := range []string{"remembers 1: unmistakable-one", "remembers 2: unmistakable-one|unmistakable-two"} {
		mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": fmt.Sprint("m", i), "session_key": "java-backend:ws:prod:task", "user_id": "u", "user_name": "u", "project": "sealed",
			"content": []string{"unmistakable-one", "unmistakable-two"}[i], "reply_ctx": fmt.Sprint("r", i),
			"runtime": map[string]any{"isolation_key": testIsolationKey, "seal_key": string(testSealKey(1)), "seal_resume": i > 0}})
		for {
			var frame map[string]any
			mustReadJSON(t, conn, &frame)
			if text, _ := json.Marshal(frame); strings.Contains(string(text), want) {
				break
			}
		}
		env.idle()
	}
	if env.left() != "K.sealed,K.session" {
		t.Fatalf("left %q", env.left())
	}
	for _, secret := range []string{string(testSealKey(1)), "unmistakable"} {
		if strings.Contains(logged.String(), secret) {
			t.Fatalf("the log holds %q", secret)
		}
	}
}

// A control plane that does not know which host runs a session asks all of them.
func TestBridgeStopIsQuietWhereTheSessionIsUnknown(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	env := newSealedEnv(t)
	platform := bs.NewPlatform("sealed")
	bs.RegisterEngine("sealed", env.engine, platform)
	if err := platform.Start(env.engine.handleMessage); err != nil {
		t.Fatal(err)
	}
	platform.SetCardNavigationHandler(env.engine.handleCardNav)
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status"})
	const key = "java-backend:ws:prod:task"
	message := func(kind string, more map[string]any) {
		frame := map[string]any{"type": kind, "session_key": key, "reply_ctx": "r1"}
		for k, v := range more {
			frame[k] = v
		}
		mustWriteJSON(t, conn, frame)
	}
	// framesUntil returns what the host sent before it answered a ping.
	framesUntil := func() []map[string]any {
		mustWriteJSON(t, conn, map[string]any{"type": "ping"})
		var frames []map[string]any
		for {
			var frame map[string]any
			mustReadJSON(t, conn, &frame)
			if frame["type"] == "pong" {
				return frames
			}
			frames = append(frames, frame)
		}
	}
	stop := map[string]any{"action": "act:/stop"}
	rotate := map[string]any{"runtime": map[string]any{"machine_capability_token": "x"}}
	message("card_action", stop)
	message("rotate_authority", rotate)
	if frames := framesUntil(); len(frames) != 0 {
		t.Fatalf("an unknown session was answered: %v", frames)
	}
	if len(env.engine.sessions.ListSessions(key)) != 0 || env.engine.workspacePool.Get(env.workspace) != nil {
		t.Fatal("a stop created a session")
	}

	release := env.holdTurns()
	defer release()
	message("message", map[string]any{"msg_id": "m1", "user_id": "u", "user_name": "u", "content": "work", "reply_ctx": "r1",
		"runtime": map[string]any{"isolation_key": testIsolationKey, "seal_key": string(testSealKey(1)), "turn_no": 3}})
	env.awaitRunning()
	message("card_action", stop)
	env.idle()
	for _, frame := range framesUntil() {
		if frame["type"] == "card" || frame["type"] == "reply" {
			t.Fatalf("a stopped sealed turn was answered with %v", frame)
		}
		if frame["type"] == "turn_status" && frame["turn_no"] != float64(3) {
			t.Fatalf("no round in %v", frame)
		}
	}
	if env.left() != "K.sealed,K.session" || len(env.engine.sessions.ListSessions(key)) != 0 {
		t.Fatalf("left %q", env.left())
	}
	// Between its turns the session is nobody's to stop.
	message("card_action", stop)
	if frames := framesUntil(); len(frames) != 0 {
		t.Fatalf("answered %v", frames)
	}
	// A session this host does know still gets its card.
	env.engine.sessions.GetOrCreateActive(key)
	message("card_action", stop)
	if frames := framesUntil(); len(frames) != 1 {
		t.Fatalf("a known session's stop: %v", frames)
	}
}

func TestBridgeFramesNameTheirRound(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	register(t, conn, "java-backend", []string{"text", "turn_status", "token_stream"})
	bp := bs.NewPlatform("proj")
	rc := newBridgeReplyCtx(bs.getAdapter("java-backend"), "session", "llm-1")
	rc.TurnNo = 4
	ctx := context.Background()
	for _, step := range []struct {
		kind string
		send func() error
	}{
		{"reply", func() error { return bp.Reply(ctx, rc, "x") }},
		{"reply_stream", func() error { return bp.sendReplyStream(rc, "x", false) }},
		{"error", func() error { return bp.ReportTurnFailure(ctx, rc, TurnFailure{Code: "C", Message: "m"}) }},
		{"turn_status", func() error { return bp.ReportTurnDispatchStatus(ctx, rc, TurnDispatchStatus{State: "started"}) }},
	} {
		if err := step.send(); err != nil {
			t.Fatal(err)
		}
		if frame := readMsg(t, conn); frame["type"] != step.kind || frame["turn_no"] != float64(4) {
			t.Fatalf("%s: %v", step.kind, frame)
		}
	}
	mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "m", "session_key": "s", "user_id": "u", "content": "x", "reply_ctx": "llm-1",
		"runtime": map[string]any{"turn_no": 4}})
	if frame := readMsg(t, conn); frame["state"] != "rejected" || frame["turn_no"] != float64(4) {
		t.Fatalf("rejection: %v", frame)
	}
}
