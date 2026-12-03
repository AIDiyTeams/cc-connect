package codex

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// skillScope is what a session may see of the shared skill library.
type skillScope struct {
	// allowlisted hides the whole library except allowed (absolute real paths).
	allowlisted bool
	allowed     []string
	// disabledDocs are SKILL.md files the Agent must not be offered.
	disabledDocs []string
	// excluded hides single skills of an otherwise visible library.
	excluded []string
}

// allowlistedSkillScope resolves a control-plane allowlist against the library.
// An entry that does not exist, or that leads out of the library, is ignored:
// that hides more, never less.
func allowlistedSkillScope(sharedDir string, allowlist []string) (skillScope, error) {
	scope := skillScope{allowlisted: true}
	if sharedDir == "" {
		return scope, nil
	}
	root, err := filepath.EvalSymlinks(sharedDir)
	if err != nil || !filepath.IsAbs(root) {
		return scope, fmt.Errorf("codex: invalid shared skills root")
	}
	for _, entry := range allowlist {
		path := filepath.Join(root, filepath.FromSlash(entry))
		if path == root || !pathWithin(root, path) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("codex: allowed skill path unavailable", "path", path, "error", err)
			}
			continue
		}
		if resolved == root || !pathWithin(root, resolved) {
			slog.Warn("codex: allowed skill path leads out of the shared library", "path", path)
			continue
		}
		scope.allowed = append(scope.allowed, resolved)
	}
	sort.Strings(scope.allowed)
	scope.allowed = slices.Compact(scope.allowed)
	scope.allowed = slices.DeleteFunc(scope.allowed, func(path string) bool {
		return slices.ContainsFunc(scope.allowed, func(other string) bool { return other != path && pathWithin(other, path) })
	})

	skills := filepath.Join(root, "skills")
	err = filepath.WalkDir(skills, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path == skills && os.IsNotExist(err) {
				return filepath.SkipAll
			}
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "node_modules" || strings.Count(strings.TrimPrefix(path, skills), string(filepath.Separator)) > 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() == "SKILL.md" && !slices.ContainsFunc(scope.allowed, func(allowed string) bool { return pathWithin(allowed, path) }) {
			scope.disabledDocs = append(scope.disabledDocs, path)
		}
		return nil
	})
	if err != nil {
		return scope, fmt.Errorf("codex: list shared skills: %w", err)
	}
	return scope, nil
}

// sameSkillAllowlist: no allowlist and an empty one are different scopes.
func sameSkillAllowlist(a, b []string) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

// skillScopeFor decides what this session's runtime may see of sharedDir.
func skillScopeFor(runtime core.SessionRuntime, sharedDir string) (skillScope, error) {
	if runtime.SkillAllowlist != nil {
		return allowlistedSkillScope(sharedDir, runtime.SkillAllowlist)
	}
	excluded, err := workbenchExcludedSkillPaths(sharedDir, strings.TrimSpace(runtime.ChatSessionID) != "")
	return skillScope{excluded: excluded}, err
}
