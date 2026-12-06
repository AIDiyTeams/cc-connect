package codex

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The model's own core text reaches the backend whole; the backend rejects what is over a limit so the model can
// rewrite it (a profile one-liner was once stored cut mid-sentence).
func TestCoreBrandAnalysisRelaysTheModelsTextUncut(t *testing.T) {
	oneLiner := strings.Repeat("Squad Fee collects team dues through Venmo, Zelle, Cash App, cash and checks. ", 20)
	features := []any{}
	for _, name := range []string{"Dues", "Reminders", "Rosters", "Payments", "Reports", "Parents", "Teams", "Exports", "Receipts", "Fees"} {
		features = append(features, name)
	}
	_, clean, err := validateBrandAnalysisStage(map[string]any{"stage": "core", "result": map[string]any{
		"productType": "SaaS", "platforms": []any{"Web"}, "audience": "Youth sports coaches",
		"oneLiner": oneLiner, "keyFeatures": append(features, "dues"),
		"categories": []any{"A", "B", "C", "D", "E"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if clean["oneLiner"] != strings.TrimSpace(oneLiner) {
		t.Fatalf("oneLiner cut to %d bytes", len(clean["oneLiner"].(string)))
	}
	if got := len(clean["keyFeatures"].([]any)); got != 10 {
		t.Fatalf("keyFeatures = %d, want all 10 distinct items", got)
	}
	if got := len(clean["categories"].([]any)); got != 5 {
		t.Fatalf("categories = %d, want 5 relayed for the backend to judge", got)
	}
}

func TestBoundedTextNeverSplitsACharacter(t *testing.T) {
	for max := 1; max <= 12; max++ {
		got := boundedText("增长机会研究", max)
		if !utf8.ValidString(got) || len(got) > max || len(got) < max-2 {
			t.Fatalf("max %d gave %q (%d bytes)", max, got, len(got))
		}
	}
}
