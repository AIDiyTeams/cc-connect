package codex

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// An MCP server may ask the person for a few values in the middle of a tool
// call ("elicitation"): which site, which account, a date. The request carries
// a flat JSON Schema. It is shown on the same form card the Agent's own forms
// use, and the answers go back to the server as typed values.

// mcpFormField remembers how one schema property maps back from an answer.
type mcpFormField struct {
	Name     string
	Kind     string            // string, number, integer, boolean, choice, choices
	Choices  map[string]string // option label -> value the server expects
	Required bool
}

// mcpForm turns an elicitation schema into form questions. It reports false for
// a schema this card cannot represent faithfully; the request is then declined
// rather than answered with guessed values.
func mcpForm(server, message string, schema map[string]any) (core.InteractionForm, []core.UserQuestion, []mcpFormField, bool) {
	properties, _ := schema["properties"].(map[string]any)
	if len(properties) == 0 || len(properties) > formMaxFields {
		return core.InteractionForm{}, nil, nil, false
	}
	required := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, name := range list {
			if text, ok := name.(string); ok {
				required[text] = true
			}
		}
	}
	// JSON object keys carry no order; required fields first, then by name.
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if required[names[i]] != required[names[j]] {
			return required[names[i]]
		}
		return names[i] < names[j]
	})

	server = strings.TrimPrefix(strings.TrimPrefix(server, "tomako_desktop_user_"), "tomako_desktop_")
	form := core.InteractionForm{Title: limitRunes(server, 80), Description: limitRunes(strings.TrimSpace(message), 500)}
	if form.Title == "" {
		form.Title = "MCP"
	}
	questions := make([]core.UserQuestion, 0, len(names))
	fields := make([]mcpFormField, 0, len(names))
	for index, name := range names {
		property, _ := properties[name].(map[string]any)
		if property == nil {
			return form, nil, nil, false
		}
		label := strings.TrimSpace(stringArg(property["title"]))
		if label == "" {
			label = name
		}
		question := core.UserQuestion{
			// The card needs a simple id; the server's own name is kept in the field.
			ID:       fmt.Sprintf("field_%d", index+1),
			Question: limitRunes(label, 120),
			HelpText: limitRunes(strings.TrimSpace(stringArg(property["description"])), 300),
			Required: required[name],
		}
		field := mcpFormField{Name: name, Required: required[name]}
		choices := mcpFormChoices(property)
		itemChoices := map[string]any(nil)
		if items, ok := property["items"].(map[string]any); ok {
			itemChoices = items
		}
		switch kind := stringArg(property["type"]); {
		case len(choices) > 0:
			field.Kind, question.InputType = "choice", "single_choice"
			field.Choices = mcpFormOptions(&question, choices)
		case kind == "array" && len(mcpFormChoices(itemChoices)) > 0:
			field.Kind, question.InputType, question.MultiSelect = "choices", "multi_choice", true
			field.Choices = mcpFormOptions(&question, mcpFormChoices(itemChoices))
		case kind == "boolean":
			field.Kind, question.InputType = "boolean", "single_choice"
			field.Choices = mcpFormOptions(&question, [][2]string{{"true", "Yes"}, {"false", "No"}})
		case kind == "number" || kind == "integer":
			field.Kind, question.InputType = kind, "number"
			question.Min, question.Max = numberArg(property["minimum"]), numberArg(property["maximum"])
		case kind == "string":
			field.Kind = "string"
			switch stringArg(property["format"]) {
			case "uri":
				question.InputType = "url"
			case "date":
				question.InputType = "date"
			default:
				question.InputType = "text"
				if length := numberArg(property["maxLength"]); length != nil && *length >= 1 && *length <= 4000 {
					question.MaxLength = int(*length)
					if *length > 200 {
						question.InputType = "textarea"
					}
				}
			}
		default:
			return form, nil, nil, false
		}
		if len(field.Choices) > formMaxOptions {
			return form, nil, nil, false
		}
		questions = append(questions, question)
		fields = append(fields, field)
	}
	return form, questions, fields, true
}

// mcpFormChoices reads the value/label pairs of an enumerated property, in the
// two shapes MCP allows: enum with optional enumNames, or oneOf of const/title.
func mcpFormChoices(property map[string]any) [][2]string {
	if property == nil {
		return nil
	}
	var choices [][2]string
	if values, ok := property["enum"].([]any); ok {
		names, _ := property["enumNames"].([]any)
		for index, value := range values {
			text, ok := value.(string)
			if !ok {
				return nil
			}
			label := text
			if index < len(names) {
				if name, ok := names[index].(string); ok && strings.TrimSpace(name) != "" {
					label = name
				}
			}
			choices = append(choices, [2]string{text, label})
		}
		return choices
	}
	options, _ := property["oneOf"].([]any)
	if options == nil {
		options, _ = property["anyOf"].([]any)
	}
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		value, ok := option["const"].(string)
		if !ok {
			return nil
		}
		label := strings.TrimSpace(stringArg(option["title"]))
		if label == "" {
			label = value
		}
		choices = append(choices, [2]string{value, label})
	}
	return choices
}

func mcpFormOptions(question *core.UserQuestion, choices [][2]string) map[string]string {
	byLabel := map[string]string{}
	for _, choice := range choices {
		label := limitRunes(strings.TrimSpace(choice[1]), 80)
		if label == "" || byLabel[label] != "" {
			label = limitRunes(choice[0], 80)
		}
		byLabel[label] = choice[0]
		question.Options = append(question.Options, core.UserQuestionOption{
			ID: fmt.Sprintf("%s-option-%d", question.ID, len(question.Options)+1), Label: label,
		})
	}
	return byLabel
}

// mcpFormContent reads the person's answers back as the typed values the
// server asked for. ok is false when the form was closed, answered in free
// words, or a required value is missing or not of its type: the server is then
// told the request was cancelled instead of being handed a partial answer.
func mcpFormContent(questions []core.UserQuestion, fields []mcpFormField, result core.PermissionResult) (map[string]any, bool) {
	if !strings.EqualFold(result.Behavior, "allow") {
		return nil, false
	}
	if text, _ := result.UpdatedInput["responseText"].(string); text != "" {
		return nil, false
	}
	answers, _ := result.UpdatedInput["answers"].(map[string]any)
	content := map[string]any{}
	for index, field := range fields {
		raw := appServerRequestUserInputAnswerValues(answers[questions[index].ID])
		values := raw[:0:0]
		for _, answer := range raw {
			if text := strings.TrimSpace(answer); text != "" && text != "__tomako_skipped__" {
				values = append(values, text)
			}
		}
		if len(values) == 0 {
			if field.Required {
				return nil, false
			}
			continue
		}
		switch field.Kind {
		case "choices":
			chosen := make([]string, 0, len(values))
			for _, label := range values {
				value, known := field.Choices[label]
				if !known {
					return nil, false
				}
				chosen = append(chosen, value)
			}
			content[field.Name] = chosen
		case "choice", "boolean":
			value, known := field.Choices[values[0]]
			if !known {
				return nil, false
			}
			if field.Kind == "boolean" {
				content[field.Name] = value == "true"
			} else {
				content[field.Name] = value
			}
		case "number", "integer":
			number, err := strconv.ParseFloat(strings.ReplaceAll(values[0], ",", ""), 64)
			if err != nil || (field.Kind == "integer" && number != float64(int64(number))) {
				return nil, false
			}
			if field.Kind == "integer" {
				content[field.Name] = int64(number)
			} else {
				content[field.Name] = number
			}
		default:
			content[field.Name] = values[0]
		}
	}
	return content, true
}
