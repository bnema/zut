package core

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The child has no Execute expectation: running it fails the test.
func TestNestedCallDoesNotStartAfterItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	child := newMockTool(t)
	child.EXPECT().Name().Return("child").Maybe()
	parent := newMockTool(t)
	parent.EXPECT().Name().Return("parent").Maybe()
	var outcome NestedOutcome
	parent.EXPECT().Execute(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(callCtx context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
		inv, ok := NestedInvokerFrom(callCtx)
		require.True(t, ok)
		outcome = inv.Invoke(ctx, "child", nil)
		return ToolResult{}, nil
	})
	tools := NewRegistry(parent, child)
	agent := NewAgent(nil, "test", "", tools)
	agent.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		if call.Name == "child" {
			cancel()
		}
		return true, "", nil
	}
	agent.runOneTool(context.Background(), provider.ToolCallBlock{ID: "p", Name: "parent"}, tools, nil)
	require.True(t, outcome.Result.IsError)
}
