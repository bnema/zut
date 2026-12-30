package session

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// turnState owns the agent until assembly/settings replaces it through the
// existing builder boundary. Deps has no OnAssistant callback: transcript
// persistence uses SessionStore.FlushSession after assistant messages and turns.
type turnState struct {
	agent  *core.Agent
	busy   bool
	cancel context.CancelFunc
	live   LiveTurn
	queue  []QueuedInput
	// held keeps host updates (see hostUpdate) that outlived their turn or
	// agent. They are not runnable work: the next turn that starts takes them.
	held []core.QueuedMessage
	// announced holds the submission sequence of each session message already
	// reported as held.
	announced  map[uint64]bool
	next       uint64
	projection turnInfoProjection
	end        core.EvTurnEnd
	endSeen    bool
	// stepOK records that the running turn got at least one reply, and steps
	// how many model steps it started.
	stepOK bool
	steps  int
	// lastFailed accounts for both the run result and the final step.
	lastFailed bool
	// input is the fresh prompt of the running turn, kept for rescue retries.
	input *Input
	// rescuing holds the queue while a failed turn waits for a rescue model.
	rescuing bool
	// rescueAborted records a user abort of the pending turn rescue.
	rescueAborted bool
	rescueEnd     core.EvTurnEnd
	// loopStop is what attached clients showed when the repetition guard
	// stopped the running turn.
	loopStop string
	// lastError is the note that explains why the last turn failed, kept for
	// clients that attach after it was published.
	lastError string
	// started is when the running turn began, for duration logging.
	started time.Time
}

// errorInto adds the last turn error. It goes after the other notes, so none of
// them replaces it on a client.
func (s *turnState) errorInto(out *Snapshot) {
	if s.lastError != "" {
		out.Notes = append(out.Notes, Note{Level: "error", Text: s.lastError})
	}
}

func (s *turnState) snapshotInto(out *Snapshot) {
	out.Live = cloneTurn(s.live)
	out.Queue = s.pendingInputs()
	if s.agent != nil {
		out.Messages = s.agent.Messages()
	}
}

// residentReport reports whether an input is a sub-agent completion report.
func residentReport(hostEvent bool, origin InputOrigin) bool {
	return hostEvent && origin == InputOriginResident
}

// sessionMessage reports whether an input is a message from another session.
func sessionMessage(hostEvent bool, origin InputOrigin) bool {
	return hostEvent && origin == InputOriginInterSession
}

// hostUpdate reports whether an input is host evidence that the model must
// receive: it joins work in progress and survives a turn that did not take it.
func hostUpdate(hostEvent bool, origin InputOrigin) bool {
	return residentReport(hostEvent, origin) || sessionMessage(hostEvent, origin)
}

// queuedFrom is the core queue entry for in, worded as text. A session message
// carries its sender into the transcript.
func queuedFrom(in Input, text string) core.QueuedMessage {
	message := core.QueuedMessage{Text: text, Images: in.Images, HostEvent: in.HostEvent, Origin: string(in.Origin), Accepted: in.accepted}
	if sessionMessage(in.HostEvent, in.Origin) && in.From != nil {
		message.Meta = core.SessionMessageMeta(core.SessionMessageSender{ID: string(in.From.SessionID), Title: in.From.Title, CWD: in.From.CWD})
	}
	return message
}

// joiningText is the wording of in when it joins a turn it did not start.
func joiningText(in Input) string {
	if in.asEvidence != "" {
		return in.asEvidence
	}
	return in.Text
}

// holdUpdates moves queued host updates out of the runnable queues. They join
// the next turn that starts. A running turn keeps its own queue.
func (c *Controller) holdUpdates() {
	moved := false
	// The agent queue holds the older updates, so it goes first.
	if !c.turn.busy && c.turn.agent != nil {
		for _, message := range c.turn.agent.DrainQueuedMessages() {
			if hostUpdate(message.HostEvent, InputOrigin(message.Origin)) {
				c.hold(message)
				moved = true
				continue
			}
			c.turn.agent.QueuePrompt(message)
		}
	}
	kept := c.turn.queue[:0:0]
	for _, q := range c.turn.queue {
		if !hostUpdate(q.Input.HostEvent, q.Input.Origin) {
			kept = append(kept, q)
			continue
		}
		c.holdUpdate(q.Input)
	}
	if moved || len(kept) != len(c.turn.queue) {
		c.turn.queue = kept
		c.publishQueue()
	}
}

// holdUpdate holds an update that never reached the agent queue.
func (c *Controller) holdUpdate(in Input) {
	if in.delivered {
		return
	}
	c.stampUpdate(&in)
	c.hold(queuedFrom(in, joiningText(in)))
}

// stampUpdate records when a host update arrived, so the model never takes one
// that waited for a new one.
func (c *Controller) stampUpdate(in *Input) {
	if in.accepted.IsZero() && hostUpdate(in.HostEvent, in.Origin) {
		in.accepted = c.deps.Clock()
	}
}

// hold keeps message for the next turn. A held session message leaves the
// published queue, so it is announced, once however often it is held again. A
// warning leaves the status line alone, which may say why the turn stopped.
func (c *Controller) hold(message core.QueuedMessage) {
	if sessionMessage(message.HostEvent, InputOrigin(message.Origin)) {
		// The sequence follows the message from queue to queue.
		if message.SubmissionSequence == 0 {
			c.turn.next++
			message.SubmissionSequence = c.turn.next
		}
		if !c.turn.announced[message.SubmissionSequence] {
			if c.turn.announced == nil {
				c.turn.announced = map[uint64]bool{}
			}
			c.turn.announced[message.SubmissionSequence] = true
			c.publish(EvNote, NoteEvent{Note: Note{Level: "warn", Text: heldNotice(message)}})
		}
	}
	c.turn.held = append(c.turn.held, message)
}

func heldNotice(message core.QueuedMessage) string {
	from, _ := core.SessionMessageSenderFromMeta(message.Meta)
	name := tools.SanitizeSessionText(from.Title)
	if strings.TrimSpace(name) == "" {
		name = tools.SanitizeSessionText(from.ID)
	}
	return `message from "` + name + `" kept for the next turn`
}

// discardReports drops waiting sub-agent reports that belong to a replaced
// conversation. Session messages are addressed to the session and stay.
func (c *Controller) discardReports() {
	c.turn.held = slices.DeleteFunc(c.turn.held, func(m core.QueuedMessage) bool {
		return residentReport(m.HostEvent, InputOrigin(m.Origin))
	})
	waiting := len(c.turn.queue)
	c.turn.queue = slices.DeleteFunc(c.turn.queue, func(q QueuedInput) bool {
		return residentReport(q.Input.HostEvent, q.Input.Origin)
	})
	if len(c.turn.queue) != waiting {
		c.publishQueue()
	}
}

