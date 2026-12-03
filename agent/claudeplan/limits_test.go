package claudeplan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readLimits(t *testing.T, path string) limitsFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file limitsFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestRateLimitEventsKeepTheLatestReadingOfEachWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subscription", "claude", "42.limits.json")
	now := time.Unix(1_800_000_000, 0)
	noteRateLimit(path, map[string]any{"status": "allowed", "rateLimitType": "five_hour", "utilization": 0.42, "resetsAt": float64(1_800_003_600)}, now)
	noteRateLimit(path, map[string]any{"status": "allowed_warning", "rateLimitType": "seven_day", "utilization": 81.0, "resetsAt": float64(1_800_400_000)}, now.Add(time.Minute))
	// Per-model buckets and overage are not windows the panel shows.
	noteRateLimit(path, map[string]any{"rateLimitType": "seven_day_opus", "utilization": 0.9}, now.Add(2*time.Minute))
	file := readLimits(t, path)
	five, week := file.Windows["five_hour"], file.Windows["seven_day"]
	if five == nil || five.UsedPercent != 42 || five.ResetsAt != 1_800_003_600 || five.Minutes != 300 {
		t.Fatalf("five_hour = %+v", five)
	}
	if week == nil || week.UsedPercent != 81 || week.ResetsAt != 1_800_400_000 || week.Minutes != 7*24*60 {
		t.Fatalf("seven_day = %+v", week)
	}
	if len(file.Windows) != 2 || file.Status != "allowed_warning" || file.ObservedAt != now.Add(time.Minute).Unix() {
		t.Fatalf("file = %+v", file)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info, err)
	}
}

func TestRateLimitEventWindowsListedTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	noteRateLimit(path, map[string]any{"status": "allowed", "unifiedWindows": map[string]any{
		"five_hour": map[string]any{"utilization": 0.1, "resetsAt": float64(100)},
		"seven_day": map[string]any{"utilization": 0.5, "resetsAt": float64(200)},
	}}, time.Unix(50, 0))
	file := readLimits(t, path)
	if file.Windows["five_hour"].UsedPercent != 10 || file.Windows["seven_day"].ResetsAt != 200 {
		t.Fatalf("file = %+v", file)
	}
}

func TestRateLimitEventWithoutAFileIsIgnored(t *testing.T) {
	noteRateLimit("", map[string]any{"rateLimitType": "five_hour", "utilization": 0.4}, time.Now())
}

func TestParseArgsReadsTheLimitsFile(t *testing.T) {
	opts, err := parseArgs([]string{"--claude", "/app/claude", "--own", "--limits", "/m/42.limits.json"})
	if err != nil || opts.limits != "/m/42.limits.json" || !opts.own {
		t.Fatalf("opts = %+v, %v", opts, err)
	}
}
