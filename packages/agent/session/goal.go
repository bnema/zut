package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/google/uuid"
)

type goalRun struct {
	id, goalID string
	tokens     uint64
	hadTool    bool
}
type goalState struct {
	controller                        *Controller
	run                               *goalRun
	interruptedID, interruptedMission string
	armed                             bool
	// waitingResidents records that only running sub-agents held back a
	// continuation, so it starts once they are done. A turn start, a goal
	// command or a new conversation clears it.
	waitingResidents bool
	plan             map[string]core.PlanUpdate
}

// initGoal seeds projections before the actor accepts commands. Assembly supplies
// InitialPlanSnapshots using core.PlanUpdateSnapshots on the full transcript,
// never on the resumed agent's potentially trimmed message window.
func (c *Controller) initGoal() {
	c.goal.controller = c
	if c.deps.SessionStore != nil {
		c.goal.plan = clonePlan(c.deps.SessionStore.InitialPlanSnapshots())
	}
}
func (c *Controller) goalProjection() (*GoalSummary, *PlanStepSummary) {
	var summary *GoalSummary
	if g := c.currentGoal(); g != nil {
		summary = &GoalSummary{Objective: g.Objective, Status: string(g.Status)}
	}
	if c.deps.SessionStore != nil {
		steps := c.deps.SessionStore.CurrentPlan()
		for idx, step := range steps {
			if step.Status == core.PlanInProgress {
				return summary, &PlanStepSummary{Index: idx + 1, Total: len(steps), Text: step.Step}
			}
		}
	}
	return summary, nil
}
func (c *Controller) publishGoal() {
	g := c.currentGoal()
	status := ""
	if g != nil {
		status = string(g.Status)
	}
	c.publish(EvGoal, GoalEvent{Goal: g, Status: status, History: c.goalHistory()})
}

// goalHistory clones the persisted goal history (nil without a store).
func (c *Controller) goalHistory() []core.SessionGoal {
	if c.deps.SessionStore == nil {
		return nil
	}
	var out []core.SessionGoal
	for _, g := range c.deps.SessionStore.CurrentGoalHistory() {
		out = append(out, *cloneGoal(&g))
	}
	return out
}
func cloneGoal(g *core.SessionGoal) *core.SessionGoal {
	if g == nil {
		return nil
	}
	v := *g
	if g.TokenBudget != nil {
		b := *g.TokenBudget
		v.TokenBudget = &b
	}
	return &v
}
func clonePlan(p map[string]core.PlanUpdate) map[string]core.PlanUpdate {
	out := make(map[string]core.PlanUpdate, len(p))
	for k, v := range p {
		v.Plan = append([]core.PlanStep(nil), v.Plan...)
		v.Changed = append([]int(nil), v.Changed...)
		if v.Explanation != nil {
			text := *v.Explanation
			v.Explanation = &text
		}
		out[k] = v
	}
	return out
}
func (s *goalState) snapshotInto(out *Snapshot) {
	out.Plan = clonePlan(s.plan)
	if s.controller == nil || s.controller.deps.SessionStore == nil {
		return
	}
	store := s.controller.deps.SessionStore
	out.GoalHistory = s.controller.goalHistory()
	if g := store.CurrentGoal(); g != nil {
		out.Info.Goal = &GoalSummary{Objective: g.Objective, Status: string(g.Status)}
	}
}
func (c *Controller) currentGoal() *core.SessionGoal {
	if c.deps.SessionStore == nil {
		return nil
	}
	return cloneGoal(c.deps.SessionStore.CurrentGoal())
}
func (c *Controller) saveGoal(g *core.SessionGoal, runtime bool) error {
	var err error
	if runtime {
		err = c.deps.SessionStore.PersistGoalRuntime(cloneGoal(g))
	} else {
		err = c.deps.SessionStore.PersistGoal(cloneGoal(g))
	}
	if err != nil {
		return err
	}
	c.publishGoal()
	return nil
}

