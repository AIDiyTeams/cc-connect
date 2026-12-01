//go:build linux

package codex

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// killProcessesInDir kills this user's processes whose working directory is
// dir or inside it, such as a backgrounded package install, except keep.
func killProcessesInDir(dir string, keep map[int]bool) int {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		root = dir
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	uid := uint32(os.Getuid())
	killed := 0
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || keep[pid] {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		info, err := os.Stat(proc)
		if err != nil {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uid {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(proc, "cwd"))
		if err != nil || !pathWithin(root, cwd) {
			continue
		}
		if syscall.Kill(pid, syscall.SIGKILL) == nil {
			killed++
		}
	}
	return killed
}
