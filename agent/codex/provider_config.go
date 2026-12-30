package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type providerAuthSource uint8

const (
	inheritProviderAuth providerAuthSource = iota
	providerEnvAuth
	providerFileAuth
)

type providerOverride struct {
	name    string
	section string
	auth    providerAuthSource
}

func newProviderOverride(name, baseURL, wireAPI string, headers map[string]string, auth providerAuthSource) providerOverride {
	if name == "" {
		return providerOverride{}
	}
	return providerOverride{name: name, section: buildProviderSection(name, baseURL, wireAPI, headers, auth), auth: auth}
}

// Materialize the final generation once. Writing an intermediate host-only
// file can race another process starting in this home and invalidates warm
// workers, even when the operator has changed nothing.
func ensureCodexProviderConfig(codexHome, inherited string, provider providerOverride) error {
	if inherited == "" && provider.name == "" {
		return nil
	}
	home, err := resolveCodexHomeForConfig(codexHome)
	if err != nil {
		return fmt.Errorf("codex: resolve codex home: %w", err)
	}
	path := filepath.Join(home, "config.toml")
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("codex: read workspace config %q: %w", path, err)
	}
	content := string(raw)
	if inherited != "" {
		// TOML root keys (including the local model catalog) must precede
		// provider sections. The workspace's own project trust follows them.
		catalog, trust := workspaceModelCatalogSetting(extractTrustOnly(content))
		content = catalog + inherited + "\n"
		if trust != "" {
			content += "\n" + strings.TrimRight(trust, "\n") + "\n"
		}
	}
	if provider.name != "" {
		content = upsertProviderSection(content, provider.name, provider.section)
	}
	if err := syncPrivateConfig(path, raw, content); err != nil {
		return fmt.Errorf("codex: write config.toml: %w", err)
	}
	return nil
}

// Never keep a symlink or a permissive file, even for identical contents.
func syncPrivateConfig(path string, existing []byte, content string) error {
	if string(existing) == content {
		if info, err := os.Lstat(path); err == nil && info.Mode() == 0o600 {
			return nil
		}
	}
	return writeFileAtomic(path, []byte(content), 0o600)
}

// A pooled worker is bound to the credential file generation. Replacing an
// identical private file would invalidate every warm worker on the next turn.
func samePrivateAuth(home string, expected []byte) bool {
	info, err := os.Lstat(filepath.Join(home, "auth.json"))
	if err != nil || info.Mode() != 0o600 || info.Size() != int64(len(expected)) {
		return false
	}
	f, err := os.OpenInRoot(home, "auth.json")
	if err != nil {
		return false
	}
	defer f.Close()
	if current, err := f.Stat(); err != nil || !os.SameFile(info, current) || current.Mode() != 0o600 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	return err == nil && bytes.Equal(data, expected)
}

