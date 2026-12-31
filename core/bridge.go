package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------------------
// BridgeServer — global WebSocket server shared across all engines
// ---------------------------------------------------------------------------

// BridgeServer exposes a WebSocket endpoint for external platform adapters.
// A single instance is created globally; each project engine receives a
// lightweight BridgePlatform handle that delegates to this server.
type BridgeServer struct {
	steering    bridgeSteeringLedger
	host        string
	port        int
	token       string
	path        string
	corsOrigins []string
	insecure    bool // allow running without token (local dev only)
	server      *http.Server

	// tokenStreamReplyPrefixes selects reply_ctx prefixes that use by-token
	// reply_stream when the adapter declares token_stream. Empty → ["cmsg-"].
	tokenStreamReplyPrefixes []string

	mu       sync.RWMutex
	adapters map[string]*bridgeAdapter // platform name → adapter

	enginesMu sync.RWMutex
	engines   map[string]*bridgeEngineRef // project name → engine ref

	// instanceID changes on every process start. Adapters compare it across
	// reconnects: a new value means turns sent to the old process are gone.
	instanceID string

	// outbox holds turn results while their adapter is away (bridge_outbox.go).
	outbox *bridgeOutbox
	// handBack keeps running turns' deliveries for TURN_SUSPENDED (bridge_handback.go).
	handBack *turnHandBack
	// departed is the last adapter of a platform that went away after it
	// declared turn_resume or desktop sync: its turns keep running and their results are held
	// for its return, under the capabilities it declared. Guarded by mu.
	departed map[string]*bridgeAdapter
	// received remembers the turns this process received (bridge_redelivery.go).
	received  *receivedTurns
	answered  *receivedTurns
	answering sync.Map // in-flight interaction keys across overlapping connections
}

type bridgeEngineRef struct {
	engine   *Engine
	platform *BridgePlatform
}

type bridgeAdapter struct {
	platform     string
	capabilities map[string]bool
	metadata     map[string]any
	conn         *websocket.Conn
	writeMu      sync.Mutex
	server       *BridgeServer

	previewMu       sync.Mutex
	previewRequests map[string]chan string // ref_id → channel receiving preview_handle
	resultMu        sync.Mutex
	resultRequests  map[string]*bridgeResultRequest
}

type bridgeResultRequest struct {
	replyCtx string
	stage    string
	ack      chan error
}

// bridgeReplyCtx carries the information needed to route replies back to the adapter.
type bridgeReplyCtx struct {
	Platform   string `json:"platform"`
	SessionKey string `json:"session_key"`
	ReplyCtx   string `json:"reply_ctx"`
	TurnNo     int    `json:"turn_no,omitempty"`

	// PreviewHandle is the platform-side streaming message id (from preview_ack
	// or a synthetic id for token_stream auto-ack). ReplyCtx must stay as the
	// original routing key (e.g. cmsg-… / llm-…) so adapters can fan out events.
	PreviewHandle               string `json:"-"`
	lastStreamText              string `json:"-"` // last full_text sent via reply_stream (for delta)
	tokenStream                 bool   `json:"-"` // adapter declared token_stream → tight flush
	isolated                    bool
	progressStyle               string
	supportsProgressCardPayload bool

	// Each turn owns one metadata record. Preview handles share the record,
	// but carry their own preview ID and delta cursor.
	meta *bridgeReplyMetadata
}

type bridgeReplyMetadata struct {
	mu           sync.Mutex
	native       bool
	unclassified bool
	finalItems   []string
	status       map[string]any
	inputTokens  int
	outputTokens int
	sessionName  string
	completedAt  time.Time
}

func (rc *bridgeReplyCtx) ObserveResponseSource(source string) {
	m := rc.meta
	m.mu.Lock()
	defer m.mu.Unlock()
	// An unclassified chunk prevents later promotion to a native answer.
	if source == "native_final" {
		m.native = true
	} else {
		m.unclassified = true
	}
}

// Final IDs retire provisional messages only with their replacement text.
func (rc *bridgeReplyCtx) ObserveFinalResponseItem(id string) {
	m := rc.meta
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.finalItems {
		if existing == id {
			return
		}
	}
	m.finalItems = append(m.finalItems, id)
}

func (rc *bridgeReplyCtx) setResult(at time.Time, input, output int, title string) {
	m := rc.meta
	m.mu.Lock()
	defer m.mu.Unlock()
	m.completedAt, m.inputTokens, m.outputTokens = at, input, output
	m.sessionName = strings.TrimSpace(title)
}

func (rc *bridgeReplyCtx) setFooter(footer string) {
	status := parseBridgeStatusFooter(footer)
	rc.meta.mu.Lock()
	rc.meta.status = status
	rc.meta.mu.Unlock()
}

// Freeze one frame. The outbox may retain it beyond this turn, so never
// expose the live slices or footer map to an adapter or retry.
func (rc *bridgeReplyCtx) attachMetadata(payload map[string]any, done bool) {
	m := rc.meta
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.finalItems) > 0 {
		payload["finalized_item_ids"] = append([]string(nil), m.finalItems...)
	}
	if m.native && !m.unclassified {
		payload["response_source"] = "native_final"
	}
	if !done {
		return
	}
	if m.inputTokens > 0 || m.outputTokens > 0 {
		payload["usage"] = map[string]any{
			"input_tokens":  m.inputTokens,
			"output_tokens": m.outputTokens,
			"total_tokens":  m.inputTokens + m.outputTokens,
		}
	}
	if len(m.status) > 0 || m.sessionName != "" {
		status := make(map[string]any, len(m.status)+1)
		for k, v := range m.status {
			status[k] = v
		}
		if m.sessionName != "" {
			status["session_name"] = m.sessionName
		}
		payload["status"] = status
	}
}

func (rc *bridgeReplyCtx) progressStyleHint() string {
	if rc == nil {
		return progressStyleLegacy
	}
	return rc.progressStyle
}

func (rc *bridgeReplyCtx) supportsProgressCardPayloadHint() bool {
	if rc == nil {
		return false
	}
	return rc.supportsProgressCardPayload
}

const bridgeReconstructReplyCtxKind = "bridge_reconstruct"

// bridgeReconstructReplyCtxPayload is a forward-compatible reply envelope for
// reconstruct_reply adapters. Receivers should ignore unknown fields.
type bridgeReconstructReplyCtxPayload struct {
	Kind                string `json:"kind"`
	Version             int    `json:"v"`
	SenderProject       string `json:"sender_project"`
	TransportChatID     string `json:"transport_chat_id"`
	TransportSessionKey string `json:"transport_session_key,omitempty"`
}

// --- Wire protocol messages ---

type bridgeMsg struct {
	Type string `json:"type"`
}

type bridgeRegister struct {
	Type         string         `json:"type"`
	Platform     string         `json:"platform"`
	Capabilities []string       `json:"capabilities"`
	Project      string         `json:"project,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

type bridgeMessage struct {
	Type       string            `json:"type"`
	MsgID      string            `json:"msg_id"`
	SessionKey string            `json:"session_key"`
	UserID     string            `json:"user_id"`
	UserName   string            `json:"user_name,omitempty"`
	Content    string            `json:"content"`
	ReplyCtx   string            `json:"reply_ctx"`
	Project    string            `json:"project,omitempty"`
	Images     []bridgeImageData `json:"images,omitempty"`
	Files      []bridgeFileData  `json:"files,omitempty"`
	Audio      *bridgeAudioData  `json:"audio,omitempty"`
	Runtime    SessionRuntime    `json:"runtime,omitempty"`
	// Redelivery marks a turn sent again after its first delivery went
	// unconfirmed; see turnRedeliveryDedupeCapability.
	Redelivery bool `json:"redelivery,omitempty"`
}

type bridgeCardAction struct {
	Type       string `json:"type"`
	SessionKey string `json:"session_key"`
	Action     string `json:"action"`
	ReplyCtx   string `json:"reply_ctx"`
	Project    string `json:"project,omitempty"`
}

type bridgeRespondInteraction struct {
	Type          string              `json:"type"`
	SessionKey    string              `json:"session_key"`
	ReplyCtx      string              `json:"reply_ctx"`
	InteractionID string              `json:"interaction_id"`
	Decision      string              `json:"decision,omitempty"`
	Answers       map[string][]string `json:"answers,omitempty"`
	ResponseText  string              `json:"response_text,omitempty"`
	Project       string              `json:"project,omitempty"`
	// Runtime carries freshly issued tool credentials for the paused turn.
	Runtime *SessionRuntime `json:"runtime,omitempty"`
}

type bridgePreviewAck struct {
	Type          string `json:"type"`
	RefID         string `json:"ref_id"`
	PreviewHandle string `json:"preview_handle"`
}

type bridgeImageData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"`          // base64
	URL      string `json:"url,omitempty"` // object URL; fetched when data is absent
	FileName string `json:"file_name,omitempty"`
}

type bridgeFileData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"` // base64
	FileName string `json:"file_name"`
}

type bridgeAudioData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"` // base64
	Format   string `json:"format"`
	Duration int    `json:"duration,omitempty"`
}

func NewBridgeServer(port int, token, path string, corsOrigins []string) *BridgeServer {
	return newBridgeServer(port, token, path, corsOrigins, false)
}

// NewBridgeServerInsecure creates a BridgeServer that allows running without token.
// This should only be used for local development.
func NewBridgeServerInsecure(port int, token, path string, corsOrigins []string) *BridgeServer {
	return newBridgeServer(port, token, path, corsOrigins, true)
}

func newBridgeServer(port int, token, path string, corsOrigins []string, insecure bool) *BridgeServer {
	if port <= 0 {
		port = 9810
	}
	if path == "" {
		path = "/bridge/ws"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	// Validate security settings
	if token == "" && !insecure {
		slog.Error("bridge: token is required when insecure mode is not enabled",
			"help", "set bridge.token in config, or use insecure=true for local development only")
		return nil
	}
	if insecure && token == "" {
		slog.Warn("bridge: running in INSECURE mode without authentication - only use for local development!")
	}

	return &BridgeServer{
		port:                     port,
		token:                    token,
		path:                     path,
		corsOrigins:              corsOrigins,
		insecure:                 insecure,
		tokenStreamReplyPrefixes: []string{"cmsg-", "llm-"},
		adapters:                 make(map[string]*bridgeAdapter),
		engines:                  make(map[string]*bridgeEngineRef),
		instanceID:               newBridgeInstanceID(),
		outbox:                   newBridgeOutbox(),
		handBack:                 newTurnHandBack(),
		departed:                 make(map[string]*bridgeAdapter),
		received:                 newReceivedTurns(),
		answered:                 newReceivedTurns(),
	}
}

func newBridgeInstanceID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("t%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// InstanceID identifies this process to adapters; see BridgeServer.instanceID.
func (bs *BridgeServer) InstanceID() string { return bs.instanceID }

// SetTokenStreamReplyPrefixes configures which reply_ctx prefixes enable
// by-token reply_stream. Empty keeps the default ["cmsg-", "llm-"].
func (bs *BridgeServer) SetTokenStreamReplyPrefixes(prefixes []string) {
	if bs == nil {
		return
	}
	cleaned := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		cleaned = []string{"cmsg-", "llm-"}
	}
	bs.tokenStreamReplyPrefixes = cleaned
}

// NewPlatform creates a BridgePlatform for a specific project engine.
func (bs *BridgeServer) NewPlatform(projectName string) *BridgePlatform {
	return &BridgePlatform{server: bs, project: projectName}
}

// RegisterEngine associates a project engine with its BridgePlatform.
func (bs *BridgeServer) RegisterEngine(projectName string, engine *Engine, bp *BridgePlatform) {
	bs.enginesMu.Lock()
	defer bs.enginesMu.Unlock()
	if err := bp.Start(engine.handleMessage); err != nil {
		slog.Warn("bridge: platform start failed", "project", projectName, "error", err)
	}
	bp.SetCardNavigationHandler(engine.handleCardNav)
	bs.engines[projectName] = &bridgeEngineRef{engine: engine, platform: bp}
}

// SetHost selects the bind address before Start. Empty preserves the default.
func (bs *BridgeServer) SetHost(host string) { bs.host = strings.TrimSpace(host) }

// Start launches the HTTP/WebSocket server.
func (bs *BridgeServer) Start() {
	mux := http.NewServeMux()
	mux.HandleFunc(bs.path, bs.handleWS)

	// Session management REST endpoints (with CORS support)
	mux.HandleFunc("/bridge/sessions", bs.corsHTTP(bs.authHTTP(bs.handleSessions)))
	mux.HandleFunc("/bridge/sessions/", bs.corsHTTP(bs.authHTTP(bs.handleSessionRoutes)))

	addr := net.JoinHostPort(bs.host, strconv.Itoa(bs.port))
	bs.server = &http.Server{Addr: addr, Handler: mux}

	go func() {
		slog.Info("bridge: server started", "addr", addr, "path", bs.path)
		if err := bs.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("bridge: server error", "error", err)
		}
	}()
}

