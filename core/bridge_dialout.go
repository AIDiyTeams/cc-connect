package core

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Dial-out mode lets cc-connect run on a machine the platform cannot reach,
// such as a user's laptop behind a home router. Instead of listening for the
// platform, cc-connect opens the WebSocket itself and then serves exactly the
// same bridge protocol on it: the platform still sends "register" first and
// drives turns, cards and steering. Only the direction of the TCP connection
// changes, so the platform side can reuse its bridge client logic unchanged.

const (
	bridgeDialInitialBackoff = time.Second
	bridgeDialMaxBackoff     = 60 * time.Second
	// A connection that stayed up this long resets the backoff.
	bridgeDialHealthyAfter = 30 * time.Second
)

// DialOutHeaderFunc returns the headers for the next dial. It is called on
// every attempt so a supervisor can rotate the machine credential on disk.
type DialOutHeaderFunc func() http.Header

// StartDialOut connects to dialURL and keeps reconnecting until ctx ends.
// The bridge token is sent as a bearer credential when headers is nil.
func (bs *BridgeServer) StartDialOut(ctx context.Context, dialURL string, headers DialOutHeaderFunc) error {
	target, err := normalizeDialURL(dialURL)
	if err != nil {
		return err
	}
	if headers == nil {
		token := bs.token
		headers = func() http.Header {
			h := http.Header{}
			if token != "" {
				h.Set("Authorization", "Bearer "+token)
			}
			return h
		}
	}
	go bs.dialLoop(ctx, target, headers)
	return nil
}

func (bs *BridgeServer) dialLoop(ctx context.Context, target string, headers DialOutHeaderFunc) {
	backoff := bridgeDialInitialBackoff
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 20 * time.Second,
	}
	for {
		if ctx.Err() != nil {
			return
		}
		conn, resp, err := dialer.DialContext(ctx, target, headers())
		if err != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			slog.Warn("bridge: dial-out failed", "url", redactDialURL(target), "status", status, "error", err, "retry_in", backoff)
			if !sleepContext(ctx, jitter(backoff)) {
				return
			}
			backoff = nextDialBackoff(backoff, status)
			continue
		}
		slog.Info("bridge: dial-out connected", "url", redactDialURL(target))
		connectedAt := time.Now()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		bs.handleConnection(conn)
		stop()
		slog.Info("bridge: dial-out disconnected", "url", redactDialURL(target), "after", time.Since(connectedAt).Round(time.Second))
		if time.Since(connectedAt) >= bridgeDialHealthyAfter {
			backoff = bridgeDialInitialBackoff
		}
		if !sleepContext(ctx, jitter(backoff)) {
			return
		}
		backoff = nextDialBackoff(backoff, 0)
	}
}

func nextDialBackoff(current time.Duration, status int) time.Duration {
	// A rejected credential will not start working by retrying quickly.
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return bridgeDialMaxBackoff
	}
	next := current * 2
	if next > bridgeDialMaxBackoff {
		return bridgeDialMaxBackoff
	}
	return next
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func normalizeDialURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
	default:
		return "", &url.Error{Op: "dial", URL: raw, Err: errUnsupportedDialScheme}
	}
	if u.Host == "" {
		return "", &url.Error{Op: "dial", URL: raw, Err: errUnsupportedDialScheme}
	}
	if u.Scheme == "ws" && !isLoopbackHost(u.Hostname()) {
		return "", &url.Error{Op: "dial", URL: raw, Err: errInsecureDialURL}
	}
	return u.String(), nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func redactDialURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	u.RawQuery = ""
	u.User = nil
	return u.String()
}

type dialURLError string

func (e dialURLError) Error() string { return string(e) }

const (
	errUnsupportedDialScheme = dialURLError("bridge dial_url must be a wss:// or https:// URL")
	errInsecureDialURL       = dialURLError("bridge dial_url must use TLS unless it points at this machine")
)