func ensureCodexAuth(codexHome, apiKey string) error {
	if apiKey == "" {
		return nil
	}
	home, err := resolveCodexHomeForConfig(codexHome)
	if err != nil {
		return fmt.Errorf("codex: resolve codex home: %w", err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return fmt.Errorf("codex: mkdir codex home: %w", err)
	}

	authPath := filepath.Join(home, "auth.json")
	payload := map[string]any{
		"OPENAI_API_KEY": apiKey,
		"auth_mode":      "apikey",
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("codex: marshal auth.json: %w", err)
	}
	data = append(data, '\n')
	if samePrivateAuth(home, data) {
		return nil
	}
	// Inherited auth may be a symlink to the developer's global login. Rename
	// a private file over the link; never follow it and overwrite that login.
	if err := writeFileAtomic(authPath, data, 0o600); err != nil {
		return fmt.Errorf("codex: write auth.json: %w", err)
	}
	slog.Debug("codex: wrote auth.json", "path", authPath)
	return nil
}

func resolveCodexHomeForConfig(explicit string) (string, error) {
	if h := strings.TrimSpace(explicit); h != "" {
		return h, nil
	}
	if h := strings.TrimSpace(os.Getenv("CODEX_HOME")); h != "" {
		return h, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".codex"), nil
}

// ensureCodexHomeInheritedConfig ensures a per-user codex_home shares the host's
// provider/cc-switch configuration without requiring every cc-connect project to
// re-declare providers.
//
//   - Without an explicit provider key, link auth.json to the global login
//     so its key rotations propagate to the workspace.
//   - config.toml CANNOT be symlinked: Codex writes per-user [projects.*] trust
//     entries into it on startup, which would funnel every user's trust into the
//     shared global file. Provider routing is synced on every StartSession.
//     Fenced sessions rebuild only their selected profile from the brand
//     runtime contract; host filesystem grants are not inherited. Per-user
//     trust entries are preserved. Editing the global
//     config.toml's provider section thus takes effect for every user on its next
//     session, giving a single source of truth equivalent to a symlink.
func ensureCodexHomeInheritedConfig(codexHome, permissionsProfile, sharedSkillsDir string, provider providerOverride) error {
	home := strings.TrimSpace(codexHome)
	if home == "" {
		return ensureCodexProviderConfig(home, "", provider)
	}
	globalHome, err := resolveCodexHomeForConfig("")
	if err != nil {
		return err
	}
	if filepath.Clean(globalHome) == filepath.Clean(home) {
		if strings.TrimSpace(permissionsProfile) != "" {
			return fmt.Errorf("codex: fenced session requires a private codex home")
		}
		return ensureCodexProviderConfig(home, "", provider)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return fmt.Errorf("codex: mkdir per-user codex home: %w", err)
	}

	// config.toml: sync provider routing config from global on every call,
	// preserving per-user [projects.*] trust entries.
	globalConfig := filepath.Join(globalHome, "config.toml")
	globalData, readErr := os.ReadFile(globalConfig)
	if readErr != nil && strings.TrimSpace(permissionsProfile) != "" {
		// A fenced task must not silently keep a stale workspace policy when
		// its authoritative configuration is missing or unreadable.
		return fmt.Errorf("codex: read global permission config %q: %w", globalConfig, readErr)
	}
	var inherited string
	if readErr == nil {
		inherited, err = fencedInheritedPermissions(extractProviderConfig(string(globalData)), permissionsProfile, sharedSkillsDir)
		if err != nil {
			return err
		}
	}
	if err := ensureCodexProviderConfig(home, inherited, provider); err != nil {
		return err
	}

	// Never replace an explicitly configured provider's private file with a
	// global login, even temporarily while preparing another session.
	if provider.auth != inheritProviderAuth {
		return nil
	}
	// auth.json: symlink to global so updates propagate to all per-user
	// workspaces. Replace any stale regular-file copy from older versions.
	globalAuth := filepath.Join(globalHome, "auth.json")
	perUserAuth := filepath.Join(home, "auth.json")
	if _, err := os.Stat(globalAuth); err == nil {
		if fi, lerr := os.Lstat(perUserAuth); lerr == nil {
			if fi.Mode()&os.ModeSymlink == 0 {
				if rerr := os.Remove(perUserAuth); rerr == nil {
					if serr := os.Symlink(globalAuth, perUserAuth); serr == nil {
						slog.Debug("codex: replaced auth.json copy with symlink to global", "dst", perUserAuth)
					}
				}
			}
		} else if os.IsNotExist(lerr) {
			if serr := os.Symlink(globalAuth, perUserAuth); serr == nil {
				slog.Debug("codex: symlinked auth.json to global", "dst", perUserAuth, "src", globalAuth)
			}
		}
	}
	return nil
}

// model_catalog_json is a native Codex root setting. The provider config ends in
// a TOML table, so appending this operator-managed workspace setting after it
// silently makes it a provider or permissions field on the next session start.
func workspaceModelCatalogSetting(config string) (setting, rest string) {
	for start := 0; start < len(config); {
		line, _, more := strings.Cut(config[start:], "\n")
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "[") {
			break
		}
		end := start + len(line)
		if more {
			end++
		}
		key, _, ok := strings.Cut(text, "=")
		if ok && strings.TrimSpace(key) == "model_catalog_json" {
			return line + "\n", config[:start] + config[end:]
		}
		start = end
	}
	return "", config
}

// extractTrustOnly returns the per-user-specific parts of a codex config.toml
// ([projects.*] trust sections and any non-shared top-level keys), stripping
// provider routing and permissions config that is re-synced from the global
// config on every StartSession. This keeps per-user trust entries intact while
// preventing stale permission profiles from surviving a security update.
func extractTrustOnly(config string) string {
	var b strings.Builder
	lines := strings.Split(config, "\n")
	inSharedSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inSharedSection = trimmed == "[model_providers]" || trimmed == "[permissions]" ||
				strings.HasPrefix(trimmed, "[model_providers.") || strings.HasPrefix(trimmed, "[permissions.") ||
				strings.HasPrefix(trimmed, "[mcp_servers."+desktopMCPServerPrefix)
			if inSharedSection {
				continue
			}
		}
		if inSharedSection {
			continue
		}
		if !strings.HasPrefix(trimmed, "[") && trimmed != "" {
			if strings.HasPrefix(trimmed, "model_provider") ||
				strings.HasPrefix(trimmed, "model =") ||
				strings.HasPrefix(trimmed, "model_reasoning_effort") ||
				strings.HasPrefix(trimmed, "default_permissions") ||
				strings.HasPrefix(trimmed, "project_root_markers") ||
				strings.HasPrefix(trimmed, "approval_policy") ||
				strings.HasPrefix(trimmed, "sandbox_mode") ||
				strings.HasPrefix(trimmed, "disable_response_storage") {
				continue
			}
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimSpace(b.String())
}