// corsHTTP wraps a handler with CORS headers. OPTIONS preflight is handled directly.
func (bs *BridgeServer) corsHTTP(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bs.setCORS(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler(w, r)
	}
}

// setCORS sets Access-Control-* headers when the request origin matches cors_origins.
func (bs *BridgeServer) setCORS(w http.ResponseWriter, r *http.Request) {
	if len(bs.corsOrigins) == 0 {
		return
	}
	origin := r.Header.Get("Origin")
	for _, o := range bs.corsOrigins {
		if o == "*" || o == origin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "86400")
			break
		}
	}
}

// Stop shuts down the server and closes all adapter connections.
func (bs *BridgeServer) Stop() {
	bs.mu.Lock()
	for _, a := range bs.adapters {
		a.conn.Close()
	}
	bs.adapters = make(map[string]*bridgeAdapter)
	bs.mu.Unlock()

	if bs.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := bs.server.Shutdown(ctx); err != nil && err != http.ErrServerClosed {
			slog.Debug("bridge: server shutdown failed", "error", err)
		}
	}
}

// ConnectedAdapters returns the names of currently connected adapters.
func (bs *BridgeServer) ConnectedAdapters() []string {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	names := make([]string, 0, len(bs.adapters))
	for name := range bs.adapters {
		names = append(names, name)
	}
	return names
}

// ---------------------------------------------------------------------------
// BridgePlatform — per-engine Platform that delegates to BridgeServer
// ---------------------------------------------------------------------------

// BridgePlatform implements core.Platform for a single project.
// It is a lightweight handle; the actual WebSocket server lives in BridgeServer.
type BridgePlatform struct {
	server       *BridgeServer
	project      string
	handler      MessageHandler
	navHandler   CardNavigationHandler
	traceStarted sync.Map
}

// Compile-time interface checks.
var (
	_ Platform                          = (*BridgePlatform)(nil)
	_ CardSender                        = (*BridgePlatform)(nil)
	_ InlineButtonSender                = (*BridgePlatform)(nil)
	_ MessageUpdater                    = (*BridgePlatform)(nil)
	_ StatusFooterSender                = (*BridgePlatform)(nil)
	_ StatusFooterUpdater               = (*BridgePlatform)(nil)
	_ StreamCompleter                   = (*BridgePlatform)(nil)
	_ FinalStreamSender                 = (*BridgePlatform)(nil)
	_ PreviewStarter                    = (*BridgePlatform)(nil)
	_ PreviewCleaner                    = (*BridgePlatform)(nil)
	_ PreviewFinishPreference           = (*BridgePlatform)(nil)
	_ TypingIndicator                   = (*BridgePlatform)(nil)
	_ AudioSender                       = (*BridgePlatform)(nil)
	_ VideoSender                       = (*BridgePlatform)(nil)
	_ ImageSender                       = (*BridgePlatform)(nil)
	_ FileSender                        = (*BridgePlatform)(nil)
	_ CardNavigable                     = (*BridgePlatform)(nil)
	_ ReplyContextReconstructor         = (*BridgePlatform)(nil)
	_ AgentTraceReporter                = (*BridgePlatform)(nil)
	_ TurnLivenessReporter              = (*BridgePlatform)(nil)
	_ AgentStructuredResultReporter     = (*BridgePlatform)(nil)
	_ TurnDispatchStatusReporter        = (*BridgePlatform)(nil)
	_ TurnFailureReporter               = (*BridgePlatform)(nil)
	_ InteractionResponseStatusReporter = (*BridgePlatform)(nil)
	_ MachineReplyChannel               = (*BridgePlatform)(nil)
)

// IsMachineReplyChannel reports whether the reply context belongs to a backend
// machine channel (llm- tasks, cmsg- studio chat). The backend owns conversation
// identity, including reset boundaries. Lifecycle status must not become a
// business reply because adapters persist replies as Agent deliverables.
func (bp *BridgePlatform) IsMachineReplyChannel(replyCtx any) bool {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return false
	}
	return strings.HasPrefix(rc.ReplyCtx, "llm-") || strings.HasPrefix(rc.ReplyCtx, "cmsg-")
}

func (bp *BridgePlatform) Name() string { return "bridge" }

func (bp *BridgePlatform) Start(handler MessageHandler) error {
	bp.handler = handler
	return nil
}

func (bp *BridgePlatform) Stop() error { return nil }

func (bp *BridgePlatform) ReportTurnDispatchStatus(
	ctx context.Context,
	replyCtx any,
	status TurnDispatchStatus,
) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context type %T", replyCtx)
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["turn_status"] {
		return ErrNotSupported
	}
	payload := map[string]any{
		"type":        "turn_status",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"state":       strings.TrimSpace(status.State),
		"queue_depth": status.QueueDepth,
	}
	if message := strings.TrimSpace(status.Message); message != "" {
		payload["message"] = message
	}
	return bp.server.sendToAdapter(rc.Platform, payload)
}

func (bp *BridgePlatform) ReportTurnFailure(
	ctx context.Context,
	replyCtx any,
	failure TurnFailure,
) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context type %T", replyCtx)
	}
	payload := map[string]any{
		"type":        "error",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"code":        strings.TrimSpace(failure.Code),
		"error":       strings.TrimSpace(failure.Message),
	}
	// The connected control plane may not be the one that sent the turn: hand
	// the delivery back so whichever one it is can send it to the next process.
	// It reaches only a control plane that declared turn_handback, which keeps it
	// out of its listeners, logs and storage (see forAdapter).
	if payload["code"] == TurnSuspendedCode {
		if delivery := bp.server.handBack.delivery(rc.Platform, rc.ReplyCtx); delivery != nil {
			payload["delivery"] = delivery
		}
	}
	return bp.server.sendToAdapter(rc.Platform, payload)
}

// SupportsTurnResume reports whether the adapter that owns replyCtx takes a cut
// turn back for re-delivery (it declared the turn_resume capability).
func (bp *BridgePlatform) SupportsTurnResume(replyCtx any) bool {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return false
	}
	a := bp.server.adapterFor(rc.Platform)
	return a != nil && a.capabilities["turn_resume"]
}

func (bp *BridgePlatform) ReportInteractionResponseStatus(
	ctx context.Context,
	replyCtx any,
	status InteractionResponseStatus,
) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context type %T", replyCtx)
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["interaction_status"] {
		return ErrNotSupported
	}
	payload := map[string]any{
		"type":           "interaction_response_status",
		"session_key":    rc.SessionKey,
		"reply_ctx":      rc.ReplyCtx,
		"interaction_id": strings.TrimSpace(status.InteractionID),
		"state":          strings.TrimSpace(status.State),
	}
	if code := strings.TrimSpace(status.Code); code != "" {
		payload["code"] = code
	}
	return bp.server.sendToAdapter(rc.Platform, payload)
}

