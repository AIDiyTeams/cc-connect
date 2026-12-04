//go:build windows

package codex

import "sync"

var windowsBrowserSlots struct {
	sync.Mutex
	held int
}

// tryBrowserSlot keeps the slot count within this process on Windows, where
// the bridge runs alone on a person's computer.
func tryBrowserSlot(_ string, slots int) (func(), bool) {
	windowsBrowserSlots.Lock()
	defer windowsBrowserSlots.Unlock()
	if windowsBrowserSlots.held >= slots {
		return nil, false
	}
	windowsBrowserSlots.held++
	var once sync.Once
	return func() {
		once.Do(func() {
			windowsBrowserSlots.Lock()
			windowsBrowserSlots.held--
			windowsBrowserSlots.Unlock()
		})
	}, true
}
