package codex

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// These are the only transports supplied by the Test desktop. Keep the
// comparison structural: a project layer can add fields to an existing name.
type desktopTool struct {
	Command string
	Args    []string
	Env     map[string]string
	EnvVars []string `toml:"env_vars" json:"env_vars"`
	Cwd     string
	Enabled *bool
}

var errDesktopTools = errors.New("codex: cannot verify desktop tool scope")

func desktopServers(home string) (map[string]desktopTool, error) {
	var config struct {
		Servers map[string]desktopTool `toml:"mcp_servers"`
	}
	if !filepath.IsAbs(home) {
		return nil, errDesktopTools
	}
	_, err := toml.DecodeFile(filepath.Join(home, "config.toml"), &config)
	if err != nil && !os.IsNotExist(err) {
		return nil, errDesktopTools
	}
	return config.Servers, nil
}

// Codex merges overrides into the user's config. Explicitly disable the
// unassigned names in this process, without passing their settings in argv.
func (s *appServerSession) isolateDesktopTools(args []string) ([]string, error) {
	machineHome, err := resolveCodexHomeForConfig("")
	if err != nil {
		return nil, errDesktopTools
	}
	managed, err := desktopServers(machineHome)
	if err != nil {
		return nil, err
	}
	s.testTools = make(map[string]desktopTool)
	for name, tool := range managed {
		if name == "tomako_desktop_browser" || name == "tomako_desktop_computer" || strings.HasPrefix(name, "tomako_desktop_scoped_") {
			s.testTools[name] = tool
		}
	}
	active, err := desktopServers(s.codexHome)
	if err != nil {
		return nil, err
	}
	disabled := make(map[string]any)
	for name := range active {
		if _, managed := s.testTools[name]; !managed {
			disabled[name] = map[string]any{"enabled": false}
		}
	}
	// The table must precede the individual desktop overrides. Placing it
	// last replaces those overrides, but still merges in personal servers.
	overrides := []string{"-c", "features.plugins=false", "-c", "features.apps=false"}
	if len(disabled) > 0 {
		overrides = append(overrides, "-c", "mcp_servers="+inlineTOML(disabled))
	}
	return slices.Insert(args, 1, overrides...), nil
}

// Check the actual merged configuration before starting OR resuming a thread.
// A project-specific or stale connector must not slip through by its name.
func (s *appServerSession) verifyDesktopTools() error {
	var result struct {
		Config *struct {
			Servers  map[string]desktopTool `json:"mcp_servers"`
			Features struct{ Plugins, Apps bool }
		}
	}
	if err := s.requestWithTimeout("config/read", map[string]string{"cwd": s.workDir}, &result, 5*time.Second); err != nil || result.Config == nil || result.Config.Servers == nil || result.Config.Features.Plugins || result.Config.Features.Apps {
		return errDesktopTools
	}
	for name, tool := range result.Config.Servers {
		if tool.Enabled != nil && !*tool.Enabled {
			continue
		}
		want, ok := s.testTools[name]
		if !ok || want.Command == "" || want.Command != tool.Command || !slices.Equal(want.Args, tool.Args) || !maps.Equal(want.Env, tool.Env) || len(tool.EnvVars) > 0 || tool.Cwd != "" {
			return errDesktopTools
		}
	}
	return nil
}