// ReportTurnAlive tells a backend that a chat turn's agent process is alive and
// still on it. Only adapters that declare the turn_alive capability receive it.
func (bp *BridgePlatform) ReportTurnAlive(_ context.Context, replyCtx any) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok || !strings.HasPrefix(rc.ReplyCtx, "cmsg-") {
		return nil
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil || !a.capabilities["turn_alive"] {
		return nil
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "turn_alive",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"occurred_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (bp *BridgePlatform) ReportAgentTrace(ctx context.Context, replyCtx any, event AgentTraceEvent) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return nil
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil || !a.capabilities["agent_trace"] {
		return nil
	}
	now := time.Now().UTC()
	// Model thinking rides a dedicated frame so the backend can persist and
	// gate it independently of tool traces. Content is capped, not summarized.
	// Thinking flows for both backend tasks (llm-) and studio chat turns
	// (cmsg-); user-facing visibility is gated by the backend adapter.
	if event.Type == EventThinking || event.Type == EventCommentary {
		if !strings.HasPrefix(rc.ReplyCtx, "llm-") && !strings.HasPrefix(rc.ReplyCtx, "cmsg-") {
			return nil
		}
		// Backend tasks persist each thinking frame; a slice of an unfinished block would
		// duplicate the completed one there. Only chat turns summarize slices.
		if event.ContentPartial && !strings.HasPrefix(rc.ReplyCtx, "cmsg-") {
			return nil
		}
		if event.ContentProvisional && (!strings.HasPrefix(rc.ReplyCtx, "cmsg-") || !a.capabilities["provisional_messages"]) {
			return nil
		}
		streamCommentary := event.Type == EventCommentary && event.ContentVersion > 0
		streamSupported := strings.HasPrefix(rc.ReplyCtx, "cmsg-") && a.capabilities["commentary_stream"]
		if streamCommentary && !streamSupported && !event.ContentDone {
			return nil // Older adapters and task consumers retain one completed note.
		}
		payload := map[string]any{
			"type":        "agent_thinking",
			"session_key": rc.SessionKey,
			"reply_ctx":   rc.ReplyCtx,
			"trace_id":    event.TraceID,
			"turn_no":     rc.TurnNo,
			"phase":       string(event.Type),
			"content":     truncateBridgeTrace(event.Content, 65536),
			"occurred_at": now.Format(time.RFC3339Nano),
		}
		if event.ContentProvisional {
			payload["phase"] = "provisional"
		}
		if event.Type == EventThinking && event.ContentKind != "" {
			payload["reasoning_kind"] = event.ContentKind
		}
		if event.Type == EventCommentary && event.ContentKind != "" {
			payload["commentary_kind"] = event.ContentKind
		}
		if streamCommentary && streamSupported {
			payload["content_version"] = event.ContentVersion
			payload["content_done"] = event.ContentDone
		}
		return bp.server.sendToAdapter(rc.Platform, payload)
	}
	// Chat receives only explicit public receipts. Raw tool arguments/results
	// remain task-only, including when a public receipt accompanies them.
	chatActivity := strings.HasPrefix(rc.ReplyCtx, "cmsg-") && event.PublicActivity != nil
	if !strings.HasPrefix(rc.ReplyCtx, "llm-") && !chatActivity {
		return nil
	}
	key := rc.ReplyCtx + ":" + event.TraceID
	durationMs := event.DurationMs
	if event.Type == EventToolUse {
		bp.traceStarted.Store(key, now)
	} else if started, found := bp.traceStarted.LoadAndDelete(key); found {
		durationMs = now.Sub(started.(time.Time)).Milliseconds()
	}
	payload := map[string]any{
		"type":        "agent_trace",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"trace_id":    event.TraceID,
		"turn_no":     rc.TurnNo,
		"event_type":  string(event.Type),
		"tool_name":   event.ToolName,
		"input":       truncateBridgeTrace(event.Input, 8000),
		"output":      truncateBridgeTrace(event.Output, 2000),
		"status":      event.Status,
		"occurred_at": now.Format(time.RFC3339Nano),
	}
	if durationMs > 0 {
		payload["duration_ms"] = durationMs
	}
	if event.ExitCode != nil {
		payload["exit_code"] = *event.ExitCode
	}
	if event.Success != nil {
		payload["success"] = *event.Success
	}
	if event.PublicActivity != nil {
		payload["public_activity"] = event.PublicActivity
	}
	if chatActivity {
		delete(payload, "input")
		delete(payload, "output")
		delete(payload, "tool_name")
	}
	return bp.server.sendToAdapter(rc.Platform, payload)
}

func (bp *BridgePlatform) ReportAgentStructuredResult(
	ctx context.Context,
	replyCtx any,
	stage string,
	result map[string]any,
) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok || !strings.HasPrefix(rc.ReplyCtx, "llm-") {
		return fmt.Errorf("bridge: structured result requires an llm task reply context")
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil {
		return fmt.Errorf("bridge: adapter %q not connected", rc.Platform)
	}
	if !a.capabilities["structured_result_ack"] {
		return fmt.Errorf("bridge: adapter %q cannot confirm structured result persistence", rc.Platform)
	}
	refBytes := make([]byte, 16)
	if _, err := rand.Read(refBytes); err != nil {
		return err
	}
	refID := base64.RawURLEncoding.EncodeToString(refBytes)
	request := &bridgeResultRequest{replyCtx: rc.ReplyCtx, stage: boundedOpaqueValue(stage, 32), ack: make(chan error, 1)}
	a.resultMu.Lock()
	if a.resultRequests == nil {
		a.resultRequests = make(map[string]*bridgeResultRequest)
	}
	a.resultRequests[refID] = request
	a.resultMu.Unlock()
	defer func() {
		a.resultMu.Lock()
		delete(a.resultRequests, refID)
		a.resultMu.Unlock()
	}()
	payload := map[string]any{
		"type":        "agent_structured_result",
		"ref_id":      refID,
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"stage":       boundedOpaqueValue(stage, 32),
		"result":      result,
		"occurred_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	// A successful WebSocket write is not a database receipt. Wait for this
	// adapter to acknowledge the same request after its transaction commits.
	if err := writeJSON(a.conn, &a.writeMu, payload); err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case err := <-request.ack:
		return err
	case <-waitCtx.Done():
		return fmt.Errorf("bridge: structured result persistence unconfirmed: %w", waitCtx.Err())
	}
}

// ReportUsageReceipt forwards a usage receipt to adapters that declared the
// usage_receipt capability. Older adapters ignore it; the receipt is then only
// in the bridge log, so the ledger is incomplete until the adapter upgrades.
func (bp *BridgePlatform) ReportUsageReceipt(_ context.Context, replyCtx any, receipt map[string]any) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: usage receipt requires a bridge reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil {
		return fmt.Errorf("bridge: adapter %q not connected", rc.Platform)
	}
	if !a.capabilities["usage_receipt"] {
		slog.Debug("bridge: adapter does not record usage receipts", "platform", rc.Platform, "kind", receipt["kind"])
		return nil
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "usage_receipt",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"receipt":     receipt,
		"occurred_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func truncateBridgeTrace(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

func (bp *BridgePlatform) Reply(ctx context.Context, replyCtx any, content string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context type %T", replyCtx)
	}
	payload := map[string]any{
		"type":        "reply",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"content":     content,
		"format":      "text",
	}
	rc.attachMetadata(payload, true)
	return bp.server.sendReplyFrame(rc, payload, true)
}

func (bp *BridgePlatform) Send(ctx context.Context, replyCtx any, content string) error {
	return bp.Reply(ctx, replyCtx, content)
}

// SendWithStatusFooter sends a final reply with structured status (ctx/model/…)
// instead of appending the footer into content as italic markdown.
func (bp *BridgePlatform) SendWithStatusFooter(ctx context.Context, replyCtx any, content, footer string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	rc.setFooter(footer)
	return bp.Reply(ctx, replyCtx, content)
}

// UpdateMessageWithStatusFooter updates streaming content and stores structured
// status for the subsequent CompleteStream(done) frame — never inlines footer text.
func (bp *BridgePlatform) UpdateMessageWithStatusFooter(ctx context.Context, replyCtx any, content, footer string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	rc.setFooter(footer)
	return bp.UpdateMessage(ctx, replyCtx, content)
}

// parseBridgeStatusFooter turns the engine footer string into structured fields
// for Studio/Java. Example: "[ctx: ~6%] · deepseek-v4-flash · medium · ~/workspaces/user-6"
// Studio displays context + effort + session_name (model/workdir kept for diagnostics only).
func parseBridgeStatusFooter(footer string) map[string]any {
	footer = strings.TrimSpace(footer)
	if footer == "" {
		return nil
	}
	// Legacy footer is one line; CCD-style may be multi-line — use first non-empty line for parts.
	line := footer
	if i := strings.IndexByte(footer, '\n'); i >= 0 {
		line = strings.TrimSpace(footer[:i])
	}
	status := map[string]any{"text": footer}
	for _, part := range strings.Split(line, " · ") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		switch {
		case strings.HasPrefix(part, "[ctx:"):
			status["context"] = part
			if m := ctxPctRe.FindStringSubmatch(part); len(m) == 2 {
				if pct, err := strconv.Atoi(m[1]); err == nil {
					status["context_pct"] = pct
				}
			}
		case strings.HasPrefix(part, "effort:"):
			status["effort"] = strings.TrimSpace(strings.TrimPrefix(part, "effort:"))
		case part == "low" || part == "medium" || part == "high" || part == "minimal" || part == "xhigh":
			status["effort"] = part
		case strings.HasPrefix(part, "~/") || strings.HasPrefix(part, "/"):
			status["workdir"] = part
		case status["model"] == nil && !strings.HasPrefix(part, "out ") && !strings.HasPrefix(part, "in ") && !strings.HasPrefix(part, "ctx "):
			status["model"] = part
		}
	}
	// Multi-line CCD: second line is often workdir
	if _, ok := status["workdir"]; !ok {
		if lines := strings.Split(footer, "\n"); len(lines) > 1 {
			if w := strings.TrimSpace(lines[len(lines)-1]); w != "" && (strings.HasPrefix(w, "~/") || strings.HasPrefix(w, "/")) {
				status["workdir"] = w
			}
		}
	}
	return status
}

var ctxPctRe = regexp.MustCompile(`\[ctx:\s*~?(\d+)%\]`)

func (bp *BridgePlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	platform := bp.server.platformFromSessionKey(sessionKey)
	if platform == "" {
		return nil, fmt.Errorf("bridge: cannot determine adapter from session key %q", sessionKey)
	}
	a := bp.server.getAdapter(platform)
	if a == nil {
		return nil, fmt.Errorf("bridge: adapter %q not connected", platform)
	}
	if !a.capabilities["reconstruct_reply"] {
		return nil, fmt.Errorf("bridge: adapter %q does not support reconstruct_reply", platform)
	}
	replyCtx, err := buildBridgeReconstructReplyCtx(bp.project, sessionKey)
	if err != nil {
		return nil, err
	}
	return newBridgeReplyCtx(a, sessionKey, replyCtx), nil
}

func newBridgeReplyCtx(a *bridgeAdapter, sessionKey, replyCtx string) *bridgeReplyCtx {
	rc := &bridgeReplyCtx{
		meta:       &bridgeReplyMetadata{},
		SessionKey: sessionKey,
		ReplyCtx:   replyCtx,
	}
	if a == nil {
		return rc
	}
	rc.Platform = a.platform
	// Token-stream path is selected by configurable reply_ctx prefixes
	// (default cmsg- and llm- for Studio and public LLM task text). Other backends set bridge.token_stream_reply_prefixes
	// or adapter metadata token_stream_reply_prefixes.
	rc.tokenStream = a.capabilities["token_stream"] && bridgeReplyCtxMatchesTokenStream(a, replyCtx)
	rc.progressStyle = bridgeProgressStyleForAdapter(a)
	rc.supportsProgressCardPayload = bridgeSupportsProgressCardPayloadForAdapter(a)
	return rc
}

func bridgeReplyCtxMatchesTokenStream(a *bridgeAdapter, replyCtx string) bool {
	prefixes := []string{"cmsg-", "llm-"}
	if a != nil && a.server != nil && len(a.server.tokenStreamReplyPrefixes) > 0 {
		prefixes = a.server.tokenStreamReplyPrefixes
	}
	if a != nil {
		if metaPrefixes := bridgeMetadataStringList(a.metadata, "token_stream_reply_prefixes"); len(metaPrefixes) > 0 {
			prefixes = metaPrefixes
		}
	}
	for _, prefix := range prefixes {
		if prefix != "" && strings.HasPrefix(replyCtx, prefix) {
			return true
		}
	}
	return false
}

func bridgeMetadataStringList(metadata map[string]any, key string) []string {
	if metadata == nil {
		return nil
	}
	raw, ok := metadata[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				continue
			}
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		return []string{s}
	default:
		return nil
	}
}

// cloneBridgeReplyCtx copies routing fields for a streaming preview handle while
// preserving the original ReplyCtx (must not be overwritten by preview_handle).
func cloneBridgeReplyCtx(rc *bridgeReplyCtx) *bridgeReplyCtx {
	if rc == nil {
		return nil
	}
	out := *rc
	return &out
}

func bridgeProgressStyleForAdapter(a *bridgeAdapter) string {
	if a == nil {
		return progressStyleLegacy
	}
	if style, ok := bridgeMetadataString(a.metadata, "progress_style"); ok {
		return normalizeProgressStyle(style)
	}
	if a.capabilities["preview"] && (a.capabilities["update_message"] || a.capabilities["token_stream"]) {
		if a.capabilities["card"] {
			return progressStyleCard
		}
		return progressStyleCompact
	}
	return progressStyleLegacy
}

func bridgeSupportsProgressCardPayloadForAdapter(a *bridgeAdapter) bool {
	if a == nil {
		return false
	}
	if supported, ok := bridgeMetadataBool(a.metadata, "supports_progress_card_payload"); ok {
		return supported
	}
	adapterName, _ := bridgeMetadataString(a.metadata, "adapter")
	return adapterName == "bot-gateway" && a.capabilities["preview"] && (a.capabilities["update_message"] || a.capabilities["token_stream"])
}

