package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestNormalizeDialURL(t *testing.T) {
	cases := map[string]string{
		"https://test.tomako.ai/ws/local-machine": "wss://test.tomako.ai/ws/local-machine",
		"wss://tomako.ai/ws/local-machine":        "wss://tomako.ai/ws/local-machine",
		"http://127.0.0.1:8080/ws/local-machine":  "ws://127.0.0.1:8080/ws/local-machine",
	}
	for in, want := range cases {
		got, err := normalizeDialURL(in)
		if err != nil || got != want {
			t.Fatalf("normalizeDialURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"http://tomako.ai/ws", "ftp://tomako.ai", "", "wss://"} {
		if _, err := normalizeDialURL(bad); err == nil {
			t.Fatalf("normalizeDialURL(%q) should fail", bad)
		}
	}
}

func TestNextDialBackoffJumpsOnRejectedCredential(t *testing.T) {
	if got := nextDialBackoff(time.Second, http.StatusUnauthorized); got != bridgeDialMaxBackoff {
		t.Fatalf("401 backoff = %v, want %v", got, bridgeDialMaxBackoff)
	}
	if got := nextDialBackoff(40*time.Second, 0); got != bridgeDialMaxBackoff {
		t.Fatalf("capped backoff = %v", got)
	}
}

// The platform accepts the connection and then speaks first, exactly as it
// does when it dials cc-connect: register -> register_ack.
func TestDialOutServesBridgeProtocol(t *testing.T) {
	gotAuth := make(chan string, 1)
	acks := make(chan map[string]any, 1)
	upgrader := websocket.Upgrader{}
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth <- r.Header.Get("Authorization")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"type": "register", "platform": "tomako", "capabilities": []string{"text"}})
		var ack map[string]any
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := conn.ReadJSON(&ack); err != nil {
			t.Errorf("read ack: %v", err)
			return
		}
		acks <- ack
	}))
	defer platform.Close()

	bs := NewBridgeServer(0, "machine-secret", "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := bs.StartDialOut(ctx, strings.Replace(platform.URL, "http://", "ws://", 1)+"/ws/local-machine", nil); err != nil {
		t.Fatalf("StartDialOut: %v", err)
	}

	select {
	case auth := <-gotAuth:
		if auth != "Bearer machine-secret" {
			t.Fatalf("Authorization = %q", auth)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cc-connect never dialed the platform")
	}
	select {
	case ack := <-acks:
		raw, _ := json.Marshal(ack)
		if ack["type"] != "register_ack" || ack["ok"] != true {
			t.Fatalf("unexpected ack %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no register_ack")
	}
}
