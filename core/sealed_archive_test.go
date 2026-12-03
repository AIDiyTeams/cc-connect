package core

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

var testIsolationKey = strings.Repeat("a1", 32)

func testSealKey(seed byte) SealKey {
	return SealKey(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32)))
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSealedArchiveRoundtrip(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	big := strings.Repeat("0123456789abcdef", sealChunkBytes/16*3) // exactly three chunks of data
	writeTree(t, workspace, map[string]string{
		".codex/sessions/rollout.jsonl": "thread", "outputs/big.bin": big, "empty": "", "run.sh": "#!/bin/sh",
		".codex/tmp/gone": "rebuilt", ".codex/logs_2.sqlite-wal": "rebuilt",
	})
	if err := os.Chmod(filepath.Join(workspace, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"inside": "outputs/big.bin", "shared": "/etc", "up": "../other"} {
		if err := os.Symlink(target, filepath.Join(workspace, link)); err != nil {
			t.Fatal(err)
		}
	}
	// What a session makes unreadable is still part of it; a socket is not.
	writeTree(t, workspace, map[string]string{"locked/file": "kept"})
	if err := os.Chmod(filepath.Join(workspace, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(workspace, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	sealed := workspace + sealedSuffix
	contents := sealedContents{skip: []string{".codex/tmp", ".codex/logs_*.sqlite*"}}
	if err := sealWorkspace(workspace, sealed, testSealKey(1), testIsolationKey, contents); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sealed)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("sealed file mode %v, %v", info.Mode(), err)
	}
	raw, _ := os.ReadFile(sealed)
	for _, plain := range []string{"thread", "rollout.jsonl", "0123456789abcdef0123456789abcdef"} {
		if bytes.Contains(raw, []byte(plain)) {
			t.Fatalf("sealed file holds %q in plain text", plain)
		}
	}
	if err := removeSealedTree(workspace); err != nil {
		t.Fatal(err)
	}
	if err := unsealWorkspace(sealed, workspace, testSealKey(1), testIsolationKey); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{".codex/sessions/rollout.jsonl": "thread", "outputs/big.bin": big, "empty": "", "locked/file": "kept", "inside": big} {
		if got, err := os.ReadFile(filepath.Join(workspace, name)); err != nil || string(got) != want {
			t.Fatalf("%s: %d bytes, %v", name, len(got), err)
		}
	}
	if info, err := os.Stat(filepath.Join(workspace, "run.sh")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("run.sh lost its mode: %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(workspace, "empty-dir")); err != nil || !info.IsDir() {
		t.Fatal("an empty directory was lost")
	}
	for _, name := range []string{"shared", "up", "pipe", ".codex/tmp", ".codex/logs_2.sqlite-wal"} {
		if _, err := os.Lstat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
			t.Fatalf("%s must not be part of the sealed copy", name)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
	// Two archives of the same content share nothing: a fresh key each time.
	other := filepath.Join(dir, "other.sealed")
	if err := sealWorkspace(workspace, other, testSealKey(1), testIsolationKey, contents); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(other)
	if bytes.Equal(raw[len(sealMagic):len(sealMagic)+sealSaltBytes], second[len(sealMagic):len(sealMagic)+sealSaltBytes]) {
		t.Fatal("salt was reused")
	}
}

func TestSealedArchiveRefusesAnythingButTheExactFile(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	writeTree(t, workspace, map[string]string{"a": strings.Repeat("x", 3*sealChunkBytes)})
	sealed := workspace + sealedSuffix
	if err := sealWorkspace(workspace, sealed, testSealKey(1), testIsolationKey, sealedContents{}); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(sealed)
	header := len(sealMagic) + sealSaltBytes
	chunk := sealChunkBytes + sealTagBytes
	flip := func(at int) []byte {
		out := bytes.Clone(good)
		out[at] ^= 1
		return out
	}
	swapped := bytes.Clone(good)
	copy(swapped[header:], good[header+chunk:header+2*chunk])
	copy(swapped[header+chunk:], good[header:header+chunk])
	for name, data := range map[string][]byte{
		"empty": {}, "short header": good[:10], "header only": good[:header], "magic": flip(0), "salt": flip(len(sealMagic)),
		"first chunk": flip(header + 5), "last byte": flip(len(good) - 1), "truncated at a chunk": good[:header+chunk],
		"truncated inside a chunk": good[:len(good)-7], "extended": append(bytes.Clone(good), 0),
		"duplicated end": append(bytes.Clone(good), good[header+3*chunk:]...), "chunks swapped": swapped,
	} {
		t.Run(name, func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "x.sealed")
			if err := os.WriteFile(bad, data, 0o600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(filepath.Dir(bad), "x")
			if err := unsealWorkspace(bad, target, testSealKey(1), testIsolationKey); err == nil {
				t.Fatal("unsealed")
			}
			for _, left := range []string{target, target + sealedStagingSuffix} {
				if _, err := os.Lstat(left); !os.IsNotExist(err) {
					t.Fatalf("%s stays behind", left)
				}
			}
		})
	}
	target := filepath.Join(dir, "target")
	if err := unsealWorkspace(sealed, target, testSealKey(2), testIsolationKey); err == nil {
		t.Fatal("another key unsealed")
	}
	if err := unsealWorkspace(sealed, target, testSealKey(1), strings.Repeat("b", 64)); err == nil {
		t.Fatal("another session's file unsealed")
	}
	if err := os.Symlink(sealed, filepath.Join(dir, "link.sealed")); err != nil {
		t.Fatal(err)
	}
	if err := unsealWorkspace(filepath.Join(dir, "link.sealed"), target, testSealKey(1), testIsolationKey); err == nil {
		t.Fatal("followed a link")
	}
	if err := unsealWorkspace(sealed, workspace, testSealKey(1), testIsolationKey); err == nil {
		t.Fatal("replaced an existing workspace")
	}
}

// sealRawTar seals a hand-made archive, as no session of ours would.
func sealRawTar(t *testing.T, dest string, headers ...*tar.Header) {
	t.Helper()
	var out bytes.Buffer
	sealer, err := newSealWriter(&out, testSealKey(1), testIsolationKey)
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewWriter(sealer)
	for _, header := range headers {
		if err := archive.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(archive, strings.NewReader(strings.Repeat("z", int(header.Size))), header.Size); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []func() error{archive.Close, sealer.Close} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dest, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSealedArchiveNeverLeavesItsWorkspace(t *testing.T) {
	file := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: 3, Mode: 0o600}
	}
	link := func(name, target string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}
	}
	directory := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o700}
	}
	for name, headers := range map[string][]*tar.Header{
		"parent":                {file("../escape")},
		"absolute":              {file("/tmp/cc-connect-escape")},
		"nested parent":         {directory("a"), file("a/../../escape")},
		"absolute link":         {link("l", "/etc")},
		"link out":              {directory("a"), link("a/l", "../../x")},
		"hard link":             {{Typeflag: tar.TypeLink, Name: "h", Linkname: "/etc/passwd"}},
		"device":                {{Typeflag: tar.TypeChar, Name: "c"}},
		"pipe":                  {{Typeflag: tar.TypeFifo, Name: "p"}},
		"write through a link":  {directory("a"), link("l", "a"), file("l")},
		"same file twice":       {file("a"), file("a")},
		"link chain then write": {link("one", "two"), link("two", "one"), file("one/x")},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			sealed := filepath.Join(dir, "ws.sealed")
			sealRawTar(t, sealed, headers...)
			if err := unsealWorkspace(sealed, filepath.Join(dir, "ws"), testSealKey(1), testIsolationKey); err == nil {
				t.Fatal("accepted")
			}
			if left, _ := os.ReadDir(dir); len(left) != 1 {
				t.Fatalf("left behind: %v", left)
			}
		})
	}
}