func bridgeMetadataString(metadata map[string]any, key string) (string, bool) {
	if metadata == nil {
		return "", false
	}
	raw, ok := metadata[key]
	if !ok {
		return "", false
	}
	value, ok := raw.(string)
	if !ok {
		return "", false
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	return value, true
}

func bridgeMetadataBool(metadata map[string]any, key string) (bool, bool) {
	if metadata == nil {
		return false, false
	}
	raw, ok := metadata[key]
	if !ok {
		return false, false
	}
	value, ok := raw.(bool)
	if !ok {
		return false, false
	}
	return value, true
}

func buildBridgeReconstructReplyCtx(project, sessionKey string) (string, error) {
	chatID, err := bridgeTransportChatID(sessionKey)
	if err != nil {
		return "", err
	}
	payload := bridgeReconstructReplyCtxPayload{
		Kind:                bridgeReconstructReplyCtxKind,
		Version:             1,
		SenderProject:       project,
		TransportChatID:     chatID,
		TransportSessionKey: sessionKey,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("bridge: marshal reconstruct reply ctx: %w", err)
	}
	return string(data), nil
}

func bridgeTransportChatID(sessionKey string) (string, error) {
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 2 || parts[1] == "" {
		return "", fmt.Errorf("bridge: invalid session key %q", sessionKey)
	}
	return parts[1], nil
}

func (bp *BridgePlatform) SendCard(ctx context.Context, replyCtx any, card *Card) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["card"] {
		return bp.Reply(ctx, replyCtx, card.RenderText())
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "card",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"card":        serializeCard(card),
	})
}

func (bp *BridgePlatform) ReplyCard(ctx context.Context, replyCtx any, card *Card) error {
	return bp.SendCard(ctx, replyCtx, card)
}

func (bp *BridgePlatform) SendWithButtons(ctx context.Context, replyCtx any, content string, buttons [][]ButtonOption) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["buttons"] {
		return bp.Reply(ctx, replyCtx, content)
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "buttons",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"content":     content,
		"buttons":     buttons,
	})
}

func (bp *BridgePlatform) SendInteraction(ctx context.Context, replyCtx any, request InteractionRequest) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["interactions"] {
		return ErrNotSupported
	}
	message := map[string]any{
		"type":           "interaction_requested",
		"session_key":    rc.SessionKey,
		"reply_ctx":      rc.ReplyCtx,
		"interaction_id": request.InteractionID,
		"kind":           request.Kind,
		"questions":      request.Questions,
		"options":        request.Options,
	}
	if request.Form != nil {
		message["form"] = request.Form
	}
	if request.UserAction != nil {
		message["userAction"] = request.UserAction
	}
	if request.Blocking != nil {
		message["blocking"] = *request.Blocking
	}
	if request.Kind == InteractionKindApproval {
		// The person decides on the exact command or change, as in Codex.
		message["tool_name"] = boundedOpaqueValue(request.ToolName, 64)
		message["input_preview"] = boundedPreview(request.InputPreview, 4000)
		if reason := boundedPreview(request.Reason, 1000); reason != "" {
			message["approval_reason"] = reason
		}
	}
	return bp.server.sendToAdapter(rc.Platform, message)
}

// boundedPreview keeps a human-readable preview within max bytes on a rune boundary.
func boundedPreview(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

func (bp *BridgePlatform) UpdateMessage(ctx context.Context, replyCtx any, content string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil {
		return ErrNotSupported
	}
	// Studio (cmsg- + token_stream): by-token reply_stream.
	// LLM Task and other sessions: keep coarse update_message (Java maps it to
	// reply_stream for fan-out, with default stream-preview throttle).
	if rc.tokenStream {
		return bp.sendReplyStream(rc, content, false)
	}
	if !a.capabilities["update_message"] {
		// No in-place edit: fall back to reply_stream so preview still works.
		if a.capabilities["preview"] {
			return bp.sendReplyStream(rc, content, false)
		}
		return ErrNotSupported
	}
	previewHandle := rc.PreviewHandle
	if previewHandle == "" {
		previewHandle = rc.ReplyCtx
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":           "update_message",
		"session_key":    rc.SessionKey,
		"reply_ctx":      rc.ReplyCtx,
		"preview_handle": previewHandle,
		"content":        content,
	})
}

// CompleteStream sends the final reply_stream frame (done=true) so adapters that
// only listen for streaming events can close the turn without a separate reply.
// Used for both Studio token streams and LLM Task coarse streams (Java completes
// on reply_stream done).
func (bp *BridgePlatform) CompleteStream(ctx context.Context, replyCtx any, content string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil {
		return fmt.Errorf("bridge: adapter %q not connected", rc.Platform)
	}
	if !(a.capabilities["preview"] || a.capabilities["token_stream"] || a.capabilities["update_message"]) {
		return nil
	}
	return bp.sendReplyStream(rc, content, true)
}

// One observation per terminal delivery, even when the same frozen frame
// needs several attempts. A queued or written frame is not a Portal commit.
type bridgeDelivery struct {
	completedAt, firstAttempt      time.Time
	lockWait, write, reconnectWait time.Duration
	attempts                       int
	written                        bool
}

func (rc *bridgeReplyCtx) startDelivery() bridgeDelivery {
	d := bridgeDelivery{firstAttempt: time.Now()}
	if rc.meta != nil {
		rc.meta.mu.Lock()
		d.completedAt = rc.meta.completedAt
		rc.meta.mu.Unlock()
	}
	return d
}

// Caller holds the adapter write lock. Only a successful socket write is
// counted as written, including after an earlier failed attempt.
func (d *bridgeDelivery) writeLocked(conn *websocket.Conn, frame any) error {
	start := time.Now()
	err := conn.WriteJSON(frame)
	d.write += time.Since(start)
	d.written = err == nil
	return err
}

func (d *bridgeDelivery) report(err error) {
	if d.completedAt.IsZero() {
		return
	}
	outcome := "queued"
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		outcome = "cancelled"
	case err != nil:
		outcome = "failed"
	case d.written:
		outcome = "written"
	}
	slog.Info("bridge: final delivery", "outcome", outcome, "attempts", d.attempts,
		"prepare", d.firstAttempt.Sub(d.completedAt), "write_lock_wait", d.lockWait,
		"write", d.write, "reconnect_wait", d.reconnectWait, "total", time.Since(d.completedAt))
}

var errBridgeWriterBusy = errors.New("bridge: adapter writer busy")

// FinishStream retains the completed token-stream answer through a short
// backend restart. No model request is replayed. This also covers an outage
// before the first preview, where the normal fallback would split stage JSON.
func (bp *BridgePlatform) FinishStream(ctx context.Context, replyCtx any, content, statusFooter string) (err error) {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok || !rc.tokenStream {
		return ErrNotSupported
	}
	if statusFooter != "" {
		rc.setFooter(statusFooter)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	payload := replyStreamPayload(rc, content, true)
	d := rc.startDelivery()
	defer func() { d.report(err) }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		d.attempts++
		err = bp.server.sendFinalToAdapter(ctx, rc.Platform, payload, &d)
		if err == nil {
			rc.lastStreamText = content
			return nil
		}
		wait := time.Now()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
		if err == errBridgeWriterBusy {
			d.lockWait += time.Since(wait)
		} else {
			d.reconnectWait += time.Since(wait)
		}
	}
	return fmt.Errorf("bridge: final delivery interrupted: %w", ctx.Err())
}

// KeepPreviewOnFinish keeps the streaming message; Java adapters render the
// done frame in-place instead of deleting the preview and sending a fresh reply.
func (bp *BridgePlatform) KeepPreviewOnFinish() bool { return true }

// Token streams carry the full answer as it grows, including beyond the IM
// preview limit. Other bridge consumers retain their configured preview limits.
func (rc *bridgeReplyCtx) StreamPreviewOverrides() (intervalMs, minDeltaChars, maxChars int, ok bool) {
	if rc == nil || !rc.tokenStream {
		return 0, 0, 0, false
	}
	return 50, 1, 0, true
}

func (bp *BridgePlatform) sendReplyStream(rc *bridgeReplyCtx, content string, done bool) error {
	if err := bp.server.sendReplyFrame(rc, replyStreamPayload(rc, content, done), done); err != nil {
		return err
	}
	rc.lastStreamText = content
	return nil
}

func replyStreamPayload(rc *bridgeReplyCtx, content string, done bool) map[string]any {
	delta := content
	if strings.HasPrefix(content, rc.lastStreamText) {
		delta = content[len(rc.lastStreamText):]
	}
	previewHandle := rc.PreviewHandle
	payload := map[string]any{
		"type":        "reply_stream",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"turn_no":     rc.TurnNo,
		"delta":       delta,
		"full_text":   content,
		"done":        done,
	}
	if previewHandle != "" {
		payload["preview_handle"] = previewHandle
	}
	rc.attachMetadata(payload, done)
	return payload
}

// Final delivery never waits indefinitely behind a stalled writer or socket.
// A failed socket is retired so the next attempt uses the registered replacement.
func (bs *BridgeServer) sendFinalToAdapter(ctx context.Context, platform string, payload map[string]any, d *bridgeDelivery) error {
	a := bs.getAdapter(platform)
	if a == nil {
		if bs.holdsFor(platform) && bs.outbox.keep(platform, payload) {
			return nil
		}
		return fmt.Errorf("bridge: adapter %q not connected", platform)
	}
	if a.holdsEvents() && bs.outbox.keepBehindFlush(platform, payload) {
		return nil
	}
	if !a.writeMu.TryLock() {
		return errBridgeWriterBusy
	}
	defer a.writeMu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := a.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := d.writeLocked(a.conn, payload); err != nil {
		_ = a.conn.Close()
		return err
	}
	// The frame has already been written: a deadline-reset failure must not
	// turn a successful send into another delivery of the same terminal frame.
	if err := a.conn.SetWriteDeadline(time.Time{}); err != nil {
		_ = a.conn.Close()
	}
	return nil
}

func (bp *BridgePlatform) SendPreviewStart(ctx context.Context, replyCtx any, content string) (previewHandle any, err error) {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return nil, fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil || !a.capabilities["preview"] {
		return nil, ErrNotSupported
	}

	handle := cloneBridgeReplyCtx(rc)

	// Studio token_stream: skip preview_ack round-trip; emit first reply_stream.
	// LLM Task keeps preview_start → preview_ack → update_message.
	if rc.tokenStream {
		handle.PreviewHandle = fmt.Sprintf("stream-%d", time.Now().UnixNano())
		if err := bp.sendReplyStream(handle, content, false); err != nil {
			return nil, err
		}
		return handle, nil
	}

	refID := fmt.Sprintf("prev-%d", time.Now().UnixNano())
	ch := make(chan string, 1)

	a.previewMu.Lock()
	a.previewRequests[refID] = ch
	a.previewMu.Unlock()

	if err := bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "preview_start",
		"ref_id":      refID,
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"content":     content,
	}); err != nil {
		a.previewMu.Lock()
		delete(a.previewRequests, refID)
		a.previewMu.Unlock()
		return nil, err
	}

	select {
	case previewID := <-ch:
		handle.PreviewHandle = previewID
		// Seed lastStreamText so the first UpdateMessage delta is correct.
		handle.lastStreamText = content
		return handle, nil
	case <-time.After(10 * time.Second):
		a.previewMu.Lock()
		delete(a.previewRequests, refID)
		a.previewMu.Unlock()
		return nil, fmt.Errorf("bridge: preview_ack timeout")
	case <-ctx.Done():
		a.previewMu.Lock()
		delete(a.previewRequests, refID)
		a.previewMu.Unlock()
		return nil, ctx.Err()
	}
}

