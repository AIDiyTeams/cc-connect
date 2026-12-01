package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// defaultModelRelayUpstream finds the gateway this host's Codex already uses,
// so the management model relay works without a separate host setting. It
// reads the active model provider from $CODEX_HOME/config.toml (or
// ~/.codex/config.toml) and accepts only a gateway on this machine: the relay
// must never forward to an address outside the host.
func defaultModelRelayUpstream() string {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(userHome, ".codex")
	}
	return modelRelayUpstreamFromCodexConfig(filepath.Join(home, "config.toml"))
}

func modelRelayUpstreamFromCodexConfig(path string) string {
	var cfg struct {
		ModelProvider  string `toml:"model_provider"`
		ModelProviders map[string]struct {
			BaseURL string `toml:"base_url"`
		} `toml:"model_providers"`
	}
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return ""
	}
	provider, ok := cfg.ModelProviders[strings.TrimSpace(cfg.ModelProvider)]
	if !ok {
		return ""
	}
	base, err := url.Parse(strings.TrimSpace(provider.BaseURL))
	if err != nil || base.Scheme != "http" {
		return ""
	}
	switch base.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return base.String()
	default:
		return ""
	}
}
