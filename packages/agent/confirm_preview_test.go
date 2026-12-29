package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bnema/zut/packages/agent/extensions"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// A reference unknown at preview time can become valid before execution, when a
// parallel call publishes it, so the user must not be asked to approve it.
func TestFailedPreviewRefusesTheCallWithoutAsking(t *testing.T) {
	dir := t.TempDir()
	assembly := &sessionAssembly{extMgr: extensions.New(dir, dir, "test", "test", "test", nil), gate: core.NewConfirmGate(nil), args: Args{NoYolo: true}}
	registry := tools.NewWebTools()
	call := provider.ToolCallBlock{ID: "1", Name: "web_open", Arguments: json.RawMessage(`{"ref_id":"web-1"}`)}
	ag := assembly.wireAgentExt(context.Background(), core.NewAgent(scriptedToolClient(t, call), "test", "", registry))
	var result core.ToolResult

	require.NoError(t, ag.Prompt(t.Context(), "run", nil, func(ev core.AgentEvent) {
		if e, ok := ev.(core.EvToolResult); ok {
			result = e.Result
		}
	}))

	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(provider.TextBlock).Text, "reference")
}
