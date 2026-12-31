package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const methodCatalogProbe = `
import {readFileSync,appendFileSync,existsSync} from "node:fs";
const [op,action] = process.argv.slice(2);
if (op !== "method" || !readFileSync(process.env.TOMAKO_TASK_ENV_FILE,"utf8").includes("IMAGE_CAPABILITY_TOKEN=")) process.exit(1);
let text = "";
for await (const chunk of process.stdin) text += chunk;
appendFileSync("calls",action+" "+text+"\n");
const row = {methodId:"sample_method",whenToUse:"Use for sample work.",typicalDuration:"4 minutes",employee:{name:"NOT_FOR_PROMPT"}};
if (action==="catalog") console.log(JSON.stringify(existsSync("revoked") ? [{...row,methodId:"another"}] : [row]));
else if (action==="plan") console.log('{"refused":[]}');
else if (action==="run") {
  const body = JSON.parse(text);
  if (body.methodId!=="sample_method" || body.requestId!=="req-1" || body.input?.request!=="Make it") process.exit(1);
  console.log(JSON.stringify({runId:"mr-0123456789abcdef0123456789abcdef",methodId:body.methodId,status:"RUNNING",sent:{files:[]},next:"End turn."}));
} else process.exit(1);`

func desktopMethodSession(t *testing.T, script string) *appServerSession {
	t.Helper()
	requireNode(t)
	t.Setenv("TOMAKO_TOOLS_DIR", "")
	s := teamToolSession(t, script)
	s.ownComputer, s.localMachine = true, &localMachine{}
	s.threadTeamTool.Store(true)
	return s
}

func TestNamedMethodRoutesOnlyTheOfferedMethod(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	s.threadID.Store("current-thread")
	s.currentTurn = "current-turn"
	params := s.threadRequestParams()
	s.offerMethodTools(params)
	if !dynamicToolsInclude(params, teamCoordinationToolName) || !dynamicToolsInclude(params, "start_sample_method") {
		t.Fatalf("missing projection or fallback: %v", toolNames(params))
	}
	spec := s.methodTools.Load().schemas(s)[0]
	if spec["type"] != "function" || spec["deferLoading"] != false {
		t.Fatal("expected an immediately available Codex function")
	}
	encoded, _ := json.Marshal(spec)
	if strings.Contains(string(encoded), "NOT_FOR_PROMPT") || !strings.Contains(string(encoded), "Use for sample work.") {
		t.Fatalf("projection leaked an identity or lost its purpose: %s", encoded)
	}
	properties := spec["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if len(properties) != 2 || properties["requestId"] == nil || properties["methodInput"] == nil {
		t.Fatalf("unexpected method arguments: %v", properties)
	}
	w := &lockedWriteCloser{}
	s.stdin = w
	s.handleDynamicToolCall(json.RawMessage("5"), json.RawMessage(`{"threadId":"current-thread","turnId":"current-turn","callId":"c1","tool":"start_sample_method","arguments":{"requestId":"req-1","methodInput":{"request":"Make it"}}}`))
	var response struct {
		Result struct {
			Success      bool
			ContentItems []struct{ Text string }
		}
	}
	line := waitForWrittenJSONLine(t, w)
	if json.Unmarshal([]byte(line), &response) != nil || !response.Result.Success || len(response.Result.ContentItems) != 1 {
		t.Fatalf("call failed: %s", line)
	}
	receipt := response.Result.ContentItems[0].Text
	for _, want := range []string{`"invocationId":"c1"`, `"status":"running"`, `"status":"RUNNING"`, `"sent":{"files":[]}`, `"next":"End turn."`} {
		if !strings.Contains(receipt, want) {
			t.Fatalf("%q missing in %s", want, receipt)
		}
	}
	dir := filepath.Dir(s.teamCoordinationScript())
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || !strings.HasPrefix(string(calls), "catalog \ncatalog \nplan ") || strings.Count(string(calls), "\nrun ") != 1 {
		t.Fatalf("expected discovery, recheck, local plan and one send: %s %v", calls, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "revoked"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"requestId": "req-1", "methodInput": map[string]any{"request": "Make it"}}
	if _, err := s.startNamedMethod(s.methodTurn(), "sample_method", "c2", args); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("stale offer accepted: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(after) != string(calls)+"catalog \n" {
		t.Fatalf("revocation must precede file planning and upload: %s", after)
	}
	// The legacy path must not be able to upload material for a revoked method either.
	args["operation"], args["methodAction"], args["methodId"] = "method", "run", "sample_method"
	if _, err := s.runTeamTool(args, s.methodTurn()); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("legacy entry bypassed revocation: %v", err)
	}
}

