package core

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// The model relay carries model calls of desktop machines to the gateway that
// only this host can reach. The path is:
//
//	desktop Codex -> Portal (machine credential + turn grant check)
//	              -> this relay (management token) -> gateway (grant check)
//
// It forwards only the Responses API, only requests that carry a signed turn
// grant, and streams the reply as it arrives.

const (
	modelRelayPrefix   = "/api/v1/model-relay"
	modelRelayMaxBytes = 32 << 20
	turnGrantMarker    = "tomako.route_grant"
)

// SetModelRelayUpstream enables /api/v1/model-relay for the given gateway base
// URL (for example http://127.0.0.1:11446/v1). Empty disables the relay.
func (m *ManagementServer) SetModelRelayUpstream(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		m.modelRelay = nil
		return nil
	}
	upstream, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if upstream.Scheme != "http" && upstream.Scheme != "https" || upstream.Host == "" {
		return dialURLError("management model_relay_upstream must be an http(s) URL")
	}
	m.modelRelay = upstream
	return nil
}

func (m *ManagementServer) handleModelRelay(w http.ResponseWriter, r *http.Request) {
	if m.modelRelay == nil {
		mgmtError(w, http.StatusNotFound, "model relay is not enabled")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, modelRelayPrefix)
	if r.Method != http.MethodPost || (rest != "/responses" && rest != "/responses/compact") {
		mgmtError(w, http.StatusNotFound, "only the Responses API is relayed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, modelRelayMaxBytes+1))
	if err != nil {
		mgmtError(w, http.StatusBadRequest, "cannot read request")
		return
	}
	if len(body) > modelRelayMaxBytes {
		mgmtError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	// The gateway treats calls without a grant as legacy internal traffic.
	// Nothing from a user's machine may take that path.
	if !bytes.Contains(body, []byte(turnGrantMarker)) && r.Header.Get("X-Bf-Tomako-Route-Grant") == "" {
		mgmtError(w, http.StatusForbidden, "a signed turn grant is required")
		return
	}

	upstream := *m.modelRelay
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = upstream.Scheme
			pr.Out.URL.Host = upstream.Host
			pr.Out.URL.Path = strings.TrimSuffix(upstream.Path, "/") + rest
			pr.Out.URL.RawQuery = ""
			pr.Out.Host = upstream.Host
			// The management token authenticated the relay; it is not the gateway's credential.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("management: model relay failed", "error", err)
			mgmtError(w, http.StatusBadGateway, "model gateway unavailable")
		},
	}
	proxy.ServeHTTP(w, r)
}
