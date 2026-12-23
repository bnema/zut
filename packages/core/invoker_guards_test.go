package core

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBothBeforeExecuteHooksApply(t *testing.T) {
	for _, refuser := range []string{"neither", "plain", "context"} {
		t.Run(refuser, func(t *testing.T) {
			tool := newMockTool(t)
			tool.EXPECT().Name().Return("x").Maybe()
			if refuser == "neither" {
				tool.EXPECT().Execute(mock.Anything, json.RawMessage(`{"n":3}`), mock.Anything).Return(ToolResult{}, nil).Once()
			}
			tools := NewRegistry(tool)
			agent := NewAgent(nil, "test", "", tools)
			agent.BeforeToolExecute = func(provider.ToolCallBlock) (bool, string, json.RawMessage) {
				return refuser != "plain", "plain", json.RawMessage(`{"n":2}`)
			}
			agent.BeforeToolExecuteContext = func(_ context.Context, call provider.ToolCallBlock) (bool, string, json.RawMessage) {
				require.JSONEq(t, `{"n":2}`, string(call.Arguments))
				return refuser != "context", "context", json.RawMessage(`{"n":3}`)
			}
			result := agent.runOneTool(context.Background(), provider.ToolCallBlock{ID: "c", Name: "x", Arguments: json.RawMessage(`{"n":1}`)}, tools, nil)
			require.Equal(t, refuser != "neither", result.IsError)
		})
	}
}
