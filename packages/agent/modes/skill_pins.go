package modes

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/tui"
)

// skillPinState is the client view of the session's skills and pinned-skill
// preload. The session owns the preload (Info.SkillPins) and the catalogue
// (SkillList); this keeps the last list fetched for the attached session, for
// the /skills picker, the /skill: suggester and /skill:<name> expansion, plus
// the raw drafts submitted while pins were pending so input history can show
// them instead of their expansion. Guarded by i.mu.
//
// The list is fetched on /skills, on every new /skill: autocomplete, after a
// pin toggle and when /skill:<name> misses it; a session cwd change (Info,
// from any client), /reload-ext and session switches drop it. Drafts belong
// to the attached session and are cleared on a switch. Between fetches it may be stale, for example after a
// SKILL.md edit, until the next of those refreshes.
type skillPinState struct {
	list   []*skills.Skill
	gen    uint64 // sessionGen the list belongs to
	listOK bool
	// drops counts dropSkillListLocked calls, so a list fetched before a
	// drop is not cached after it.
	drops  uint64
	drafts []string
}

// maxPinnedDrafts bounds the raw drafts remembered for input history.
const maxPinnedDrafts = 8

const skillListUnsupported = "daemon too old to list skills; run \"zut daemon restart\""

// cachedSkillsLocked returns the list fetched for the attached session and
// whether there is one. The caller holds i.mu.
func (i *Interactive) cachedSkillsLocked() ([]*skills.Skill, bool) {
	if !i.skillPins.listOK || i.skillPins.gen != i.sessionGen {
		return nil, false
	}
	return i.skillPins.list, true
}

// dropSkillListLocked forgets the cached list (cwd or extension changes).
func (i *Interactive) dropSkillListLocked() {
	i.skillPins.list, i.skillPins.listOK = nil, false
	i.skillPins.drops++
}

// resetSkillPinsLocked forgets the list and drafts of the previous session
// on a session switch. The caller holds i.mu.
func (i *Interactive) resetSkillPinsLocked() {
	i.dropSkillListLocked()
	i.skillPins.drafts = nil
}

// startSkillListLocked lists the session's skills off the render loop and
// runs apply on the loop, without i.mu, unless the attached session changed
// meanwhile. A successful result refreshes the cache first. The caller holds
// i.mu.
func (i *Interactive) startSkillListLocked(apply func(list []*skills.Skill, res session.SkillList, err error)) {
	gen, drops, port, parent := i.sessionGen, i.skillPins.drops, i.port, i.runCtx
	if port == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	timeout := i.sessionCallTimeout()
	go func() {
		ctx, cancel := context.WithTimeout(parent, timeout)
		res, err := port.SkillList(ctx)
		cancel()
		select {
		case i.loopCalls <- func() {
			i.mu.Lock()
			if gen != i.sessionGen {
				i.mu.Unlock()
				return
			}
			var list []*skills.Skill
			if err == nil {
				list = skillsFromEntries(res.Skills)
				if drops == i.skillPins.drops {
					i.skillPins.list, i.skillPins.gen, i.skillPins.listOK = list, gen, true
				}
			}
			i.mu.Unlock()
			apply(list, res, err)
			i.invalidate()
		}:
		case <-parent.Done():
		}
	}()
}

// skillsFromEntries converts listed entries for the picker and expansion.
func skillsFromEntries(entries []session.SkillEntry) []*skills.Skill {
	out := make([]*skills.Skill, 0, len(entries))
	for _, e := range entries {
		out = append(out, &skills.Skill{
			Name: e.Name, Aliases: e.Aliases, Description: e.Description, Body: e.Body,
			Path: e.Path, Source: e.Source, DisableModelInvocation: e.DisableModelInvocation,
		})
	}
	return out
}

// reportSkillListErrorLocked shows a listing failure in the status line.
func (i *Interactive) reportSkillListErrorLocked(err error) {
	i.statusOK = ""
	if errors.Is(err, session.ErrUnknownRequest) {
		i.statusErr = skillListUnsupported
		return
	}
	i.statusErr = "skills: " + err.Error()
}

// applySkillListLocked feeds a listing's pins and warnings to the picker.
func (i *Interactive) applySkillListLocked(res session.SkillList) {
	i.skillsDialog.pins = res.Pins
	i.skillsDialog.canPin = true
	i.addSkillPinWarningsLocked(res.Warnings)
}

// openSkillsDialog opens the skill inspector on a fresh listing, so edits to
// a SKILL.md made during a session show up on the next /skills. A daemon
// without skill_list gets a hint and an empty, read-only picker.
func (i *Interactive) openSkillsDialog() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.startSkillListLocked(func(list []*skills.Skill, res session.SkillList, err error) {
		i.mu.Lock()
		defer i.mu.Unlock()
		if err != nil {
			i.reportSkillListErrorLocked(err)
			if errors.Is(err, session.ErrUnknownRequest) {
				i.skillsDialog.Open(nil)
				i.skillsDialog.pins, i.skillsDialog.canPin = skills.Pins{}, false
			}
			return
		}
		i.skillsDialog.Open(list)
		i.applySkillListLocked(res)
	})
}

