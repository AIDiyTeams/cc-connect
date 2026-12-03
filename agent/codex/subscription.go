package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/chenhg5/cc-connect/core"
)

// A desktop conversation can run its model on the person's own ChatGPT plan.
// Vendor terms allow that only through OpenAI's unmodified Codex, signed in by
// the person in Codex's own login flow. So such a session:
//   - starts the official binary the desktop app names (local_subscription_codex),
//     never this app's Codex fork;
//   - uses a Codex home of its own, where the desktop app ran `codex login`.
//     The bridge never reads, copies or links any sign-in file into it;
//   - names no Tomako model provider, catalog or gateway-backed memory model,
//     and sends no Tomako metadata with model requests (they go to OpenAI).
//
// Everything else (platform tools, skills, AGENTS.md, MCP servers, permission
// mode) is the same as a Tomako-funded desktop conversation.
//
// The person may instead choose the ChatGPT sign-in Codex already has on this
// computer (their own ~/.codex), as they would in Codex itself. Then the
// session runs in that home and writes nothing into it: Tomako's MCP servers
// and permission profiles come as -c overrides, its desktop rules and skills
// as developer instructions, and Disconnect only stops using it.

var errSubscriptionUnavailable = errors.New("codex: this computer cannot run the person's own subscription")

// A conversation on the person's Claude plan runs Anthropic's unmodified
// claude behind this same session (agent/claudeplan): the session starts
// `cc-connect claude-app-server`, which speaks the app-server protocol and
// drives claude. Its sign-in home is a Tomako one (CLAUDE_CONFIG_DIR) or the
// person's own ~/.claude, chosen and checked by the desktop app as for Codex.

// subscriptionSession is how a subscription conversation starts on this machine.
type subscriptionSession struct {
	harness string // core.SubscriptionHarnessCodex or core.SubscriptionHarnessClaude
	binary  string // the official Codex or claude binary
	home    string // its home, where the person signed in
	model   string
	own     bool // home is the person's own ~/.codex or ~/.claude; nothing is written into it
}

// claude reports whether the session runs on the person's Claude plan.
func (sub *subscriptionSession) claude() bool {
	return sub != nil && sub.harness == core.SubscriptionHarnessClaude
}

// subscriptionClaudeHome is the claude config home the desktop app signs the
// account into: <machine dir>/subscription/claude/<userID>.
func (m *localMachine) subscriptionClaudeHome(userID string) string {
	if m == nil || !filepath.IsAbs(m.PermissionFile) || !accountHomeName.MatchString(userID) {
		return ""
	}
	return filepath.Join(filepath.Dir(m.PermissionFile), "subscription", "claude", userID)
}

// subscriptionCodexHome is the Codex home the desktop app signs the account
// into: <machine dir>/subscription/codex/<userID>, next to the account homes.
func (m *localMachine) subscriptionCodexHome(userID string) string {
	if m == nil || !filepath.IsAbs(m.PermissionFile) || !accountHomeName.MatchString(userID) {
		return ""
	}
	return filepath.Join(filepath.Dir(m.PermissionFile), "subscription", "codex", userID)
}

