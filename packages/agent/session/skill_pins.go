package session

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/core"
)

// SkillPinsRawMetaKey stores the original text of a prompt expanded with pinned skills.
const SkillPinsRawMetaKey = "zut_skill_pins_raw"

// skillPinsState is the actor-owned pinned-skill preload of one conversation.
// While armed, the first eligible input to start a turn gets the pinned skill
// bodies folded into its text (see consumeSkillPins). Queued input stays raw:
// expansion happens at turn start, so queue recall and clearing need nothing.
type skillPinsState struct {
	armed bool
	// view is the cached Info projection; nil when nothing is pending.
	view *SkillPinsInfo
}

// armSkillPins arms the preload for the current CWD. It runs at construction,
// before the actor goroutine starts (like initAdvisor and initProfiles), and
// on the actor after a successful ChangeCWD. It reads pin preferences and
// discovers skills through SkillStore.
func (c *Controller) armSkillPins() {
	if !c.deps.PreloadSkillPins || c.deps.SkillStore == nil {
		return
	}
	c.pins.armed = true
	c.refreshSkillPinsView()
}

// refreshSkillPinsView re-resolves the pending selection without changing
// whether pins are armed.
func (c *Controller) refreshSkillPinsView() {
	c.pins.view = nil
	pins, err := c.deps.SkillStore.LoadSkillPins(c.deps.CWD)
	if err != nil {
		// Consumption retries the load; the warning explains a missing preload.
		c.pins.view = &SkillPinsInfo{Warnings: []string{"load pinned skills: " + err.Error()}}
		return
	}
	if len(pins.Project) == 0 && len(pins.Global) == 0 {
		return
	}
	available := c.deps.SkillStore.SkillSnapshot(c.deps.CWD)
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

// SkillList lists the user-visible skills (built-ins excluded) with the pin
// preferences for the session cwd. It is read-only, so it runs while a turn
// or compaction is active. Only the cwd and store are read on the actor;
// skill discovery and the pin file read run off it so a slow filesystem
// never stalls the session. A pin load failure is reported as a warning so
// the skills are still listed.
func (c *Controller) SkillList(ctx context.Context) (SkillList, error) {
	var store SkillStore
	var cwd string
	if err := c.call(ctx, func() { store, cwd = c.deps.SkillStore, c.deps.CWD }); err != nil {
		return SkillList{}, err
	}
	if store == nil {
		return SkillList{}, errors.New("skill store unavailable")
	}
	out := SkillList{CWD: cwd, Skills: []SkillEntry{}}
	for _, s := range skills.VisibleSkills(store.SkillSnapshot(cwd)) {
		out.Skills = append(out.Skills, SkillEntry{
			Name: s.Name, Aliases: append([]string(nil), s.Aliases...), Description: s.Description,
			Body: s.Body, Path: s.Path, Source: s.Source, DisableModelInvocation: s.DisableModelInvocation,
		})
	}
	pins, err := store.LoadSkillPins(cwd)
	if err != nil {
		out.Warnings = []string{"load pinned skills: " + err.Error()}
		return out, nil
	}
	out.Pins = pins
	return out, nil
}

// skillPinsEligible reports whether in is a genuine user prompt that may
// consume armed pins. Host events and generated prompts (NoSkillPins) never
// do; headless Telegram input is not the conversation's own user.
func (c *Controller) skillPinsEligible(in Input) bool {
	if in.HostEvent || in.NoSkillPins || in.delivered || (strings.TrimSpace(in.Text) == "" && len(in.Images) == 0) {
		return false
	}
	return in.Origin == InputOriginUser || (in.Origin == InputOriginTelegram && !c.deps.Headless)
}

// skillPinsPending reports whether in would consume armed pins at turn start.
func (c *Controller) skillPinsPending(in Input) bool {
	return c.pins.armed && c.skillPinsEligible(in)
}

// skillPinsHoldSteer reports whether a busy steer of in must queue so pending
// pins expand at its turn start. With nothing resolved to preload (no pins,
// or only unavailable ones) steering is unaffected. Re-read preferences here
// because another session can change them after this conversation is armed.
func (c *Controller) skillPinsHoldSteer(in Input) bool {
	if !c.skillPinsPending(in) {
		return false
	}
	c.refreshSkillPinsView()
	return c.pins.view != nil && len(c.pins.view.Pending) > 0
}

// inputInvokedSkills returns the skills recorded on in, or the skill that a
// /skill: invocation in its text expands, read before queue merging or pinned
// skills rewrite the text. Only genuine user input counts. The slice is never
// nil, so callers can tell a read input from an unread one. Actor only.
func (c *Controller) inputInvokedSkills(in Input) []core.RetainedSkill {
	if in.invokedSkills != nil {
		return in.invokedSkills
	}
	out := []core.RetainedSkill{}
	if c.skillPinsEligible(in) {
		if name := skills.InvokedSkillName(in.Text); name != "" {
			out = append(out, core.RetainedSkill{Name: name})
		}
	}
	return out
}

// appendInvokedSkills adds each skill of more to list unless list already
// names it; a duplicate only fills a missing path, so a pinned skill's known
// path survives a name-only /skill: invocation of the same skill.
func appendInvokedSkills(list []core.RetainedSkill, more ...core.RetainedSkill) []core.RetainedSkill {
	for _, s := range more {
		idx := slices.IndexFunc(list, func(existing core.RetainedSkill) bool { return existing.Name == s.Name })
		switch {
		case idx < 0:
			list = append(list, s)
		case list[idx].Path == "":
			// Copy before writing: list may be shared with a queued input.
			list = slices.Clone(list)
			list[idx].Path = s.Path
		}
	}
	return list
}

// consumeSkillPins disarms the preload and returns text with the currently
// pinned skills folded in. Pins are re-read because they may have changed
// since arming. A load failure is reported as a warning note and leaves the
// text raw. Load failures and unavailable pins are also logged for headless
// clients, which render no notes; per the session logging policy the log
// carries only content-free data (an error category, a count). The pinned
// skills are returned so the prompt can be tagged with them; core retains
// them when it appends the prompt. Actor only.
func (c *Controller) consumeSkillPins(text string) (string, []core.RetainedSkill) {
	c.pins.armed = false
	c.pins.view = nil
	pins, err := c.deps.SkillStore.LoadSkillPins(c.deps.CWD)
	if err != nil {
		c.logger().Warn("pinned skills load failed", "error_category", errorCategory(err))
		c.publish(EvNote, NoteEvent{Note: Note{Level: "warn", Text: "pinned skills not loaded: " + err.Error()}})
		return text, nil
	}
	if len(pins.Project) == 0 && len(pins.Global) == 0 {
		return text, nil
	}
	selected, warnings := pins.Resolve(c.deps.SkillStore.SkillSnapshot(c.deps.CWD))
	if len(warnings) > 0 {
		c.logger().Warn("pinned skills unavailable", "count", len(warnings))
	}
	pinned := make([]core.RetainedSkill, 0, len(selected))
	for _, s := range selected {
		pinned = append(pinned, skills.Retained(s))
	}
	return skills.PreloadPrompt(selected, text), pinned
}
