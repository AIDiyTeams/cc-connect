package codex

import (
	"os"
	"path/filepath"
	"testing"
)

// The desktop app ships only the tool clients and runs them with its own
// binary; a cloud host keeps finding them in the skill library with `node`.
func TestDesktopToolsComeFromTheAppAndItsRuntime(t *testing.T) {
	skills := t.TempDir()
	tools := t.TempDir()
	for _, dir := range []string{skills, tools} {
		if err := os.WriteFile(filepath.Join(dir, "web-read.mjs"), []byte("//"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(skills, "tomako-image-tool.mjs"), []byte("//"), 0o644); err != nil {
		t.Fatal(err)
	}
	cloud := &appServerSession{extraEnv: []string{"SKILLS_OL_DIR=" + skills}}
	if got := cloud.webReaderScript("web-read.mjs"); got != filepath.Join(skills, "web-read.mjs") {
		t.Fatalf("cloud script = %q", got)
	}
	desktop := &appServerSession{extraEnv: []string{"SKILLS_OL_DIR=" + skills, "TOMAKO_TOOLS_DIR=" + tools}}
	if got := desktop.webReaderScript("web-read.mjs"); got != filepath.Join(tools, "web-read.mjs") {
		t.Fatalf("desktop script = %q", got)
	}
	if got := desktop.imageToolScript(); got != filepath.Join(skills, "tomako-image-tool.mjs") {
		t.Fatalf("a tool missing from the app falls back to the library: %q", got)
	}
	t.Setenv("TOMAKO_TOOL_NODE", "")
	if toolNode() != "node" {
		t.Fatal("cloud hosts run tools with node")
	}
	t.Setenv("TOMAKO_TOOL_NODE", "/Applications/Tomako.app/Contents/Resources/tools/node")
	if toolNode() != "/Applications/Tomako.app/Contents/Resources/tools/node" {
		t.Fatal("the desktop runtime is not used")
	}
}

// A desktop behind a fake-IP proxy must be able to read public pages.
func TestWebReaderSeesTheFakeIPSetting(t *testing.T) {
	t.Setenv("TOMAKO_ALLOW_FAKE_IP_DNS", "1")
	t.Setenv("TOMAKO_DESKTOP_SECRET", "x")
	env := webReadEnv()
	found := false
	for _, entry := range env {
		if entry == "TOMAKO_ALLOW_FAKE_IP_DNS=1" {
			found = true
		}
		if entry == "TOMAKO_DESKTOP_SECRET=x" {
			t.Fatal("unlisted variables must not reach the reader")
		}
	}
	if !found {
		t.Fatal("the fake-IP setting does not reach the reader")
	}
}

