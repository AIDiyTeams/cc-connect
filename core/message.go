package core

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// UnauthorizedAccessMessage is safe to show to an inbound sender when the
// platform boundary rejects their identity. Keep it user-facing: do not mention
// allow_from, user IDs, or chat IDs.
const UnauthorizedAccessMessage = "角色未授权，请联系管理员添加权限。"

// MergeEnv returns base env with entries from extra overriding same-key entries.
// This prevents duplicate keys (e.g. two PATH entries) which cause the override
// to be silently ignored on Linux (getenv returns the first match).
func MergeEnv(base, extra []string) []string {
	keys := make(map[string]bool, len(extra))
	for _, e := range extra {
		if k, _, ok := strings.Cut(e, "="); ok {
			keys[k] = true
		}
	}
	merged := make([]string, 0, len(base)+len(extra))
	for _, e := range base {
		if k, _, ok := strings.Cut(e, "="); ok && keys[k] {
			continue
		}
		merged = append(merged, e)
	}
	return append(merged, extra...)
}

// CheckAllowFrom logs a security warning at startup when allow_from is not
// configured (defaults to permit-all). Platforms should call this during init.
func CheckAllowFrom(platform, allowFrom string) {
	if strings.TrimSpace(allowFrom) == "" {
		slog.Warn("allow_from is not set — all users are permitted. "+
			"Set allow_from in config to restrict access.",
			"platform", platform)
	}
}

// RedactToken replaces a secret token in text with [REDACTED] to prevent
// token leakage in logs or error messages.
func RedactToken(text, token string) string {
	if token == "" || text == "" {
		return text
	}
	return strings.ReplaceAll(text, token, "[REDACTED]")
}

// AllowList checks whether a user ID is permitted based on a comma-separated
// allow_from string. Returns true if allowFrom is empty or "*" (allow all),
// or if the userID is in the list. Comparison is case-insensitive.
func AllowList(allowFrom, userID string) bool {
	allowFrom = strings.TrimSpace(allowFrom)
	if allowFrom == "" || allowFrom == "*" {
		return true
	}
	for _, id := range strings.Split(allowFrom, ",") {
		if strings.EqualFold(strings.TrimSpace(id), userID) {
			return true
		}
	}
	return false
}

// ImageAttachment represents an image sent by the user.
type ImageAttachment struct {
	MimeType string // e.g. "image/png", "image/jpeg"
	Data     []byte // raw image bytes
	FileName string // original filename (optional)
}

// FileAttachment represents a file (PDF, doc, spreadsheet, etc.) sent by the user.
type FileAttachment struct {
	MimeType string // e.g. "application/pdf", "text/plain"
	Data     []byte // raw file bytes
	FileName string // original filename
}

// SaveFilesToDisk saves file attachments to workDir/.cc-connect/attachments/
// and returns the list of absolute file paths. Agents can reference these paths
// in their prompts so the CLI can read them with built-in tools.
//
// The attachment FileName is treated as untrusted user input (it comes from
// the IM/HTTP upload metadata) and is sanitized to a basename before being
// joined into attachDir. Without this, FileName="../../escape.txt" was
// written to workDir/escape.txt — outside the intended attachments
// directory.
func SaveFilesToDisk(workDir string, files []FileAttachment) []string {
	if len(files) == 0 {
		return nil
	}
	attachDir := filepath.Join(workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("SaveFilesToDisk: mkdir failed", "dir", attachDir, "error", err)
	}

	var paths []string
	for i, f := range files {
		fname := sanitizeAttachmentFileName(f.FileName)
		if fname == "" {
			fname = fmt.Sprintf("file_%d_%d", time.Now().UnixMilli(), i)
		}
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, f.Data, 0o644); err != nil {
			slog.Error("SaveFilesToDisk: write failed", "error", err)
			continue
		}
		paths = append(paths, fpath)
		slog.Debug("SaveFilesToDisk: file saved", "path", fpath, "name", f.FileName, "mime", f.MimeType, "size", len(f.Data))
	}
	return paths
}