func (bp *BridgePlatform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	rc, ok := previewHandle.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid preview handle")
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil || !a.capabilities["delete_message"] {
		return ErrNotSupported
	}
	handle := rc.PreviewHandle
	if handle == "" {
		handle = rc.ReplyCtx
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":           "delete_message",
		"session_key":    rc.SessionKey,
		"reply_ctx":      rc.ReplyCtx,
		"preview_handle": handle,
	})
}

func (bp *BridgePlatform) StartTyping(ctx context.Context, replyCtx any) (stop func()) {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return func() {}
	}
	a := bp.server.getAdapter(rc.Platform)
	if a == nil || !a.capabilities["typing"] {
		return func() {}
	}
	_ = bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "typing_start",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
	})
	return func() {
		_ = bp.server.sendToAdapter(rc.Platform, map[string]any{
			"type":        "typing_stop",
			"session_key": rc.SessionKey,
			"reply_ctx":   rc.ReplyCtx,
		})
	}
}

func (bp *BridgePlatform) SendAudio(ctx context.Context, replyCtx any, audio []byte, format string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["audio"] {
		return ErrNotSupported
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "audio",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"data":        base64.StdEncoding.EncodeToString(audio),
		"format":      format,
	})
}

func (bp *BridgePlatform) SendVideo(ctx context.Context, replyCtx any, video []byte, format string, fileName string) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["video"] {
		return ErrNotSupported
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "video",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"data":        base64.StdEncoding.EncodeToString(video),
		"format":      format,
		"file_name":   fileName,
	})
}

func (bp *BridgePlatform) SendImage(ctx context.Context, replyCtx any, img ImageAttachment) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["image"] {
		return ErrNotSupported
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "image",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"data":        base64.StdEncoding.EncodeToString(img.Data),
		"mime_type":   img.MimeType,
		"file_name":   img.FileName,
	})
}

func (bp *BridgePlatform) SendFile(ctx context.Context, replyCtx any, file FileAttachment) error {
	rc, ok := replyCtx.(*bridgeReplyCtx)
	if !ok {
		return fmt.Errorf("bridge: invalid reply context")
	}
	a := bp.server.adapterFor(rc.Platform)
	if a == nil || !a.capabilities["file"] {
		return ErrNotSupported
	}
	return bp.server.sendToAdapter(rc.Platform, map[string]any{
		"type":        "file",
		"session_key": rc.SessionKey,
		"reply_ctx":   rc.ReplyCtx,
		"data":        base64.StdEncoding.EncodeToString(file.Data),
		"mime_type":   file.MimeType,
		"file_name":   file.FileName,
	})
}

func (bp *BridgePlatform) SetCardNavigationHandler(h CardNavigationHandler) {
	bp.navHandler = h
}

// ---------------------------------------------------------------------------
// WebSocket connection handling (on BridgeServer)
// ---------------------------------------------------------------------------

// checkOrigin validates the WebSocket origin against CORS origins.
// In insecure mode, it allows all origins. Otherwise, it checks against CORS origins or same host.
func (bs *BridgeServer) checkOrigin(r *http.Request) bool {
	// In insecure mode, allow all origins (for local development)
	if bs.insecure {
		return true
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		// No origin header (e.g., non-browser client) - allow only if authenticated
		// The authentication check happens before this, so we allow
		return true
	}

	// If CORS origins are configured, check against them
	if len(bs.corsOrigins) > 0 {
		for _, o := range bs.corsOrigins {
			if o == "*" || o == origin {
				return true
			}
		}
		slog.Warn("bridge: websocket origin rejected", "origin", origin, "allowed", bs.corsOrigins)
		return false
	}

	// No CORS configured - require same-host (origin must match host)
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	// Parse origin to get host
	if idx := strings.Index(origin, "://"); idx > 0 {
		originHost := origin[idx+3:]
		if originHost == host {
			return true
		}
	}
	slog.Warn("bridge: websocket origin mismatch", "origin", origin, "host", host)
	return false
}

func (bs *BridgeServer) handleWS(w http.ResponseWriter, r *http.Request) {
	if !bs.authenticate(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Use a custom upgrader with origin checking
	upgrader := websocket.Upgrader{
		CheckOrigin: bs.checkOrigin,
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("bridge: websocket upgrade failed", "error", err)
		return
	}

	slog.Info("bridge: new connection", "remote", conn.RemoteAddr())
	bs.handleConnection(conn)
}

func (bs *BridgeServer) handleConnection(conn *websocket.Conn) {
	defer conn.Close()

	if err := conn.SetReadDeadline(time.Now().Add(90 * time.Second)); err != nil {
		slog.Debug("bridge: set read deadline failed", "error", err)
		return
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})

	// First message must be "register"
	_, raw, err := conn.ReadMessage()
	if err != nil {
		slog.Error("bridge: read register failed", "error", err)
		return
	}

	var reg bridgeRegister
	if err := json.Unmarshal(raw, &reg); err != nil || reg.Type != "register" {
		if err := writeJSON(conn, nil, map[string]any{"type": "register_ack", "ok": false, "error": "first message must be register"}); err != nil {
			slog.Debug("bridge: write register ack failed", "error", err)
		}
		return
	}

	if reg.Platform == "" {
		if err := writeJSON(conn, nil, map[string]any{"type": "register_ack", "ok": false, "error": "platform name is required"}); err != nil {
			slog.Debug("bridge: write register ack failed", "error", err)
		}
		return
	}

	caps := make(map[string]bool, len(reg.Capabilities))
	for _, c := range reg.Capabilities {
		caps[c] = true
	}
	caps["text"] = true

	adapter := &bridgeAdapter{
		platform:        reg.Platform,
		capabilities:    caps,
		metadata:        reg.Metadata,
		conn:            conn,
		server:          bs,
		previewRequests: make(map[string]chan string),
	}

	// team_coordination_tool_v1: a runtime cmo_api gives the Agent the typed
	// tomako_team_coordination tool, so Portal may name it in the prompt.
	// execution_profile_v1: an unattended runtime gets no tool that waits on a person.
	// platform_doc:<name>: the shared platform documents this runtime can read.
	runtimeCaps := append([]string{"interaction_text_v1", "turn_steer_v1", "authority_rotation_v1", "output_schema_v1", "turn_budget_v1", "team_coordination_tool_v1", "execution_profile_v1", "external_isolation_v1",
		"sealed_session_v1", "skill_allowlist_v1", "session_purge_v1", "forget_conversation_v1", turnResumeRuntimeCapability,
		turnRedeliveryDedupeCapability, desktopTurnSync, "turn_priority_v1"}, platformDocCapabilities()...)

	bs.mu.Lock()
	if old, exists := bs.adapters[reg.Platform]; exists {
		old.conn.Close()
		slog.Info("bridge: replaced existing adapter", "platform", reg.Platform)
	}
	bs.adapters[reg.Platform] = adapter
	delete(bs.departed, reg.Platform)
	// Live events queue behind held ones until the flush below has sent them.
	bs.outbox.beginFlush(reg.Platform)
	bs.mu.Unlock()

	runtimeCaps = bs.contactCapabilities(runtimeCaps)
	if err := writeJSON(conn, &adapter.writeMu, map[string]any{
		"type": "register_ack", "ok": true,
		"runtime_capabilities": runtimeCaps,
		"instance_id":          bs.instanceID,
	}); err != nil {
		slog.Debug("bridge: write register ack failed", "error", err)
		return
	}

	if bridgeMetadataStringListContains(reg.Metadata, "control_plane", bridgeCapabilitiesSnapshotProto) {
		if err := writeJSON(conn, &adapter.writeMu, bs.buildCapabilitiesSnapshot()); err != nil {
			slog.Debug("bridge: write capabilities snapshot failed", "platform", reg.Platform, "error", err)
			return
		}
	}

	slog.Info("bridge: adapter registered", "platform", reg.Platform, "capabilities", reg.Capabilities)
	bs.flushOutbox(adapter)
	adapter.syncDesktopTurns(true)
	lastRunningSync := time.Now()

	defer func() {
		bs.mu.Lock()
		if bs.adapters[reg.Platform] == adapter {
			delete(bs.adapters, reg.Platform)
			if adapter.holdsEvents() {
				bs.departed[reg.Platform] = adapter
			}
		}
		bs.mu.Unlock()
		slog.Info("bridge: adapter disconnected", "platform", reg.Platform)
	}()

	for {
		if err := conn.SetReadDeadline(time.Now().Add(90 * time.Second)); err != nil {
			slog.Debug("bridge: set read deadline failed", "platform", reg.Platform, "error", err)
			return
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				slog.Debug("bridge: read error", "platform", reg.Platform, "error", err)
			}
			return
		}

		var base bridgeMsg
		if err := json.Unmarshal(raw, &base); err != nil {
			slog.Debug("bridge: invalid JSON", "platform", reg.Platform, "error", err)
			continue
		}

		switch base.Type {
		case "message":
			adapter.handleMessage(raw)
		case "card_action":
			adapter.handleCardAction(raw)
		case "steer":
			go adapter.handleSteer(raw)
		case "respond_interaction":
			adapter.handleRespondInteraction(raw)
		case "rotate_authority":
			adapter.handleRotateAuthority(raw)
		case "preview_ack":
			adapter.handlePreviewAck(raw)
		case "structured_result_ack":
			adapter.handleStructuredResultAck(raw)
		case "purge_session":
			go adapter.handlePurgeSession(raw)
		case "forget_conversation":
			go adapter.handleForgetConversation(raw)
		case "end_turn":
			adapter.endDesktopTurn(raw)
		case "ping":
			if err := writeJSON(conn, &adapter.writeMu, map[string]any{"type": "pong", "ts": time.Now().UnixMilli()}); err != nil {
				slog.Debug("bridge: write pong failed", "platform", reg.Platform, "error", err)
				return
			}
			includeRunning := time.Since(lastRunningSync) >= 4*time.Minute
			adapter.syncDesktopTurns(includeRunning)
			if includeRunning {
				lastRunningSync = time.Now()
			}
		default:
			slog.Debug("bridge: unknown message type", "platform", reg.Platform, "type", base.Type)
		}
	}
}

func (a *bridgeAdapter) handleRespondInteraction(raw json.RawMessage) {
	a.server.refreshHandedBackRuntime(a.platform, raw)
	var response bridgeRespondInteraction
	if err := json.Unmarshal(raw, &response); err != nil || response.InteractionID == "" || response.SessionKey == "" {
		slog.Debug("bridge: invalid respond_interaction payload", "error", err)
		return
	}
	// A replay and the original answer can cross on reconnect. An already
	// delivered answer must never trigger INTERACTION_NOT_PENDING continuation.
	var answerKey string
	if a.capabilities[desktopTurnSync] && strings.HasPrefix(response.ReplyCtx, "cmsg-") {
		key := response.SessionKey + "\x00" + response.ReplyCtx + "\x00" + response.InteractionID
		if _, busy := a.server.answering.LoadOrStore(a.platform+"\x00"+key, struct{}{}); busy {
			return
		}
		defer a.server.answering.Delete(a.platform + "\x00" + key)
		answerKey = key
		if a.server.answered.contains(a.platform, key) {
			a.sendInteractionResponseStatus(response, "accepted", "")
			return
		}
	}
	ref := a.server.resolveInteractionEngine(response.SessionKey, response.Project, response.InteractionID)
	if ref == nil {
		slog.Warn("bridge: no engine for interaction response",
			"interaction_id", response.InteractionID,
			"session_key", response.SessionKey,
			"project", response.Project)
		a.sendInteractionResponseStatus(response, "rejected", "INTERACTION_NOT_PENDING")
		return
	}
	var authority *SessionRuntime
	if response.Runtime != nil {
		normalized := normalizeSessionRuntime(*response.Runtime)
		normalized.SealKey = ""
		authority = &normalized
	}
	if err := ref.engine.RespondInteractionTextWithAuthority(response.SessionKey, response.InteractionID,
		response.Decision, response.Answers, authority, response.ResponseText); err != nil {
		slog.Warn("bridge: interaction response rejected", "interaction_id", response.InteractionID, "error", err)
		code := "INTERACTION_RUNTIME_REJECTED"
		if errors.Is(err, ErrInteractionNotPending) {
			// The paused turn is gone (released or cut); the control plane continues instead.
			code = "INTERACTION_NOT_PENDING"
		}
		a.sendInteractionResponseStatus(response, "rejected", code)
		return
	}
	if answerKey != "" {
		a.server.answered.repeated(a.platform, answerKey, false)
	}
	a.sendInteractionResponseStatus(response, "accepted", "")
}

