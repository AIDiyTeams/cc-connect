package codex

import (
	"os"
	"path/filepath"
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
