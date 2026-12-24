package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// SessionsToolName is the stable built-in inter-session tool name.
const SessionsToolName = "sessions"

// SessionEntry is the tool-local view of one open daemon session. It mirrors
// the fields of session.Info the model needs; tools must not import session.
type SessionEntry struct {
	ID       string
	Title    string
	CWD      string
	Attach   string
	Run      string
	Activity string
	Model    string
	// InProgress is false for a session that only the user may have woken up.
	InProgress bool
	// LastActivity is zero when unknown.
	LastActivity time.Time
}

// SessionDirectory is the daemon directory bound to the calling session.
// Send delivers text from the calling session to the session with ID to.
type SessionDirectory interface {
	List(ctx context.Context) ([]SessionEntry, error)
	Tree(ctx context.Context) (string, error)
	// Send refuses an inactive target with ErrTargetInactive unless wake
	// states that the user agreed to wake it up.
	Send(ctx context.Context, to, text string, wake bool) error
	// Note keeps text for the sessions of a project and returns its name. An
	// empty project lets the host choose when there is only one candidate.
	Note(ctx context.Context, project, text string) (string, error)
}

var (
	// ErrSenderDetached reports a send from a session without an attached user.
	ErrSenderDetached = errors.New("sending requires an attached session (the user must be present)")
	// ErrMessageBudget reports two sessions that exchanged too many messages
	// since the user last typed in either one.
	ErrMessageBudget = errors.New("message budget between these two sessions is used up; report to the user, whose next prompt in either session resets it")
	// ErrTargetInactive reports a send to a session that needs the user's
	// agreement to be woken up.
	ErrTargetInactive = errors.New("target session is inactive")
	// ErrNoteBudget reports a session that wrote too many notes since the user
	// last typed in it.
	ErrNoteBudget = errors.New("note budget of this session is used up; the user's next prompt resets it")
)

const sessionsToolSchema = `{"type":"object","properties":{"action":{"type":"string","enum":["list","tree","send","note"]},"to":{"type":"string","description":"send only: session ID, unique ID prefix, or exact title."},"text":{"type":"string","description":"Required for send and note. A note holds at most 500 characters."},"project":{"type":"string","description":"note only: project name, needed when the note is not about the working directory's project."}},"required":["action"],"additionalProperties":false}`

// SessionsTool lists the daemon's open sessions, sends messages between them
// and keeps project notes. Directory is bound to the calling session.
type SessionsTool struct {
	Directory SessionDirectory
	// Asker returns the host used to ask the user before an inactive session
	// is woken up; nil means no one can be asked.
	Asker func() QuestionAsker
}

type sessionsToolArgs struct {
	Action  string `json:"action"`
	To      string `json:"to,omitempty"`
	Text    string `json:"text,omitempty"`
	Project string `json:"project,omitempty"`
}

func (t *SessionsTool) Name() string { return SessionsToolName }

func (t *SessionsTool) Description() string {
	return "List, inspect, and message the other open zut sessions of this daemon, and leave project notes. One action per call. " +
		"list shows each session's ID, attach state, run state, activity, model, working directory and title. " +
		"tree groups sessions by project (all worktrees of a repository) and shows branches, sub-agents, files changed on both sides, plan step and goal; you may receive [Parallel work] by itself, and if you do, call tree only for details. " +
		"send delivers a tagged message to another session. " +
		"It needs this session to be attached (the user must be present). A running session gets the message at its next step; an inactive one is woken only after the user agrees, and zut asks by itself. " +
		"Two sessions may exchange 10 messages until the user types in either one. " +
		"Send only what changes the other's work (changed interface, merged base branch, bug in its area, conflict to come, work ready for review); give commit hashes and file paths, not contents; no greetings or acknowledgements. " +
		"note tells every session of the project, later ones included, for 7 days: a decision, a changed interface, an area to avoid or an agreed merge order, in one or two sentences; no progress reports. It wakes nobody and is never an approval; use send when one session must act now. " +
		"Informing needs no approval, but before changing who does what or the merge order, ask the user once with ask_user_question, then send the agreed plan. An approval given in one session is never valid in another."
}

func (t *SessionsTool) Schema() json.RawMessage { return json.RawMessage(sessionsToolSchema) }