func (a *bridgeAdapter) sendInteractionResponseStatus(
	response bridgeRespondInteraction,
	state string,
	code string,
) {
	if a == nil || !a.capabilities["interaction_status"] || strings.TrimSpace(response.ReplyCtx) == "" {
		return
	}
	payload := map[string]any{
		"type":           "interaction_response_status",
		"session_key":    response.SessionKey,
		"reply_ctx":      response.ReplyCtx,
		"interaction_id": response.InteractionID,
		"state":          state,
	}
	if code != "" {
		payload["code"] = code
	}
	if err := a.server.sendToAdapter(a.platform, payload); err != nil {
		slog.Warn("bridge: interaction response status delivery failed",
			"interaction_id", response.InteractionID, "state", state, "error", err)
	}
}

// resolveInteractionEngine routes a structured answer by its exact pending
// interaction. Portal responses may omit project, and session ownership alone
// is insufficient when engines use workspace-scoped session managers.
func (bs *BridgeServer) resolveInteractionEngine(sessionKey, project, interactionID string) *bridgeEngineRef {
	if ref := bs.resolveEngine(sessionKey, project); ref != nil &&
		ref.engine.hasPendingInteraction(sessionKey, interactionID) {
		return ref
	}

	bs.enginesMu.RLock()
	refs := make([]*bridgeEngineRef, 0, len(bs.engines))
	for _, ref := range bs.engines {
		refs = append(refs, ref)
	}
	bs.enginesMu.RUnlock()
	for _, ref := range refs {
		if ref.engine.hasPendingInteraction(sessionKey, interactionID) {
			return ref
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Adapter message handlers
// ---------------------------------------------------------------------------

func (a *bridgeAdapter) handleMessage(raw json.RawMessage) {
	var m bridgeMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		slog.Debug("bridge: invalid message payload", "error", err)
		return
	}

	if m.SessionKey == "" || m.UserID == "" {
		slog.Debug("bridge: message missing required fields", "platform", a.platform)
		return
	}
	if a.server.received.repeated(a.platform, m.ReplyCtx, m.Redelivery) {
		slog.Warn("bridge: repeated delivery of a received turn dropped", "platform", a.platform, "reply_ctx", m.ReplyCtx)
		return
	}
	if err := ValidateIsolationKey(m.Runtime.IsolationKey); err != nil {
		a.sendTurnDispatchRejection(m, "INVALID_ISOLATION", "invalid external conversation scope")
		return
	}
	if err := ValidateSealedRuntime(m.Runtime); err != nil {
		a.sendTurnDispatchRejection(m, "INVALID_SEALED_SESSION", "invalid sealed session scope")
		return
	}

	ref := a.server.resolveEngine(m.SessionKey, m.Project)
	if ref == nil {
		slog.Warn("bridge: no engine for session", "platform", a.platform, "session_key", m.SessionKey, "project", m.Project)
		a.sendTurnDispatchRejection(m, "ENGINE_UNAVAILABLE", "no engine is available for this session")
		return
	}
	if a.capabilities["turn_resume"] {
		// Two control-plane instances that overlap may both send a cut turn
		// again; the turn already runs here, so the second copy is dropped.
		if m.Runtime.Resume != nil && a.server.handBack.delivery(a.platform, m.ReplyCtx) != nil {
			slog.Warn("bridge: duplicate resumed delivery dropped", "platform", a.platform, "reply_ctx", m.ReplyCtx)
			return
		}
		a.server.handBack.keep(a.platform, m.ReplyCtx, raw)
	}

	rc := newBridgeReplyCtx(a, m.SessionKey, m.ReplyCtx)
	msg := &Message{
		SessionKey: m.SessionKey,
		Platform:   a.platform,
		MessageID:  m.MsgID,
		UserID:     m.UserID,
		UserName:   m.UserName,
		Content:    m.Content,
		Runtime:    normalizeSessionRuntime(m.Runtime),
		ReplyCtx:   rc,
	}
	rc.TurnNo = msg.Runtime.TurnNo
	rc.isolated = msg.Runtime.IsolationKey != ""
	// Older control planes duplicate trusted runtime values as leading prompt
	// markers. Remove only exact matches before routing slash Skills. Runtime
	// authority is never inferred from this text; legacy agents get the markers
	// restored by sendWithSessionRuntime after command expansion.
	msg.Content = stripMatchingRuntimeMarkers(msg.Runtime, msg.Content)

	for _, img := range m.Images {
		var data []byte
		var err error
		if strings.TrimSpace(img.URL) != "" {
			// URL-form attachments are canonical-sized object URLs published by the
			// control plane; fetching them here lets the image enter the turn as a
			// real image block instead of the agent spending tool rounds on it.
			data, err = fetchBridgeImage(img.URL)
			if err != nil {
				slog.Warn("bridge: image url fetch failed", "error", err, "file", img.FileName)
				msg.Content += "\n[image attachment failed to load: " + img.FileName + "]"
				continue
			}
		} else {
			data, err = base64.StdEncoding.DecodeString(img.Data)
			if err != nil {
				slog.Debug("bridge: invalid image base64", "error", err)
				continue
			}
		}
		msg.Images = append(msg.Images, ImageAttachment{
			MimeType: img.MimeType, Data: data, FileName: img.FileName,
		})
	}

	for _, f := range m.Files {
		data, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			slog.Debug("bridge: invalid file base64", "error", err)
			continue
		}
		msg.Files = append(msg.Files, FileAttachment{
			MimeType: f.MimeType, Data: data, FileName: f.FileName,
		})
	}

	if m.Audio != nil {
		if data, err := base64.StdEncoding.DecodeString(m.Audio.Data); err == nil {
			msg.Audio = &AudioAttachment{
				MimeType: m.Audio.MimeType, Data: data,
				Format: m.Audio.Format, Duration: m.Audio.Duration,
			}
		}
	}

	slog.Info("bridge: message received",
		"platform", a.platform, "session_key", m.SessionKey,
		"user", m.UserID, "content_len", len(m.Content),
	)

	if ref.platform.handler == nil {
		slog.Warn("bridge: engine platform has no message handler", "platform", a.platform, "session_key", m.SessionKey, "project", m.Project)
		a.sendTurnDispatchRejection(m, "ENGINE_NOT_READY", "engine message handler is not ready")
		return
	}
	ref.platform.handler(ref.platform, msg)
}

// A successfully written WebSocket frame is not proof that a turn entered an
// engine. Report pre-admission failures on the existing typed turn-status lane
// so the control plane can fail the durable assistant message instead of
// leaving it PENDING forever. Older adapters simply omit this capability.
func (a *bridgeAdapter) sendTurnDispatchRejection(m bridgeMessage, code, message string) {
	if a == nil || !a.capabilities["turn_status"] || strings.TrimSpace(m.ReplyCtx) == "" {
		return
	}
	payload := map[string]any{
		"type":        "turn_status",
		"session_key": m.SessionKey,
		"reply_ctx":   m.ReplyCtx,
		"turn_no":     max(m.Runtime.TurnNo, 0),
		"state":       "rejected",
		"queue_depth": 0,
		"code":        strings.TrimSpace(code),
		"message":     strings.TrimSpace(message),
	}
	if err := a.server.sendToAdapter(a.platform, payload); err != nil {
		slog.Warn("bridge: turn rejection delivery failed",
			"reply_ctx", m.ReplyCtx, "code", code, "error", err)
	}
}

func normalizeSessionRuntime(runtime SessionRuntime) SessionRuntime {
	if runtime.Resume != nil && runtime.Resume.Attempt < 2 {
		runtime.Resume = nil
	}
	runtime.Scene = boundedOpaqueValue(runtime.Scene, 64)
	runtime.LogicalModel = boundedOpaqueValue(runtime.LogicalModel, 64)
	runtime.GatewayModel = boundedOpaqueValue(runtime.GatewayModel, 128)
	switch strings.ToLower(strings.TrimSpace(runtime.WebSearch)) {
	case "live":
		runtime.WebSearch = "live"
	case "cached":
		runtime.WebSearch = "cached"
	case "disabled":
		runtime.WebSearch = "disabled"
	default:
		runtime.WebSearch = ""
	}
	runtime.RouteGrant = boundedSecretValue(runtime.RouteGrant, 12*1024)
	runtime.WorkingDir = boundedSecretValue(runtime.WorkingDir, 1024)
	runtime.RoutePolicyID = boundedOpaqueValue(runtime.RoutePolicyID, 64)
	runtime.InferenceRequestID = boundedOpaqueValue(runtime.InferenceRequestID, 96)
	runtime.WorkspaceID = boundedOpaqueValue(runtime.WorkspaceID, 64)
	runtime.BrandID = boundedOpaqueValue(runtime.BrandID, 128)
	runtime.UserID = boundedOpaqueValue(runtime.UserID, 32)
	runtime.ChatSessionID = boundedOpaqueValue(runtime.ChatSessionID, 64)
	runtime.TaskID = boundedOpaqueValue(runtime.TaskID, 96)
	runtime.MachineCapabilityToken = boundedSecretValue(runtime.MachineCapabilityToken, 16*1024)
	runtime.ImageCapabilityToken = boundedSecretValue(runtime.ImageCapabilityToken, 16*1024)
	runtime.DocumentCapabilityToken = boundedSecretValue(runtime.DocumentCapabilityToken, 16*1024)
	runtime.EmployeeCommandCapabilityToken = boundedSecretValue(runtime.EmployeeCommandCapabilityToken, 16*1024)
	runtime.EmployeeID = boundedSecretValue(runtime.EmployeeID, 96)
	runtime.EmployeeCapabilityOrigin = boundedSecretValue(runtime.EmployeeCapabilityOrigin, 512)
	runtime.ProductUpdateCapabilityToken = boundedSecretValue(runtime.ProductUpdateCapabilityToken, 16*1024)
	runtime.TaskAuthorityEnvelopeB64 = boundedSecretValue(runtime.TaskAuthorityEnvelopeB64, 192*1024)
	// Not a secret, but a malformed API must be dropped whole, never truncated.
	runtime.CmoAPI = boundedSecretValue(runtime.CmoAPI, 512)
	runtime.MethodFilesAPI = boundedSecretValue(runtime.MethodFilesAPI, 512)
	runtime.SkillAllowlist = normalizeSkillAllowlist(runtime.SkillAllowlist)
	switch strings.ToLower(strings.TrimSpace(runtime.ReasoningEffort)) {
	case "low", "medium", "high", "xhigh", "max", "ultra":
		runtime.ReasoningEffort = strings.ToLower(strings.TrimSpace(runtime.ReasoningEffort))
	default:
		runtime.ReasoningEffort = ""
	}
	if runtime.RoutePolicyVersion < 0 {
		runtime.RoutePolicyVersion = 0
	}
	if runtime.TurnNo < 0 {
		runtime.TurnNo = 0
	}
	modalities := make([]string, 0, len(runtime.RequiredModalities))
	for _, modality := range runtime.RequiredModalities {
		switch strings.ToUpper(strings.TrimSpace(modality)) {
		case "TEXT":
			modalities = append(modalities, "TEXT")
		case "IMAGE":
			modalities = append(modalities, "IMAGE")
		case "AUDIO":
			modalities = append(modalities, "AUDIO")
		case "VIDEO":
			modalities = append(modalities, "VIDEO")
		}
	}
	runtime.RequiredModalities = modalities
	runtime.WebReader = normalizeHelperModelRoute(runtime.WebReader)
	if strings.ToLower(strings.TrimSpace(runtime.ExecutionProfile)) == ExecutionProfileUnattended {
		runtime.ExecutionProfile = ExecutionProfileUnattended
	} else {
		runtime.ExecutionProfile = ""
	}
	return runtime
}

// A helper route without a usable gateway model is dropped whole, never guessed.
func normalizeHelperModelRoute(route *HelperModelRoute) *HelperModelRoute {
	if route == nil {
		return nil
	}
	out := HelperModelRoute{
		RouteGrant:    boundedSecretValue(route.RouteGrant, 12*1024),
		LogicalModel:  boundedOpaqueValue(route.LogicalModel, 64),
		GatewayModel:  boundedSecretValue(route.GatewayModel, 128),
		RoutePolicyID: boundedOpaqueValue(route.RoutePolicyID, 64),
	}
	if out.GatewayModel == "" {
		return nil
	}
	if route.RoutePolicyVersion > 0 {
		out.RoutePolicyVersion = route.RoutePolicyVersion
	}
	switch effort := strings.ToLower(strings.TrimSpace(route.ReasoningEffort)); effort {
	case "minimal", "low", "medium", "high":
		out.ReasoningEffort = effort
	}
	return &out
}

func boundedOpaqueValue(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) > max {
		return value[:max]
	}
	return value
}

