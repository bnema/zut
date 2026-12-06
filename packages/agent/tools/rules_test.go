package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bnema/zut/packages/core"
)

func TestRulesToolParsesOperations(t *testing.T) {
	tool := &RulesTool{}
	for raw, want := range map[string]core.RulesOperation{
		`{"action":"add","text":"always sign commits"}`: {Action: "add", Text: "always sign commits"},
		`{"action":"remove","index":2}`:                 {Action: "remove", Index: 2},
		`{"action":"list"}`:                             {Action: "list"},
	} {
		res, err := tool.Execute(context.Background(), json.RawMessage(raw), nil)
		if err != nil || res.IsError {
			t.Fatalf("%s: err=%v result=%+v", raw, err, res)
		}
		if got, ok := res.Details.(core.RulesOperation); !ok || got != want {
			t.Fatalf("%s: details = %#v, want %#v", raw, res.Details, want)
		}
	}
}

func TestRulesToolRejectsBadArguments(t *testing.T) {
	tool := &RulesTool{}
	for _, raw := range []string{`{}`, `{"action":""}`, `{"action":"add","extra":1}`, `not json`, `{"action":"list"} {}`} {
		res, err := tool.Execute(context.Background(), json.RawMessage(raw), nil)
		if err != nil || !res.IsError {
			t.Fatalf("%s accepted: %+v", raw, res)
		}
	}
	if tool.AllowArgumentRewrite() {
		t.Fatal("rules arguments must not be rewritten")
	}
}
