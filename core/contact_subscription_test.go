package core

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

type contactTestAgent struct {
	stubAgent
	draft *contactTestDraft
}

type contactTestDraft struct{ *cujAgentSession }

func (*contactTestAgent) SupportsContactSubscription() bool { return true }
func (a *contactTestAgent) StartContactSubscription(context.Context, SessionRuntime) (AgentSession, error) {
	return a.draft, nil
}
func (*contactTestDraft) SetSessionRuntime(SessionRuntime) error { return nil }
func (*contactTestDraft) SupportsToolAuthority() bool            { return true }
func (*contactTestDraft) SupportsDeveloperInstructions() bool    { return true }
func (*contactTestDraft) SupportsOutputSchema() bool             { return true }

func TestBridgeContactSubscriptionUsesOneShotWorker(t *testing.T) {
	bs, url := startTestBridge(t, "")
	const capName = "isolated_contact_subscription_v1"
	if slices.Contains(bs.contactCapabilities(nil), capName) {
		t.Fatal("no engine advertised a subscription")
	}
	agent := &contactTestAgent{draft: &contactTestDraft{newCUJAgentSession()}}
	agent.draft.reply = `{"reply":"draft only"}`
	bp := bs.NewPlatform("desktop")
	engine := NewEngine("desktop", agent, []Platform{bp}, "", LangEnglish)
	defer engine.Stop()
	bs.RegisterEngine("desktop", engine, bp)
	conn := dialWS(t, url, nil)
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "java", "capabilities": []string{"text"}})
	var ack struct {
		Caps []string `json:"runtime_capabilities"`
	}
	mustReadJSON(t, conn, &ack)
	if !slices.Contains(ack.Caps, capName) {
		t.Fatal("desktop did not advertise its worker")
	}
	const content = "!echo external message"
	mustWriteJSON(t, conn, map[string]any{"type": "message", "msg_id": "m1", "session_key": "java:ws:brand:contact", "user_id": "4",
		"reply_ctx": "cmsg-contact", "content": content, "runtime": map[string]any{
			"isolation_key": strings.Repeat("b", 64), "user_id": "4", "model_funding": "user_subscription",
			"subscription_harness": "codex", "subscription_model": "gpt-5", "machine_capability_token": "private",
			"developer_instructions": "Return only a draft.", "output_schema": map[string]string{"type": "object"},
		}})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var out map[string]any
		mustReadJSON(t, conn, &out)
		if out["type"] == "error" {
			t.Fatal(out)
		}
		if out["type"] == "reply" {
			if out["content"] != agent.draft.reply {
				t.Fatal(out)
			}
			break
		}
	}
	agent.draft.mu.Lock()
	defer agent.draft.mu.Unlock()
	if !slices.Equal(agent.draft.sentPrompts, []string{content}) {
		t.Fatalf("not a single clean request: %q", agent.draft.sentPrompts)
	}
}
