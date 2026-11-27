package session

import "github.com/bnema/zut/packages/agent/skills"

// skillPinsState is the actor-owned pinned-skill preload of one conversation.
// While armed, the first eligible input to start a turn gets the pinned skill
// bodies folded into its text (see consumeSkillPins). Queued input stays raw:
// expansion happens at turn start, so queue recall and clearing need nothing.
type skillPinsState struct {
	armed bool
	// view is the cached Info projection; nil when nothing is pending.
	view *SkillPinsInfo
}

// armSkillPins runs once at construction, before the actor goroutine starts,
// like initAdvisor and initProfiles: it reads pin preferences and discovers
// skills through SkillStore. FirstPromptTransform (headless preload) keeps
// ownership of the first prompt when set, so the two paths never both apply.
func (c *Controller) armSkillPins() {
	if !c.deps.PreloadSkillPins || c.deps.SkillStore == nil || c.deps.FirstPromptTransform != nil {
		return
	}
	c.pins.armed = true
	c.pins.view = nil
	pins, err := c.deps.SkillStore.LoadSkillPins(c.deps.CWD)
	if err != nil {
		// Consumption retries the load; the warning explains a missing preload.
		c.pins.view = &SkillPinsInfo{Warnings: []string{"load pinned skills: " + err.Error()}}
		return
	}
	available := c.deps.SkillStore.SkillSnapshot()
	selected, warnings := pins.Resolve(available)
	if len(selected) == 0 && len(warnings) == 0 {
		return
	}
	view := &SkillPinsInfo{Warnings: warnings}
	for _, s := range selected {
		project, global := pins.Scopes(available, s)
		view.Pending = append(view.Pending, PinnedSkill{Name: s.Name, Project: project, Global: global})
	}
	c.pins.view = view
}

// skillPinsEligible reports whether in is a genuine user prompt that may
// consume armed pins. Host events and generated prompts (NoSkillPins) never
// do; headless Telegram input is not the conversation's own user.
func (c *Controller) skillPinsEligible(in Input) bool {
	if in.HostEvent || in.NoSkillPins {
		return false
	}
	return in.Origin == InputOriginUser || (in.Origin == InputOriginTelegram && !c.deps.Headless)
}

// skillPinsPending reports whether in would consume armed pins at turn start.
func (c *Controller) skillPinsPending(in Input) bool {
	return c.pins.armed && c.skillPinsEligible(in)
}

// consumeSkillPins disarms the preload and returns text with the currently
// pinned skills folded in. Pins are re-read because they may have changed
// since arming. A load failure is reported as a warning note and leaves the
// text raw, like the headless preload. Actor only.
func (c *Controller) consumeSkillPins(text string) string {
	c.pins.armed = false
	c.pins.view = nil
	pins, err := c.deps.SkillStore.LoadSkillPins(c.deps.CWD)
	if err != nil {
		c.publish(EvNote, NoteEvent{Note: Note{Level: "warn", Text: "pinned skills not loaded: " + err.Error()}})
		return text
	}
	selected, _ := pins.Resolve(c.deps.SkillStore.SkillSnapshot())
	return skills.PreloadPrompt(selected, text)
}