// subscriptionFor returns how to start runtime's conversation on its owner's
// subscription, nil for a Tomako-funded turn, or an error when the turn asks
// for a subscription this computer cannot honour. It never falls back to
// Tomako's gateway: the person chose who pays.
func (m *localMachine) subscriptionFor(runtime core.SessionRuntime, permissionsProfile string) (*subscriptionSession, error) {
	if !runtime.UsesSubscription() {
		return nil, nil
	}
	switch {
	case m == nil || strings.TrimSpace(permissionsProfile) != "":
		return nil, fmt.Errorf("%w: only a conversation on the person's own computer can", errSubscriptionUnavailable)
	case runtime.SubscriptionHarness != core.SubscriptionHarnessCodex && runtime.SubscriptionHarness != core.SubscriptionHarnessClaude:
		return nil, fmt.Errorf("%w: unsupported harness %q", errSubscriptionUnavailable, runtime.SubscriptionHarness)
	case runtime.ExecutionModel() == "":
		return nil, fmt.Errorf("%w: no model was chosen", errSubscriptionUnavailable)
	}
	if runtime.SubscriptionHarness == core.SubscriptionHarnessClaude {
		return m.claudeSubscriptionFor(runtime)
	}
	binary := strings.TrimSpace(m.SubscriptionCodex)
	if !filepath.IsAbs(binary) {
		return nil, fmt.Errorf("%w: OpenAI's Codex is not installed for Tomako", errSubscriptionUnavailable)
	}
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		return nil, fmt.Errorf("%w: OpenAI's Codex is missing at %s", errSubscriptionUnavailable, binary)
	}
	home := m.subscriptionCodexHome(runtime.UserID)
	if home == "" {
		return nil, fmt.Errorf("%w: unknown account", errSubscriptionUnavailable)
	}
	switch m.codexSignInChoice(runtime.UserID) {
	case "off":
		return nil, fmt.Errorf("%w: ChatGPT is disconnected in Tomako on this computer", errSubscriptionUnavailable)
	case "own":
		// Codex may keep this sign-in in the keychain, so only the home itself
		// is checked; the desktop app confirmed the sign-in when connecting.
		own := filepath.Clean(strings.TrimSpace(m.UserCodexHome))
		if info, err := os.Stat(own); !filepath.IsAbs(own) || err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%w: Codex is not signed in on this computer", errSubscriptionUnavailable)
		}
		return &subscriptionSession{harness: core.SubscriptionHarnessCodex, binary: binary, home: own, model: runtime.ExecutionModel(), own: true}, nil
	}
	// Only whether the person has signed in; the file itself is Codex's.
	if _, err := os.Lstat(filepath.Join(home, "auth.json")); err != nil {
		return nil, fmt.Errorf("%w: ChatGPT is not connected in Tomako on this computer", errSubscriptionUnavailable)
	}
	return &subscriptionSession{harness: core.SubscriptionHarnessCodex, binary: binary, home: home, model: runtime.ExecutionModel()}, nil
}

// claudeSubscriptionFor is subscriptionFor for the person's Claude plan. claude
// keeps its sign-in in the keychain, so only the chosen home is checked; the
// desktop app confirmed the sign-in with `claude auth status` when connecting.
func (m *localMachine) claudeSubscriptionFor(runtime core.SessionRuntime) (*subscriptionSession, error) {
	binary := strings.TrimSpace(m.SubscriptionClaude)
	if !filepath.IsAbs(binary) {
		return nil, fmt.Errorf("%w: Anthropic's claude is not installed for Tomako", errSubscriptionUnavailable)
	}
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		return nil, fmt.Errorf("%w: Anthropic's claude is missing at %s", errSubscriptionUnavailable, binary)
	}
	home := m.subscriptionClaudeHome(runtime.UserID)
	if home == "" {
		return nil, fmt.Errorf("%w: unknown account", errSubscriptionUnavailable)
	}
	sub := &subscriptionSession{harness: core.SubscriptionHarnessClaude, binary: binary, home: home, model: runtime.ExecutionModel()}
	switch signInChoice(home) {
	case "off":
		return nil, fmt.Errorf("%w: Claude is disconnected in Tomako on this computer", errSubscriptionUnavailable)
	case "own":
		sub.home, sub.own = filepath.Clean(strings.TrimSpace(m.UserClaudeHome)), true
		if !filepath.IsAbs(sub.home) {
			return nil, fmt.Errorf("%w: Claude is not signed in on this computer", errSubscriptionUnavailable)
		}
		return sub, nil
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: Claude is not connected in Tomako on this computer", errSubscriptionUnavailable)
	}
	return sub, nil
}

// forThread keeps an existing conversation on the sign-in it started with: its
// record is only in that Codex home, and choosing another sign-in is for new
// conversations. Disconnecting (subscriptionFor) still refuses every turn.
func (sub *subscriptionSession) forThread(m *localMachine, userID, threadID string) (*subscriptionSession, error) {
	if sub.claude() {
		// claude resumes from the home the conversation started in; a changed
		// sign-in shows as claude's own "no conversation found" error.
		return sub, nil
	}
	if threadID == "" || threadID == core.ContinueSession || findSessionFile(threadID, sub.home) != "" {
		return sub, nil
	}
	other := &subscriptionSession{harness: sub.harness, binary: sub.binary, model: sub.model, own: !sub.own, home: m.subscriptionCodexHome(userID)}
	if other.own {
		other.home = filepath.Clean(strings.TrimSpace(m.UserCodexHome))
	}
	if !filepath.IsAbs(other.home) || findSessionFile(threadID, other.home) == "" {
		return sub, nil
	}
	if !other.own {
		if _, err := os.Lstat(filepath.Join(other.home, "auth.json")); err != nil {
			return nil, fmt.Errorf("%w: this conversation uses a ChatGPT sign-in that was disconnected; start a new conversation", errSubscriptionUnavailable)
		}
	}
	return other, nil
}

