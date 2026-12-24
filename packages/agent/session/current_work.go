package session

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// sideRequestTimeout bounds the hidden requests for session metadata.
const sideRequestTimeout = 10 * time.Second

// workState backs Info.CurrentWork. It is actor-owned and kept in memory only.
type workState struct {
	// lines are the model-written lines that may still be shown, ordered by
	// message number; the last one is current. They are those of the waiting
	// messages and the newest of the others.
	lines []workLine
	// seq numbers the user messages. Those up to outdated get no line anymore.
	seq, outdated uint64
	// steered holds the messages behind each entry of the agent queue, by its
	// sequence.
	steered map[uint64][]uint64
	// cancel and done belong to the latest request.
	cancel context.CancelFunc
	done   <-chan struct{}
	// shown is the line of the last published Info.
	shown string
	// running and completed describe the plan as last seen.
	running   []string
	completed int
}

// workLine is the line written for one user message.
type workLine struct {
	message uint64
	text    string
}

// line is the current model-written line, empty when there is none.
func (w *workState) line() string {
	if len(w.lines) == 0 {
		return ""
	}
	return w.lines[len(w.lines)-1].text
}

// find locates the line of message, or where it belongs.
func (w *workState) find(message uint64) (int, bool) {
	return slices.BinarySearchFunc(w.lines, message, func(l workLine, message uint64) int { return cmp.Compare(l.message, message) })
}

// workMessages numbers the user messages in carries.
func (in Input) workMessages() []uint64 {
	if in.workSeq == 0 {
		return nil
	}
	return append(slices.Clone(in.workMerged), in.workSeq)
}

// sideRequest runs a hidden provider request off the actor. It is cancelled on
// timeout and when the session closes; done is closed when run returns.
func (c *Controller) sideRequest(run func(context.Context)) (cancel context.CancelFunc, done <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), sideRequestTimeout)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer cancel()
		go func() {
			select {
			case <-c.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		run(ctx)
	}()
	return cancel, finished
}

// currentWork is the plan step in progress, else the model-written line.
func (c *Controller) currentWork(step *PlanStepSummary) string {
	if step != nil {
		return strings.Join(strings.Fields(step.Text), " ")
	}
	return c.work.line()
}

// refreshCurrentWork publishes Info if the line changed since it last did.
func (c *Controller) refreshCurrentWork() {
	if _, step := c.goalProjection(); c.currentWork(step) != c.work.shown {
		c.publishTurnInfo()
	}
}

// userMessage reports whether a person wrote in. Clients set NoSkillPins on the
// prompts they generate.
func userMessage(in Input) bool {
	return !in.HostEvent && !in.NoSkillPins && (in.Origin == InputOriginUser || in.Origin == InputOriginTelegram) &&
		(strings.TrimSpace(in.Text) != "" || len(in.Images) > 0)
}

// requestCurrentWork asks for a new line after an accepted user message.
// lastAnswer is the assistant's answer the message replies to.
func (c *Controller) requestCurrentWork(in Input, lastAnswer string) {
	ag := c.turnSeam.currentAgent()
	if ag == nil {
		return
	}
	// The queues changed: forget what no message can bring back.
	c.pruneCurrentWork()
	// A client that opts out of side requests gets no line, and an older one
	// would be outdated.
	if !provider.SupportsSidePrediction(ag.Client) {
		// The empty line goes with the message if it is taken back.
		c.setCurrentWork(in.workSeq, "")
		return
	}
	if _, step := c.goalProjection(); step != nil {
		return
	}
	request := core.CurrentWorkInput{Previous: c.work.line(), LastAnswer: lastAnswer, Message: in.Text}
	if strings.TrimSpace(in.Text) == "" {
		request.Message = "[image]"
	}
	if g := c.currentGoal(); g != nil && g.Status == core.GoalActive {
		request.Goal = g.Objective
	}
	// Plan work from here on outdates the line.
	c.work.running, c.work.completed = nil, 0
	if c.deps.SessionStore != nil {
		c.work.running, c.work.completed = planProgress(c.deps.SessionStore.CurrentPlan())
	}
	seq, client, model := in.workSeq, ag.Client, ag.Model
	c.work.cancel, c.work.done = c.sideRequest(func(ctx context.Context) {
		line, err := core.GenerateCurrentWork(ctx, client, model, request)
		// The line is a best-effort hint: on failure the previous one stays.
		if err != nil {
			return
		}
		_ = c.call(context.Background(), func() {
			if seq == c.work.seq {
				c.setCurrentWork(seq, line)
			}
		})
	})
}

