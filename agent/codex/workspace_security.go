package codex

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// workspaceSecurityStartupArgs builds process-local overrides for a trusted
// named brand profile. The app-server keeps its existing CODEX_HOME, while its
// sandboxed commands cannot read that home's credentials or session history.
//
// The caller must prepare scratchDir as a real private directory below .tmp
// before launch. brokerPublicDir, when set, must be a private directory outside
// the workspace containing only the session socket and non-secret handles. This
// helper performs no I/O; the caller must reject symlinked directories. Inherited
// profiles are rebuilt by fencedInheritedPermissions so stale host paths and
// local network/socket exceptions cannot survive recursive CLI merging. Broker mode requires the Linux proxy's exact UDS relay and
// read-only child mounts in the matching Codex release.
func workspaceSecurityStartupArgs(profile, workDir, scratchDir, brokerPublicDir, sharedSkillsDir string, excludedSkills ...string) ([]string, error) {
	return scopedWorkspaceSecurityArgs(profile, workDir, scratchDir, brokerPublicDir, sharedSkillsDir, skillScope{excluded: excludedSkills})
}

// scopedWorkspaceSecurityArgs is workspaceSecurityStartupArgs with the part of
// the shared skill library this process may see.
func scopedWorkspaceSecurityArgs(profile, workDir, scratchDir, brokerPublicDir, sharedSkillsDir string, skills skillScope) ([]string, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return nil, nil
	}
	if strings.HasPrefix(profile, ":") || strings.ContainsAny(profile, "\r\n\x00") {
		return nil, fmt.Errorf("codex: workspace security requires a named host profile")
	}
	if !filepath.IsAbs(workDir) || !filepath.IsAbs(scratchDir) ||
		strings.ContainsAny(workDir+scratchDir, "\r\n\x00") {
		return nil, fmt.Errorf("codex: workspace security requires absolute workspace and scratch paths")
	}
	workDir = filepath.Clean(workDir)
	scratchDir = filepath.Clean(scratchDir)
	tmpDir := filepath.Join(workDir, ".tmp")
	rel, err := filepath.Rel(tmpDir, scratchDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("codex: workspace security requires a private scratch child")
	}
	scratchKey := filepath.ToSlash(filepath.Join(".tmp", rel))
	quote := func(value string) string {
		data, _ := json.Marshal(value) // JSON quoted strings are valid TOML basic strings.
		return string(data)
	}
	// :minimal includes /etc for libc, TLS and fonts. Hide only deployment
	// credentials and service definitions; Unix owner mode is not a sandbox
	// boundary because the app-server and its commands use the same UID.
	filesystemRules := `, "/etc/cc-connect" = "none", "/etc/systemd" = "none"`
	inside := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if brokerPublicDir != "" {
		if !filepath.IsAbs(brokerPublicDir) || strings.ContainsAny(brokerPublicDir, "\r\n\x00") {
			return nil, fmt.Errorf("codex: workspace security requires an absolute broker public path")
		}
		brokerPublicDir = filepath.Clean(brokerPublicDir)
		// Keep public handles outside the private state trees and forbid
		// granting an ancestor or workspace-wide read.
		if inside(workDir, brokerPublicDir) || inside(brokerPublicDir, workDir) {
			return nil, fmt.Errorf("codex: broker public directory must be outside the workspace and its ancestors")
		}
		filesystemRules += ", " + quote(brokerPublicDir) + " = " + quote("read")
	}
	if sharedSkillsDir != "" {
		if !filepath.IsAbs(sharedSkillsDir) || strings.ContainsAny(sharedSkillsDir, "\r\n\x00") {
			return nil, fmt.Errorf("codex: workspace security requires an absolute shared Skills path")
		}
		sharedSkillsDir = filepath.Clean(sharedSkillsDir)
		if inside(sharedSkillsDir, workDir) || inside(workDir, sharedSkillsDir) {
			return nil, fmt.Errorf("codex: shared Skills must be independent of the workspace")
		}
		// Exact runtime-package exclusions require no per-command tree scan.
		// Inheritance grants only the active shared root. Keep visual caches,
		// examples, platform-facts and public Skill implementation dependencies.
		var neverVisible []string
		for _, relative := range []string{
			".git", ".github", ".codex", ".agents", "test", "test-fixtures", "docs", "deploy", "archives",
			"AGENTS.md", "CONTRIBUTING.md", "tomako-video-generate.test.mjs",
			"brand-analysis-pipeline.mjs", "onboarding-activation-pipeline.mjs",
			"scripts/signals-x-search-worker.py", "scripts/__pycache__", "skills/brand-name-finder-kit/scripts/__pycache__",
			"skills/result-writer/scripts/__pycache__",
		} {
			neverVisible = append(neverVisible, filepath.Join(sharedSkillsDir, filepath.FromSlash(relative)))
		}
		if skills.allowlisted {
			// Nothing but the listed paths. An exclusion is stated only where an
			// allowed path would otherwise show it: everything else is hidden
			// already, and a mask needs a visible parent to be placed on.
			filesystemRules += ", " + quote(sharedSkillsDir) + " = " + quote("none")
			within := func(path string, roots []string) bool {
				return slices.ContainsFunc(roots, func(root string) bool { return inside(root, path) })
			}
			var allowed []string
			for _, path := range skills.allowed {
				if !filepath.IsAbs(path) || path == sharedSkillsDir || !inside(sharedSkillsDir, path) || strings.ContainsAny(path, "\r\n\x00") {
					return nil, fmt.Errorf("codex: allowed skill path must be inside the shared skills directory")
				}
				if !within(path, neverVisible) {
					allowed = append(allowed, path)
					filesystemRules += ", " + quote(path) + " = " + quote("read")
				}
			}
			for _, path := range neverVisible {
				if within(path, allowed) {
					filesystemRules += ", " + quote(path) + " = " + quote("none")
				}
			}
		} else {
			for _, path := range neverVisible {
				filesystemRules += ", " + quote(path) + " = " + quote("none")
			}
		}
	}
	var disabledSkills []string
	for _, path := range skills.disabledDocs {
		disabledSkills = append(disabledSkills, "{ path = "+quote(path)+", enabled = false }")
	}
	for _, path := range skills.excluded {
		if !filepath.IsAbs(path) || sharedSkillsDir == "" || !inside(filepath.Join(sharedSkillsDir, "skills"), path) || filepath.Dir(path) != filepath.Join(sharedSkillsDir, "skills") {
			return nil, fmt.Errorf("codex: excluded skill must be a direct child of the shared skills directory")
		}
		filesystemRules += ", " + quote(path) + " = " + quote("none")
		disabledSkills = append(disabledSkills, "{ path = "+quote(filepath.Join(path, "SKILL.md"))+", enabled = false }")
	}
	// Codex splits CLI override keys on every dot, without parsing TOML quoted
	// key segments. Keep paths and profile names in the inline table value so
	// dots, quotes and spaces cannot change the permission hierarchy.
	override := fmt.Sprintf(
		"permissions = { %s = { filesystem = { %s = { %s = %s, %s = %s, %s = %s, %s = %s }%s } } }",
		quote(profile), quote(":workspace_roots"),
		quote(".codex"), quote("none"),
		quote(".codex/memories"), quote("write"),
		quote(".tmp"), quote("none"),
		quote(scratchKey), quote("write"),
		filesystemRules,
	)
	args := []string{"-c", override}
	if len(disabledSkills) > 0 {
		args = append(args, "-c", "skills.config = ["+strings.Join(disabledSkills, ", ")+"]")
	}
	if brokerPublicDir != "" {
		// Keep general public web access, but route it through the managed proxy
		// so direct localhost/private connections cannot bypass capability scope.
		// The proxy alone can connect to this session's immutable socket path.
		network := fmt.Sprintf(
			`features.network_proxy = { enabled = true, proxy_url = "http://127.0.0.1:0", enable_socks5 = false, allow_upstream_proxy = false, allow_local_binding = false, dangerously_allow_all_unix_sockets = false, mode = "full", domains = { "*" = "allow" }, unix_sockets = { %s = "allow" } }`,
			quote(filepath.Join(brokerPublicDir, "cap.sock")),
		)
		args = append(args, "-c", network)
	}
	return args, nil
}