// pendingInputs projects both waiting queues for chips and draft recall. Core
// steering items have no controller ID: SlideBackQueued owns their retrieval.
func (s *turnState) pendingInputs() []QueuedInput {
	out := append([]QueuedInput(nil), s.queue...)
	if s.agent != nil {
		for _, message := range s.agent.PendingQueuedMessages() {
			// Host updates waiting here reach the running or next turn.
			// Other host evidence may be retained after errors without being
			// runnable: publishing it would make headless completion wait forever.
			in := Input{Text: message.Text, Images: message.Images, HostEvent: message.HostEvent, Origin: InputOriginUser}
			if message.HostEvent {
				in.Origin = InputOrigin(message.Origin)
				if !hostUpdate(true, in.Origin) {
					continue
				}
				if from, ok := core.SessionMessageSenderFromMeta(message.Meta); ok && in.Origin == InputOriginInterSession {
					in.From = &Sender{SessionID: ID(from.ID), Title: from.Title, CWD: from.CWD}
				}
			}
			out = append(out, QueuedInput{Input: in})
		}
	}
	return out
}

func cloneTurn(in LiveTurn) LiveTurn {
	in.Tools = append([]LiveTool(nil), in.Tools...)
	for i := range in.Tools {
		in.Tools[i].CallsActive = nil
		for id := range in.Tools[i].activeCalls {
			in.Tools[i].CallsActive = append(in.Tools[i].CallsActive, id)
		}
		in.Tools[i].activeCalls = nil
		in.Tools[i].Calls = append([]NestedCall(nil), in.Tools[i].Calls...)
		for j := range in.Tools[i].Calls {
			in.Tools[i].Calls[j].Args = append([]byte(nil), in.Tools[i].Calls[j].Args...)
		}
		in.Tools[i].Nested = append([]string(nil), in.Tools[i].Nested...)
		// Args accumulate streamed deltas and stay partial JSON until the call
		// completes; exposing them would make the snapshot unencodable.
		if json.Valid(in.Tools[i].Args) {
			in.Tools[i].Args = append([]byte(nil), in.Tools[i].Args...)
		} else {
			in.Tools[i].ArgsPartial = string(in.Tools[i].Args)
			in.Tools[i].Args = nil
		}
		if in.Tools[i].Result != nil {
			r := *in.Tools[i].Result
			in.Tools[i].Result = &r
		}
	}
	return in
}

// Submit starts idle work, queues busy work, or steers the running agent.
// The request context governs command delivery only, never the agent lifetime.
//
// Compaction counts as busy: input is queued and runs once it ends; input that
// would steer joins the prompt resumed after auto-compaction or a rescue. When idle
// with held queued input, the new input joins the queue and the queue drains.
//
// Input.Hidden messages are text-only: they become hidden user context through
// core.Agent.AppendUserContext, so non-text blocks are skipped with an error
// note. Steering cannot carry hidden context, so a busy steer with Hidden set
// is queued instead.
func (c *Controller) Submit(ctx context.Context, in Input) error {
	var result error
	err := c.call(ctx, func() {
		c.cancelPrediction()
		if in.Origin == "" {
			in.Origin = InputOrigin("user")
		}
		c.stampUpdate(&in)
		if in.Origin == InputOriginUser || in.Origin == InputOriginTelegram {
			c.turn.projection.LastUserInputAt = c.deps.Clock()
		}
		wantsWork := !c.deps.Headless && userMessage(in)
		// A message that starts, or waits to start, the first turn makes the
		// title request, whose title is its line.
		titles := c.settings.title == "" && !c.settings.titleStarted && in.Origin == InputOriginUser && strings.TrimSpace(in.Text) != ""
		// Read the answer before a turn can add to the transcript. A resumed
		// session builds its agent, and with it the transcript, lazily.
		var lastAnswer string
		var buildErr error
		if wantsWork && !titles {
			if buildErr = c.ensureAgent(); buildErr == nil {
				lastAnswer = lastAnswerText(c.turn.agent)
			}
		}
		// Idle with nothing to start it on, the message is refused.
		refused := buildErr != nil && !c.isBusy() && len(c.turn.queue) == 0
		if wantsWork && !refused {
			// This message outdates any older request. Its number follows it
			// through the queues, and its title or line may come later.
			c.cancelCurrentWork()
			in.workSeq = c.work.seq
		}
		if c.isBusy() {
			if c.turn.busy && c.turn.agent != nil && c.steerable(in) {
				// Steering starts no turn, so no title request.
				if titles {
					titles = false
					lastAnswer = lastAnswerText(c.turn.agent)
				}
				c.turn.next++
				c.steer(c.turn.agent, in, c.turn.next)
				c.publishQueue()
			} else {
				c.enqueue(in)
			}
		} else if len(c.turn.queue) > 0 {
			// Held input (e.g. after an aborted rescue) runs first, in order.
			c.enqueue(in)
			c.drainQueued()
		} else {
			// Do not build a second time for the error already at hand.
			if result = buildErr; !refused {
				result = c.startTurn(in)
			}
			// A failed start queued nothing. Nobody can resend a session
			// message, so it waits for the next turn.
			if result != nil && sessionMessage(in.HostEvent, in.Origin) {
				c.holdUpdate(in)
				c.publishError(result.Error())
				result = nil
			}
		}
		if wantsWork && !titles && result == nil {
			c.requestCurrentWork(in, lastAnswer)
		}
	})
	if err != nil {
		return err
	}
	return result
}

// Abort cancels an in-flight compaction, or else the active turn and its
// pending interactions.
func (c *Controller) Abort(ctx context.Context) error {
	return c.call(ctx, func() {
		if c.shellCancel != nil {
			c.shellCancel()
			return
		}
		if c.compactSeam.compacting() {
			c.compactSeam.abortCompaction()
			return
		}
		c.cancelTurn()
	})
}

// CancelQueued removes one queued input by its published identifier.
func (c *Controller) CancelQueued(ctx context.Context, id string) error {
	var result error
	err := c.call(ctx, func() {
		result = ErrUnknownRequest
		for i, q := range c.turn.queue {
			if q.ID == id {
				c.turn.queue = append(c.turn.queue[:i], c.turn.queue[i+1:]...)
				c.publishQueue()
				c.withdrawCurrentWork(q.Input.workMessages()...)
				result = nil
				break
			}
		}
	})
	if err != nil {
		return err
	}
	return result
}

