package core

import (
	"os"
	"path/filepath"
	"strings"
)

// platformDocCapabilityPrefix marks a runtime capability that names one shared
// platform document this process can hand to the Agent.
const platformDocCapabilityPrefix = "platform_doc:"

// platformDocCapabilities announces the shared platform documents installed next
// to this process. An installed app carries its own copy of them, so a client
// that tells the Agent to read a document first checks that this runtime has it.
func platformDocCapabilities() []string {
	dir := strings.TrimSpace(os.Getenv("SKILLS_OL_DIR"))
	if dir == "" {
		return nil
	}
	docs := WorkspaceShareOptions{}.Normalize().PlatformDocs
	entries, err := os.ReadDir(filepath.Join(dir, docs.SourceSubdir))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() && isSharedPlatformFactFile(entry.Name(), docs) {
			out = append(out, platformDocCapabilityPrefix+entry.Name())
		}
	}
	return out
}