// sanitizeAttachmentFileName reduces a user-supplied attachment filename to a
// safe basename suitable for joining into an attachment directory. It strips
// any directory components (both `/` and `\`, the latter so Linux strips
// Windows-style paths too) and rejects parent / current-directory references.
// Returns "" when the input cannot produce a safe basename, so callers can
// fall back to a generated name.
func sanitizeAttachmentFileName(name string) string {
	// Normalize backslashes to forward slashes so filepath.Base on any OS
	// strips Windows-style separators in attacker-supplied paths too.
	name = filepath.ToSlash(name)
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

// AppendFileRefs appends file path references to a prompt string.
func AppendFileRefs(prompt string, filePaths []string) string {
	if len(filePaths) == 0 {
		return prompt
	}
	if prompt == "" {
		prompt = "Please analyze the attached file(s)."
	}
	return prompt + "\n\n(Files saved locally, please read them: " + strings.Join(filePaths, ", ") + ")"
}

// AudioAttachment represents a voice/audio message sent by the user.
type AudioAttachment struct {
	MimeType string // e.g. "audio/amr", "audio/ogg", "audio/mp4"
	Data     []byte // raw audio bytes
	Format   string // short format hint: "amr", "ogg", "m4a", "mp3", "wav", etc.
	Duration int    // duration in seconds (if known)
}

// LocationAttachment represents a geographical location sent by the user.
type LocationAttachment struct {
	Latitude             float64 // latitude coordinate
	Longitude            float64 // longitude coordinate
	HorizontalAccuracy   float64 // accuracy radius in meters (optional)
	LivePeriod           int     // time period for live location updates in seconds (optional)
	Heading              int     // direction of movement in degrees (optional)
	ProximityAlertRadius int     // maximum distance for proximity alerts in meters (optional)
}

// Message represents a unified incoming message from any platform.
type Message struct {
	SessionKey   string // unique key for user context, e.g. "feishu:{chatID}:{userID}"
	Platform     string
	MessageID    string // platform message ID for tracing
	Recalled     bool   // true for platform message recall/delete events targeting MessageID
	ChannelID    string
	UserID       string
	UserName     string
	ChatName     string // human-readable chat/group name (optional)
	Content      string
	Images       []ImageAttachment   // attached images (if any)
	Files        []FileAttachment    // attached files (if any)
	Audio        *AudioAttachment    // voice message (if any)
	Location     *LocationAttachment // geographical location (if any)
	ExtraContent string              // platform-enriched content (e.g. location text, reply quote) prepended for the agent
	ChannelKey   string              // platform-provided channel identifier for workspace binding (optional)
	ReplyCtx     any                 // platform-specific context needed for replying
	FromVoice    bool                // true if message originated from voice transcription
	ModeOverride string              // if set, temporarily override agent permission mode for this message
	Runtime      SessionRuntime      // trusted per-turn model routing metadata from the platform adapter
	// IsPermissionResponse is set by inline-button / card-action paths in
	// platforms when a synthesized message is forwarded as a permission
	// decision (e.g. Telegram handleCallbackQuery for perm:allow/deny,
	// Feishu onCardAction, QQBot interaction button, bridge card_action).
	// The engine uses this flag to drop STALE callbacks silently when no
	// matching pending request exists, instead of letting the literal
	// "allow"/"deny" string reach the agent prompt stream. Plain text
	// "allow"/"deny" typed by a real user must NOT set this flag — they
	// continue to flow through the regular message handler.
	IsPermissionResponse bool
	// UserMessageTimeMs is the platform message creation time in Unix milliseconds
	// when known (e.g. Feishu im.message.message_received create_time). Used to
	// drop late redeliveries that reuse a new message_id but an older create_time
	// than a message already processed. Zero means unset (no ordering hint).
	UserMessageTimeMs int64
}

// SessionRuntime carries opaque control-plane routing data for one agent turn.
// It is never inferred from prompt text and must only be populated by a trusted
// platform adapter such as the authenticated Tomako Bridge connection.
type SessionRuntime struct {
	// Local absolute limit shared by admission, thread preparation and Send.
	// Never accept a caller-supplied clock or transfer it between hosts.
	TurnDeadline time.Time `json:"-"`
	// Retired trial counters are local to offline fixtures. Never accept or replay them over the bridge.
	ResearchLimits *ResearchLimits `json:"-"`
	// IsolationKey is a Portal-computed SHA-256 scope for one external conversation.
	// It is trusted runtime metadata, never derived from message text.
	IsolationKey string `json:"isolation_key,omitempty"`
	// SealKey makes this an isolated session that is kept only as an encrypted
	// file between its turns (see sealed_session.go). The engine takes it out of
	// the runtime before anything else sees the turn: it never reaches an agent,
	// the environment, a file, a hook or a log.
	SealKey SealKey `json:"seal_key,omitempty"`
	// SealResume says an earlier turn of this session ran somewhere. A host that
	// holds no sealed copy of it must fail the turn instead of starting anew.
	SealResume bool `json:"seal_resume,omitempty"`
	// Resume marks a re-delivery of a turn cut when its process went away
	// (turn_resume.go). It never comes from message text.
	Resume *TurnResume `json:"resume,omitempty"`
	// Sealed is set by the engine, never by a message: this turn belongs to a
	// sealed session, so no content of it may be kept outside its workspace.
	Sealed bool `json:"-"`
	// SkillAllowlist, when present, names the only paths of the shared skill
	// library (relative to its root) this session may see. Present and empty
	// hides all of it; nil leaves the library's ordinary rules in place.
	SkillAllowlist []string `json:"skill_allowlist,omitempty"`
	// MethodFilesAPI is where this turn reads the files attached to its task.
	MethodFilesAPI string `json:"method_files_api,omitempty"`
	// Explicit delivery keeps downloaded reference inputs out of generated results.
	MediaDeliveryMode  string   `json:"media_delivery_mode,omitempty"`
	Scene              string   `json:"scene,omitempty"`
	LogicalModel       string   `json:"logical_model,omitempty"`
	GatewayModel       string   `json:"gateway_model,omitempty"`
	WebSearch          string   `json:"web_search,omitempty"`
	RoutePolicyID      string   `json:"route_policy_id,omitempty"`
	RoutePolicyVersion int64    `json:"route_policy_version,omitempty"`
	InferenceRequestID string   `json:"inference_request_id,omitempty"`
	RouteGrant         string   `json:"route_grant,omitempty"`
	RequiredModalities []string `json:"required_modalities,omitempty"`
	WorkspaceID        string   `json:"workspace_id,omitempty"`
	BrandID            string   `json:"brand_id,omitempty"`
	UserID             string   `json:"user_id,omitempty"`
	ChatSessionID      string   `json:"chat_session_id,omitempty"`
	TaskID             string   `json:"task_id,omitempty"`
	ReasoningEffort    string   `json:"reasoning_effort,omitempty"`
	TurnNo             int      `json:"turn_no,omitempty"`
	// DeveloperInstructions is trusted application policy for this turn, not
	// user input. Adapters must opt into native developer-role delivery.
	DeveloperInstructions string `json:"developer_instructions,omitempty"`
	// Machine authority is delivered on the trusted Bridge runtime lane so it
	// stays outside model-visible prompts for ToolAuthoritySession adapters.
	// Other adapters retain the legacy prompt-marker compatibility path.
	MachineCapabilityToken         string `json:"machine_capability_token,omitempty"`
	ImageCapabilityToken           string `json:"image_capability_token,omitempty"`
	DocumentCapabilityToken        string `json:"document_capability_token,omitempty"`
	EmployeeCommandCapabilityToken string `json:"employee_command_capability_token,omitempty"`
	// Employee routing is supplied by the authenticated control plane per turn.
	// An empty ID means that tools must explicitly select a target; it is not a grant.
	EmployeeID                   string `json:"employee_id,omitempty"`
	EmployeeCapabilityOrigin     string `json:"employee_capability_origin,omitempty"`
	ProductUpdateCapabilityToken string `json:"product_update_capability_token,omitempty"`
	TaskAuthorityEnvelopeB64     string `json:"task_authority_envelope_b64,omitempty"`
	// CmoAPI is the product's CMO coordination API, set by Portal only where it
	// issues the cmo.coordinate capability. It is the explicit signal that this
	// turn may coordinate the product's AI employees; never inferred from text.
	CmoAPI string `json:"cmo_api,omitempty"`
	// OutputSchema is supplied by the authenticated control plane, never parsed
	// from user prose. A session must explicitly support native constrained output.
	OutputSchema json.RawMessage `json:"output_schema,omitempty"`
	// Trusted per-turn deadline; 0 keeps the engine default, 1..3600 seconds is bounded.
	TurnBudgetSeconds int `json:"turn_budget_seconds,omitempty"`
	// WebReader is the Portal-resolved route of the helper model that answers one
	// question about a page read by the web page tool. Nil keeps that mode off.
	WebReader *HelperModelRoute `json:"web_reader,omitempty"`
	// SchedulingClass is the trusted initiator's priority. Unattended is a
	// separate tool restriction, e.g. a person requesting a private draft.
	SchedulingClass string `json:"scheduling_class,omitempty"`
	// ExecutionProfile "unattended" marks work Portal runs on a schedule with
	// nobody watching (a standing task's run): no tool may wait on a person.
	ExecutionProfile string `json:"execution_profile,omitempty"`
	// WorkingDir is the folder on the user's computer a desktop conversation
	// works in. Only an agent running on that computer honours it, and only
	// inside folders granted there.
	WorkingDir string `json:"working_dir,omitempty"`
	// ToolProfile is a trusted control-plane capability selection, never inferred
	// from user text. Public research exposes search/reading without workbench actions.
	ToolProfile      string `json:"tool_profile,omitempty"`
	FirstVisitSearch bool   `json:"first_visit_search,omitempty"`
	// ResearchSearchSupplement lets an ordinary public-research turn (not a
	// first visit) make explicit supplement=true searches through the task's
	// AIsa capability. Regular searches keep the research route. Trusted
	// control-plane metadata only; ignored outside public research.
	ResearchSearchSupplement bool `json:"research_search_supplement,omitempty"`
	// ResearchExternalData adds the read-only tomako_external_data tool to a
	// public-research turn (first visit or ordinary): Portal's ExternalData
	// discover/describe/execute/read through this turn's machine capability.
	// Trusted control-plane metadata only; ignored outside public research.
	ResearchExternalData bool `json:"research_external_data,omitempty"`
	// ModelFunding, SubscriptionHarness and SubscriptionModel mark a desktop turn
	// whose model runs on the person's own subscription; see subscription.go.
	// SubscriptionReasoningEffort is the effort the person chose from the
	// levels that model's official program lists; empty keeps that program's
	// own default. ReasoningEffort above stays the frozen Tomako model's.
	ModelFunding                string `json:"model_funding,omitempty"`
	SubscriptionHarness         string `json:"subscription_harness,omitempty"`
	SubscriptionModel           string `json:"subscription_model,omitempty"`
	SubscriptionReasoningEffort string `json:"subscription_reasoning_effort,omitempty"`
}

// DeadlineExpired reports whether the local turn budget has been spent.
func (r SessionRuntime) DeadlineExpired() bool {
	return !r.TurnDeadline.IsZero() && !time.Now().Before(r.TurnDeadline)
}

// ResearchLimits bounds physical provider attempts and page reads, including retries.
type ResearchLimits struct {
	Searches int `json:"searches"`
	Reads    int `json:"reads"`
}

const ToolProfilePublicResearch = "public_research"
const ToolProfileGithubProject = "github_project"

// ExecutionProfileUnattended is the only ExecutionProfile value; see SessionRuntime.
const ExecutionProfileUnattended = "unattended"

// Unattended reports whether nobody is present to answer this turn.
func (r SessionRuntime) Unattended() bool { return r.ExecutionProfile == ExecutionProfileUnattended }

// HelperModelRoute is a Portal-owned route for a bounded helper call made on a
// turn's behalf. The bridge never picks or defaults such a model itself.
type HelperModelRoute struct {
	RouteGrant         string `json:"route_grant,omitempty"`
	LogicalModel       string `json:"logical_model,omitempty"`
	GatewayModel       string `json:"gateway_model,omitempty"`
	RoutePolicyID      string `json:"route_policy_id,omitempty"`
	RoutePolicyVersion int64  `json:"route_policy_version,omitempty"`
	ReasoningEffort    string `json:"reasoning_effort,omitempty"`
}

// EventType distinguishes different kinds of agent output.
type EventType string

const (
	EventText              EventType = "text"               // intermediate or final text
	EventToolUse           EventType = "tool_use"           // tool invocation info
	EventToolResult        EventType = "tool_result"        // tool execution result
	EventResult            EventType = "result"             // final aggregated result
	EventError             EventType = "error"              // error occurred
	EventPermissionRequest EventType = "permission_request" // agent requests permission via stdio protocol
	EventThinking          EventType = "thinking"           // thinking/processing status
	EventCommentary        EventType = "commentary"         // public progress, separate from reasoning and final text
	EventPlanUpdate        EventType = "plan_update"        // agent-authored task plan/status update
	EventLifecycle         EventType = "lifecycle"          // internal runtime stage timing
	EventStructuredResult  EventType = "structured_result"  // trusted structured stage result
	EventUsageReceipt      EventType = "usage_receipt"      // provider usage for the control-plane ledger (Metadata["receipt"])
)

// UserQuestion represents a structured question from AskUserQuestion.
//
// A question with InputType set is one field of a form rather than a choice
// card: it can take free text, a number, a date or a URL, and may be optional.
type UserQuestion struct {
	Action      *QuestionAction      `json:"action,omitempty"`
	ID          string               `json:"id,omitempty"`
	Question    string               `json:"question"`
	Header      string               `json:"header"`
	Options     []UserQuestionOption `json:"options"`
	MultiSelect bool                 `json:"multiSelect"`
	InputType   string               `json:"inputType,omitempty"`
	Required    bool                 `json:"required,omitempty"`
	Placeholder string               `json:"placeholder,omitempty"`
	HelpText    string               `json:"helpText,omitempty"`
	Min         *float64             `json:"min,omitempty"`
	Max         *float64             `json:"max,omitempty"`
	MaxLength   int                  `json:"maxLength,omitempty"`
	AllowOther  bool                 `json:"allowOther,omitempty"`
}

// QuestionAction is a destination the person can open before answering the question.
// Opening a destination never answers the question or authorizes further work.
type QuestionAction struct {
	ID    string `json:"id,omitempty"`
	Kind  string `json:"kind"`
	Value string `json:"value,omitempty"`
	// Purpose says what the person does at a browser page (sign_in, verify, confirm, review
	// or other), so the app can label its button; the app owns the wording.
	Purpose string `json:"purpose,omitempty"`
}

// InteractionUserAction names a browser step only the user can do, so the app can
// offer the matching one-click action beside the question.
type InteractionUserAction struct {
	Kind    string   `json:"kind"`            // sign_in, connect_local_chrome or take_over
	Site    string   `json:"site"`            // the first website or service the step is for
	Sites   []string `json:"sites,omitempty"` // every site the step is for, when there are several
	Browser string   `json:"browser"`         // local-chrome or cloud
}

// InteractionForm frames a set of questions answered together on one card.
type InteractionForm struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	SubmitLabel string `json:"submitLabel,omitempty"`
}