// SlideBackQueued returns the newest queued input to the editor.
func (c *Controller) SlideBackQueued(ctx context.Context) (Input, error) {
	var in Input
	var result error
	err := c.call(ctx, func() {
		index := -1
		var latest uint64
		for n, q := range c.turn.queue {
			// A retry is not a draft: its prompt is already in the transcript.
			if q.Input.HostEvent || q.Input.delivered {
				continue
			}
			sequence, _ := strconv.ParseUint(q.ID, 10, 64)
			if index < 0 || sequence > latest {
				index, latest = n, sequence
			}
		}
		if c.turn.agent != nil {
			pending := c.turn.agent.PendingQueuedMessages()
			for n := len(pending) - 1; n >= 0; n-- {
				if pending[n].HostEvent {
					continue
				}
				if index < 0 || pending[n].SubmissionSequence > latest {
					// Core may inject this draft concurrently; Pop returns only
					// an item still pending and never removes injected input.
					if message, ok := c.turn.agent.PopQueuedUserMessage(); ok {
						in = Input{Text: message.Text, Images: message.Images, Origin: InputOriginUser}
						c.publishQueue()
						c.withdrawCurrentWork(c.work.steered[message.SubmissionSequence]...)
						return
					}
				}
				break
			}
		}
		if index >= 0 {
			in = c.turn.queue[index].Input
			c.turn.queue = append(c.turn.queue[:index], c.turn.queue[index+1:]...)
			c.publishQueue()
			c.withdrawCurrentWork(in.workMessages()...)
			return
		}
		result = ErrUnknownRequest
	})
	if err != nil {
		return Input{}, err
	}
	return in, result
}

// ClearQueuedUser discards every queued user input, both the controller
// queue and the running agent's steering queue, and publishes the new queue
// so attached clients refresh. Host-queued inputs (extension events, subagent
// reports) are kept: unlike the legacy in-process Ctrl+C, which dropped the
// whole local queue, the daemon queue is shared by every client and its host
// evidence is not the user's draft to discard (same rule as SlideBackQueued).
// Clearing an empty queue is not an error.
//
// The agent steering queue is cleared too: if a turn has just started, its
// pending steering input is dropped as well. Both queues are projected to
// attached clients so chips and recall hints reflect pending input.
func (c *Controller) ClearQueuedUser(ctx context.Context) error {
	return c.call(ctx, func() {
		kept := c.turn.queue[:0:0]
		var withdrawn []uint64
		for _, q := range c.turn.queue {
			if q.Input.HostEvent {
				kept = append(kept, q)
			} else {
				withdrawn = append(withdrawn, q.Input.workMessages()...)
			}
		}
		changed := len(kept) != len(c.turn.queue)
		c.turn.queue = kept
		if c.turn.agent != nil {
			for {
				message, ok := c.turn.agent.PopQueuedUserMessage()
				if !ok {
					break
				}
				withdrawn = append(withdrawn, c.work.steered[message.SubmissionSequence]...)
				changed = true
			}
		}
		if changed {
			c.publishQueue()
		}
		c.withdrawCurrentWork(withdrawn...)
	})
}

func (c *Controller) publishQueue() {
	c.publish(EvQueue, QueueEvent{Queue: c.turn.pendingInputs()})
}
func (c *Controller) publishTurnInfo() {
	c.updateInfo()
	info := c.Info()
	c.work.shown = info.CurrentWork
	c.publish(EvInfo, InfoEvent{Info: info})
}
func (c *Controller) publishError(text string) {
	c.publish(EvNote, NoteEvent{Note: Note{Level: "error", Text: text}})
}

// RepetitionStopText is what the user reads when the repetition guard stops a
// turn after count identical attempts.
func RepetitionStopText(count int) string {
	return fmt.Sprintf("stopped a repetitive loop after %d identical attempts", count)
}

// publishTurnError publishes why a turn failed and keeps it for snapshots.
func (c *Controller) publishTurnError(text string) {
	c.turn.lastError = text
	c.publishError(text)
}
func (c *Controller) startTurn(in Input) error { return c.runTurn(in, false) }

// showRunningTool names a tool that still runs, as calls can overlap.
func (c *Controller) showRunningTool() {
	if c.turn.projection.Activity.Kind != "tool" {
		return
	}
	for _, t := range c.turn.live.Tools {
		if t.State != "running" {
			continue
		}
		name, since := t.Name, t.StartedAt
		for _, call := range t.Calls {
			if !call.Done {
				name, since = call.Name, call.StartedAt
				break
			}
		}
		c.turn.projection.Activity = Activity{Kind: "tool", Tool: name, Since: since}
		return
	}
	c.turn.projection.Activity = Activity{Kind: "waiting_model", Since: c.deps.Clock()}
}

// steerable reports whether a busy Submit of in would steer the running turn
// instead of waiting for it to end. Armed pins expand at turn start; steering
// would bypass them, so the first eligible prompt queues instead.
func (c *Controller) steerable(in Input) bool {
	human := !in.HostEvent && (in.Origin == InputOriginUser || in.Origin == InputOriginTelegram)
	steer := in.Mode == SubmitModeSteer || (human && (in.Mode == SubmitModeAuto || in.Mode == ""))
	return steer && len(in.Hidden) == 0 && !c.skillPinsHoldSteer(in)
}

// steer hands in to the agent steering queue for the next safe boundary. It
// reports false when the agent rejects empty input.
func (c *Controller) steer(ag *core.Agent, in Input, sequence uint64) bool {
	message := queuedFrom(in, joiningText(in))
	message.SubmissionSequence = sequence
	message.Meta = core.WithInvokedSkills(message.Meta, c.inputInvokedSkills(in))
	if messages := in.workMessages(); messages != nil {
		if c.work.steered == nil {
			c.work.steered = make(map[uint64][]uint64)
		}
		c.work.steered[sequence] = messages
	}
	return ag.QueuePrompt(message)
}

// startTurnSteeringQueued starts in after compaction or a rescue. Input that
// would have steered a running turn but was queued because compaction or the
// rescue held the transcript joins the turn at its first boundary instead of
// waiting for it to end. The handoff happens in runTurn once the turn is
// certain to start, so a deferral (another compaction) keeps the queue intact.
func (c *Controller) startTurnSteeringQueued(in Input) error {
	in.steerQueued = true
	return c.startTurn(in)
}

// injectsMidTurn reports whether in joins a running turn at its next safe
// boundary without being steered by a user. Headless --orchestrate keeps its
// one-turn-per-report continuation, which does not concern session messages.
func (c *Controller) injectsMidTurn(in Input) bool {
	return sessionMessage(in.HostEvent, in.Origin) ||
		(residentReport(in.HostEvent, in.Origin) && !c.deps.HeadlessOrchestrate)
}

// steerQueuedInto moves queued input that would steer a running turn, and any
// waiting update that joins one, to the steering queue of ag, keeping order.
// Actor only; called after the trigger has consumed armed skill pins.
func (c *Controller) steerQueuedInto(ag *core.Agent) {
	c.moveQueuedInto(ag, func(in Input) bool { return c.injectsMidTurn(in) || c.steerable(in) })
}