func boundedSecretValue(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) > max || strings.ContainsAny(value, "\r\n\x00") {
		return ""
	}
	return value
}

func (a *bridgeAdapter) handleCardAction(raw json.RawMessage) {
	var ca bridgeCardAction
	if err := json.Unmarshal(raw, &ca); err != nil {
		slog.Debug("bridge: invalid card_action payload", "error", err)
		return
	}

	slog.Debug("bridge: card_action", "platform", a.platform, "action", ca.Action, "session_key", ca.SessionKey, "project", ca.Project)

	ref := a.server.resolveEngine(ca.SessionKey, ca.Project)
	if ca.Action == "act:/stop" {
		// A stopped turn is never handed back for another delivery.
		a.server.handBack.forget(a.platform, ca.ReplyCtx)
		// A control plane may send a stop to every host. One that stops a sealed
		// session, or that does not know the session, has nothing to show for it.
		sealed := false
		for _, each := range a.server.engineRefs() {
			sealed = each.engine.stopSealedTurns(ca.SessionKey) || sealed
		}
		if sealed || ref == nil || !ref.engine.knowsSession(ca.SessionKey) {
			slog.Debug("bridge: stop handled without a card", "session_key", ca.SessionKey, "sealed", sealed)
			return
		}
	}
	if ref == nil {
		return
	}

	// perm: — permission response; convert to a regular message for the engine
	if strings.HasPrefix(ca.Action, "perm:") {
		var responseText string
		switch ca.Action {
		case "perm:allow":
			responseText = "allow"
		case "perm:deny":
			responseText = "deny"
		case "perm:allow_all":
			responseText = "allow all"
		default:
			return
		}
		a.dispatchAsPermissionResponse(ref, ca.SessionKey, ca.ReplyCtx, responseText)
		return
	}

	// askq: — AskUserQuestion answer; forward as a regular message
	if strings.HasPrefix(ca.Action, "askq:") {
		a.dispatchAsMessage(ref, ca.SessionKey, ca.ReplyCtx, ca.Action)
		return
	}

	// cmd: — command shortcut from a card button; forward as a message
	if strings.HasPrefix(ca.Action, "cmd:") {
		cmdText := strings.TrimPrefix(ca.Action, "cmd:")
		a.dispatchAsMessage(ref, ca.SessionKey, ca.ReplyCtx, cmdText)
		return
	}

	// nav: / act: — card navigation and in-place updates
	if ref.platform.navHandler == nil {
		return
	}

	card := ref.platform.navHandler(ca.Action, ca.SessionKey)
	if card == nil {
		return
	}

	if a.capabilities["card"] {
		_ = a.server.sendToAdapter(a.platform, map[string]any{
			"type":        "card",
			"session_key": ca.SessionKey,
			"reply_ctx":   ca.ReplyCtx,
			"card":        serializeCard(card),
		})
	} else {
		rc := newBridgeReplyCtx(a, ca.SessionKey, ca.ReplyCtx)
		_ = ref.platform.Reply(context.Background(), rc, card.RenderText())
	}
}

// dispatchAsMessage converts a card action into a regular user message
// and dispatches it to the engine's message handler.
func (a *bridgeAdapter) dispatchAsMessage(ref *bridgeEngineRef, sessionKey, replyCtx, content string) {
	if ref.platform.handler == nil {
		return
	}
	msg := &Message{
		SessionKey: sessionKey,
		Platform:   a.platform,
		UserID:     "web-admin",
		UserName:   "Web Admin",
		Content:    content,
		ReplyCtx:   newBridgeReplyCtx(a, sessionKey, replyCtx),
	}
	go ref.platform.handler(ref.platform, msg)
}

// dispatchAsPermissionResponse is the permission-callback sibling of
// dispatchAsMessage. It sets IsPermissionResponse on the synthesized
// Message so the engine's handlePendingPermission can drop stale clicks
// (e.g. user tapped an old "Allow" card after the session was reset) —
// preventing the literal "allow"/"deny" string from reaching the agent's
// prompt stream (issue #826).
func (a *bridgeAdapter) dispatchAsPermissionResponse(ref *bridgeEngineRef, sessionKey, replyCtx, content string) {
	if ref.platform.handler == nil {
		return
	}
	msg := &Message{
		SessionKey:           sessionKey,
		Platform:             a.platform,
		UserID:               "web-admin",
		UserName:             "Web Admin",
		Content:              content,
		ReplyCtx:             newBridgeReplyCtx(a, sessionKey, replyCtx),
		IsPermissionResponse: true,
	}
	go ref.platform.handler(ref.platform, msg)
}

func (a *bridgeAdapter) handlePreviewAck(raw json.RawMessage) {
	var ack bridgePreviewAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		return
	}

	a.previewMu.Lock()
	ch, ok := a.previewRequests[ack.RefID]
	if ok {
		delete(a.previewRequests, ack.RefID)
	}
	a.previewMu.Unlock()

	if ok {
		ch <- ack.PreviewHandle
	}
}

// Only accept indexed schema paths from the typed rejection. Never forward
// arbitrary tool content, channel names, or backend exception messages.
var brandPersonaField = regexp.MustCompile(`^audienceSegments\[[0-3]\]\.(name|description|role|task|value|trigger|alternative|concern|painPoints|channels|signals|evidence|channelDetails)$`)

func brandRejectedFields(raw json.RawMessage) string {
	var fields []string
	if len(raw) > 3000 || json.Unmarshal(raw, &fields) != nil || len(fields) == 0 || len(fields) > 52 {
		return ""
	}
	for _, f := range fields {
		if !brandPersonaField.MatchString(f) {
			return ""
		}
	}
	return strings.Join(fields, ", ")
}

// The backend owns the limits. Only relay schema paths and measured counts,
// never a rejected value or a free-form backend error.
func brandFieldLimit(raw json.RawMessage) string {
	var v struct {
		Field   string `json:"field"`
		Maximum int    `json:"maximum"`
		Actual  int    `json:"actual"`
	}
	if len(raw) == 0 || len(raw) > 256 || json.Unmarshal(raw, &v) != nil || v.Maximum <= 0 || v.Actual <= v.Maximum {
		return ""
	}
	switch v.Field {
	case "core.categories", "core.targetMarkets", "core.platforms":
		return fmt.Sprintf("%s has %d distinct items, maximum %d. Keep the most relevant items", v.Field, v.Actual, v.Maximum)
	case "core.brandName", "core.productName", "core.oneLiner", "core.audienceSegments[].name", "core.categories[]", "core.targetMarkets[]", "core.platforms[]":
		return fmt.Sprintf("%s has %d characters, maximum %d. Rewrite it more concisely", v.Field, v.Actual, v.Maximum)
	default:
		return ""
	}
}

func (a *bridgeAdapter) handleStructuredResultAck(raw json.RawMessage) {
	var ack struct {
		RefID         string          `json:"ref_id"`
		ReplyCtx      string          `json:"reply_ctx"`
		Stage         string          `json:"stage"`
		Status        string          `json:"status"`
		MissingFields json.RawMessage `json:"missing_fields"`
		FieldLimit    json.RawMessage `json:"field_limit"`
	}
	if json.Unmarshal(raw, &ack) != nil {
		return
	}
	a.resultMu.Lock()
	request := a.resultRequests[ack.RefID]
	if request == nil || request.replyCtx != ack.ReplyCtx || request.stage != ack.Stage {
		a.resultMu.Unlock()
		return
	}
	delete(a.resultRequests, ack.RefID)
	a.resultMu.Unlock()
	if ack.Status != "persisted" {
		if ack.Stage == "core" && ack.Status == "rejected" {
			if hint := brandFieldLimit(ack.FieldLimit); hint != "" {
				request.ack <- fmt.Errorf("bridge: core not persisted. %s. Correct only that field and resubmit the complete profile once. Keep all evidenced features and other valid fields. Do not recrawl", hint)
				return
			}
			if fields := brandRejectedFields(ack.MissingFields); fields != "" {
				request.ack <- fmt.Errorf("bridge: core not persisted. Missing or incomplete fields: %s. Correct the complete profile once with collected evidence only. State specific gaps without inventing facts or recrawling", fields)
				return
			}
		}
		request.ack <- fmt.Errorf("bridge: backend rejected structured result persistence")
		return
	}
	request.ack <- nil
}

// ---------------------------------------------------------------------------
// Session management REST API (on BridgeServer)
// ---------------------------------------------------------------------------

// authHTTP wraps an HTTP handler with token authentication.
func (bs *BridgeServer) authHTTP(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !bs.authenticate(r) {
			bridgeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		handler(w, r)
	}
}

func bridgeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data}); err != nil {
		slog.Debug("bridge: write JSON failed", "error", err)
	}
}

func bridgeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg}); err != nil {
		slog.Debug("bridge: write JSON failed", "error", err)
	}
}

// resolveEngineForSessionKey returns the engine ref for a given session key and optional project.
func (bs *BridgeServer) resolveEngineForSessionKey(sessionKey, project string) *bridgeEngineRef {
	return bs.resolveEngine(sessionKey, project)
}