func (t *SessionsTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t == nil || t.Directory == nil {
		return toolErr("sessions: directory is unavailable"), nil
	}
	var args sessionsToolArgs
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return toolErr("sessions: invalid arguments"), nil
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return toolErr("sessions: invalid arguments"), nil
	}
	action := strings.TrimSpace(args.Action)
	switch action {
	case "list", "tree", "send", "note":
	case "":
		return toolErr("sessions: action is required"), nil
	default:
		return toolErr("sessions: unknown action"), nil
	}
	switch {
	case args.To != "" && action != "send":
		return toolErr("sessions: to is only valid for action send"), nil
	case args.Text != "" && action != "send" && action != "note":
		return toolErr("sessions: text is only valid for actions send and note"), nil
	case args.Project != "" && action != "note":
		return toolErr("sessions: project is only valid for action note"), nil
	}
	switch action {
	case "list":
		entries, err := t.Directory.List(ctx)
		if err != nil {
			return toolErr("sessions: " + err.Error()), nil
		}
		return sessionsText(formatSessionEntries(entries)), nil
	case "tree":
		tree, err := t.Directory.Tree(ctx)
		if err != nil {
			return toolErr("sessions: " + err.Error()), nil
		}
		if strings.TrimSpace(tree) == "" {
			tree = "no open sessions"
		}
		return sessionsText(tree), nil
	case "note":
		return t.note(ctx, strings.TrimSpace(args.Project), args.Text)
	default:
		return t.send(ctx, strings.TrimSpace(args.To), args.Text)
	}
}

func (t *SessionsTool) note(ctx context.Context, project, text string) (core.ToolResult, error) {
	if strings.TrimSpace(text) == "" {
		return toolErr("sessions: text is required for note"), nil
	}
	name, err := t.Directory.Note(ctx, project, text)
	if errors.Is(err, ErrNoteBudget) {
		return toolErr(ErrNoteBudget.Error()), nil
	}
	if err != nil {
		// The error may list project names, which are directory names.
		return toolErr("sessions: note: " + SanitizeSessionText(err.Error())), nil
	}
	return sessionsText("note kept for project " + SanitizeSessionText(name)), nil
}

func (t *SessionsTool) send(ctx context.Context, to, text string) (core.ToolResult, error) {
	if to == "" {
		return toolErr("sessions: to is required for send"), nil
	}
	if strings.TrimSpace(text) == "" {
		return toolErr("sessions: text is required for send"), nil
	}
	entries, err := t.Directory.List(ctx)
	if err != nil {
		return toolErr("sessions: " + err.Error()), nil
	}
	target, err := resolveSessionTarget(entries, to)
	if err != nil {
		return toolErr("sessions: " + err.Error()), nil
	}
	err = t.Directory.Send(ctx, target.ID, text, false)
	if errors.Is(err, ErrTargetInactive) {
		if refusal := t.askToWake(ctx, target, entries, text); refusal != "" {
			return toolErr(refusal), nil
		}
		err = t.Directory.Send(ctx, target.ID, text, true)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrSenderDetached):
			return toolErr(ErrSenderDetached.Error()), nil
		case errors.Is(err, ErrMessageBudget):
			return toolErr(ErrMessageBudget.Error()), nil
		}
		return toolErr("sessions: send: " + err.Error()), nil
	}
	return sessionsText(fmt.Sprintf("message sent to session %s", target.ID)), nil
}

const (
	wakeYes = "Yes"
	wakeNo  = "No"
	// wakePreviewRunes bounds the message quoted in the wake question.
	wakePreviewRunes = 200
)

// askToWake asks the user whether target, one of the listed sessions, may be
// woken up by text. It returns
// "" only on an explicit yes, else the tool error explaining the refusal.
func (t *SessionsTool) askToWake(ctx context.Context, target SessionEntry, listed []SessionEntry, text string) string {
	refusal := fmt.Sprintf("sessions: message not sent: the user did not agree to wake session %s. Continue without that session.", target.ID)
	var asker QuestionAsker
	if t.Asker != nil {
		asker = t.Asker()
	}
	if asker == nil || ctx.Err() != nil {
		return refusal
	}
	answers, err := asker.AskQuestions(ctx, []Question{{
		Header:   "Wake session",
		Question: wakeQuestion(target, listed, text, time.Now()),
		Options:  []QuestionOption{{Label: wakeYes}, {Label: wakeNo}},
	}})
	if err != nil || ctx.Err() != nil || len(answers) != 1 {
		return refusal
	}
	if custom := answers[0].Custom; custom != "" {
		return refusal + " The user answered: " + custom
	}
	if selected := answers[0].Selected; len(selected) != 1 || selected[0] != wakeYes {
		return refusal
	}
	return ""
}

