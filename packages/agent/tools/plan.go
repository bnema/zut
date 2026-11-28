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
	PlanToolName = "plan"
	planSchema   = `{
  "type":"object",
  "properties":{
    "action":{"type":"string","enum":["set","add","update","remove","clear","show"],"description":"Plan action to perform."},
    "explanation":{"type":"string","description":"Optional explanation for this plan change."},
    "steps":{"type":"array","description":"Steps for the set and add actions. set replaces the whole checklist and requires at least one step; add appends. Use clear to remove every step.","items":{"type":"object","properties":{"step":{"type":"string","description":"Task step text."},"status":{"type":"string","enum":["pending","in_progress","completed"],"description":"Step status, pending when omitted."}},"required":["step"],"additionalProperties":false}},
    "updates":{"type":"array","minItems":1,"description":"Step edits for the update action, applied together in one call. Every index refers to the plan before the call. When several steps change at the same moment, list them all here instead of making one call per step.","items":{"type":"object","properties":{"index":{"type":"integer","minimum":1,"description":"1-based position of the step to edit."},"status":{"type":"string","enum":["pending","in_progress","completed"],"description":"New status."},"step":{"type":"string","description":"New step text."}},"required":["index"],"additionalProperties":false}},
    "index":{"type":"integer","minimum":1,"description":"1-based step position for the remove action."}
  },
  "required":["action"],
  "additionalProperties":false
}`
)

// PlanTool lets the model maintain a persisted, session-scoped task checklist
// through one CRUD surface. It only parses arguments: core owns the plan state,
// so validation against the current checklist and the model-visible result text
// happen after execution, where that state is available.
type PlanTool struct{}

var _ core.ToolArgumentRewritePolicy = (*PlanTool)(nil)

type planArgs struct {
	Action      *string         `json:"action"`
	Explanation *string         `json:"explanation"`
	Steps       []planArgStep   `json:"steps"`
	Updates     []planArgUpdate `json:"updates"`
	Index       int             `json:"index"`
	// Status and Step are the retired single-step update form. They are not
	// in the schema; they are decoded only so a model copying an old call
	// from its context gets an error naming the current shape.
	Status *string `json:"status"`
	Step   *string `json:"step"`
}

type planArgUpdate struct {
	Index  int     `json:"index"`
	Status string  `json:"status"`
	Step   *string `json:"step"`
}

type planArgStep struct {
	Step   *string `json:"step"`
	Status *string `json:"status"`
}

func (t *PlanTool) Name() string { return PlanToolName }

// AllowArgumentRewrite keeps the displayed checklist identical to the plan the
// model submitted. Guards may still allow or refuse the call.
func (t *PlanTool) AllowArgumentRewrite() bool { return false }

func (t *PlanTool) Description() string {
	return "Maintain a persisted task checklist. Actions: set (replace every step), add, update (edit one or more steps in one call via updates), remove one step, clear, show the current checklist. When several steps change at the same moment, send them in one update call, for example completing step 2 and starting step 3: {\"action\":\"update\",\"updates\":[{\"index\":2,\"status\":\"completed\"},{\"index\":3,\"status\":\"in_progress\"}]}. Several steps may be in_progress at once when work runs in parallel (for example concurrent sub-agents); prefer add/update/remove deltas over re-sending the whole list with set."
}

func (t *PlanTool) Schema() json.RawMessage { return json.RawMessage(planSchema) }

func (t *PlanTool) Execute(_ context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args planArgs
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return planError(), nil
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return planError(), nil
	}
	if args.Action == nil || *args.Action == "" {
		return planError(), nil
	}
	if args.Status != nil || args.Step != nil {
		return core.ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: `plan: update takes updates:[{"index":N,"status":"...","step":"..."}]; top-level status and step are not supported`}},
			IsError: true,
		}, nil
	}

	op := core.PlanOperation{
		Action:      *args.Action,
		Explanation: args.Explanation,
		Index:       args.Index,
	}
	// Index ranges, duplicates, and status values are validated by core against
	// the current plan, which returns actionable messages. The tool only carries
	// the values.
	for _, update := range args.Updates {
		op.Updates = append(op.Updates, core.PlanStepUpdate{
			Index:  update.Index,
			Text:   update.Step,
			Status: core.PlanStepStatus(update.Status),
		})
	}
	for _, step := range args.Steps {
		if step.Step == nil {
			return planError(), nil
		}
		var status core.PlanStepStatus
		if step.Status != nil {
			status = core.PlanStepStatus(*step.Status)
		}
		op.Steps = append(op.Steps, core.PlanStep{Step: *step.Step, Status: status})
	}

	return core.ToolResult{
		// Placeholder content: core replaces it with the summary or listing
		// produced against the current plan.
		Content: []provider.Content{provider.TextBlock{Text: "Plan updated"}},
		Details: op,
	}, nil
}

func planError() core.ToolResult {
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "invalid arguments"}},
		IsError: true,
	}
}