// expandSkillSlash expands /skill:<name> [request] from the cached list, or
// from a fresh listing when the list is missing or lacks the skill, and
// submits the prompt.
func (i *Interactive) expandSkillSlash(ctx context.Context, cmd string) {
	expand := func(list []*skills.Skill, report bool) bool {
		prompt, _, err := expandSkillCommand(cmd, list)
		if err != nil {
			if report {
				i.mu.Lock()
				i.statusErr, i.statusOK = err.Error(), ""
				i.mu.Unlock()
			}
			return false
		}
		i.submitOrQueuePrompt(ctx, prompt)
		return true
	}
	i.mu.Lock()
	cached, ok := i.cachedSkillsLocked()
	i.mu.Unlock()
	if ok && expand(cached, false) {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.startSkillListLocked(func(list []*skills.Skill, _ session.SkillList, err error) {
		if err != nil {
			i.mu.Lock()
			i.reportSkillListErrorLocked(err)
			i.mu.Unlock()
			return
		}
		expand(list, true)
	})
}

// refreshSkillSuggestionsLocked shows the cached skills in the /skill:
// suggester and refreshes them from a new listing. The caller holds i.mu and
// owns i.suggest.
func (i *Interactive) refreshSkillSuggestionsLocked() {
	cached, _ := i.cachedSkillsLocked()
	i.suggest.SetSkills(cached)
	i.startSkillListLocked(func(list []*skills.Skill, _ session.SkillList, err error) {
		if err != nil {
			return
		}
		i.mu.Lock()
		i.suggest.SetSkills(list)
		i.mu.Unlock()
	})
}

// skillPinToggleRequest validates a picker key: 'p' (project) or 'g'
// (global) on a listed skill of a pinnable picker. ok is false when the key is
// not a pin key or the picker does not pin (closed, body view, empty,
// read-only); the caller then forwards the key to the dialog.
func skillPinToggleRequest(k tui.Key, d *skillsDialog) (name string, global, ok bool) {
	if k.Kind != tui.KeyRune || (k.Rune != 'p' && k.Rune != 'g') {
		return "", false, false
	}
	sk := d.selectedSkill()
	if sk == nil || !d.canPin {
		return "", false, false
	}
	return sk.Name, k.Rune == 'g', true
}

// handleSkillPinKey applies the picker's p/g keys through the session and
// then refreshes the picker from a new listing. It reports whether the key
// was consumed.
func (i *Interactive) handleSkillPinKey(k tui.Key) bool {
	i.mu.Lock()
	name, global, ok := skillPinToggleRequest(k, i.skillsDialog)
	gen, port, parent := i.sessionGen, i.port, i.runCtx
	i.mu.Unlock()
	if !ok || port == nil {
		return ok
	}
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(parent, i.sessionCallTimeout())
		err := port.ToggleSkillPin(ctx, name, global)
		cancel()
		select {
		case i.loopCalls <- func() { i.finishSkillPinToggle(gen, err) }:
		case <-parent.Done():
		}
	}()
	return true
}

// finishSkillPinToggle reports a toggle and refreshes the open picker.
func (i *Interactive) finishSkillPinToggle(gen uint64, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if gen != i.sessionGen {
		return
	}
	if err != nil {
		i.statusOK, i.statusErr = "", "save skill pin: "+err.Error()
		i.invalidate()
		return
	}
	i.statusOK, i.statusErr = "skill pins updated", ""
	i.startSkillListLocked(func(list []*skills.Skill, res session.SkillList, err error) {
		i.mu.Lock()
		defer i.mu.Unlock()
		if err != nil {
			i.reportSkillListErrorLocked(err)
			return
		}
		if i.skillsDialog.Active() {
			i.skillsDialog.Refresh(list)
			i.applySkillListLocked(res)
		}
	})
	i.invalidate()
}

// skillPinsNotice renders the read-only "[Pinned skills]" section shown above
// the input while the session has pins pending, never as editor text.
func skillPinsNotice(pins *session.SkillPinsInfo, th tui.Theme, cols int) []string {
	if pins == nil || len(pins.Pending) == 0 || cols < 4 {
		return nil
	}
	names := make([]string, 0, len(pins.Pending))
	for _, p := range pins.Pending {
		name := p.Name
		switch {
		case p.Project && p.Global:
			name += " (project + global)"
		case p.Project:
			name += " (project)"
		case p.Global:
			name += " (global)"
		}
		names = append(names, name)
	}
	return tui.RenderPinnedSkills(th, names, cols)
}

// addSkillPinWarningsLocked shows pin warnings in the host-only reload error
// list, skipping ones already shown. The caller must hold i.mu.
func (i *Interactive) addSkillPinWarningsLocked(warnings []string) {
	for _, w := range warnings {
		if w = "skill pins: " + w; !slices.Contains(i.reloadErrors, w) {
			i.reloadErrors = append(i.reloadErrors, w)
		}
	}
}

// recordPinnedDraftLocked remembers a raw user draft submitted while pins
// are pending: the session folds them into one of these drafts. The caller
// holds i.mu.
func (i *Interactive) recordPinnedDraftLocked(in session.Input) {
	p := i.portInfo.SkillPins
	if p == nil || len(p.Pending) == 0 || in.HostEvent || in.NoSkillPins || in.Origin != session.InputOriginUser || in.Text == "" {
		return
	}
	i.skillPins.drafts = append(i.skillPins.drafts, in.Text)
	if n := len(i.skillPins.drafts); n > maxPinnedDrafts {
		i.skillPins.drafts = slices.Clone(i.skillPins.drafts[n-maxPinnedDrafts:])
	}
}

// rawPinnedDraft maps a transcript prompt expanded with pinned skills back to
// the draft the user typed. Only a prompt starting with the preload header and
// ending with the request marker and a recorded draft is mapped, so user text
// resembling a preamble is never changed.
func rawPinnedDraft(text string, drafts []string) string {
	if !strings.HasPrefix(text, skills.PreloadPromptHeader) {
		return text
	}
	for _, d := range drafts {
		if strings.HasSuffix(text, skills.PreloadPromptRequestMarker+d) {
			return d
		}
	}
	return text
}