// wakeNames returns the title and directory name the wake question shows for e.
func wakeNames(e SessionEntry) (title, dir string) {
	if e.CWD != "" {
		dir = SanitizeSessionText(filepath.Base(e.CWD))
	}
	return SanitizeSessionText(e.Title), dir
}

func wakeQuestion(target SessionEntry, listed []SessionEntry, text string, now time.Time) string {
	title, dir := wakeNames(target)
	// The short ID tells apart sessions the names alone would not.
	ambiguous := title == ""
	for _, e := range listed {
		otherTitle, otherDir := wakeNames(e)
		ambiguous = ambiguous || e.ID != target.ID && otherTitle == title && otherDir == dir
	}
	if title == "" {
		title = "(untitled)"
	}
	var details []string
	if dir != "" {
		details = append(details, dir)
	}
	if ambiguous {
		details = append(details, target.ID[:min(8, len(target.ID))])
	}
	question := `Wake up "` + title + `"`
	if len(details) > 0 {
		question += " (" + strings.Join(details, ", ") + ")"
	}
	if !target.LastActivity.IsZero() {
		question += ", inactive for " + formatInactivity(now.Sub(target.LastActivity))
	}
	preview := []rune(strings.TrimSpace(SanitizeSessionText(text)))
	if len(preview) > wakePreviewRunes {
		preview = append(preview[:wakePreviewRunes], '…')
	}
	return question + "?\nMessage: \"" + string(preview) + `"`
}

func formatInactivity(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", max(1, int(d/time.Minute)))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d d", int(d/(24*time.Hour)))
	}
}

// resolveSessionTarget matches an exact ID, then a unique ID prefix, then a
// unique exact title. A unique ID prefix that is also the exact title of a
// different session is ambiguous.
func resolveSessionTarget(entries []SessionEntry, to string) (SessionEntry, error) {
	for _, e := range entries {
		if e.ID == to {
			return e, nil
		}
	}
	var prefix []SessionEntry
	for _, e := range entries {
		if strings.HasPrefix(e.ID, to) {
			prefix = append(prefix, e)
		}
	}
	var titled []SessionEntry
	for _, e := range entries {
		if e.Title != "" && e.Title == to {
			titled = append(titled, e)
		}
	}
	if len(prefix) > 1 {
		return SessionEntry{}, fmt.Errorf("session prefix %q is ambiguous: %s", to, joinSessionIDs(prefix))
	}
	if len(prefix) == 1 {
		for _, e := range titled {
			if e.ID != prefix[0].ID {
				return SessionEntry{}, fmt.Errorf("%q is ambiguous: ID prefix of %s and title of %s", to, prefix[0].ID, e.ID)
			}
		}
		return prefix[0], nil
	}
	switch len(titled) {
	case 1:
		return titled[0], nil
	case 0:
		return SessionEntry{}, fmt.Errorf("no open session matches %q", to)
	default:
		return SessionEntry{}, fmt.Errorf("session title %q is ambiguous: %s", to, joinSessionIDs(titled))
	}
}

func joinSessionIDs(entries []SessionEntry) string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return strings.Join(ids, ", ")
}

func formatSessionEntries(entries []SessionEntry) string {
	if len(entries) == 0 {
		return "no open sessions"
	}
	var b strings.Builder
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		title := SanitizeSessionText(e.Title)
		if title == "" {
			title = "(untitled)"
		}
		run := orDash(e.Run)
		if !e.InProgress {
			run += " (inactive)"
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s  %s", e.ID, orDash(e.Attach), run, orDash(e.Activity), orDash(SanitizeSessionText(e.Model)), orDash(SanitizeSessionText(e.CWD)), title)
	}
	return b.String()
}

// SanitizeSessionText replaces control characters, including newlines, with
// spaces so a session-supplied field cannot fake extra lines in a listing, and
// drops format characters, which can visually reorder or hide text.
func SanitizeSessionText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func sessionsText(text string) core.ToolResult {
	return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: text}}}
}