func TestSealedArchiveIsBounded(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	writeTree(t, workspace, map[string]string{"keep": "kept"})
	// Sparse files: large on paper, nothing on disk.
	grow := func(name string, size int64) {
		path := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	grow(".tmp/huge", maxSealedBytes+1)
	sealed := workspace + sealedSuffix
	if err := sealWorkspace(workspace, sealed, testSealKey(1), testIsolationKey, sealedContents{scratch: []string{".tmp"}}); err != nil {
		t.Fatalf("too much scratch must not cost the session: %v", err)
	}
	target := filepath.Join(dir, "out")
	if err := unsealWorkspace(sealed, target, testSealKey(1), testIsolationKey); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(target, ".tmp")); !os.IsNotExist(err) {
		t.Fatal("scratch over the limit was kept")
	}
	before, _ := os.ReadFile(sealed)
	grow("huge", maxSealedBytes+1)
	if err := sealWorkspace(workspace, sealed, testSealKey(1), testIsolationKey, sealedContents{scratch: []string{".tmp"}}); err == nil {
		t.Fatal("sealed more than the limit")
	}
	if after, _ := os.ReadFile(sealed); !bytes.Equal(before, after) {
		t.Fatal("a failed seal changed the sealed file")
	}
}

func TestSealKeyIsNeverPrinted(t *testing.T) {
	key := testSealKey(7)
	runtime := SessionRuntime{IsolationKey: testIsolationKey, SealKey: key}
	encoded, err := json.Marshal(runtime)
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logged, nil))
	logger.Info("x", "key", key, "runtime", runtime, "pointer", &runtime)
	for _, text := range []string{string(encoded), logged.String(), fmt.Sprint(key), fmt.Sprintf("%v %+v %#v %s %q", runtime, runtime, runtime, key, key)} {
		if strings.Contains(text, string(key)) {
			t.Fatalf("key disclosed: %s", text)
		}
	}
	var decoded SessionRuntime
	if err := json.Unmarshal([]byte(`{"seal_key":"`+string(key)+`"}`), &decoded); err != nil || decoded.SealKey != key {
		t.Fatal("a message's key must decode")
	}
}