func TestNamedMethodUntrustedArgumentsAndTurnChange(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	for _, args := range []map[string]any{
		{"requestId": "req-1", "methodInput": map[string]any{"request": "Make it"}, "methodId": "another"},
		{"requestId": "req-1", "methodInput": map[string]any{"request": "Make it"}, "target": "mac"},
		{"requestId": "req-1", "methodInput": map[string]any{"keyPointsOnly": true, "files": []any{map[string]any{"path": "private.pdf"}}}},
		{"requestId": "req-1", "methodInput": map[string]any{"keyPointsOnly": "true"}},
		{"requestId": "req-1", "methodInput": map[string]any{"complete": false}},
	} {
		if _, err := s.startNamedMethod(s.methodTurn(), "sample_method", "c", args); err == nil {
			t.Fatalf("accepted invalid call %v", args)
		}
	}
	owner := s.methodTurn()
	s.runtime.ImageCapabilityToken = "changed-capability"
	if _, err := s.startNamedMethod(owner, "sample_method", "c", map[string]any{"requestId": "req-1", "methodInput": map[string]any{"request": "Make it"}}); err == nil {
		t.Fatal("scheduled call acquired another turn's credentials")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.teamCoordinationScript()), "calls")); !os.IsNotExist(err) {
		t.Fatal("helper started on invalid call")
	}
}

func TestNamedMethodDiscoveryScopeAndFallback(t *testing.T) {
	for _, change := range []func(*appServerSession){
		func(s *appServerSession) { s.ownComputer = false },
		func(s *appServerSession) { s.threadTeamTool.Store(false) },
		func(s *appServerSession) { s.runtime.ToolProfile = core.ToolProfilePublicResearch },
		func(s *appServerSession) { s.runtime.ExecutionProfile = core.ExecutionProfileUnattended },
		func(s *appServerSession) { s.runtime.Scene = "brand_analysis" },
		func(s *appServerSession) { s.runtime.ImageCapabilityToken = "" },
	} {
		s := desktopMethodSession(t, methodCatalogProbe)
		change(s)
		if s.discoverMethodTools(s.methodTurn(), methodDiscoveryBudget) != nil {
			t.Fatal("expanded a restricted profile")
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(s.teamCoordinationScript()), "calls")); !os.IsNotExist(err) {
			t.Fatal("unnecessary helper started")
		}
	}
	for _, invalid := range [][]methodOffer{nil, {{ID: "../bad"}}, {{ID: "xx"}, {ID: "xx"}}, {{ID: strings.Repeat("a", 59)}}} {
		if methodCatalog(invalid) != nil {
			t.Fatal("accepted invalid or duplicate definition")
		}
	}
	s := desktopMethodSession(t, `console.log('{"error":"unavailable"}')`)
	params := s.threadRequestParams()
	s.offerMethodTools(params)
	if s.methodTools.Load() != nil || !dynamicToolsInclude(params, teamCoordinationToolName) {
		t.Fatal("invalid discovery broke fallback")
	}
	s = desktopMethodSession(t, `setTimeout(()=>{},10000)`)
	start := time.Now()
	if s.discoverMethodTools(s.methodTurn(), 30*time.Millisecond) != nil || time.Since(start) > 2*time.Second {
		t.Fatal("optional catalog blocked thread start")
	}
}

