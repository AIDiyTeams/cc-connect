//go:build !windows

package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// tryBrowserSlot takes the first free slot-N.lock in dir without waiting. The
// lock belongs to the open file, so it is released when the bridge closes it or
// exits, and every process on the host that uses dir shares the same slots.
func tryBrowserSlot(dir string, slots int) (func(), bool) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false
	}
	for i := 0; i < slots; i++ {
		file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("slot-%d.lock", i)), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			continue
		}
		if syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return func() {
				_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
				_ = file.Close()
			}, true
		}
		_ = file.Close()
	}
	return nil, false
}