// moveQueuedInto moves the queued input selected by move to the steering queue
// of ag, keeping its order. Actor only.
func (c *Controller) moveQueuedInto(ag *core.Agent, move func(Input) bool) {
	kept := c.turn.queue[:0:0]
	moved := false
	for _, q := range c.turn.queue {
		sequence, _ := strconv.ParseUint(q.ID, 10, 64)
		if move(q.Input) && c.steer(ag, q.Input, sequence) {
			moved = true
			continue
		}
		kept = append(kept, q)
	}
	c.turn.queue = kept
	if moved {
		c.publishQueue()
	}
}

func (c *Controller) runTurn(in Input, continuing bool) error {
	c.cancelPrediction()
	if c.turn.busy || c.shellCancel != nil {
		return ErrBusy
	}
	if c.compactSeam.compacting() {
		if continuing {
			return ErrBusy
		}
		// Compaction owns the transcript; the input runs once it ends.
		c.enqueue(in)
		return nil
	}
	// Baseline compacts only before fresh input, never between agent-queued messages.
	if !continuing && c.compactSeam.maybeAutoCompact(in) {
		return nil
	}
	if err := c.ensureAgent(); err != nil {
		return err
	}
	if !continuing {
		c.goalSeam.goalBeforeTurn(&in)
		// Mirror the baseline goal reassessment path: append text as user context
		// with the hidden-message metadata before Prompt adds the visible input.
		for _, message := range in.Hidden {
			var text strings.Builder
			for _, content := range message.Content {
				if block, ok := content.(provider.TextBlock); ok {
					text.WriteString(block.Text)
				} else {
					c.publishError(fmt.Sprintf("hidden message: skipped non-text %T block", content))
				}
			}
			c.turn.agent.AppendUserContext(text.String(), core.StripReservedStateMeta(message.Meta))
		}
	}
	ag := c.turn.agent
	// The turn now always starts. Held updates are the oldest waiting work.
	for _, message := range c.turn.held {
		ag.QueuePrompt(message)
	}
	c.turn.held = nil
	// A retry still queued has nothing left to do: this turn answers the whole
	// transcript.
	waiting := len(c.turn.queue)
	c.turn.queue = slices.DeleteFunc(c.turn.queue, func(q QueuedInput) bool { return q.Input.delivered })
	if len(c.turn.queue) != waiting {
		c.publishQueue()
	}
	if !continuing {
		// A recovered turn is still the same turn for the guard.
		if in.overflowCause == nil {
			ag.ResetRepetitionGuard()
		}
		c.applyScheduledGuard(ag, in.Origin)
		// Read the invocation before pins rewrite the text.
		in.invokedSkills = c.inputInvokedSkills(in)
		if c.skillPinsPending(in) {
			raw := in.Text
			var pinned []core.RetainedSkill
			in.Text, pinned = c.consumeSkillPins(raw)
			if in.Text != raw {
				in.skillPinsRaw = &raw
			}
			in.invokedSkills = appendInvokedSkills(in.invokedSkills, pinned...)
		}
		if in.HostEvent && !in.delivered {
			// Queue the host input before any steered input so it keeps its place.
			ag.QueuePrompt(queuedFrom(in, in.Text))
		}
	}
	// Hand waiting updates, and after compaction or a rescue the queued
	// steerable input, to the turn. Reports joining a turn that a report
	// started keep their standalone wording.
	if residentReport(in.HostEvent, in.Origin) {
		for i := range c.turn.queue {
			c.turn.queue[i].Input.asEvidence = ""
		}
	}
	if in.steerQueued {
		in.steerQueued = false
		c.steerQueuedInto(ag)
	} else {
		c.moveQueuedInto(ag, c.injectsMidTurn)
	}
	// A retry, on a rescue model or after an overflow, only continues. After a
	// partial reply the request would end on the assistant, which some models
	// reject. The partial is already saved, so it stays and a hidden message
	// follows it, unless a server tool still waits to be resumed.
	if in.delivered && ag.QueuedMessageCount() == 0 && !ag.AwaitingServerTool() {
		if m := ag.Messages(); len(m) > 0 && m[len(m)-1].Role == provider.RoleAssistant {
			ag.AppendUserContext(rescueContinuePrompt, map[string]string{AutoCompactContinueMetaKey: "true"})
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.turn.cancel = cancel
	c.turn.busy = true
	c.turn.lastFailed = false
	// The end of this turn decides afresh whether the goal continues.
	c.goal.waitingResidents = false
	c.turn.live = LiveTurn{Origin: in.Origin}
	c.turn.end = core.EvTurnEnd{}
	c.turn.endSeen = false
	c.turn.stepOK = false
	c.turn.steps = 0
	c.turn.loopStop = ""
	c.turn.lastError = ""
	c.turn.started = c.deps.Clock()
	c.logger().Info("turn started", "origin", logOrigin(in.Origin), "continuing", continuing)
	c.turn.input = nil
	if !continuing {
		retry := in
		retry.Hidden = nil
		c.turn.input = &retry
	}
	c.turn.projection.ContextMax = ag.ContextWindow
	c.turn.projection.Activity = Activity{Kind: "waiting_model", Since: c.deps.Clock()}
	c.publishTurnInfo()
	turnDone := make(chan struct{})
	c.turnDone = turnDone
	cwd := c.deps.CWD
	go func() {
		defer close(turnDone)
		// Controller.Done is daemon-owned; client disconnect cannot cancel a turn.
		finished := make(chan struct{})
		go func() {
			select {
			case <-c.Done():
				cancel()
			case <-finished:
			}
		}()
		callbacks := c.newTurnCallbacks()
		callbacks.push(func() { c.residentSeam.residentsRunStarted() })
		sink := func(ev core.AgentEvent) {
			// The actor applies events later. Writes are recorded here, so the
			// next model call of this turn already sees a conflict.
			c.recordToolWrites(cwd, ev)
			callbacks.pushEvent(ev)
		}
		// A recovered turn only has the steps the overflowed one left.
		limit := ag.MaxSteps
		if in.stepsUsed > 0 && limit > 0 {
			ag.MaxSteps = limit - in.stepsUsed
		}
		var err error
		if continuing {
			err = ag.Continue(ctx, sink)
		} else if in.HostEvent || in.delivered {
			// runTurn queued the host input on the actor, and the input of a
			// retry is already there.
			err = ag.Continue(ctx, sink)
		} else {
			var meta map[string]string
			if in.skillPinsRaw != nil {
				meta = map[string]string{SkillPinsRawMetaKey: *in.skillPinsRaw}
			}
			err = ag.PromptWithMeta(ctx, in.Text, in.Images, core.WithInvokedSkills(meta, in.invokedSkills), sink)
		}
		if in.stepsUsed > 0 {
			ag.MaxSteps = limit
		}
		callbacks.push(func() { c.residentSeam.residentsRunEnded(); c.finishTurn(ctx, err); close(callbacks.finished) })
		close(finished)
	}()
	return nil
}
func (c *Controller) finishTurn(ctx context.Context, err error) {
	origin := c.turn.live.Origin
	duration := c.deps.Clock().Sub(c.turn.started)
	c.turn.lastFailed = err != nil || ctx.Err() != nil ||
		(c.turn.endSeen && (c.turn.end.Err != nil || c.turn.end.Stop != provider.StopEnd))
	if c.turn.lastFailed {
		cause := err
		if cause == nil {
			cause = ctx.Err()
		}
		if cause == nil {
			cause = c.turn.end.Err
		}
		attrs := []any{"origin", logOrigin(origin), "duration", duration, "error_category", errorCategory(cause), "stop", string(c.turn.end.Stop)}
		c.logger().Warn("turn failed", append(attrs, providerStopAttrs(cause)...)...)
	} else {
		c.logger().Info("turn ended", "origin", logOrigin(origin), "duration", duration)
	}
	c.restoreScheduledGuard()
	failed := c.turn.input
	c.turn.input = nil
	// The final assistant message lives in Messages; idle has no live turn.
	c.turn.live = LiveTurn{}
	c.turn.busy = false
	c.turn.cancel = nil
	c.turn.projection.LastTurnEndedAt = c.deps.Clock()
	c.turn.projection.Activity = Activity{Kind: "idle", Since: c.turn.projection.LastTurnEndedAt}
	if c.deps.SessionStore != nil {
		c.deps.SessionStore.FlushSession()
	}
	// Baseline offers a model rescue for recoverable provider failures and
	// retries the prompt, so those are not reported here.
	rescue := err != nil && ctx.Err() == nil && failed != nil && rescueEligible(err)
	// A full context window is compacted and the turn continues, so it is not
	// reported. It starts before the info below, which would say idle.
	recovering := false
	if c.overflowRecoverable(ctx, err, failed) {
		retry := Input{Origin: origin}
		if failed != nil {
			retry = *failed
		}
		retry.delivered, retry.overflowCause = true, err
		retry.overflows++
		retry.stepsUsed += c.turn.steps - 1
		c.turn.rescueEnd = c.turn.end
		c.turn.rescueEnd.Err = err
		// Said once the compaction holds the session busy.
		if recovering = c.compactSeam.recoverOverflow(retry); recovering {
			c.publish(EvNote, NoteEvent{Note: Note{Level: "info", Text: "context limit reached; compacting, then continuing"}})
		}
	}
	// Apply tools that became available during the turn before the next. A
	// failure is said first, so it does not replace the turn error.
	c.applyToolRefresh()
	// Clients do not show a turn's error by themselves. Said here, before the
	// idle info that ends an RPC prompt and before a queued turn starts. A
	// blocked turn reports it on its end event only.
	cause := err
	if cause == nil {
		cause = c.turn.end.Err
	}
	if !rescue && !recovering && cause != nil && ctx.Err() == nil && !errors.Is(cause, context.Canceled) {
		if c.turn.loopStop != "" && errors.Is(cause, core.ErrRepetitiveLoop) {
			// The guard's own wording, which attached clients show once.
			c.publishTurnError(c.turn.loopStop)
		} else {
			c.publishTurnError(turnErrorText(cause, c.turn.agent.Model))
		}
	}
	// Clients see the session busy while the rescue holds the queue.
	c.turn.rescuing = rescue
	// Match interactive_turn: repetition stops autonomous work but preserves
	// explicit prompts; ordinary errors preserve host evidence without running
	// it immediately; cancellation discards both. Scheduled work is separate.
	// Host updates are always held for the next turn: sub-agent results and
	// session messages cannot be asked for again.
	repetitive := errors.Is(err, core.ErrRepetitiveLoop)
	if !recovering && (repetitive || ctx.Err() != nil || err != nil) {
		pending := c.turn.agent.DrainQueuedMessages()
		host := c.turn.queue
		c.turn.queue = nil
		var explicit []core.QueuedMessage
		var discarded []uint64
		for _, message := range pending {
			if hostUpdate(message.HostEvent, InputOrigin(message.Origin)) {
				c.hold(message)
			} else if repetitive && !message.HostEvent {
				explicit = append(explicit, message)
			} else if ctx.Err() == nil && message.HostEvent {
				c.turn.agent.QueuePrompt(message)
			} else {
				discarded = append(discarded, c.work.steered[message.SubmissionSequence]...)
			}
		}
		for _, q := range host {
			switch {
			case hostUpdate(q.Input.HostEvent, q.Input.Origin):
				c.holdUpdate(q.Input)
			case q.Input.Origin == "scheduler":
				if !repetitive {
					c.turn.queue = append(c.turn.queue, q)
				}
			case repetitive:
				if q.Input.HostEvent {
					c.turn.agent.QueuePrompt(core.QueuedMessage{Text: q.Input.Text, Images: q.Input.Images, HostEvent: true})
				} else {
					c.turn.queue = append(c.turn.queue, q)
				}
			case ctx.Err() == nil && q.Input.HostEvent:
				c.turn.agent.QueuePrompt(core.QueuedMessage{Text: q.Input.Text, Images: q.Input.Images, HostEvent: true})
			default:
				discarded = append(discarded, q.Input.workMessages()...)
			}
		}
		// Baseline order: surviving queued items first, then explicit prompts
		// typed during the repetitive loop, with fresh identifiers.
		for _, message := range explicit {
			c.turn.next++
			c.requeue(message, c.turn.next)
		}
		c.publishQueue()
		// Other sessions must not hear about work that will not run.
		c.withdrawCurrentWork(discarded...)
	}
	c.publishTurnInfo()
	if recovering {
		return
	}
	// A rescued failure is not a terminal goal error. rescueTurn waits off the
	// actor; input that would steer joins the retried turn, the rest runs after
	// it.
	if rescue {
		c.turn.rescueEnd = c.turn.end
		c.turn.rescueEnd.Err = err
		// The failed turn put its input in the transcript, or holds it.
		failed.delivered = true
		// The user picks another model: it has its own window and budget.
		failed.overflowCause, failed.overflows, failed.stepsUsed = nil, 0, 0
		c.compactSeam.rescueTurn(err, *failed)
		return
	}
	if len(c.turn.queue) > 0 {
		c.startQueued()
		return
	}
	// A submission can arrive after core's final boundary but before this
	// actor callback. Continue so accepted steering is never stranded.
	if err == nil && ctx.Err() == nil && c.turn.agent.QueuedMessageCount() > 0 {
		e := c.runTurn(Input{Origin: origin}, true)
		if e == nil {
			return
		}
		c.publishError(e.Error())
	}
	end := c.turn.end
	if err != nil {
		end.Err = err
	}
	c.goalSeam.goalAfterTurn(end)
}

// maxOverflowRecoveries bounds the compactions of one turn.
const maxOverflowRecoveries = 3

// overflowRecoverable reports whether a turn that failed with err can continue
// after a compaction. A recovered turn that overflows again before any reply
// is not compacted again.
func (c *Controller) overflowRecoverable(ctx context.Context, err error, failed *Input) bool {
	if ctx.Err() != nil || !provider.IsContextOverflowError(err) {
		return false
	}
	ag := c.turn.agent
	used := c.turn.steps - 1
	if failed != nil {
		if failed.overflows >= maxOverflowRecoveries || (failed.overflowCause != nil && !c.turn.stepOK) {
			return false
		}
		used += failed.stepsUsed
	}
	if ag.MaxSteps > 0 && used >= ag.MaxSteps {
		return false
	}
	// A lone message is the task itself: a summary would only paraphrase it.
	return ag.CompactTail() > 0
}

// abandonOverflow ends a turn whose recovery failed or was aborted. Input the
// model never read is kept: it runs next, or on the next message after an
// abort, as after a failed or aborted rescue.
func (c *Controller) abandonOverflow(cause error, aborted bool) {
	c.turn.lastFailed = true
	if aborted {
		c.turn.rescueEnd = core.EvTurnEnd{Stop: provider.StopAborted}
		c.goalSeam.goalOnAbort()
	} else {
		c.publishTurnError(turnErrorText(cause, c.turn.agent.Model))
	}
	// Updates wait; steering the agent never read becomes queued input again.
	c.holdUpdates()
	for _, message := range c.turn.agent.DrainQueuedMessages() {
		if message.HostEvent {
			c.turn.agent.QueuePrompt(message)
			continue
		}
		c.requeue(message, message.SubmissionSequence)
	}
	c.publishQueue()
	c.endGoalWait()
	// The goal hears of this turn before queued input starts another.
	c.rescueFailed()
	c.applyToolRefresh()
	switch {
	case !aborted:
		c.drainQueued()
	case len(c.turn.queue) > 0:
		c.publish(EvNote, NoteEvent{Note: Note{Level: "info", Text: "queued prompts held; they run on your next message"}})
	}
}

// requeue puts a steering message the agent did not read back in the queue,
// before any input numbered after id.
func (c *Controller) requeue(message core.QueuedMessage, id uint64) {
	in := Input{Text: message.Text, Images: message.Images, Origin: cmp.Or(InputOrigin(message.Origin), InputOriginUser)}
	if messages := c.work.steered[message.SubmissionSequence]; len(messages) > 0 {
		in.workMerged, in.workSeq = messages[:len(messages)-1], messages[len(messages)-1]
	}
	at := slices.IndexFunc(c.turn.queue, func(q QueuedInput) bool {
		n, _ := strconv.ParseUint(q.ID, 10, 64)
		return n > id
	})
	if at < 0 {
		at = len(c.turn.queue)
	}
	c.turn.queue = slices.Insert(c.turn.queue, at, QueuedInput{ID: fmt.Sprint(id), Input: in})
}

// startQueued starts the first non-scheduler queued input, or the first item.
func (c *Controller) startQueued() {
	index := 0
	for i, q := range c.turn.queue {
		if q.Input.Origin != "scheduler" {
			index = i
			break
		}
	}
	// Consecutive plain user inputs stacked during a turn run together as
	// one turn, so the model sees them all at once.
	end := index + 1
	if batchableQueued(c.turn.queue[index].Input) {
		for end < len(c.turn.queue) && batchableQueued(c.turn.queue[end].Input) {
			end++
		}
	}
	taken := append([]QueuedInput(nil), c.turn.queue[index:end]...)
	c.turn.queue = append(c.turn.queue[:index], c.turn.queue[end:]...)
	c.publishQueue()
	// Merging hides every invocation header but the first, so read each
	// item's /skill: invocation before the batch becomes one prompt.
	merged := mergeQueued(taken)
	if len(taken) > 1 {
		merged.invokedSkills = []core.RetainedSkill{}
		for _, q := range taken {
			merged.invokedSkills = appendInvokedSkills(merged.invokedSkills, c.inputInvokedSkills(q.Input)...)
		}
	}
	// Input queued behind a retry joins it, as input typed during a rescue does.
	merged.steerQueued = merged.steerQueued || merged.delivered
	if e := c.startTurn(merged); e != nil {
		// Restore the items at their position so a failed start never loses input.
		c.turn.queue = append(c.turn.queue[:index], append(taken, c.turn.queue[index:]...)...)
		c.publishQueue()
		c.publishError(e.Error())
	}
}

// batchableQueued reports whether a queued input can merge with its
// neighbours: new user text without hidden context or host provenance.
func batchableQueued(in Input) bool {
	return in.Origin == InputOriginUser && !in.HostEvent && !in.delivered && len(in.Hidden) == 0 && in.From == nil
}

// mergeQueued joins queued inputs into one, in order.
func mergeQueued(items []QueuedInput) Input {
	if len(items) == 1 {
		return items[0].Input
	}
	merged := items[0].Input
	texts := make([]string, 0, len(items))
	merged.Images = nil
	for _, q := range items {
		// The batch opts out of pinned skills only when every item does.
		merged.NoSkillPins = merged.NoSkillPins && q.Input.NoSkillPins
		if t := strings.TrimSpace(q.Input.Text); t != "" {
			texts = append(texts, t)
		}
		merged.Images = append(merged.Images, q.Input.Images...)
	}
	// The batch is withdrawn as a whole, under the number of its newest message.
	var messages []uint64
	for _, q := range items {
		messages = append(messages, q.Input.workMessages()...)
	}
	if len(messages) > 0 {
		slices.Sort(messages)
		merged.workMerged, merged.workSeq = messages[:len(messages)-1], messages[len(messages)-1]
	}
	merged.Text = strings.Join(texts, "\n\n")
	return merged
}

// drainQueued runs on the actor. It is a no-op while busy (turn running or
// compaction active). With an empty queue it only resumes a goal that waited
// for sub-agents.
func (c *Controller) drainQueued() {
	c.flushToolRefresh()
	if c.isBusy() {
		return
	}
	if len(c.turn.queue) == 0 {
		c.resumeWaitingGoal()
		return
	}
	c.startQueued()
}

// enqueueFront puts in at the head of the queue with a fresh identifier.
func (c *Controller) enqueueFront(in Input) {
	c.turn.next++
	c.turn.queue = append([]QueuedInput{{ID: fmt.Sprint(c.turn.next), Input: in}}, c.turn.queue...)
	c.publishQueue()
}
func (c *Controller) enqueue(in Input) {
	c.cancelPrediction()
	c.stampUpdate(&in)
	c.turn.next++
	if c.turn.busy && c.turn.agent != nil && c.injectsMidTurn(in) && c.steer(c.turn.agent, in, c.turn.next) {
		c.publishQueue()
		return
	}
	c.turn.queue = append(c.turn.queue, QueuedInput{ID: fmt.Sprint(c.turn.next), Input: in})
	c.publishQueue()
}
func (c *Controller) tool(id string) *LiveTool {
	for i := range c.turn.live.Tools {
		if c.turn.live.Tools[i].ID == id {
			return &c.turn.live.Tools[i]
		}
	}
	c.turn.live.Tools = append(c.turn.live.Tools, LiveTool{ID: id})
	return &c.turn.live.Tools[len(c.turn.live.Tools)-1]
}

// freshTool returns the entry for a call being made. Providers may reuse an ID
// in a later round, so a finished entry starts over.
func (c *Controller) freshTool(id string) *LiveTool {
	t := c.tool(id)
	if t.Result != nil {
		*t = LiveTool{ID: id}
	}
	return t
}
func (c *Controller) applyAgentEvent(ev core.AgentEvent) {
	before := c.turn.projection
	switch e := ev.(type) {
	case core.EvUserMessage:
		c.publishQueue()
	case core.EvTurnEnd:
		c.turn.end = e
		c.turn.endSeen = true
		c.turn.stepOK = c.turn.stepOK || e.Err == nil
	case core.EvRepetitionGuard:
		if e.Stage == core.RepetitionGuardStopped {
			c.turn.loopStop = RepetitionStopText(e.Count)
		}
	case core.EvTurnStart:
		c.turn.steps = e.Step
		c.turn.live.TurnID = e.TurnID
	case core.EvAssistantStart:
		c.turn.live.AssistantText = ""
	case core.EvTextDelta:
		c.turn.live.AssistantText += e.Delta
		if c.turn.projection.Activity.Kind != "streaming" {
			c.turn.projection.Activity = Activity{Kind: "streaming", Since: c.deps.Clock()}
		}
	case core.EvToolUseStart:
		t := c.freshTool(e.ID)
		t.Name = e.Name
		t.State = "composing"
	case core.EvToolUseArgs:
		t := c.tool(e.ID)
		t.Args = append(t.Args, e.Delta...)
	case core.EvToolUseEnd:
		c.tool(e.ID).State = "pending"
	case core.EvToolCall:
		t := c.freshTool(e.ID)
		t.Name = e.Name
		t.Args = append([]byte(nil), e.Args...)
		t.State = "pending"
	case core.EvToolExecutionStarted:
		t := c.tool(e.ID)
		t.Name = e.Name
		t.State = "running"
		t.StartedAt = c.deps.Clock()
		c.turn.projection.Activity = Activity{Kind: "tool", Tool: e.Name, Since: c.deps.Clock()}
	case core.EvNestedToolStarted:
		c.turn.projection.Activity.Tool = e.Name
		for idx := range c.turn.live.Tools {
			p := &c.turn.live.Tools[idx]
			if p.ID == e.ParentID {
				p.StartNestedCall(e.ID, e.Name, e.Target, c.deps.Clock())
				c.showRunningTool()
				break
			}
		}
	case core.EvNestedToolResult:
		for idx := range c.turn.live.Tools {
			parent := &c.turn.live.Tools[idx]
			if parent.ID != e.ParentID {
				continue
			}
			parent.FinishNestedCall(e)
			status := "ok"
			if e.IsError {
				status = "error"
			}
			if e.Denied {
				status = "denied"
			}
			line := "↳ " + e.Name + " " + status + "\n"
			parent.Nested = append(parent.Nested, line)
			if len(parent.Nested) > 8 {
				parent.Nested = append([]string(nil), parent.Nested[len(parent.Nested)-8:]...)
			}
			parent.Progress = NestedDisplayText(parent.Progress + line)
			break
		}
		c.showRunningTool()
	case core.EvToolProgress:
		c.tool(e.ID).Progress += e.Text
	case core.EvToolResult:
		t := c.tool(e.ID)
		r := e.Result
		t.Result = &r
		t.State = "done"
		if r.IsError {
			t.State = "error"
		}
		c.showRunningTool()
	case core.EvUsage:
		c.turn.projection.Usage = c.turn.projection.Usage.Add(e.Usage)
		if !e.External {
			c.turn.projection.ContextUsed = e.Usage.PromptTokens()
		}
		if e.Limits != nil && !e.External {
			c.turn.projection.Limits = *e.Limits
		}
	case core.EvAssistantMessage:
		if c.deps.SessionStore != nil {
			c.deps.SessionStore.FlushSession()
		}
	}
	c.goal.observe(ev)
	c.compact.observe(ev)
	c.res.observe(ev)
	c.publishAgent(ev)
	c.observePlanWork(ev)
	if projectionChanged(before, c.turn.projection) {
		c.publishTurnInfo()
	}
}

// projectionChanged ignores activity timestamps so streaming does not flood EvInfo.
func projectionChanged(a, b turnInfoProjection) bool {
	return a.Activity.Kind != b.Activity.Kind || a.Activity.Tool != b.Activity.Tool || !a.Activity.Since.Equal(b.Activity.Since) || a.Usage != b.Usage || a.ContextUsed != b.ContextUsed || a.ContextMax != b.ContextMax || a.Limits != b.Limits
}

// isBusy reports a running turn, a pending turn rescue or an in-flight compaction.
func (c *Controller) isBusy() bool {
	return c.shellCancel != nil || c.turn.busy || c.turn.rescuing || c.compactSeam.compacting()
}

// endRescue runs on the actor when the turn rescue completes.
func (c *Controller) endRescue() (aborted bool) {
	aborted = c.turn.rescueAborted
	c.turn.rescuing, c.turn.rescueAborted = false, false
	if aborted {
		c.holdUpdates()
	}
	return aborted
}

// rescueFailed reports the failed turn once; a retried turn reports its own end.
func (c *Controller) rescueFailed() {
	end := c.turn.rescueEnd
	c.turn.rescueEnd = core.EvTurnEnd{}
	c.goalSeam.goalAfterTurn(end)
}
func (c *Controller) turnOrigin() InputOrigin {
	if c.turn.busy {
		return c.turn.live.Origin
	}
	return ""
}
func (c *Controller) cancelTurn() {
	c.goalSeam.goalOnAbort()
	if c.turn.rescuing {
		c.turn.rescueAborted = true
	}
	if c.turn.cancel != nil {
		c.turn.cancel()
	}
	c.confirmSeam.denyAllPending("turn cancelled")
}

// turnInfoProjection carries turn-owned activity and usage into the actor Info.
type turnInfoProjection struct {
	Activity                Activity
	Usage                   provider.Usage
	ContextUsed, ContextMax int
	LastUserInputAt         time.Time
	LastTurnEndedAt         time.Time
	// Limits is the latest account allowance snapshot; zero when none.
	Limits provider.SubscriptionLimits
}

func (c *Controller) turnInfo() turnInfoProjection {
	p := c.turn.projection
	if p.Activity.Kind == "" {
		p.Activity.Kind = "idle"
	}
	return p
}

// currentAgent returns the active agent, building it lazily on the actor. The
// seam cannot return an error; a failed build returns nil and can be retried.
// Turn startup uses ensureAgent directly to retain the builder's error.
func (c *Controller) currentAgent() *core.Agent {
	if c.ensureAgent() != nil {
		return nil
	}
	return c.turn.agent
}
func (c *Controller) ensureAgent() error {
	if c.turn.agent != nil {
		return nil
	}
	if c.deps.AgentBuilder == nil {
		return errors.New("session agent builder unavailable")
	}
	ag, p, m, err := c.deps.AgentBuilder.BuildAgent()
	if err != nil {
		return err
	}
	if ag == nil {
		return errors.New("session agent builder returned nil")
	}
	c.turn.agent = ag
	c.deps.Provider, c.deps.Model = p, m
	if c.deps.AuthMethod != nil && c.authMethod() != c.Info().AuthMethod {
		c.publishTurnInfo()
	}
	return nil
}

// setAgent changes the actor-owned agent only when execution has stopped.
// A nil agent clears the cache so the next access rebuilds through AgentBuilder.
// Compaction may adopt a rescue agent, so only a running turn blocks it.
func (c *Controller) setAgent(ag *core.Agent) error {
	if c.turn.busy {
		return ErrBusy
	}
	// A prediction against the old agent is stale after any swap.
	c.cancelPrediction()
	old := c.turn.agent
	c.turn.agent = ag
	if old != ag {
		// The error belongs to the replaced model or transcript.
		c.turn.lastError = ""
	}
	if old != nil && old != ag {
		held := len(c.turn.held)
		for _, message := range old.DrainQueuedMessages() {
			if hostUpdate(message.HostEvent, InputOrigin(message.Origin)) {
				c.hold(message)
			} else if c.compact.busy {
				// A rescue model keeps the transcript, so steering follows it.
				ag.QueuePrompt(message)
			}
		}
		if len(c.turn.held) != held {
			c.publishQueue()
		}
	}
	return nil
}

// turnCallbacks serializes run callbacks without waiting on the actor. In
// particular, a reentrant sink called by actor-owned hooks cannot deadlock.
// One worker preserves sink order and the final run boundary in the same FIFO
// and applies each pending batch in a single actor call. The sink never blocks;
// past callbackMergeThreshold entries, consecutive text or tool-progress deltas
// for the same target are merged so the backlog stays bounded without loss.
type turnCallbacks struct {
	mu       sync.Mutex
	pending  []turnCallback
	wake     chan struct{}
	finished chan struct{}
}

// turnCallback holds either an agent event or an actor function.
type turnCallback struct {
	ev core.AgentEvent
	fn func()
}

const callbackMergeThreshold = 256

func (c *Controller) newTurnCallbacks() *turnCallbacks {
	q := &turnCallbacks{wake: make(chan struct{}, 1), finished: make(chan struct{})}
	go func() {
		for {
			select {
			case <-c.Done():
				return
			case <-q.finished:
				return
			case <-q.wake:
				for {
					q.mu.Lock()
					batch := q.pending
					q.pending = nil
					q.mu.Unlock()
					if len(batch) == 0 {
						break
					}
					if c.call(context.Background(), func() {
						for _, item := range batch {
							if item.fn != nil {
								item.fn()
							} else {
								c.applyAgentEvent(item.ev)
							}
						}
					}) != nil {
						return
					}
				}
			}
		}
	}()
	return q
}
func (q *turnCallbacks) push(fn func()) { q.add(turnCallback{fn: fn}) }
func (q *turnCallbacks) pushEvent(ev core.AgentEvent) {
	q.add(turnCallback{ev: ev})
}
func (q *turnCallbacks) add(item turnCallback) {
	q.mu.Lock()
	if n := len(q.pending); n >= callbackMergeThreshold && item.ev != nil {
		last := &q.pending[n-1]
		switch e := item.ev.(type) {
		case core.EvTextDelta:
			if prev, ok := last.ev.(core.EvTextDelta); ok {
				prev.Delta += e.Delta
				last.ev = prev
				item = turnCallback{}
			}
		case core.EvToolProgress:
			if prev, ok := last.ev.(core.EvToolProgress); ok && prev.ID == e.ID {
				prev.Text += e.Text
				last.ev = prev
				item = turnCallback{}
			}
		}
	}
	if item.ev != nil || item.fn != nil {
		q.pending = append(q.pending, item)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// maxErrorTextBytes bounds an error note: a provider may answer with a whole
// HTML page.
const maxErrorTextBytes = 4 << 10

// cutErrorText shortens text to maxErrorTextBytes without splitting a rune.
func cutErrorText(text string) string {
	if len(text) <= maxErrorTextBytes {
		return text
	}
	end := maxErrorTextBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// turnErrorText is what the user reads about a turn that failed on model.
func turnErrorText(err error, model string) string {
	text := cutErrorText(err.Error())
	if provider.IsModelRejectedError(err, model) {
		text += "; pick another model with /model"
	}
	return text
}

// rescueEligible mirrors modes.classifyRescueError: network, auth, permission,
// rate-limit and provider-unavailable failures can be fixed by switching
// models; context overflow has its own compaction path. A refusal can too,
// except when only a different prompt helps.
func rescueEligible(err error) bool {
	// Typed errors come first: their text holds provider prose.
	var refusal *provider.RefusalError
	if errors.As(err, &refusal) {
		return refusal.Category != provider.RefusalCategoryReasoningExtraction
	}
	var unknown *provider.StopReasonError
	if errors.As(err, &unknown) {
		return false
	}
	if err == nil || provider.IsContextOverflowError(err) {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, needle := range []string{
		"timeout", "deadline exceeded", "connection refused", "connection reset", "no such host", "tls handshake", "eof",
		"http 401", " 401:", "invalid_authentication", "token expired", "api key appears to be invalid",
		"http 403", " 403:", "permission denied", "forbidden",
		"http 429", " 429:", "rate limit", "rate_limit", "too many requests", "quota",
		"http 500", "http 502", "http 503", "http 504", " 500:", " 502:", " 503:", " 504:", "upstream connect error", "service unavailable", "internal server error", "bad gateway", "gateway timeout",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// ShellEscapeMetaKey marks user context appended from a client "!command".
// Clients use it to keep shell output out of input history and the session
// tree, and to hide it while the shell overlay shows the same output.
const ShellEscapeMetaKey = "shell_escape"