// SetGoal persists an explicit goal lifecycle command before scheduling work.
func (c *Controller) SetGoal(ctx context.Context, command GoalCommand) error {
	var result error
	err := c.call(ctx, func() { result = c.setGoal(command) })
	if err != nil {
		return err
	}
	return result
}
func (c *Controller) setGoal(command GoalCommand) error {
	if c.deps.SessionStore == nil {
		return errors.New("goal: session persistence is unavailable")
	}
	g := c.currentGoal()
	wake := false
	switch command.Op {
	case "set":
		objective := strings.TrimSpace(command.Objective)
		if objective == "" {
			return errors.New("goal: objective is required")
		}
		g = &core.SessionGoal{Objective: objective, Status: core.GoalActive, Owner: core.GoalOwnerUser}
		if b := c.deps.GoalMaxTokenBudget; b != nil && *b > 0 {
			v := *b
			g.TokenBudget = &v
		}
		wake = true
	case "clear":
		g = nil
	case "pause", "resume", "complete":
		if g == nil {
			return errors.New("goal: no goal")
		}
		g.Reason = ""
		switch command.Op {
		case "pause":
			g.Status = core.GoalPaused
		case "resume":
			g.Status = core.GoalActive
			wake = true
		case "complete":
			g.Status = core.GoalDone
		}
	default:
		return fmt.Errorf("goal: unknown operation %q", command.Op)
	}
	if err := c.saveGoal(g, false); err != nil {
		return err
	}
	c.goal.armed, c.goal.waitingResidents = false, false
	if wake {
		return c.continueGoal()
	}
	return nil
}
func (c *Controller) continueGoal() error {
	g := c.currentGoal()
	if g == nil || g.Status != core.GoalActive || strings.TrimSpace(g.Objective) == "" || c.goal.armed || c.goal.run != nil || c.turnSeam.isBusy() {
		return nil
	}
	if c.residentSeam.residentsRunning() {
		c.goal.waitingResidents = true
		return nil
	}
	if g.TokenBudget != nil && g.TokensUsed >= *g.TokenBudget {
		g.Status = core.GoalBudgetLimited
		g.Reason = "configured token budget exhausted"
		g.ContinuationID = ""
		return c.saveGoal(g, false)
	}
	// A lease from a previous daemon has no associated running turn. Replacing
	// it here recovers the active goal without starting work during restore.
	run := &goalRun{id: uuid.NewString(), goalID: g.ID}
	g.ContinuationID = run.id
	if err := c.saveGoal(g, true); err != nil {
		return err
	}
	c.goal.run = run
	c.goal.waitingResidents = false
	text := g.Objective + "\n\nContinue working autonomously toward this active goal. Do not stop at a progress update. Continue until the goal is complete or blocked, then call update_goal. If the current objective has become invalid and a replacement is necessary, you may supersede it only with a concrete objective inside the same mission; never use superseded to avoid difficult work or broaden scope."
	if g.ConsecutiveNoProgressTurns > 0 {
		text += " You ended the prior continuation without taking a concrete action. Inspect the current state and take the next action now; do not merely say that you will continue."
	}
	if g.ID != "" {
		text += " When superseding this goal, use goal_id " + g.ID + "."
	}
	if g.MissionID != "" {
		text += " When setting a next goal, use mission_id " + g.MissionID + " and keep it within the same user mission."
	}
	if err := c.turnSeam.startTurn(Input{Origin: InputOriginGoal, Text: text}); err != nil {
		c.goal.run = nil
		g.ContinuationID = ""
		if cleanup := c.saveGoal(g, true); cleanup != nil {
			return fmt.Errorf("%w (clear lease: %v)", err, cleanup)
		}
		return err
	}
	return nil
}

// resumeWaitingGoal starts a continuation that waited for sub-agents when no
// report turn did: their end may have produced no report for the model. Call
// it only when the session is idle with an empty queue.
func (c *Controller) resumeWaitingGoal() {
	if !c.goal.waitingResidents {
		return
	}
	c.goal.waitingResidents = false
	if err := c.continueGoal(); err != nil {
		c.goalError(err)
	}
}

// endGoalWait runs when the user stops the work in progress, so that stopping
// never starts the goal later. It gives up a wait that is already over, and one
// whose turn would take held reports to the model; call it after holdUpdates.
// A wait for running sub-agents with no report held stays.
func (c *Controller) endGoalWait() {
	reportHeld := slices.ContainsFunc(c.turn.held, func(m core.QueuedMessage) bool {
		return residentReport(m.HostEvent, InputOrigin(m.Origin))
	})
	if reportHeld || !c.residentSeam.residentsRunning() {
		c.goal.waitingResidents = false
	}
}

