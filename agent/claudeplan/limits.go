package claudeplan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Claude has no command that reads the plan's usage limits; claude reports them
// only while it works, as stream-json rate_limit_event messages. The adapter
// keeps the latest reading of each window in a small file the desktop app
// reads for its usage panel (--limits, a path beside Tomako's own sign-in
// choice, never inside ~/.claude). It holds percentages and reset times only.

// limitWindow is one usage window as the desktop app reads it.
type limitWindow struct {
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    int64   `json:"resetsAt,omitempty"` // unix seconds
	Minutes     int     `json:"minutes"`
}

// limitsFile is what --limits holds.
type limitsFile struct {
	ObservedAt int64                   `json:"observedAt"` // unix seconds of the latest reading
	Status     string                  `json:"status,omitempty"`
	Windows    map[string]*limitWindow `json:"windows"`
}

// windowMinutes names the windows the panel shows; other kinds (per-model
// weekly buckets, overage) are left out.
var windowMinutes = map[string]int{"five_hour": 5 * 60, "seven_day": 7 * 24 * 60}

var limitsMu sync.Mutex

// noteRateLimit records one rate_limit_event's reading in path.
func noteRateLimit(path string, info map[string]any, now time.Time) {
	if path == "" || info == nil {
		return
	}
	limitsMu.Lock()
	defer limitsMu.Unlock()
	var file limitsFile
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &file)
	}
	if file.Windows == nil {
		file.Windows = map[string]*limitWindow{}
	}
	changed := false
	set := func(kind string, utilization any, resetsAt any) {
		minutes, known := windowMinutes[kind]
		used, ok := percentOf(utilization)
		if !known || !ok {
			return
		}
		window := &limitWindow{UsedPercent: used, Minutes: minutes}
		if reset, ok := resetsAt.(float64); ok && reset > 0 {
			window.ResetsAt = int64(reset)
		}
		file.Windows[kind] = window
		changed = true
	}
	if kind, _ := info["rateLimitType"].(string); kind != "" {
		set(kind, info["utilization"], info["resetsAt"])
	}
	if windows, ok := info["unifiedWindows"].(map[string]any); ok {
		for kind, value := range windows {
			if window, ok := value.(map[string]any); ok {
				set(kind, window["utilization"], window["resetsAt"])
			}
		}
	}
	if status, _ := info["status"].(string); status != "" {
		file.Status = status
		changed = true
	}
	if !changed {
		return
	}
	file.ObservedAt = now.Unix()
	data, err := json.Marshal(file)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// percentOf reads a window's utilization: claude passes the API's fraction
// (0.42); a value above 1 is taken as already a percentage.
func percentOf(value any) (float64, bool) {
	number, ok := value.(float64)
	if !ok || number < 0 {
		return 0, false
	}
	if number <= 1 {
		number *= 100
	}
	if number > 100 {
		number = 100
	}
	return number, true
}
