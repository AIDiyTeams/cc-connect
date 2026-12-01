package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelRelayUpstreamFromCodexConfig(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	local := write("model_provider = \"bifrost\"\n[model_providers.bifrost]\nbase_url = \"http://127.0.0.1:11446/v1\"\n")
	if got := modelRelayUpstreamFromCodexConfig(local); got != "http://127.0.0.1:11446/v1" {
		t.Fatalf("local gateway = %q", got)
	}
	remote := write("model_provider = \"x\"\n[model_providers.x]\nbase_url = \"https://api.example.com/v1\"\n")
	if got := modelRelayUpstreamFromCodexConfig(remote); got != "" {
		t.Fatalf("remote gateway must not be relayed, got %q", got)
	}
	if got := modelRelayUpstreamFromCodexConfig(filepath.Join(t.TempDir(), "missing.toml")); got != "" {
		t.Fatalf("missing config = %q", got)
	}
}
