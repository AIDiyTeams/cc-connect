package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePlatformPack(t *testing.T, dir, manifest string, skills ...string) {
	t.Helper()
	for _, name := range skills {
		if err := os.MkdirAll(filepath.Join(dir, "skills", name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "skills", name, "SKILL.md"), []byte("---\nname: "+name+"\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if manifest != "" {
		if err := os.WriteFile(filepath.Join(dir, platformSkillsManifest), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLinkPlatformSkills_LinksOnlyListedSkills(t *testing.T) {
	pack, home := t.TempDir(), t.TempDir()
	writePlatformPack(t, pack, `{"version":1,"skills":["brand-update","create-image"]}`, "brand-update", "create-image", "result-writer")
	if err := linkPlatformSkills(home, pack); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"brand-update", "create-image"} {
		if target, err := os.Readlink(filepath.Join(home, "skills", name)); err != nil || target != filepath.Join(pack, "skills", name) {
			t.Fatalf("%s: link %q, %v", name, target, err)
		}
	}
	// A document folder under skills/ is shipped for its links, never loaded.
	if _, err := os.Lstat(filepath.Join(home, "skills", "result-writer")); !os.IsNotExist(err) {
		t.Fatalf("result-writer must not be linked: %v", err)
	}
}

func TestLinkPlatformSkills_KeepsPersonsOwnSkillAndFollowsUpdates(t *testing.T) {
	oldPack, newPack, home := t.TempDir(), t.TempDir(), t.TempDir()
	writePlatformPack(t, oldPack, `{"version":1,"skills":["brand-update","edit-image"]}`, "brand-update", "edit-image")
	writePlatformPack(t, newPack, `{"version":1,"skills":["brand-update","create-image"]}`, "brand-update", "create-image")
	own := filepath.Join(home, "skills", "create-image")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := linkPlatformSkills(home, oldPack); err != nil {
		t.Fatal(err)
	}
	if err := linkPlatformSkills(home, newPack); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(home, "skills", "brand-update")); target != filepath.Join(newPack, "skills", "brand-update") {
		t.Fatalf("brand-update should follow the new app location, got %q", target)
	}
	if _, err := os.Lstat(filepath.Join(home, "skills", "edit-image")); !os.IsNotExist(err) {
		t.Fatalf("a skill the new app no longer ships must be unlinked: %v", err)
	}
	if info, err := os.Lstat(own); err != nil || !info.IsDir() {
		t.Fatalf("the person's own create-image must stay: %v", err)
	}
}

func TestLinkPlatformSkills_CloudHostWithoutManifestIsUntouched(t *testing.T) {
	pack, home := t.TempDir(), t.TempDir()
	writePlatformPack(t, pack, "", "brand-update")
	if err := linkPlatformSkills(home, pack); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "skills")); !os.IsNotExist(err) {
		t.Fatalf("no manifest, no links: %v", err)
	}
	for _, manifest := range []string{`{"version":2,"skills":[]}`, `{"version":1,"skills":["../x"]}`, `{"version":1,"skills":[],"x":1}`} {
		writePlatformPack(t, pack, manifest)
		if err := linkPlatformSkills(home, pack); err == nil {
			t.Fatalf("manifest %s should be refused", manifest)
		}
	}
}

func TestWriteDesktopAgents_RulesThenPersonsOwnAndNeverTheirFile(t *testing.T) {
	pack, home, user := t.TempDir(), t.TempDir(), t.TempDir()
	writePlatformPack(t, pack, `{"version":1,"skills":[]}`)
	if err := os.WriteFile(filepath.Join(pack, desktopRulesFile), []byte("# Tomako 桌面端\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(user, "AGENTS.md")
	if err := os.WriteFile(own, []byte("my rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// linkUserCodexAssets made the brand's AGENTS.md a link to the person's file.
	target := filepath.Join(home, "AGENTS.md")
	if err := os.Symlink(own, target); err != nil {
		t.Fatal(err)
	}
	if err := writeDesktopAgents(home, pack, user); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(target)
	text := string(data)
	if !strings.HasPrefix(text, desktopRulesMarker) || !strings.Contains(text, "# Tomako 桌面端") || !strings.HasSuffix(text, "my rules\n") ||
		strings.Index(text, "# Tomako 桌面端") > strings.Index(text, "my rules") {
		t.Fatalf("rules first, then the person's own instructions:\n%s", text)
	}
	if mine, _ := os.ReadFile(own); string(mine) != "my rules\n" {
		t.Fatalf("the person's own file must not change: %q", mine)
	}
	// A later edit of the person's file reaches the next session.
	if err := os.WriteFile(own, []byte("my new rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeDesktopAgents(home, pack, user); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); !strings.HasSuffix(string(data), "my new rules\n") {
		t.Fatalf("the person's edit should be picked up: %s", data)
	}
}

func TestWriteDesktopAgents_LeavesOtherFilesAndCloudHostsAlone(t *testing.T) {
	pack, home := t.TempDir(), t.TempDir()
	writePlatformPack(t, pack, "")
	if err := os.WriteFile(filepath.Join(pack, desktopRulesFile), []byte("rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeDesktopAgents(home, pack, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("a pack without a manifest writes nothing: %v", err)
	}
	writePlatformPack(t, pack, `{"version":1,"skills":[]}`)
	other := filepath.Join(home, "AGENTS.md")
	if err := os.WriteFile(other, []byte("someone else's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeDesktopAgents(home, pack, ""); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(other); string(data) != "someone else's" {
		t.Fatalf("a file not written by cc-connect must stay: %q", data)
	}
}
