package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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

var errSubscriptionUnavailable = errors.New("codex: this computer cannot run the person's own subscription")

// subscriptionSession is how a subscription conversation starts on this machine.
type subscriptionSession struct {
	binary string // the official Codex binary
	home   string // its Codex home, where the person signed in
	model  string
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
	case runtime.SubscriptionHarness != core.SubscriptionHarnessCodex:
		return nil, fmt.Errorf("%w: unsupported harness %q", errSubscriptionUnavailable, runtime.SubscriptionHarness)
	case runtime.ExecutionModel() == "":
		return nil, fmt.Errorf("%w: no model was chosen", errSubscriptionUnavailable)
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
	// Only whether the person has signed in; the file itself is Codex's.
	if _, err := os.Lstat(filepath.Join(home, "auth.json")); err != nil {
		return nil, fmt.Errorf("%w: ChatGPT is not connected in Tomako on this computer", errSubscriptionUnavailable)
	}
	return &subscriptionSession{binary: binary, home: home, model: runtime.ExecutionModel()}, nil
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