// handleSessions handles GET /bridge/sessions and POST /bridge/sessions.
func (bs *BridgeServer) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		sessionKey := r.URL.Query().Get("session_key")
		if sessionKey == "" {
			bridgeError(w, http.StatusBadRequest, "session_key query parameter is required")
			return
		}
		project := r.URL.Query().Get("project")
		ref := bs.resolveEngineForSessionKey(sessionKey, project)
		if ref == nil {
			bridgeError(w, http.StatusNotFound, "no engine found for session key")
			return
		}

		sessions := ref.engine.sessions.ListSessions(sessionKey)
		activeID := ref.engine.sessions.ActiveSessionID(sessionKey)

		list := make([]map[string]any, len(sessions))
		for i, s := range sessions {
			list[i] = map[string]any{
				"id":            s.ID,
				"name":          s.GetName(),
				"history_count": len(s.History),
			}
		}

		bridgeJSON(w, http.StatusOK, map[string]any{
			"sessions":          list,
			"active_session_id": activeID,
		})

	case http.MethodPost:
		var body struct {
			SessionKey string `json:"session_key"`
			Name       string `json:"name"`
			Project    string `json:"project,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			bridgeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if body.SessionKey == "" {
			bridgeError(w, http.StatusBadRequest, "session_key is required")
			return
		}
		ref := bs.resolveEngineForSessionKey(body.SessionKey, body.Project)
		if ref == nil {
			bridgeError(w, http.StatusNotFound, "no engine found for session key")
			return
		}
		name := body.Name
		if name == "" {
			name = "default"
		}
		s := ref.engine.sessions.NewSession(body.SessionKey, name)
		bridgeJSON(w, http.StatusOK, map[string]any{
			"id":      s.ID,
			"name":    s.GetName(),
			"message": "session created",
		})

	default:
		bridgeError(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

// handleSessionRoutes dispatches /bridge/sessions/{sub} routes.
func (bs *BridgeServer) handleSessionRoutes(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/bridge/sessions/")
	if sub == "" {
		bridgeError(w, http.StatusBadRequest, "session id required")
		return
	}

	// POST /bridge/sessions/switch
	if sub == "switch" {
		bs.handleSessionSwitch(w, r)
		return
	}

	// GET or DELETE /bridge/sessions/{id}
	sessionKey := r.URL.Query().Get("session_key")
	if sessionKey == "" {
		bridgeError(w, http.StatusBadRequest, "session_key query parameter is required")
		return
	}
	project := r.URL.Query().Get("project")
	ref := bs.resolveEngineForSessionKey(sessionKey, project)
	if ref == nil {
		bridgeError(w, http.StatusNotFound, "no engine found for session key")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s := ref.engine.sessions.FindByID(sub)
		if s == nil {
			bridgeError(w, http.StatusNotFound, "session not found")
			return
		}
		histLimit := 50
		if v := r.URL.Query().Get("history_limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				histLimit = n
			}
		}
		hist := s.GetHistory(histLimit)
		histJSON := make([]map[string]any, len(hist))
		for i, h := range hist {
			histJSON[i] = map[string]any{
				"role":    h.Role,
				"content": h.Content,
			}
		}
		bridgeJSON(w, http.StatusOK, map[string]any{
			"id":      s.ID,
			"name":    s.GetName(),
			"history": histJSON,
		})

	case http.MethodDelete:
		if ref.engine.sessions.DeleteByID(sub) {
			bridgeJSON(w, http.StatusOK, map[string]string{"message": "session deleted"})
		} else {
			bridgeError(w, http.StatusNotFound, "session not found")
		}

	default:
		bridgeError(w, http.StatusMethodNotAllowed, "GET or DELETE only")
	}
}

// handleSessionSwitch handles POST /bridge/sessions/switch.
func (bs *BridgeServer) handleSessionSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		bridgeError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body struct {
		SessionKey string `json:"session_key"`
		Target     string `json:"target"`
		Project    string `json:"project,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		bridgeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.SessionKey == "" || body.Target == "" {
		bridgeError(w, http.StatusBadRequest, "session_key and target are required")
		return
	}
	ref := bs.resolveEngineForSessionKey(body.SessionKey, body.Project)
	if ref == nil {
		bridgeError(w, http.StatusNotFound, "no engine found for session key")
		return
	}
	s, err := ref.engine.sessions.SwitchSession(body.SessionKey, body.Target)
	if err != nil {
		bridgeError(w, http.StatusNotFound, err.Error())
		return
	}
	bridgeJSON(w, http.StatusOK, map[string]any{
		"message":           "session switched",
		"active_session_id": s.ID,
	})
}

// ---------------------------------------------------------------------------
// Internal helpers (on BridgeServer)
// ---------------------------------------------------------------------------

func (bs *BridgeServer) authenticate(r *http.Request) bool {
	// If token is not set, only allow in insecure mode
	if bs.token == "" {
		return bs.insecure
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			return subtle.ConstantTimeCompare([]byte(auth[7:]), []byte(bs.token)) == 1
		}
	}
	if tok := r.Header.Get("X-Bridge-Token"); tok != "" {
		return subtle.ConstantTimeCompare([]byte(tok), []byte(bs.token)) == 1
	}
	if tok := r.URL.Query().Get("token"); tok != "" {
		return subtle.ConstantTimeCompare([]byte(tok), []byte(bs.token)) == 1
	}
	return false
}

func (bs *BridgeServer) getAdapter(platform string) *bridgeAdapter {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	return bs.adapters[platform]
}

// adapterFor returns platform's adapter, or, while it is away, the departed one
// that retains events across reconnects: senders keep using its capabilities and their
// events are held for its return.
func (bs *BridgeServer) adapterFor(platform string) *bridgeAdapter {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	if a := bs.adapters[platform]; a != nil {
		return a
	}
	return bs.departed[platform]
}

// holdsFor reports whether events for platform are held while it is away.
func (bs *BridgeServer) holdsFor(platform string) bool {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	a := bs.adapters[platform]
	if a == nil {
		a = bs.departed[platform]
	}
	return a.holdsEvents()
}

// sendToAdapter writes msg to platform's adapter. For an adapter that declared
// turn_resume or desktop sync, an event that settles or delivers a turn is held while the
// adapter is away or its write fails, and sent when it registers again
// (bridge_outbox.go); that counts as sent. Other adapters are unchanged.
func (bs *BridgeServer) sendToAdapter(platform string, msg map[string]any) error {
	return bs.writeToAdapter(platform, msg, nil)
}

func (bs *BridgeServer) sendReplyFrame(rc *bridgeReplyCtx, msg map[string]any, done bool) error {
	if !done {
		return bs.sendToAdapter(rc.Platform, msg)
	}
	d := rc.startDelivery()
	d.attempts = 1
	err := bs.writeToAdapter(rc.Platform, msg, &d)
	d.report(err)
	return err
}

func (bs *BridgeServer) writeToAdapter(platform string, msg map[string]any, d *bridgeDelivery) error {
	defer bs.handBack.ended(platform, msg)
	bs.mu.RLock()
	a := bs.adapters[platform]
	departed := bs.departed[platform]
	bs.mu.RUnlock()
	if a == nil {
		if departed.holdsEvents() && bs.outbox.keep(platform, msg) {
			return nil
		}
		return fmt.Errorf("bridge: adapter %q not connected", platform)
	}
	if a.holdsEvents() && bs.outbox.keepBehindFlush(platform, msg) {
		return nil
	}
	frame := forAdapter(a, msg)
	var err error
	if d == nil {
		err = writeJSON(a.conn, &a.writeMu, frame)
	} else {
		wait := time.Now()
		a.writeMu.Lock()
		d.lockWait = time.Since(wait)
		err = d.writeLocked(a.conn, frame)
		a.writeMu.Unlock()
	}
	if err != nil && a.holdsEvents() && bs.outbox.keep(platform, msg) {
		slog.Warn("bridge: event held for the adapter's return", "platform", platform, "type", msg["type"], "error", err)
		return nil
	}
	return err
}

func bridgeMetadataStringListContains(metadata map[string]any, key, want string) bool {
	if metadata == nil || key == "" || want == "" {
		return false
	}
	raw, ok := metadata[key]
	if !ok {
		return false
	}
	items, ok := raw.([]any)
	if !ok {
		if stringsList, ok := raw.([]string); ok {
			for _, item := range stringsList {
				if strings.TrimSpace(item) == want {
					return true
				}
			}
		}
		return false
	}
	for _, item := range items {
		if s, ok := item.(string); ok && strings.TrimSpace(s) == want {
			return true
		}
	}
	return false
}

func (bs *BridgeServer) platformFromSessionKey(sessionKey string) string {
	if idx := strings.Index(sessionKey, ":"); idx > 0 {
		candidate := sessionKey[:idx]
		bs.mu.RLock()
		_, ok := bs.adapters[candidate]
		bs.mu.RUnlock()
		if ok {
			return candidate
		}
	}
	return ""
}

// resolveEngine finds the engine to handle a message.
// It first tries to match by project name, then by session_key ownership,
// and finally falls back to the single-engine case.
func (bs *BridgeServer) resolveEngine(sessionKey, project string) *bridgeEngineRef {
	bs.enginesMu.RLock()
	defer bs.enginesMu.RUnlock()

	if project != "" {
		if ref, ok := bs.engines[project]; ok {
			return ref
		}
	}

	if len(bs.engines) == 1 {
		for _, ref := range bs.engines {
			return ref
		}
	}

	// Try to find the engine that owns sessions for this key.
	for _, ref := range bs.engines {
		if sessions := ref.engine.sessions.ListSessions(sessionKey); len(sessions) > 0 {
			return ref
		}
	}

	return nil
}

func writeJSON(conn *websocket.Conn, mu *sync.Mutex, v any) error {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	return conn.WriteJSON(v)
}

// serializeCard converts a Card into a JSON-friendly map for the bridge protocol.
func serializeCard(c *Card) map[string]any {
	result := make(map[string]any)
	if c.Header != nil {
		result["header"] = map[string]string{
			"title": c.Header.Title,
			"color": c.Header.Color,
		}
	}
	var elements []map[string]any
	for _, elem := range c.Elements {
		switch e := elem.(type) {
		case CardMarkdown:
			elements = append(elements, map[string]any{"type": "markdown", "content": e.Content})
		case CardDivider:
			elements = append(elements, map[string]any{"type": "divider"})
		case CardActions:
			var btns []map[string]any
			for _, b := range e.Buttons {
				btns = append(btns, map[string]any{
					"text": b.Text, "btn_type": b.Type, "value": b.Value,
				})
			}
			elements = append(elements, map[string]any{
				"type": "actions", "buttons": btns, "layout": string(e.Layout),
			})
		case CardNote:
			m := map[string]any{"type": "note", "text": e.Text}
			if e.Tag != "" {
				m["tag"] = e.Tag
			}
			elements = append(elements, m)
		case CardListItem:
			elements = append(elements, map[string]any{
				"type": "list_item", "text": e.Text,
				"btn_text": e.BtnText, "btn_type": e.BtnType, "btn_value": e.BtnValue,
			})
		case CardSelect:
			var opts []map[string]string
			for _, o := range e.Options {
				opts = append(opts, map[string]string{"text": o.Text, "value": o.Value})
			}
			elements = append(elements, map[string]any{
				"type": "select", "placeholder": e.Placeholder,
				"options": opts, "init_value": e.InitValue,
			})
		}
	}
	result["elements"] = elements
	return result
}