// codexSignInChoice is the sign-in the desktop app recorded for the account
// beside its subscription home (<userID>.json): "own", this computer's existing
// Codex sign-in; "off", none; otherwise the one made in Tomako.
func (m *localMachine) codexSignInChoice(userID string) string {
	home := m.subscriptionCodexHome(userID)
	if home == "" {
		return ""
	}
	return signInChoice(home)
}

// signInChoice reads the choice the desktop app keeps beside a sign-in home.
func signInChoice(home string) string {
	data, err := os.ReadFile(home + ".json")
	if err != nil || len(data) > 1024 {
		return ""
	}
	var choice struct {
		Home string `json:"home"`
	}
	if json.Unmarshal(data, &choice) != nil {
		return ""
	}
	return choice.Home
}

// ownHomeArgs are the -c overrides that give a session in the person's own
// Codex home what the machine's Codex home gives a Tomako conversation: the
// desktop app's MCP servers (not the person's, which their home already has)
// and permission profiles. OpenAI is named as the provider, whatever the
// person's own config chooses, so the turn runs on their ChatGPT plan.
func ownHomeArgs(machineConfig string) ([]string, error) {
	var config map[string]any
	if _, err := toml.Decode(machineConfig, &config); err != nil {
		return nil, fmt.Errorf("codex: read machine config: %w", err)
	}
	args := []string{"-c", `model_provider="openai"`}
	add := func(key string, value any) {
		args = append(args, "-c", key+"="+inlineTOML(value))
	}
	if value, ok := config["default_permissions"]; ok {
		add("default_permissions", value)
	}
	for _, table := range []string{"permissions", "mcp_servers"} {
		entries, _ := config[table].(map[string]any)
		names := make([]string, 0, len(entries))
		for name := range entries {
			if table == "mcp_servers" && (!strings.HasPrefix(name, "tomako_desktop_") || strings.HasPrefix(name, "tomako_desktop_user_")) {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			add(table+"."+tomlKey(name), entries[name])
		}
	}
	return args, nil
}

// inlineTOML writes a decoded TOML value back as an inline value for -c.
func inlineTOML(value any) string {
	switch v := value.(type) {
	case string:
		data, _ := json.Marshal(v) // a JSON string is a TOML basic string
		return string(data)
	case bool:
		return strconv.FormatBool(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = inlineTOML(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []map[string]any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = inlineTOML(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = tomlKey(key) + " = " + inlineTOML(v[key])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		data, _ := json.Marshal(fmt.Sprint(v))
		return string(data)
	}
}

func tomlKey(key string) string {
	if key != "" && strings.Trim(key, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == "" {
		return key
	}
	data, _ := json.Marshal(key)
	return string(data)
}

// ownHomeInstructions are the desktop rules and Tomako skills a session in the
// person's own Codex home would otherwise find in AGENTS.md and skills/.
// Codex reads the person's own AGENTS.md and skills there itself.
func ownHomeInstructions(sharedDir, bundledSkillsDir string) string {
	var b strings.Builder
	if sharedDir != "" {
		if names, err := readPlatformSkills(sharedDir); err == nil && names != nil {
			if rules, err := os.ReadFile(filepath.Join(sharedDir, desktopRulesFile)); err == nil {
				b.WriteString(strings.TrimRight(string(rules), "\n") + "\n\n")
			}
		}
	}
	var skills []string
	if names, err := readPlatformSkills(sharedDir); err == nil {
		for _, name := range names {
			skills = append(skills, filepath.Join(sharedDir, "skills", name, "SKILL.md"))
		}
	}
	if entries, err := os.ReadDir(bundledSkillsDir); err == nil && bundledSkillsDir != "" {
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".") {
				skills = append(skills, filepath.Join(bundledSkillsDir, entry.Name(), "SKILL.md"))
			}
		}
	}
	var listed []string
	for _, file := range skills {
		if _, err := os.Stat(file); err != nil {
			continue
		}
		line := "- " + filepath.Base(filepath.Dir(file))
		if description := skillDescription(file); description != "" {
			line += ": " + description
		}
		listed = append(listed, line+" (file: "+file+")")
	}
	if len(listed) > 0 {
		b.WriteString("## Tomako skills\n\nThese skills are available in this conversation in addition to your own. Before using one, read its SKILL.md in full and follow it.\n\n")
		b.WriteString(strings.Join(listed, "\n") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// skillDescription is a SKILL.md's one-line front-matter description, if any.
func skillDescription(file string) string {
	data, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(data), "---") {
		return ""
	}
	lines := strings.Split(string(data), "\n")[1:]
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			break
		}
		if value, ok := strings.CutPrefix(line, "description:"); ok {
			value = strings.TrimSpace(value)
			if strings.HasPrefix(value, ">") || strings.HasPrefix(value, "|") {
				// A block scalar: its indented lines, folded into one.
				var folded []string
				for _, next := range lines[i+1:] {
					if !strings.HasPrefix(next, " ") && !strings.HasPrefix(next, "\t") {
						break
					}
					folded = append(folded, strings.TrimSpace(next))
				}
				return strings.Join(folded, " ")
			}
			if value == "" {
				return ""
			}
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
			return strings.Trim(value, "'")
		}
	}
	return ""
}

// prepareSubscriptionHome gives the subscription home the desktop app's own
// MCP servers and permission profiles from the machine's Codex home, without
// its Tomako model provider, and keeps the home's own project trust.
func prepareSubscriptionHome(home string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("codex: subscription home: %w", err)
	}
	globalHome, err := resolveCodexHomeForConfig("")
	if err != nil {
		return err
	}
	if filepath.Clean(globalHome) == filepath.Clean(home) {
		return fmt.Errorf("codex: the subscription home must not be the machine's Codex home")
	}
	global, err := os.ReadFile(filepath.Join(globalHome, "config.toml"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("codex: read machine config: %w", err)
	}
	path := filepath.Join(home, "config.toml")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("codex: read subscription config: %w", err)
	}
	return writeFileAtomic(path, []byte(subscriptionConfig(string(global), string(existing))), 0o600)
}

// subscriptionConfig is the machine's host-managed config without any model
// provider or model selection, followed by the subscription home's own trust.
func subscriptionConfig(global, existing string) string {
	// Root keys Codex kept in this home go before every table; its tables
	// (project trust) go last. Our own header is written afresh.
	var root, tables strings.Builder
	inTables := false
	for _, line := range strings.Split(extractTrustOnly(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inTables = true
		}
		switch {
		case inTables:
			tables.WriteString(line + "\n")
		case trimmed != "" && trimmed != subscriptionConfigHeader[0] && trimmed != subscriptionConfigHeader[1]:
			root.WriteString(line + "\n")
		}
	}
	var b strings.Builder
	b.WriteString(subscriptionConfigHeader[0] + "\n" + subscriptionConfigHeader[1] + "\n")
	b.WriteString(root.String())
	inProvider := false
	for _, line := range strings.Split(extractProviderConfig(global), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inProvider = trimmed == "[model_providers]" || strings.HasPrefix(trimmed, "[model_providers.")
		}
		if inProvider || strings.HasPrefix(trimmed, "model_provider") || strings.HasPrefix(trimmed, "model =") ||
			strings.HasPrefix(trimmed, "model_reasoning_effort") {
			continue
		}
		b.WriteString(line + "\n")
	}
	if trust := strings.TrimSpace(tables.String()); trust != "" {
		b.WriteString("\n" + trust + "\n")
	}
	return b.String()
}

var subscriptionConfigHeader = [2]string{
	"# Written by Tomako for conversations on the person's own ChatGPT plan.",
	"# The model provider is OpenAI's default; sign-in belongs to Codex.",
}