func TestNamedMethodResumeKeepsOnlyTopLevelRoutes(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"dynamic_tools":[{"name":"start_sample_method","type":"function"},{"name":"start_foreign","namespace":"third-party","type":"function"},{"name":"start_other","type":"namespace"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.runtime.ImageCapabilityToken = ""
	s.restoreMethodTools(readRolloutProfile(path).functions)
	c := s.methodTools.Load()
	if c == nil || len(c.ordered) != 1 || c.ordered[0].id != "method.sample_method" {
		t.Fatalf("unexpected resume bindings: %v", c)
	}
	if len(c.schemas(s)) != 0 {
		t.Fatal("restoring declarations granted a missing capability")
	}
	s.runtime.ImageCapabilityToken = testCmoToken
	if len(c.schemas(s)) != 1 {
		t.Fatal("historical route lost when the capability returned")
	}
	s.restoreMethodTools(readRolloutProfile(path + ".missing").functions)
	if s.methodTools.Load() != nil {
		t.Fatal("reused another thread's declarations")
	}
}

func TestNamedMethodProjectionBudgetDoesNotRemoveLegacyMethods(t *testing.T) {
	s := desktopMethodSession(t, `console.log(JSON.stringify(Array.from({length:9},(_,i)=>({methodId:"sample_"+i,whenToUse:"A sample"}))))`)
	params := s.threadRequestParams()
	s.offerMethodTools(params)
	if s.methodTools.Load() != nil || !dynamicToolsInclude(params, teamCoordinationToolName) {
		t.Fatal("large catalog should remain accessible through the original tool")
	}
	if err := s.checkMethodOffer(s.methodTurn(), "sample_8"); err != nil {
		t.Fatal(err)
	}
}

func TestNamedMethodReceiptState(t *testing.T) {
	for raw, want := range map[string]string{"RUNNING": "running", "WAITING_ANSWER": "needs_input", "DELIVERED": "completed", "STOPPED": "cancelled", "FAILED": "failed", "FUTURE": "unknown"} {
		output := `{"methodId":"one","runId":"mr-0123456789abcdef0123456789abcdef","status":"` + raw + `"}`
		got, err := namedMethodReceipt(output, "one", "c")
		if err != nil || !strings.Contains(got, `"status":"`+want+`"`) {
			t.Errorf("state=%s got=%s err=%v", raw, got, err)
		}
		if _, err := namedMethodReceipt(output, "other", "c"); err == nil {
			t.Error("accepted receipt from a different method")
		}
	}
	if _, err := namedMethodReceipt(`{"methodId":"one","status":"DELIVERED"}`, "one", "c"); err == nil {
		t.Error("accepted receipt without a run")
	}
}

func TestNamedMethodAndTeamToolRejectOtherTurns(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	s.threadID.Store("current-thread")
	s.currentTurn = "current-turn"
	s.methodTools.Store(methodCatalog([]methodOffer{{ID: "sample_method"}}))
	for _, name := range []string{"start_sample_method", teamCoordinationToolName} {
		for _, scope := range [][2]string{{"old-thread", "current-turn"}, {"current-thread", "old-turn"}} {
			w := &lockedWriteCloser{}
			s.stdin = w
			request := dynamicToolRequest{ThreadID: scope[0], TurnID: scope[1], Tool: name, Arguments: map[string]any{"requestId": "req-1", "methodInput": map[string]any{"request": "Make it"}}}
			if name == teamCoordinationToolName {
				request.Arguments["operation"] = "context"
			}
			wire, _ := json.Marshal(request)
			s.handleDynamicToolCall(json.RawMessage("2"), wire)
			if !strings.Contains(w.String(), "tool not available for this turn") {
				t.Fatalf("expected synchronous refusal: %s", w.String())
			}
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.teamCoordinationScript()), "calls")); !os.IsNotExist(err) {
		t.Fatal("unexpected call from another thread or turn")
	}
}

func TestNamedMethodContinuationRequiresOwnedAndAvailableRun(t *testing.T) {
	for _, tc := range []struct {
		name, run, method, expected string
		allowed                     bool
	}{
		{"another run", "mr-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sample", "status", false},
		{"removed method", testRunID, "revoked", "status catalog", false},
		{"authorized", testRunID, "sample", "status catalog plan continue", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := desktopMethodSession(t, `
import {appendFileSync} from "node:fs";
const action = process.argv[3];
appendFileSync("calls",action+" ");
if (action==="status") console.log(JSON.stringify({runId:"`+tc.run+`",methodId:"`+tc.method+`",status:"WAITING_ANSWER"}));
else if(action==="catalog") console.log('[{"methodId":"sample","whenToUse":"sample"}]');
else if(action==="plan") console.log('{"refused":[]}');
else if(action==="continue") console.log('{"status":"RUNNING"}');
else process.exit(1);`)
			args := map[string]any{"operation": "method", "methodAction": "continue", "runId": testRunID, "requestId": "c1", "methodInput": map[string]any{"request": "Revise"}}
			_, err := s.runTeamTool(args, s.methodTurn())
			if (err == nil) != tc.allowed {
				t.Fatalf("allow=%v got err=%v", tc.allowed, err)
			}
			calls, readErr := os.ReadFile(filepath.Join(filepath.Dir(s.teamCoordinationScript()), "calls"))
			if readErr != nil || strings.TrimSpace(string(calls)) != tc.expected {
				t.Fatalf("wrong call order: %q %v", calls, readErr)
			}
		})
	}
}

// Both entry points share the helper's on-disk attempt and run records. A
// concurrent retry must see what the first process wrote before it plans.
func TestNamedMethodAndLegacyCallSerializeLocalUpdates(t *testing.T) {
	s := desktopMethodSession(t, methodCatalogProbe)
	owner := s.methodTurn()
	input := map[string]any{"request": "Make it"}
	errs := make(chan error, 2)
	go func() {
		_, err := s.startNamedMethod(owner, "sample_method", "c1", map[string]any{"requestId": "req-1", "methodInput": input})
		errs <- err
	}()
	go func() {
		_, err := s.runTeamTool(map[string]any{"operation": "method", "methodAction": "run", "methodId": "sample_method", "requestId": "req-1", "methodInput": input}, owner)
		errs <- err
	}()
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(s.teamCoordinationScript()), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(calls)), "\n") {
		action, _, _ := strings.Cut(line, " ")
		actions = append(actions, action)
	}
	if strings.Join(actions, " ") != "catalog plan run catalog plan run" {
		t.Fatalf("concurrent helper calls interleaved: %v", actions)
	}
}
