package codex

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/chenhg5/cc-connect/core"
)

// Exact public model descriptor from Codex rust-v0.153.4:
// https://github.com/openai/codex/blob/rust-v0.153.4/codex-rs/models-manager/models.json
// Only use_responses_lite changes. Lite omits hosted web_search for the custom
// Responses provider. This startup-only catalog restores standard Responses
// without changing the model, prompt, reasoning, provider, or host configuration.
// Revalidate this compatibility fixture when upgrading the test Codex runtime.
//
//go:embed native_web_models.json
var nativeWebModels []byte

// Public DeepSeek Codex descriptor, retrieved 2026-09-09 from the setup
// referenced by https://api-docs.deepseek.com/quick_start/agent_integrations/codex/.
// The slug uses our gateway namespace. The tool-output budget is 128k tokens:
// the archive function returns a bounded batch, and the official 10k default
// would truncate its JSON in conversation history. Preserve all other metadata.
//
//go:embed deepseek_web_models.json
var deepseekWebModels []byte

func needsNativeWebModelCatalog(runtime core.SessionRuntime) bool {
	if normalizeWebSearch(runtime.WebSearch) != "live" {
		return false
	}
	switch strings.TrimSpace(runtime.GatewayModel) {
	case "tomako/gpt-5.6-sol", "gpt-5.6-sol", "tomako/deepseek-v4-flash-vision-exp",
		gpt61SolGatewaySlug, "gpt-6.1-sol":
	default:
		return false
	}
	switch strings.TrimSpace(runtime.Scene) {
	case "brand_competitor_discovery", "growth_opportunity_user_voice_plan", "growth_opportunity_user_voice_search", "growth_opportunity_user_voice_judge":
		return true
	default:
		return false
	}
}

// GPT-6.1 Sol is the platform default model behind the gateway slug below. Codex has no
// metadata for that namespaced slug, so native-search scenes would fall back to Responses
// Lite, which omits hosted web_search. Its descriptor is the public GPT-5.6 Sol one above
// (same tool, shell and image capabilities) under the gateway slug, defaulting to the
// platform's medium effort.
const gpt61SolGatewaySlug = "tomako/gpt-6.1-sol"

// Codex has no built-in metadata for the DeepSeek gateway slugs, so without a catalog every
// DeepSeek conversation runs on generic fallbacks: tool output cut at 10 KB and Responses
// Lite, which sends the base prompt as a developer message, sends the tool list as an input
// item and turns off parallel tool calls. DeepSeek's own Codex setup declares standard
// Responses and a 10,000-token tool-output budget
// (https://api-docs.deepseek.com/quick_start/agent_integrations/codex/). The conversation
// catalog adopts those two settings from the official descriptor and keeps everything else
// that changes behaviour as it is today: compaction at the fallback threshold (90% of the
// generic 272k window; the uplink re-sends the whole context on every call), no multi-agent
// v2 team prompt, no verbosity parameter, no original-detail images, and the generic Codex
// base prompt for sessions without an application base prompt.
const (
	deepSeekToolOutputTokens       = 10000
	deepSeekAutoCompactTokenLimit  = 244800
	deepSeekConversationCatalogTag = "deepseek:"
	nativeWebModelCatalogTag       = "native-web"
)

func isDeepSeekGatewayModel(model string) bool {
	slug := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(strings.TrimPrefix(slug, "tomako/"), "deepseek-")
}

// modelCatalogFor names the startup catalog a runtime needs, or "" for none. The catalog
// is a process start argument, so a live process serves a runtime only when they agree.
func modelCatalogFor(runtime core.SessionRuntime) string {
	kind := baseModelCatalogFor(runtime)
	if kind != "" && runtime.ToolProfile != "" {
		return runtime.ToolProfile + ":" + kind
	}
	return kind
}

func baseModelCatalogFor(runtime core.SessionRuntime) string {
	if needsNativeWebModelCatalog(runtime) {
		return nativeWebModelCatalogTag
	}
	if model := strings.TrimSpace(runtime.GatewayModel); isDeepSeekGatewayModel(model) {
		return deepSeekConversationCatalogTag + model
	}
	return ""
}

// Cache only the immutable descriptor bytes for each model/tool shape.
// The source is embedded in this binary. A bounded cache prevents arbitrary
// gateway aliases from increasing resident memory without limit. No runtime,
// user-specific config, file path, or credential is retained.
type modelCatalogKey struct {
	kind       string
	restricted bool
}

var modelCatalogs = struct {
	sync.RWMutex
	data map[modelCatalogKey][]byte
}{data: make(map[modelCatalogKey][]byte)}

func writeModelCatalog(envFile string, runtime core.SessionRuntime) (string, error) {
	kind := baseModelCatalogFor(runtime)
	if kind == "" {
		return "", nil
	}
	if envFile == "" {
		return "", fmt.Errorf("codex: model catalog requires a private session directory")
	}
	data, err := cachedModelCatalog(kind, runtime.ToolProfile != "")
	if err != nil {
		return "", err
	}
	name := "deepseek-models.json"
	if kind == nativeWebModelCatalogTag {
		name = "native-web-models.json"
	}
	path := filepath.Join(filepath.Dir(envFile), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("codex: write model catalog: %w", err)
	}
	return path, nil
}

func cachedModelCatalog(kind string, restricted bool) ([]byte, error) {
	const maxCatalogs = 16
	key := modelCatalogKey{kind, restricted}
	modelCatalogs.RLock()
	data := modelCatalogs.data[key]
	modelCatalogs.RUnlock()
	if data != nil {
		return data, nil
	}
	// A new alias must never stall every other session on JSON encoding.
	data, err := buildModelCatalog(kind, restricted)
	if err == nil {
		modelCatalogs.Lock()
		if len(modelCatalogs.data) < maxCatalogs {
			modelCatalogs.data[key] = data
		}
		modelCatalogs.Unlock()
	}
	return data, err
}

