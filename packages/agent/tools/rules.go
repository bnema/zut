package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const (
	RulesToolName = "rules"
	rulesSchema   = `{
  "type":"object",
  "properties":{
    "action":{"type":"string","enum":["add","remove","list"],"description":"add records a durable user instruction, remove deletes one by index, list shows the registry."},
    "text":{"type":"string","description":"One-line instruction for add, worded as close to the user's own words as possible."},
    "index":{"type":"integer","minimum":1,"description":"1-based rule position for remove."}
  },
  "required":["action"],
  "additionalProperties":false
}`
)

// RulesTool lets the model keep a registry of durable user instructions that
// survives compaction verbatim. It only parses arguments: core owns the
// registry, validates the operation, and renders the result.
type RulesTool struct{}

var _ core.ToolArgumentRewritePolicy = (*RulesTool)(nil)

func (t *RulesTool) Name() string { return RulesToolName }

// AllowArgumentRewrite keeps the recorded rule identical to what the model
// submitted. Guards may still allow or refuse the call.
func (t *RulesTool) AllowArgumentRewrite() bool { return false }

func (t *RulesTool) Description() string {
	return "Keep durable user instructions that must survive context compaction. When the user states a standing preference, prohibition, or workflow (for example \"always sign commits\", \"never push before 18:00\"), call add with one line close to their words. Call remove when the user revokes a rule, and list to see indices. Rules are re-shown verbatim after compaction; do not record one-off task details."
}

func (t *RulesTool) Schema() json.RawMessage { return json.RawMessage(rulesSchema) }

func (t *RulesTool) Execute(_ context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args struct {
		Action string `json:"action"`
		Text   string `json:"text"`
		Index  int    `json:"index"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil || args.Action == "" {
		return rulesError(), nil
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return rulesError(), nil
	}
	return core.ToolResult{
		// Placeholder content: core replaces it with the registry listing.
		Content: []provider.Content{provider.TextBlock{Text: "Rules updated"}},
		Details: core.RulesOperation{Action: args.Action, Text: args.Text, Index: args.Index},
	}, nil
}

func rulesError() core.ToolResult {
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "invalid arguments"}},
		IsError: true,
	}
}