func (c *Controller) goalAfterTurn(end core.EvTurnEnd) {
	run := c.goal.run
	c.goal.run = nil
	if run != nil {
		g := c.currentGoal()
		if g != nil && g.ID == run.goalID {
			g.ContinuationID = ""
			g.TokensUsed += run.tokens
			runtime := true
			if g.Status == core.GoalActive {
				if terminalGoalError(end) {
					// A failed continuation cannot make progress by rescheduling itself.
					g.Status = core.GoalBlocked
					if errors.Is(end.Err, core.ErrRepetitiveLoop) {
						g.Status = core.GoalStalled
					}
					g.Reason = end.Err.Error()
					runtime = false
				} else if g.TokenBudget != nil && g.TokensUsed >= *g.TokenBudget {
					g.Status = core.GoalBudgetLimited
					g.Reason = "configured token budget exhausted"
					runtime = false
				} else if end.Err == nil && end.Stop != provider.StopLength && end.Stop != provider.StopAborted {
					if run.hadTool {
						g.ConsecutiveNoProgressTurns = 0
					} else {
						g.ConsecutiveNoProgressTurns++
					}
					if g.ConsecutiveNoProgressTurns >= 2 {
						g.Status = core.GoalStalled
						g.Reason = "agent ended consecutive continuations without a concrete action"
						runtime = false
					}
				}
			}
			if err := c.saveGoal(g, runtime); err != nil {
				c.goalError(err)
				return
			}
		}
	}
	if end.Err != nil || end.Stop == provider.StopAborted {
		return
	}
	if err := c.continueGoal(); err != nil {
		c.goalError(err)
	}
}
func terminalGoalError(end core.EvTurnEnd) bool {
	return end.Err != nil && !errors.Is(end.Err, context.Canceled) && end.Stop != provider.StopAborted
}
func (c *Controller) goalError(err error) {
	c.publish(EvNote, NoteEvent{Note: Note{Level: "error", Text: err.Error()}})
}
func (c *Controller) goalIdle() bool {
	g := c.currentGoal()
	return g == nil || g.Status != core.GoalActive
}
func (s *goalState) observe(ev core.AgentEvent) {
	switch e := ev.(type) {
	case core.EvToolResult:
		if _, ok := tools.GoalUpdateFromResult(e.Result); ok && s.controller != nil {
			c := s.controller
			g := c.currentGoal()
			if g == nil || g.Status != core.GoalActive || g.ID != s.interruptedID || g.MissionID != s.interruptedMission {
				s.armed = false
			}
			c.publishGoal()
		}

	case core.EvUsage:
		if s.run != nil {
			for _, n := range []int{e.Usage.InputTokens, e.Usage.OutputTokens, e.Usage.CacheReadTokens, e.Usage.CacheWriteTokens} {
				if n > 0 {
					s.run.tokens += uint64(n)
				}
			}
		}
	case core.EvToolCall:
		if s.run != nil && e.Name != "update_goal" {
			s.run.hadTool = true
		}
	case core.EvPlanUpdate:
		if s.plan == nil {
			s.plan = make(map[string]core.PlanUpdate)
		}
		s.plan[e.CallID] = clonePlan(map[string]core.PlanUpdate{e.CallID: e.Update})[e.CallID]
		if s.controller != nil {
			s.controller.publish(EvPlan, PlanEvent{Plan: clonePlan(s.plan)})
		}
	}
}

// goalOnAbort leaves the persisted goal active, but blocks autonomous wakes
// until the next ordinary user prompt has handled the interruption.
func (c *Controller) goalOnAbort() {
	g := c.currentGoal()
	if g == nil || g.Status != core.GoalActive {
		return
	}
	c.goal.interruptedID = g.ID
	c.goal.interruptedMission = g.MissionID
	c.goal.armed = true
}

// goalBeforeTurn appends a hidden reassessment message before the next user
// prompt without changing the visible user input.
func (c *Controller) goalBeforeTurn(in *Input) {
	if in == nil || in.Origin != InputOriginUser || !c.goal.armed {
		return
	}
	g := c.currentGoal()
	if g == nil || g.Status != core.GoalActive || strings.TrimSpace(g.Objective) == "" || g.ID != c.goal.interruptedID || g.MissionID != c.goal.interruptedMission {
		c.goal.armed = false
		return
	}
	c.goal.armed = false
	text := "The previous turn was interrupted by the user; the autonomous goal below remains active. Handle the latest user message first. Classify it as changing, settling, blocking, or incidental to that goal. If it is incidental, answer it briefly and then continue the goal autonomously without waiting for the user to say continue. Call update_goal only for a genuine complete, blocked, or superseded transition.\n\nActive goal: " + g.Objective
	if g.ID != "" {
		text += " When superseding this goal, use goal_id " + g.ID + "."
	}
	if g.MissionID != "" {
		text += " When setting a next goal, use mission_id " + g.MissionID + " and keep it within the same user mission."
	}
	in.Hidden = append(in.Hidden, provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Meta:    map[string]string{"zut_goal_interrupt_reassess": "true"},
	})
}
