package core

import (
	"context"
	"testing"
	"time"
)

func TestBridgeDesktopTurnSync(t *testing.T) {
	for _, mode := range []string{"reconnect", "timeout", "timeout-before-new-message", "timeout-racing-message"} {
		t.Run(mode, func(t *testing.T) {
			bs, url := startTestBridge(t, "")
			platform := bs.NewPlatform("local")
			first, next := newBridgeInteractionAgentSession("s1"), newBridgeInteractionAgentSession("s2")
			sessions := make(chan AgentSession, 2)
			sessions <- first
			sessions <- next
			e := NewEngine("local", &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) { return <-sessions, nil }}, []Platform{platform}, "", LangEnglish)
			bs.RegisterEngine("local", e, platform)
			caps := []string{"text", "interactions", "interaction_status", "turn_status", "desktop_turn_sync_v1"}
			c := dialWS(t, url, nil)
			register(t, c, "desktop", caps)
			key := "desktop:room:user"
			send := func(id string) {
				mustWriteJSON(t, c, map[string]any{"type": "message", "session_key": key, "reply_ctx": id, "msg_id": id, "user_id": "user", "content": "continue"})
			}
			send("cmsg-1")
			select {
			case <-first.sendStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("turn did not start")
			}
			close(first.unblock)
			first.events <- Event{Type: EventPermissionRequest, RequestID: "native", ToolName: "AskUserQuestion", Questions: []UserQuestion{{ID: "color", Question: "Which color?"}}, ToolInputRaw: map[string]any{"questions": []any{map[string]any{"id": "color", "question": "Which color?"}}}}
			question := readMsg(t, c)
			id := question["interaction_id"]
			if id == nil {
				t.Fatalf("missing question: %v", question)
			}
			end := map[string]any{"type": "end_turn", "session_key": key, "reply_ctx": "cmsg-1"}
			if mode == "reconnect" {
				c.Close()
				c = dialWS(t, url, nil)
				register(t, c, "desktop", caps)
				sync := readMsg(t, c)
				if sync["type"] != "turn_sync" || sync["interaction_id"] != id || sync["reply_ctx"] != "cmsg-1" || sync["session_key"] != key {
					t.Fatalf("wrong sync %v", sync)
				}
				// A second probe must still find the question if the first response was lost.
				mustWriteJSON(t, c, map[string]any{"type": "ping"})
				if readMsg(t, c)["type"] != "pong" || readMsg(t, c)["interaction_id"] != id {
					t.Fatal("missing second probe")
				}
				answer := map[string]any{"type": "respond_interaction", "interaction_id": id, "session_key": key, "reply_ctx": "cmsg-1", "answers": map[string][]string{"color": {"blue"}}}
				mustWriteJSON(t, c, answer)
				if ack := readMsg(t, c); ack["state"] != "accepted" {
					t.Fatal(ack)
				}
				select {
				case got := <-first.responses:
					if got.requestID != "native" || got.result.UpdatedInput["answers"].(map[string]any)["color"] != "blue" {
						t.Fatal(got)
					}
				case <-time.After(time.Second):
					t.Fatal("answer lost")
				}
				mustWriteJSON(t, c, answer)
				if ack := readMsg(t, c); ack["state"] != "accepted" {
					t.Fatalf("duplicate triggered fallback: %v", ack)
				}
				select {
				case <-first.responses:
					t.Fatal("duplicated answer")
				default:
				}
				first.events <- Event{Type: EventResult, Done: true, Content: "resumed"}
				if result := readMsg(t, c); result["reply_ctx"] != "cmsg-1" || result["content"] != "resumed" {
					t.Fatal(result)
				}
				return
			} else if mode == "timeout" {
				send("cmsg-2")
			}
			mustWriteJSON(t, c, end)
			if mode == "timeout-racing-message" {
				send("cmsg-2")
			}
			select {
			case <-first.responses:
				t.Fatal("a new message was consumed by the expired question")
			case <-first.closed:
			case <-time.After(3 * time.Second):
				t.Fatal("expired agent did not stop")
			}
			if mode == "timeout-before-new-message" {
				send("cmsg-2")
			}
			select {
			case <-next.sendStarted:
			case <-time.After(4 * time.Second):
				t.Fatal("new turn did not start")
			}
			close(next.unblock)
			mustWriteJSON(t, c, end)
			mustWriteJSON(t, c, map[string]any{"type": "ping"})
			for {
				if readMsg(t, c)["type"] == "pong" {
					break
				}
			}
			select {
			case <-next.closed:
				t.Fatal("late stop closed the new agent")
			default:
			}
			next.events <- Event{Type: EventResult, Done: true, Content: "fresh result"}
			for {
				m := readMsg(t, c)
				if m["type"] == "reply" {
					if m["reply_ctx"] != "cmsg-2" || m["content"] != "fresh result" {
						t.Fatal(m)
					}
					break
				}
			}
		})
	}
}