func TestValidateSealedRuntime(t *testing.T) {
	good := testSealKey(1)
	for name, tc := range map[string]struct {
		runtime SessionRuntime
		ok      bool
	}{
		"ordinary":           {SessionRuntime{}, true},
		"isolated only":      {SessionRuntime{IsolationKey: testIsolationKey}, true},
		"sealed":             {SessionRuntime{IsolationKey: testIsolationKey, SealKey: good}, true},
		"resumed":            {SessionRuntime{IsolationKey: testIsolationKey, SealKey: good, SealResume: true}, true},
		"resume without key": {SessionRuntime{IsolationKey: testIsolationKey, SealResume: true}, false},
		"no isolation":       {SessionRuntime{SealKey: good}, false},
		"short":              {SessionRuntime{IsolationKey: testIsolationKey, SealKey: good[:42]}, false},
		"padded":             {SessionRuntime{IsolationKey: testIsolationKey, SealKey: good + "="}, false},
		"31 bytes":           {SessionRuntime{IsolationKey: testIsolationKey, SealKey: SealKey(base64.RawURLEncoding.EncodeToString(make([]byte, 31)))}, false},
		"standard alphabet":  {SessionRuntime{IsolationKey: testIsolationKey, SealKey: SealKey(base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 32)))}, false},
	} {
		if err := ValidateSealedRuntime(tc.runtime); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNormalizeSkillAllowlist(t *testing.T) {
	if normalizeSkillAllowlist(nil) != nil {
		t.Fatal("no allowlist became one")
	}
	if got := normalizeSkillAllowlist([]string{}); got == nil || len(got) != 0 {
		t.Fatal("an empty allowlist must stay an allowlist")
	}
	got := normalizeSkillAllowlist([]string{" skills/a ", "skills/b/", "./x.mjs", "../x", "/etc", "", ".", "a/../../b", `a\b`, "a\nb", "a/../c", strings.Repeat("x", 600)})
	if strings.Join(got, ",") != "skills/a,skills/b,x.mjs,c" {
		t.Fatalf("got %q", got)
	}
	var runtime SessionRuntime
	if err := json.Unmarshal([]byte(`{"skill_allowlist":[]}`), &runtime); err != nil || normalizeSessionRuntime(runtime).SkillAllowlist == nil {
		t.Fatal("an empty allowlist from the bridge was read as none")
	}
}