// UserQuestionOption is one choice in a UserQuestion.
type UserQuestionOption struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// Event represents a single piece of agent output streamed back to the engine.
type Event struct {
	Type EventType
	// ResponseSource is transport provenance, set by an adapter from native phase metadata.
	ResponseSource           string
	TraceID                  string          // stable tool/item id used to pair use and result audit events
	PublicActivity           *PublicActivity // optional typed, public execution receipt
	Content                  string
	ContentProvisional       bool                   // Native item phase is not final until item/completed.
	ContentKind              string                 // For EventThinking: "summary" (provider reasoning summary) or "raw" (full reasoning text).
	ContentPartial           bool                   // For EventThinking: a slice of a reasoning block still being written; the completed block follows.
	ContentVersion           int64                  // cumulative public commentary snapshot; zero is legacy completed prose
	ContentDone              bool                   // seals this commentary item, not the task
	ToolName                 string                 // populated for EventToolUse, EventPermissionRequest
	ToolInput                string                 // human-readable summary of tool input
	ToolInputRaw             map[string]any         // raw tool input (for EventPermissionRequest, used in allow response)
	ApprovalReason           string                 // EventPermissionRequest: why the Agent asks, in its own words; empty when it gave none
	ToolResult               string                 // populated for EventToolResult
	ToolStatus               string                 // optional status for EventToolResult (e.g. completed/failed)
	ToolExitCode             *int                   // optional exit code for EventToolResult
	ToolSuccess              *bool                  // optional success flag for EventToolResult
	SessionID                string                 // agent-managed session ID for conversation continuity
	RequestID                string                 // unique request ID for EventPermissionRequest
	Questions                []UserQuestion         // populated when ToolName == "AskUserQuestion"
	Form                     *InteractionForm       // set when the questions are the fields of one form
	UserAction               *InteractionUserAction // set when the question asks for a browser step only the user can do
	NonBlocking              bool                   // EventPermissionRequest shown without pausing the turn; a DetachedAnswerer takes its answer
	ProgressTasks            []ProgressTask         // populated for EventPlanUpdate; safe user-facing steps only
	Done                     bool
	Error                    error
	InputTokens              int // token usage from agent result events
	OutputTokens             int
	CacheCreationInputTokens int            // cache-write tokens (new content written to cache)
	CacheReadInputTokens     int            // cache-read tokens (prior context retrieved from cache)
	Metadata                 map[string]any // optional metadata from agent (e.g. compaction_continue)
	DeliveryAck              chan error     // optional in-process acknowledgement for trusted result delivery
	Synthetic                bool           // true if this is a synthetic/generated message (not from real user)
}

// HistoryEntry is one turn in a conversation.
type HistoryEntry struct {
	Role      string    `json:"role"` // "user" or "assistant"
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

// AgentSessionInfo describes one session as reported by the agent backend.
type AgentSessionInfo struct {
	ID           string
	Summary      string
	MessageCount int
	ModifiedAt   time.Time
	GitBranch    string
}
