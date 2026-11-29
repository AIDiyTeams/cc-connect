package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The desktop app ships part of the skill library in its own layout
// (SKILLS_OL_DIR): clients, platform documents and a few platform skills.
// desktop-skills.json names the skills a conversation loads; other files under
// skills/ are documents they link to. linkPlatformSkills makes exactly those
// skills visible in a brand's Codex home, as links, so an app update reaches
// every brand at once. A cloud host has no manifest and is left alone.

const platformSkillsManifest = "desktop-skills.json"

func readPlatformSkills(sharedDir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(sharedDir, platformSkillsManifest))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Version int      `json:"version"`
		Skills  []string `json:"skills"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if len(data) > 65536 || decoder.Decode(&manifest) != nil || manifest.Version != 1 {
		return nil, fmt.Errorf("codex: invalid %s", platformSkillsManifest)
	}
	for _, name := range manifest.Skills {
		if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return nil, fmt.Errorf("codex: invalid platform skill name %q", name)
		}
	}
	return manifest.Skills, nil
}

// isPlatformSkillLink reports whether a link in a Codex home was made by
// linkPlatformSkills: it points at <pack>/skills/<name> of some pack.
func isPlatformSkillLink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(path)
	if err != nil || filepath.Base(filepath.Dir(target)) != "skills" {
		return false
	}
	_, err = os.Stat(filepath.Join(filepath.Dir(filepath.Dir(target)), platformSkillsManifest))
	return err == nil
}

func linkPlatformSkills(codexHome, sharedDir string) error {
	if codexHome == "" || sharedDir == "" {
		return nil
	}
	names, err := readPlatformSkills(sharedDir)
	if err != nil || names == nil {
		return err
	}
	dir := filepath.Join(codexHome, "skills")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
		source := filepath.Join(sharedDir, "skills", name)
		if _, err := os.Stat(filepath.Join(source, "SKILL.md")); err != nil {
			return fmt.Errorf("codex: platform skill %s: %w", name, err)
		}
		link := filepath.Join(dir, name)
		if current, err := os.Readlink(link); err == nil && current == source {
			continue
		}
		// Replace only a link this function made (an older app location); a
		// person's own skill of the same name is not touched.
		if isPlatformSkillLink(link) {
			if err := os.Remove(link); err != nil {
				return err
			}
		}
		if err := os.Symlink(source, link); err != nil && !os.IsExist(err) {
			return err
		}
	}
	// A skill a newer app no longer ships is unlinked.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		link := filepath.Join(dir, entry.Name())
		if !wanted[entry.Name()] && isPlatformSkillLink(link) {
			if err := os.Remove(link); err != nil {
				return err
			}
		}
	}
	return nil
}

// The pack also carries the desktop edition of the platform rules that a cloud
// workspace reads as AGENTS.md. A desktop conversation may work in the person's
// own folder, so the rules go into the brand's Codex home AGENTS.md, which
// Codex reads whatever the working folder; the person's own ~/.codex/AGENTS.md
// follows them, re-read at every session start.

const (
	desktopRulesFile   = "desktop-rules.md"
	desktopRulesMarker = "<!-- Tomako desktop rules, written by cc-connect from the app's tool pack -->"
)

func writeDesktopAgents(codexHome, sharedDir, userCodexHome string) error {
	if codexHome == "" || sharedDir == "" {
		return nil
	}
	if names, err := readPlatformSkills(sharedDir); err != nil || names == nil {
		return err // no manifest: not a desktop pack
	}
	target := filepath.Join(codexHome, "AGENTS.md")
	// Only a link (to the person's own file) or a file written here is replaced.
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink == 0 {
		data, err := os.ReadFile(target)
		if err != nil || !strings.HasPrefix(string(data), desktopRulesMarker) {
			return err
		}
	}
	rules, err := os.ReadFile(filepath.Join(sharedDir, desktopRulesFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	content := desktopRulesMarker + "\n\n" + strings.TrimRight(string(rules), "\n") + "\n"
	if userCodexHome != "" && filepath.Clean(userCodexHome) != filepath.Clean(codexHome) {
		if own, err := os.ReadFile(filepath.Join(userCodexHome, "AGENTS.md")); err == nil && strings.TrimSpace(string(own)) != "" {
			content += "\n\n# 用户自己的 Codex 说明（~/.codex/AGENTS.md）\n\n" + string(own)
		}
	}
	if current, err := os.ReadFile(target); err == nil && string(current) == content {
		return nil
	}
	return writeFileAtomic(target, []byte(content), 0o600)
}
