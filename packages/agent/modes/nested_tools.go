package modes

import (
	"time"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/tui"
)

// nestedTools holds the live nested-call state of running tools by call ID.
type nestedTools map[string]*session.LiveTool

func (n *nestedTools) get(id string) *session.LiveTool {
	if *n == nil {
		*n = make(nestedTools)
	}
	if (*n)[id] == nil {
		(*n)[id] = &session.LiveTool{}
	}
	return (*n)[id]
}

// apply updates the view of a tool from one of its execution events and
// returns it, or nil when nothing shown changed.
func (n *nestedTools) apply(ev core.AgentEvent, find func(id string) *tui.ToolCallView, clock func() time.Time) *tui.ToolCallView {
	var tc *tui.ToolCallView
	switch e := ev.(type) {
	case core.EvToolExecutionStarted:
		if tc = find(e.ID); tc == nil || tc.Name != "codemode" {
			return nil // Only codemode shows its run time.
		}
		tc.StartedAt = clock()
	case core.EvNestedToolStarted:
		if tc = find(e.ParentID); tc == nil || tc.Done {
			return nil
		}
		target := e.Target
		if target == "" {
			target = tui.ShortArgs(e.Name, e.Args)
		}
		n.get(e.ParentID).StartNestedCall(e.ID, e.Name, target, clock())
		n.show(tc)
	case core.EvNestedToolResult:
		if tc = find(e.ParentID); tc == nil || tc.Done {
			return nil
		}
		n.get(e.ParentID).FinishNestedCall(e)
		n.show(tc)
	case core.EvToolResult:
		if tc = find(e.ID); tc == nil {
			return nil
		}
		tc.Done, tc.Error, tc.Preview = true, e.Result.IsError, ""
		tc.Result = toolResultText(e.Result)
		tc.Content = append([]provider.Content(nil), e.Result.Content...)
		tc.MutatedFiles = append([]string(nil), e.Result.Context.Mutates...)
		tc.Activity, tc.Running, tc.Timing = e.Result.Activity, nil, e.Result.Timing
		delete(*n, e.ID)
	}
	return tc
}

func (n *nestedTools) show(tc *tui.ToolCallView) {
	tc.Activity, tc.Running, tc.RunningSince = n.get(tc.ID).NestedActivity()
}

// timedToolView copies tc for rendering with its current run times.
func timedToolView(tc tui.ToolCallView, now time.Time) tui.ToolCallView {
	if tc.Done {
		return tc
	}
	if !tc.StartedAt.IsZero() {
		tc.Elapsed = now.Sub(tc.StartedAt)
	}
	tc.RunningElapsed = nil
	for _, since := range tc.RunningSince {
		tc.RunningElapsed = append(tc.RunningElapsed, now.Sub(since))
	}
	return tc
}
