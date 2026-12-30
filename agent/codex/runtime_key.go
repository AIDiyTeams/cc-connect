package codex

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/chenhg5/cc-connect/core"
)

// A plan contains only process-wide settings. Tool and model grants belong
// to a single thread and never participate in the pool key or child environment.
type runtimePlan struct {
	key              [32]byte
	binary, dir      string
	args, env        []string
	catalog          []byte
	auth, executable os.FileInfo
	configHash       [32]byte
	binaryPath       string
}

func (p *runtimePlan) compatible(next *runtimePlan) bool {
	return p.key == next.key && os.SameFile(p.auth, next.auth) && os.SameFile(p.executable, next.executable)
}

// Planning precedes Send. Recheck the material a child would load, outside
// the pool lock, even for a request that waited on somebody else's startup.
func (p *runtimePlan) current() bool {
	home := filepath.Join(p.dir, ".codex")
	for _, dir := range []string{home, filepath.Join(p.dir, ".tmp")} {
		if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
			return false
		}
	}
	if _, err := os.Lstat(filepath.Join(home, "hooks.json")); !os.IsNotExist(err) {
		return false
	}
	same := func(path string, expected os.FileInfo) bool {
		info, err := os.Stat(path)
		return err == nil && os.SameFile(info, expected) && info.Size() == expected.Size() &&
			info.Mode() == expected.Mode() && info.ModTime().Equal(expected.ModTime())
	}
	if !same(p.binaryPath, p.executable) || !same(filepath.Join(home, "auth.json"), p.auth) {
		return false
	}
	config, err := os.ReadFile(filepath.Join(home, "config.toml"))
	return err == nil && sha256.Sum256(config) == p.configHash
}

// An upper bound for test traffic before a memory budget has been assigned.
// Retain only digests of the most recent scopes, never credentials or requests.
type researchWindow struct {
	recent [128]struct {
		key [32]byte
		at  time.Time
	}
	cursor int
}

func (w *researchWindow) observe(key [32]byte, now time.Time) bool {
	for i, entry := range w.recent {
		if entry.key == key && !entry.at.IsZero() {
			w.recent[i].at = now
			return now.Sub(entry.at) < time.Minute
		}
	}
	w.recent[w.cursor].key = key
	w.recent[w.cursor].at = now
	w.cursor = (w.cursor + 1) % len(w.recent)
	return false
}

func (s *appServerSession) planResearchRuntime(r core.SessionRuntime) *runtimePlan {
	if r.ToolProfile != core.ToolProfilePublicResearch {
		return nil
	}
	pool := researchWorkers
	if pool.budgetMB == 0 && os.Getenv("TOMAKO_ENV_NAMESPACE") != "test" {
		return nil
	}
	plan, reason := s.researchPlan(r)
	repeat := false
	if plan != nil {
		pool.mu.Lock()
		repeat = pool.window.observe(plan.key, time.Now())
		pool.mu.Unlock()
	}
	slog.Info("codex research runtime eligibility", "reason", reason, "repeat_60s", repeat, "budgeted", pool.budgetMB > 0)
	if pool.budgetMB == 0 {
		return nil
	}
	return plan
}

