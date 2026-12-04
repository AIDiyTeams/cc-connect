package codex

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func approvalTestSession(ctx context.Context) (*appServerSession, *lockedWriteCloser) {
	stdin := &lockedWriteCloser{}
	return &appServerSession{
		events: make(chan core.Event, 4), ctx: ctx,
		pendingApprovals: make(map[string]chan core.PermissionResult), stdin: stdin,
	}, stdin
}

// A person who returns to an approval card after the former five-minute limit
// must still be able to allow it and have the same turn continue.
func TestAppServerSession_ApprovalStaysAnswerablePastFiveMinutes(t *testing.T) {
	requests := []struct {
		name, method, accepted string
		params                 map[string]any
	}{
		{"command", "item/commandExecution/requestApproval", `"decision":"accept"`,
			map[string]any{"command": "node submit.mjs", "cwd": "/work"}},
		{"file change", "item/fileChange/requestApproval", `"decision":"accept"`, map[string]any{"reason": "write notes"}},
		{"permissions", "item/permissions/requestApproval", `"scope":"turn"`,
			map[string]any{"permissions": map[string]any{"network": true}}},
		{"mcp tool", "mcpServer/elicitation/request", `"action":"accept"`, map[string]any{
			"serverName": "aisa", "message": "Allow aisa to run batch_use?",
			"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		}},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s, stdin := approvalTestSession(ctx)
				s.handleServerRequest(serverRequestProbe(t, `0`, request.method, request.params))
				event := <-s.events
				time.Sleep(20 * time.Minute)
				synctest.Wait()
				if got := stdin.String(); got != "" {
					t.Fatalf("the approval was answered without the user: %s", got)
				}
				if err := s.RespondPermission(event.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
					t.Fatalf("a late answer must still be accepted: %v", err)
				}
				synctest.Wait()
				if got := stdin.String(); !strings.Contains(got, `"id":0`) || !strings.Contains(got, request.accepted) {
					t.Fatalf("the late approval did not reach Codex: %s", got)
				}
			})
		})
	}
}

// After a slow first answer, the next approval of the same turn is a request
// of its own: it is raised and answered independently.
func TestAppServerSession_SecondApprovalInTheSameTurnIsRaised(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, stdin := approvalTestSession(ctx)
		params := map[string]any{"command": "curl https://example.com"}
		s.handleServerRequest(serverRequestProbe(t, `0`, "item/commandExecution/requestApproval", params))
		first := <-s.events
		time.Sleep(6 * time.Minute)
		if err := s.RespondPermission(first.RequestID, core.PermissionResult{Behavior: "deny"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		s.handleServerRequest(serverRequestProbe(t, `1`, "item/commandExecution/requestApproval", params))
		second := <-s.events
		if second.Type != core.EventPermissionRequest || second.RequestID == first.RequestID {
			t.Fatalf("second approval = %#v, want a new request", second)
		}
		time.Sleep(6 * time.Minute)
		if err := s.RespondPermission(second.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got := stdin.String()
		if !strings.Contains(got, `"decision":"decline"`) || !strings.Contains(got, `"id":1`) || !strings.Contains(got, `"decision":"accept"`) {
			t.Fatalf("replies = %s", got)
		}
	})
}

// Codex closing a request on its own (the turn ended or was interrupted) is
// reported, so the card is retired; a normal answer is not a withdrawal.
func TestAppServerSession_ReportsARequestCodexWithdrew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, _ := approvalTestSession(ctx)
		params := map[string]any{"command": "npm publish"}
		resolved := func(id string) {
			s.handleNotification("serverRequest/resolved", json.RawMessage(`{"threadId":"t","requestId":`+id+`}`))
		}
		closed := func(ch <-chan struct{}) bool {
			select {
			case <-ch:
				return true
			default:
				return false
			}
		}

		s.handleServerRequest(serverRequestProbe(t, `0`, "item/commandExecution/requestApproval", params))
		answered := <-s.events
		answeredGone := s.PermissionWithdrawn(answered.RequestID)
		if err := s.RespondPermission(answered.RequestID, core.PermissionResult{Behavior: "allow"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		resolved(`0`)
		if closed(answeredGone) {
			t.Fatal("an answered request was reported as withdrawn")
		}

		s.handleServerRequest(serverRequestProbe(t, `1`, "item/commandExecution/requestApproval", params))
		withdrawn := <-s.events
		gone := s.PermissionWithdrawn(withdrawn.RequestID)
		if closed(gone) {
			t.Fatal("an open request was reported as withdrawn")
		}
		resolved(`1`)
		synctest.Wait()
		if !closed(gone) {
			t.Fatal("a request Codex closed was not reported")
		}
		if err := s.RespondPermission(withdrawn.RequestID, core.PermissionResult{Behavior: "allow"}); err == nil {
			t.Fatal("a withdrawn request accepted an answer")
		}

		// Withdrawn before anyone asked, and by the process going away.
		s.handleServerRequest(serverRequestProbe(t, `2`, "item/commandExecution/requestApproval", params))
		early := <-s.events
		s.rejectPendingApprovals(io.EOF)
		synctest.Wait()
		if !closed(s.PermissionWithdrawn(early.RequestID)) {
			t.Fatal("a request lost with the process was not reported")
		}
		if s.PermissionWithdrawn("never-raised") != nil {
			t.Fatal("an unknown request must not read as withdrawn")
		}
	})
}

// The person decides on the Agent's own explanation; Codex sends it as the request's reason.
// Without one the card falls back to the command alone, and a file change keeps its preview.
func TestAppServerSession_ApprovalCarriesTheAgentsReason(t *testing.T) {
	cases := []struct {
		name, method, want string
		params             map[string]any
	}{
		{"command with reason", "item/commandExecution/requestApproval", "需要安装制作 PPT 的组件，是否允许？",
			map[string]any{"command": "pip install python-pptx", "cwd": "/work", "reason": "  需要安装制作 PPT 的组件，是否允许？ "}},
		{"command without reason", "item/commandExecution/requestApproval", "",
			map[string]any{"command": "curl -sI https://example.com", "cwd": "/work"}},
		{"file change", "item/fileChange/requestApproval", "", map[string]any{"reason": "write notes"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, _ := approvalTestSession(ctx)
			s.handleServerRequest(serverRequestProbe(t, `0`, tc.method, tc.params))
			event := <-s.events
			if event.ApprovalReason != tc.want {
				t.Fatalf("reason = %q, want %q", event.ApprovalReason, tc.want)
			}
			if tc.method == "item/fileChange/requestApproval" && event.ToolInput != "write notes" {
				t.Fatalf("a file change keeps its preview: %q", event.ToolInput)
			}
		})
	}
}
