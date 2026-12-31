package subagents

import (
	"path/filepath"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewContextUsage(t *testing.T) {
	assert.Nil(t, NewContextUsage(0, 1000, 0))
	assert.Equal(t, &ContextUsage{UsedTokens: 850, MaxTokens: 1000, Percent: 85}, NewContextUsage(850, 1000, 0))
	// A known size keeps a visible percentage.
	assert.Equal(t, 1, NewContextUsage(1, 1000, 0).Percent)
	assert.Equal(t, "unknown, compactions: 2", NewContextUsage(0, 1000, 2).String())
}

func TestCompletionUpdateReportsContext(t *testing.T) {
	completion := (ResidentCompletion{ChildID: "child", Task: "task", Context: NewContextUsage(231000, 272000, 1)}).Completion()

	assert.Contains(t, FormatCompletionUpdate([]Completion{completion}, ""),
		"child: completed — task\n  context: 84% (231000/272000 tokens), compactions: 1")
}

func TestCompactionCountSurvivesReconciliation(t *testing.T) {
	root := t.TempDir()
	journal, err := OpenResidentJournal(root, "compacted")
	require.NoError(t, err)
	spec := ResidentChildSpec{ID: "compacted", SessionID: "session", Provider: "openai", Model: "gpt-5"}
	require.NoError(t, journal.Accept(spec, "task"))
	journal.ConfigureUsage(1000, false)
	require.NoError(t, journal.AcceptFollowUp(spec, "turn-1", "follow up"))
	require.NoError(t, journal.RecordTurnStarted(spec, "turn-1"))
	live := newResidentLiveProjection()
	journal.SetEventObserver(func(event core.AgentEvent) { live.Apply(event) })
	usage := provider.Usage{InputTokens: 900}
	require.NoError(t, journal.RecordAgentEvent(core.EvUsage{Usage: usage, Cumulative: usage}))
	assert.Equal(t, 900, live.Snapshot().ContextUsed)

	require.NoError(t, journal.RecordCompacted([]provider.Message{{
		Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "summary"}},
	}}))

	// The measured size described the replaced transcript.
	assert.Zero(t, live.Snapshot().ContextUsed)
	assert.Equal(t, 1, live.Snapshot().Compactions)
	dir := journal.Dir()
	require.NoError(t, journal.Close())
	stored, err := ReadResidentMetadata(filepath.Join(dir, residentMetadataName))
	require.NoError(t, err)
	assert.Equal(t, 1, stored.Compactions)
	assert.Zero(t, stored.ContextUsed)

	rebuilt, err := ReconcileResidentJournal(filepath.Join(root, spec.ID))
	require.NoError(t, err)
	assert.Equal(t, 1, rebuilt.Compactions)
	assert.Zero(t, rebuilt.ContextUsed)

	// A resumed child keeps counting from the stored value.
	resumed, err := OpenResidentJournal(root, spec.ID)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, resumed.Close()) })
	assert.Equal(t, 1, resumed.ConfigureUsage(1000, false).Compactions)
}
