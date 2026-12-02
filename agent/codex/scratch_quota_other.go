//go:build !linux

package codex

// Cloud conversations run on Linux hosts; elsewhere the quota only empties the directory.
func killProcessesInDir(string, map[int]bool) int { return 0 }
