package codex

import (
	"encoding/json"
	"fmt"
	"path/filepath"
)

// A desktop conversation reaches Tomako's own services through the session's
// capability broker, as a fenced cloud workspace does, while every other
// destination keeps the mode the person chose. The model's sandboxed commands
// hold only broker handles, never the turn's capability tokens.
//
// Codex builds its managed network proxy only for a session whose sandbox
// allows network when the session starts. Each desktop turn still sends the
// person's own sandbox policy with network off; Codex then routes commands'
// traffic through the proxy, which allows no domain, and macOS's sandbox
// admits a direct connection to this one socket. Full access runs commands
// without a sandbox or proxy. Turning network on per turn instead would bypass
// the proxy entirely, since Codex never starts it later. With no domain
// allowed the proxy refuses other hosts outright and asks for no per-host
// approval, so anything else still reaches the person as today's escalation.
func desktopChannelStartupArgs(socket string) []string {
	if dir, err := filepath.EvalSymlinks(filepath.Dir(socket)); err == nil {
		socket = filepath.Join(dir, filepath.Base(socket))
	}
	quoted, _ := json.Marshal(socket) // JSON quoted strings are valid TOML basic strings.
	return []string{
		"-c", "sandbox_workspace_write.network_access=true",
		"-c", fmt.Sprintf(`features.network_proxy = { enabled = true, proxy_url = "http://127.0.0.1:0", enable_socks5 = false, allow_upstream_proxy = false, allow_local_binding = false, dangerously_allow_all_unix_sockets = false, mode = "full", unix_sockets = { %s = "allow" } }`, quoted),
	}
}
