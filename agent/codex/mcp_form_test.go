package codex

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func mcpSchema(t *testing.T, raw string) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

// A tool that asks "which site, how many days, include drafts?" gets a form
// card, and the answers return as the typed values its schema names.
func TestMcpFormAsksEachFieldAndReturnsTypedValues(t *testing.T) {
	schema := mcpSchema(t, `{"type":"object","required":["site","days"],"properties":{
		"site":{"type":"string","title":"Site","enum":["prod","test"],"enumNames":["Production","Test"]},
		"days":{"type":"integer","title":"Days","minimum":1,"maximum":90},
		"drafts":{"type":"boolean","title":"Include drafts"},
		"note":{"type":"string","description":"Anything to add","maxLength":500},
		"tags":{"type":"array","items":{"enum":["seo","geo"]}},
		"home":{"type":"string","format":"uri"}}}`)
	form, questions, fields, ok := mcpForm("tomako_desktop_user_posthog", "Which data should I read?", schema)
	if !ok {
		t.Fatal("a flat schema must become a form")
	}
	if form.Title != "posthog" || form.Description != "Which data should I read?" {
		t.Fatalf("form = %+v", form)
	}
	names, types := []string{}, []string{}
	for index, question := range questions {
		names = append(names, fields[index].Name)
		types = append(types, question.InputType)
	}
	if !reflect.DeepEqual(names, []string{"days", "site", "drafts", "home", "note", "tags"}) {
		t.Fatalf("required fields come first, then by name: %v", names)
	}
	if !reflect.DeepEqual(types, []string{"number", "single_choice", "single_choice", "url", "textarea", "multi_choice"}) {
		t.Fatalf("types = %v", types)
	}
	if questions[1].Options[0].Label != "Production" || !questions[0].Required || questions[3].Required {
		t.Fatalf("questions = %+v", questions[:2])
	}

	answers := map[string]any{"field_1": "30", "field_2": "Test", "field_3": "No", "field_6": []any{"seo", "geo"}}
	content, answered := mcpFormContent(questions, fields, core.PermissionResult{Behavior: "allow", UpdatedInput: map[string]any{"answers": answers}})
	want := map[string]any{"days": int64(30), "site": "test", "drafts": false, "tags": []string{"seo", "geo"}}
	if !answered || !reflect.DeepEqual(content, want) {
		t.Fatalf("content = %#v, answered = %v", content, answered)
	}
}

// The tool never receives guessed or partial values.
func TestMcpFormIsCancelledRatherThanHalfAnswered(t *testing.T) {
	schema := mcpSchema(t, `{"type":"object","required":["days"],"properties":{"days":{"type":"integer"},"plan":{"oneOf":[{"const":"free","title":"Free"},{"const":"pro","title":"Pro"}]}}}`)
	_, questions, fields, ok := mcpForm("posthog", "", schema)
	if !ok {
		t.Fatal("expected a form")
	}
	allow := func(input map[string]any) core.PermissionResult {
		return core.PermissionResult{Behavior: "allow", UpdatedInput: input}
	}
	for name, result := range map[string]core.PermissionResult{
		"closed":             {Behavior: "deny"},
		"answered in words":  allow(map[string]any{"responseText": "just use last month"}),
		"required missing":   allow(map[string]any{"answers": map[string]any{"field_2": "Pro"}}),
		"not a whole number": allow(map[string]any{"answers": map[string]any{"field_1": "2.5"}}),
		"unknown choice":     allow(map[string]any{"answers": map[string]any{"field_1": "7", "field_2": "Enterprise"}}),
	} {
		if content, answered := mcpFormContent(questions, fields, result); answered {
			t.Fatalf("%s: answered with %#v", name, content)
		}
	}
	content, answered := mcpFormContent(questions, fields, allow(map[string]any{"answers": map[string]any{"field_1": "7", "field_2": "Pro"}}))
	if !answered || content["plan"] != "pro" || content["days"] != int64(7) {
		t.Fatalf("content = %#v", content)
	}
}

func TestMcpFormDeclinesWhatACardCannotShow(t *testing.T) {
	for name, raw := range map[string]string{
		"nested object": `{"properties":{"address":{"type":"object","properties":{"city":{"type":"string"}}}}}`,
		"no fields":     `{"properties":{}}`,
		"untyped":       `{"properties":{"x":{}}}`,
	} {
		if _, _, _, ok := mcpForm("s", "", mcpSchema(t, raw)); ok {
			t.Fatalf("%s must be declined", name)
		}
	}
}