func modelDescriptor(data []byte) (map[string]any, error) {
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, fmt.Errorf("codex: decode model descriptor: %w", err)
	}
	if len(catalog.Models) != 1 || catalog.Models[0] == nil {
		return nil, fmt.Errorf("codex: expected one model descriptor")
	}
	return catalog.Models[0], nil
}

func buildModelCatalog(kind string, restricted bool) ([]byte, error) {
	deepseek, err := modelDescriptor(deepseekWebModels)
	if err != nil {
		return nil, err
	}
	models := []map[string]any{deepseek}
	if kind == nativeWebModelCatalogTag {
		sol, err := modelDescriptor(nativeWebModels)
		if err != nil {
			return nil, err
		}
		updated := maps.Clone(sol)
		updated["slug"] = gpt61SolGatewaySlug
		updated["display_name"] = "GPT-6.1 Sol"
		updated["default_reasoning_level"] = "medium"
		updated["use_responses_lite"] = false
		models = []map[string]any{sol, deepseek, updated}
	} else {
		deepseek["slug"] = strings.TrimPrefix(kind, deepSeekConversationCatalogTag)
		deepseek["use_responses_lite"] = false
		deepseek["truncation_policy"] = map[string]any{"mode": "tokens", "limit": deepSeekToolOutputTokens}
		deepseek["auto_compact_token_limit"] = deepSeekAutoCompactTokenLimit
		deepseek["multi_agent_version"] = "v1"
		deepseek["support_verbosity"] = false
		deepseek["default_verbosity"] = nil
		deepseek["supports_image_detail_original"] = false
		delete(deepseek, "model_messages")
		deepseek["base_instructions"] = codexDefaultBaseInstructions
	}
	// Codex ignores the retired apply_patch flag. Remove mutation tools
	// from the descriptor before any bytes are written to the private file.
	if restricted {
		for _, model := range models {
			model["apply_patch_tool_type"] = nil
			model["shell_type"] = "disabled"
		}
	}
	return json.Marshal(map[string]any{"models": models})
}

func (s *appServerSession) SupportsSessionRuntime(runtime core.SessionRuntime) bool {
	if s.isolationKey != runtime.IsolationKey || s.sealed != runtime.Sealed || !sameSkillAllowlist(s.skillAllowlist, runtime.SkillAllowlist) ||
		s.subscription != runtime.UsesSubscription() {
		return false
	}
	if s.subscription {
		s.runtimeMu.RLock()
		samePlan := s.runtime.UserID == runtime.UserID && s.runtime.SubscriptionHarness == runtime.SubscriptionHarness &&
			s.runtime.ExecutionModel() == runtime.ExecutionModel()
		s.runtimeMu.RUnlock()
		if !samePlan {
			return false
		}
		if runtime.SubscriptionHarness == core.SubscriptionHarnessCodex {
			// Official Codex starts without a gateway catalog or helper-model budget.
			// Recheck the sign-in before reuse. A different home needs normal thread resolution.
			plan, err := s.localMachine.subscriptionFor(runtime, s.permissionsProfile)
			return err == nil && plan.home == s.codexHome
		}
	}
	if s.lease != nil {
		s.runtimeMu.RLock()
		r := s.runtime
		s.runtimeMu.RUnlock()
		if r.ToolProfile != runtime.ToolProfile || r.RouteGrant != runtime.RouteGrant || r.LogicalModel != runtime.LogicalModel ||
			r.TaskID != runtime.TaskID || r.ChatSessionID != runtime.ChatSessionID || r.UserID != runtime.UserID ||
			r.WorkspaceID != runtime.WorkspaceID || r.BrandID != runtime.BrandID || r.ModelFunding != runtime.ModelFunding ||
			r.RoutePolicyID != runtime.RoutePolicyID || r.RoutePolicyVersion != runtime.RoutePolicyVersion ||
			r.WorkingDir != runtime.WorkingDir || r.ExecutionProfile != runtime.ExecutionProfile ||
			r.SchedulingClass != runtime.SchedulingClass || r.WebSearch != runtime.WebSearch || r.Scene != runtime.Scene ||
			!sameResearchLimits(r.ResearchLimits, runtime.ResearchLimits) ||
			r.FirstVisitSearch != runtime.FirstVisitSearch || r.ResearchSearchSupplement != runtime.ResearchSearchSupplement ||
			r.ResearchExternalData != runtime.ResearchExternalData || r.GatewayModel != runtime.GatewayModel ||
			!s.ReleaseAfterReply(runtime) {
			return false
		}
	}
	kind := modelCatalogFor(runtime)
	model := strings.TrimSpace(runtime.GatewayModel)
	if model == "" {
		s.runtimeMu.RLock()
		model = s.model
		s.runtimeMu.RUnlock()
	}
	return s.modelCatalogKind == kind && s.startupToolOutputTokens == toolOutputTokensFor(model, kind)
}

func sameResearchLimits(a, b *core.ResearchLimits) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// Codex has no descriptor for any gateway slug, so a model without a catalog runs on
// the generic fallback and every tool output is cut to 10 KB: a fact or skill file, or
// a browser page, loses its middle (a 10-21 GPT-6 Luna turn read one browser note in
// five pieces). Bound output to 8k tokens without replacing the model metadata.
// Catalogs (DeepSeek, native search) keep their own output policies.
func toolOutputTokensFor(model, catalog string) int {
	if catalog == "" && strings.HasPrefix(strings.TrimSpace(model), "tomako/") {
		return 8000
	}
	return 0
}
