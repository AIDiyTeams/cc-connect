package core

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRegisterAckNamesThePlatformDocumentsThisRuntimeHas(t *testing.T) {
	dir := t.TempDir()
	facts := filepath.Join(dir, "platform-facts")
	if err := os.MkdirAll(facts, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"platform-team-work.md", "AGENTS.md", "README.md", "platform-notes.txt"} {
		if err := os.WriteFile(filepath.Join(facts, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SKILLS_OL_DIR", dir)

	_, wsURL := startTestBridge(t, "")
	conn := dialWS(t, wsURL, nil)
	mustWriteJSON(t, conn, map[string]any{"type": "register", "platform": "portal", "capabilities": []string{"text"}})
	var ack map[string]any
	mustReadJSON(t, conn, &ack)

	var got []string
	caps, _ := ack["runtime_capabilities"].([]any)
	for _, c := range caps {
		if s, _ := c.(string); len(s) > len(platformDocCapabilityPrefix) && s[:len(platformDocCapabilityPrefix)] == platformDocCapabilityPrefix {
			got = append(got, s)
		}
	}
	if want := []string{"platform_doc:platform-team-work.md"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("platform documents = %v, want %v", got, want)
	}
}

func TestPlatformDocCapabilitiesAreEmptyWithoutASharedLibrary(t *testing.T) {
	t.Setenv("SKILLS_OL_DIR", "")
	if got := platformDocCapabilities(); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	t.Setenv("SKILLS_OL_DIR", filepath.Join(t.TempDir(), "missing"))
	if got := platformDocCapabilities(); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
