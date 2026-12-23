package codex

import (
	"strings"
	"testing"
)

func coreProfile(productType string, features ...string) map[string]any {
	list := make([]any, 0, len(features))
	for _, feature := range features {
		list = append(list, feature)
	}
	return map[string]any{"brandName": "BeadPattern", "description": "Turns photos into bead patterns.", "audience": "Bead crafters",
		"productType": productType, "platforms": []any{"Web"}, "keyFeatures": list}
}

// Production 12-03 (beadpattern.net): the model sent "AI SaaS" three times and only heard "invalid".
func TestCoreBrandAnalysisNamesTheRejectedProductTypeAndTheAllowedOnes(t *testing.T) {
	_, err := normalizeCoreBrandAnalysis(coreProfile("AI SaaS", "Photo to pattern", "Color codes", "PDF export"))
	if err == nil || !strings.Contains(err.Error(), `"AI SaaS"`) || !strings.Contains(err.Error(), "SaaS, Software, Hardware") {
		t.Fatalf("err=%v", err)
	}
}

func TestCoreBrandAnalysisNamesTheRejectedPlatform(t *testing.T) {
	profile := coreProfile("SaaS", "Photo to pattern")
	profile["platforms"] = []any{"Website"}
	_, err := normalizeCoreBrandAnalysis(profile)
	if err == nil || !strings.Contains(err.Error(), `"Website"`) || !strings.Contains(err.Error(), "Web, iOS") {
		t.Fatalf("err=%v", err)
	}
}

// The prompt lets a small site report the one or two features its evidence shows; the backend keeps them.
func TestCoreBrandAnalysisKeepsAProfileWithFewerThanThreeFeatures(t *testing.T) {
	clean, err := normalizeCoreBrandAnalysis(coreProfile("SaaS", "Photo to pattern", "Color codes"))
	if err != nil || len(clean["keyFeatures"].([]any)) != 2 {
		t.Fatalf("clean=%v err=%v", clean, err)
	}
	if _, err := normalizeCoreBrandAnalysis(coreProfile("SaaS")); err == nil {
		t.Fatal("a profile without any feature was accepted")
	}
}

func TestCoreBrandAnalysisExplainsFeatureObjectsInsteadOfAskingForMoreFeatures(t *testing.T) {
	profile := coreProfile("SaaS")
	profile["keyFeatures"] = []any{map[string]any{"name": "Observed capability", "evidence": "Verified in FAQ"}}
	_, err := normalizeCoreBrandAnalysis(profile)
	if err == nil || !strings.Contains(err.Error(), "array of strings") || !strings.Contains(err.Error(), "not an object") {
		t.Errorf("unhelpful correction: %v", err)
	}
	profile["keyFeatures"] = []any{"Observed capability (verified in FAQ)"}
	profile["pricing"] = "One-time credits, no recurring grant"
	out, err := normalizeCoreBrandAnalysis(profile)
	if err != nil || out["pricing"] != profile["pricing"] || len(out["keyFeatures"].([]any)) != 1 {
		t.Errorf("valid correction missing: %v", err)
	}
}