func (s *appServerSession) researchPlan(r core.SessionRuntime) (*runtimePlan, string) {
	if len(s.localProjectDirs) > 0 || r.Sealed || s.ownComputer || s.localMachine != nil || s.subscription || s.sealed || r.IsolationKey != "" ||
		s.url != "stdio://" || s.permissionsProfile == "" || s.workingMemory || s.resumeID != "" ||
		r.WorkingDir != "" || r.UsesSubscription() || r.ToolProfile != core.ToolProfilePublicResearch ||
		r.SchedulingClass != "background" || !s.ReleaseAfterReply(r) {
		return nil, "dedicated"
	}
	if r.WorkspaceID == "" || r.BrandID == "" || r.UserID == "" || r.GatewayModel == "" ||
		r.RoutePolicyID == "" || r.RoutePolicyVersion <= 0 || r.RouteGrant == "" ||
		!filepath.IsAbs(s.workDir) || s.codexHome != filepath.Join(s.workDir, ".codex") {
		return nil, "scope"
	}
	env := codexProcessEnv(core.MergeEnv(s.extraEnv, []string{"CODEX_HOME=" + s.codexHome, "TOMAKO_CAPABILITY_BROKER_REQUIRED=1"}))
	if envValue(env, "TOMAKO_ENV_NAMESPACE") == "" {
		return nil, "environment"
	}
	env = slices.DeleteFunc(env, func(v string) bool {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "PATH", "USER", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "CODEX_HOME", "TOMAKO_ENV_NAMESPACE":
			return false
		}
		return true
	})
	slices.Sort(env)
	exe, err := exec.LookPath(s.binary)
	if err != nil {
		return nil, "binary"
	}
	binary, err := filepath.EvalSymlinks(exe)
	if err != nil || !filepath.IsAbs(binary) {
		return nil, "binary"
	}
	for _, dir := range []string{s.workDir, s.codexHome} {
		if real, err := filepath.EvalSymlinks(dir); err != nil || dir != real {
			return nil, "directory"
		}
	}
	// A shared process never inherits per-project hooks, MCP or agent state.
	for _, name := range []string{"config.toml", "auth.json"} {
		info, err := os.Lstat(filepath.Join(s.codexHome, name))
		if err != nil || !info.Mode().IsRegular() {
			return nil, "shared_home"
		}
	}
	if _, err := os.Lstat(filepath.Join(s.codexHome, "hooks.json")); !os.IsNotExist(err) {
		return nil, "custom_config"
	}
	config, err := os.ReadFile(filepath.Join(s.codexHome, "config.toml"))
	var root map[string]any
	if err != nil {
		return nil, "config"
	}
	if _, err = toml.Decode(string(config), &root); err != nil {
		return nil, "config"
	}
	for _, k := range []string{"mcp_servers", "hooks", "plugins", "profiles", "model_catalog_json", "shell_environment_policy"} {
		if _, ok := root[k]; ok {
			return nil, "custom_config"
		}
	}
	if root["default_permissions"] != s.permissionsProfile || len(s.securityStartupArgs) > 0 || len(s.ownHomeArgs) > 0 {
		return nil, "permissions"
	}
	// Process credentials are bound to the current on-disk file generation.
	// Never read the account's token or persist a key outside this bridge.
	var generation []string
	var files []os.FileInfo
	for _, path := range []string{binary, filepath.Join(s.codexHome, "auth.json")} {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, "generation"
		}
		files = append(files, info)
		generation = append(generation, fmt.Sprintf("%s/%d/%d/%v", info.Name(), info.Size(), info.ModTime().UnixNano(), info.Mode()))
	}
	kind := baseModelCatalogFor(r)
	if kind == "" {
		return nil, "catalog"
	}
	data, err := cachedModelCatalog(kind, true)
	if err != nil {
		return nil, "catalog"
	}
	tmp := filepath.Join(s.workDir, ".tmp")
	if err := os.Mkdir(tmp, 0700); err != nil && !os.IsExist(err) {
		return nil, "scratch"
	}
	if info, err := os.Lstat(tmp); err != nil || !info.IsDir() {
		return nil, "scratch"
	}
	args := s.startupArgs()
	// Only the Go lease may execute its read-only dynamic tools. No socket,
	// authority file, workspace mounts or session scratch enter the worker.
	fence := fmt.Sprintf(`permissions = { %q = { filesystem = { ":minimal" = "read", ":workspace_roots" = { "." = "none", ".codex" = "none", ".codex/memories" = "none", ".tmp" = "none" }, "/etc/cc-connect" = "none", "/etc/systemd" = "none" }, network = { enabled = false } } }`, s.permissionsProfile)
	for _, setting := range []string{fence, "features.memories=false", "features.shell_tool=false", "features.unified_exec=false",
		"features.multi_agent=false", "features.multi_agent_v2=false", "features.image_generation=false", "features.tool_search=false",
		"features.hooks=false", "skills.include_instructions=false", "project_doc_max_bytes=0", "web_search=\"disabled\""} {
		args = append(args, "-c", setting)
	}
	identity, err := json.Marshal([]any{r.WorkspaceID, r.BrandID, r.UserID, r.ModelFunding, r.RoutePolicyID, r.RoutePolicyVersion,
		r.GatewayModel, r.LogicalModel, r.ExecutionProfile, r.Scene, r.WebSearch, r.SkillAllowlist, r.FirstVisitSearch, r.ResearchSearchSupplement, r.ResearchExternalData,
		s.workDir, binary, generation, args, env, sha256.Sum256(config), sha256.Sum256(data)})
	if err != nil {
		return nil, "config"
	}
	return &runtimePlan{
		key: sha256.Sum256(identity), dir: s.workDir, args: args, env: env, catalog: data,
		binary: binary, binaryPath: exe, executable: files[0], auth: files[1], configHash: sha256.Sum256(config),
	}, "eligible"
}