// extractProviderConfig extracts the host-managed runtime config: provider keys,
// fixed permission selection, [model_providers.*], [permissions.*] and the
// desktop app's own MCP servers ([mcp_servers.tomako_desktop_*], e.g. computer
// control on a user's Mac). Other MCP servers and project trust entries remain
// private to each workspace, so cloud hosts inherit exactly what they did.
func extractProviderConfig(config string) string {
	var b strings.Builder
	lines := strings.Split(config, "\n")
	inSharedSection := false
	seenSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			seenSection = true
			inSharedSection = trimmed == "[model_providers]" || trimmed == "[permissions]" ||
				strings.HasPrefix(trimmed, "[model_providers.") || strings.HasPrefix(trimmed, "[permissions.") ||
				strings.HasPrefix(trimmed, "[mcp_servers."+desktopMCPServerPrefix)
		}
		switch {
		case inSharedSection:
			b.WriteString(line + "\n")
		case !seenSection && trimmed != "":
			if strings.HasPrefix(trimmed, "model_provider") ||
				strings.HasPrefix(trimmed, "model =") ||
				strings.HasPrefix(trimmed, "model_reasoning_effort") ||
				strings.HasPrefix(trimmed, "default_permissions") ||
				strings.HasPrefix(trimmed, "project_root_markers") ||
				strings.HasPrefix(trimmed, "approval_policy") ||
				strings.HasPrefix(trimmed, "sandbox_mode") ||
				strings.HasPrefix(trimmed, "disable_response_storage") {
				b.WriteString(line + "\n")
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func buildProviderSection(name, baseURL, wireAPI string, headers map[string]string, auth providerAuthSource) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[model_providers.%s]\n", name)
	fmt.Fprintf(&sb, "name = %q\n", name)
	if baseURL != "" {
		fmt.Fprintf(&sb, "base_url = %q\n", baseURL)
	}
	if auth == providerFileAuth {
		// Fenced processes never inherit API keys. Codex treats a missing
		// env_key as an error before it considers CODEX_HOME/auth.json.
		sb.WriteString("requires_openai_auth = true\n")
	} else {
		sb.WriteString("env_key = \"OPENAI_API_KEY\"\n")
	}
	if wireAPI != "" {
		fmt.Fprintf(&sb, "wire_api = %q\n", wireAPI)
	}
	if len(headers) > 0 {
		fmt.Fprintf(&sb, "\n[model_providers.%s.http_headers]\n", name)
		for _, k := range slices.Sorted(maps.Keys(headers)) {
			fmt.Fprintf(&sb, "%q = %q\n", k, headers[k])
		}
	}
	return sb.String()
}

// upsertProviderSection replaces an existing [model_providers.<name>] section
// or appends a new one at the end of the config content.
func upsertProviderSection(content, name, newSection string) string {
	sectionHeader := fmt.Sprintf("[model_providers.%s]", name)
	subSectionPrefix := fmt.Sprintf("[model_providers.%s.", name)

	if !strings.Contains(content, sectionHeader) {
		trimmed := strings.TrimRight(content, "\n\t ")
		if trimmed == "" {
			return newSection
		}
		return trimmed + "\n\n" + newSection
	}

	idx := strings.Index(content, sectionHeader)

	after := content[idx+len(sectionHeader):]
	end := len(content)
	lines := strings.Split(after, "\n")
	offset := idx + len(sectionHeader)
	for _, line := range lines {
		offset += len(line) + 1
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 0 && trimmed[0] == '[' && !strings.HasPrefix(trimmed, subSectionPrefix) && trimmed != sectionHeader {
			end = offset - len(line) - 1
			break
		}
	}

	return strings.TrimRight(content[:idx], "\n") + "\n\n" + newSection + "\n" + content[end:]
}