// setCurrentWork records the line of message seq. A newer message's line stays
// the current one.
func (c *Controller) setCurrentWork(seq uint64, line string) {
	if seq <= c.work.outdated {
		return
	}
	i, found := c.work.find(seq)
	if !found {
		c.work.lines = slices.Insert(c.work.lines, i, workLine{message: seq})
	}
	c.work.lines[i].text = line
	c.pruneCurrentWork()
	c.refreshCurrentWork()
}

// pruneCurrentWork keeps the lines of the waiting messages, which can be taken
// back, and the newest one of the others to return to.
func (c *Controller) pruneCurrentWork() {
	waiting := map[uint64]bool{}
	for _, q := range c.turn.queue {
		for _, message := range q.Input.workMessages() {
			waiting[message] = true
		}
	}
	steered := map[uint64][]uint64{}
	if c.turn.agent != nil {
		for _, queued := range c.turn.agent.PendingQueuedMessages() {
			if messages, ok := c.work.steered[queued.SubmissionSequence]; ok {
				steered[queued.SubmissionSequence] = messages
				for _, message := range messages {
					waiting[message] = true
				}
			}
		}
	}
	c.work.steered = steered
	newest := true
	for i := len(c.work.lines) - 1; i >= 0; i-- {
		if waiting[c.work.lines[i].message] {
			continue
		}
		if !newest {
			c.work.lines = slices.Delete(c.work.lines, i, i+1)
		}
		newest = false
	}
}

func (c *Controller) cancelCurrentWork() {
	c.work.seq++
	if c.work.cancel != nil {
		c.work.cancel()
	}
}

// withdrawCurrentWork drops the lines of messages that will not run, which
// brings back the line of the newest message still running or waiting.
func (c *Controller) withdrawCurrentWork(messages ...uint64) {
	// A late answer for one of them is ignored.
	if slices.Contains(messages, c.work.seq) {
		c.cancelCurrentWork()
	}
	c.work.lines = slices.DeleteFunc(c.work.lines, func(l workLine) bool { return slices.Contains(messages, l.message) })
	c.pruneCurrentWork()
	c.refreshCurrentWork()
}

// clearCurrentWork forgets the line and any line still being written.
func (c *Controller) clearCurrentWork() {
	c.cancelCurrentWork()
	c.work.lines, c.work.outdated = nil, c.work.seq
}

// planProgress returns the steps in progress and the number completed.
func planProgress(plan []core.PlanStep) (running []string, completed int) {
	for _, step := range plan {
		switch step.Status {
		case core.PlanInProgress:
			running = append(running, step.Step)
		case core.PlanCompleted:
			completed++
		}
	}
	return running, completed
}

// observePlanWork outdates the model-written line once the plan moved past it:
// a step started, or one was completed without having been in progress.
func (c *Controller) observePlanWork(ev core.AgentEvent) {
	update, ok := ev.(core.EvPlanUpdate)
	if !ok {
		return
	}
	running, completed := planProgress(update.Update.Plan)
	started := slices.ContainsFunc(running, func(step string) bool { return !slices.Contains(c.work.running, step) })
	if started || (len(c.work.running) == 0 && completed > c.work.completed) {
		c.clearCurrentWork()
	}
	c.work.running, c.work.completed = running, completed
	c.refreshCurrentWork()
}

// lastAnswerText returns the text of the newest assistant answer of ag.
func lastAnswerText(ag *core.Agent) string {
	if ag == nil {
		return ""
	}
	messages := ag.Messages()
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != provider.RoleAssistant {
			continue
		}
		var text strings.Builder
		for _, content := range messages[i].Content {
			if block, ok := content.(provider.TextBlock); ok {
				text.WriteString(block.Text)
			}
		}
		if strings.TrimSpace(text.String()) != "" {
			return text.String()
		}
	}
	return ""
}
