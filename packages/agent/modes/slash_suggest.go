package modes

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"

	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/tui"
)

// slashCommand is one entry in the autocomplete popup. Header rows
// (group dividers like "── extensions ───") are real entries
// flagged with header=true; they render but aren't navigable.
type slashCommand struct {
	Name   string // with leading "/"
	Desc   string
	Header bool // true = visual divider, not selectable
}

// slashCancelsTurn reports whether the named slash command, when run
// while a turn is in flight, requires the active turn to be cancelled
// first. The destructive commands (those that mutate the transcript
// or rebuild the agent) need a quiet state; the rest run alongside
// the streaming response without trouble.
func slashCancelsTurn(head string) bool {
	switch strings.ToLower(head) {
	case "/clear", "/compact", "/logout", "/login", "/model", "/llama", "/reload-ext", "/cd", "/fork":
		return true
	}
	return false
}

// splitSlash separates the command from its arguments at the first whitespace.
// Only that separator is consumed; the rest is passed to extensions verbatim.
func splitSlash(text string) (head, args string) {
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	if idx := strings.IndexFunc(text, unicode.IsSpace); idx >= 0 {
		_, size := utf8.DecodeRuneInString(text[idx:])
		return text[:idx], text[idx+size:]
	}
	return text, ""
}

func slashCommandCancelsTurn(cmd string) bool {
	head, args := splitSlash(cmd)
	return parsedSlashCancelsTurn(head, args)
}

func parsedSlashCancelsTurn(head, args string) bool {
	if slashCancelsTurn(head) {
		return true
	}
	action, _ := splitSlash(args)
	return strings.EqualFold(head, "/session") && strings.EqualFold(action, "fork")
}

// slashCatalog lists every slash command the interactive mode handles.
// Keep in sync with runSlash().
var slashCatalog = []slashCommand{
	{Name: "/help", Desc: "show key bindings and commands"},
	{Name: "/info", Desc: "show the current session's details and file path"},
	{Name: "/login", Desc: "log in via api key or subscription"},
	{Name: "/logout", Desc: "clear a provider's credentials"},
	{Name: "/model", Desc: "pick a model (or /model <id>)"},
	{Name: "/reasoning", Desc: "set the reasoning level"},
	{Name: "/profile", Desc: "activate model + reasoning + fast-mode profile (/profile <1-9>)"},
	{Name: "/fast", Desc: "toggle fast mode"},
	{Name: "/advisor", Desc: "passive reviewer model watching the agent (/advisor provider/model:reasoning | on | off)"},
	{Name: "/orchestrator", Desc: "toggle automatic subagent orchestration"},
	{Name: "/goal", Desc: "start or control an autonomous goal"},
	{Name: "/llama", Desc: "manage llama.cpp router models"},
	{Name: "/find", Desc: "search sessions and messages across all projects"},
	{Name: "/pin", Desc: "pin this session to the top of /find, or unpin it (/pin [reason])"},
	{Name: "/fork", Desc: "pick a user message and fork; inherits parent launch settings"},
	{Name: "/session", Desc: "inspect, export, import, fork, or browse the current session"},
	{Name: "/jump", Desc: "scroll the chat to a previous turn (or /jump <text>)"},
	{Name: "/compact", Desc: "summarize and replace the transcript to free up context"},
	{Name: "/study", Desc: "read every file in the cwd (or a passed file/dir) so the agent has full context"},
	{Name: "/btw", Desc: "side-chat that doesn't add to the main thread (saves tokens)"},
	{Name: "/jail", Desc: "confine tools to the current directory"},
	{Name: "/unjail", Desc: "allow tools to touch paths outside this directory"},
	{Name: "/skills", Desc: "list discovered skills (SKILL.md files)"},
	{Name: "/subagents", Desc: "supervise background subagents with lifecycle, logs, and optional worktrees"},
	{Name: "/reload-ext", Desc: "hot-reload all extensions (re-read manifests and respawn)"},
	{Name: "/telegram", Desc: "connect or disconnect the telegram bridge"},
	{Name: "/settings", Desc: "open settings"},
	{Name: "/copy", Desc: "copy the last assistant quote/code block (or /copy all)"},
	{Name: "/clear", Desc: "clear the chat transcript"},
	{Name: "/detach", Desc: "detach from the daemon session (keeps it running)"},
	{Name: "/exit", Desc: "exit zut"},
}

var sessionSlashCommands = []slashCommand{
	{Name: "/session timeline", Desc: "inspect context, messages, and tool calls"},
	{Name: "/session export", Desc: "write the current session to a .zutsession file"},
	{Name: "/session import", Desc: "load a .zutsession file into this directory"},
	{Name: "/session fork", Desc: "branch from a past user message; inherits parent launch settings"},
	{Name: "/session tree", Desc: "switch branches; new forks inherit parent launch settings"},
}

// slashSuggester renders the popup that appears when the editor starts
// with "/". It does not own any input state — the editor drives.
const slashSuggestPageSize = 8

type slashSuggester struct {
	cursor int

	// jailed and llamaConfigured drive state-dependent command visibility.
	jailed          bool
	llamaConfigured bool

	// extra are commands contributed by extensions, refreshed each
	// frame from the extension manager. Empty when no extensions
	// have registered any. Sorted by name in SetExtra so map
	// iteration order doesn't reshuffle the popup between frames.
	extra []slashCommand

	// skills are dynamic /skill:<name> entries. skillInputActive tracks
	// whether the editor is already in one autocomplete session so the
	// interactive mode can refresh discovery once instead of every frame.
	skills           []slashCommand
	skillInputActive bool

	// lastMatches is the list shown in the most recent Render call.
	// Up/Down read it so they know which indexes to skip across
	// header rows.
	lastMatches []slashCommand
}

// SetExtra updates the extension-contributed command list. Called
// once per render with the live snapshot from the extension manager.
// The list is sorted by name so the popup ordering stays stable
// across redraws (Manager.Commands() iterates a map, which Go
// randomises).
func (s *slashSuggester) SetExtra(cmds []slashCommand) {
	sorted := append([]slashCommand(nil), cmds...)
	sortSlashCommands(sorted)
	s.extra = sorted
}

// SetSkills updates the user-visible /skill:<name> completion entries.
// Built-ins stay hidden, while skills that disable model invocation remain
// available because explicit invocation is their intended entry point.
func (s *slashSuggester) SetSkills(list []*skills.Skill) {
	visible := skills.VisibleSkills(list)
	commands := make([]slashCommand, 0, len(visible))
	for _, skill := range visible {
		commands = append(commands, slashCommand{
			Name: skillCommandPrefix + skill.Name,
			Desc: strings.TrimSpace(skill.Description),
		})
	}
	sortSlashCommands(commands)
	s.skills = commands
	s.cursor = 0
}

func sortSlashCommands(commands []slashCommand) {
	sort.Slice(commands, func(i, j int) bool {
		left, right := strings.ToLower(commands[i].Name), strings.ToLower(commands[j].Name)
		if left == right {
			return commands[i].Name < commands[j].Name
		}
		return left < right
	})
}

// SkillInputStarted reports the first frame of a /skill: autocomplete
// session. Leaving the prefix resets it, so the next attempt refreshes skill
// discovery while ordinary redraws reuse the existing list.
func (s *slashSuggester) SkillInputStarted(input string) bool {
	active := strings.HasPrefix(strings.ToLower(input), skillCommandPrefix)
	started := active && !s.skillInputActive
	s.skillInputActive = active
	return started
}

// SetJailed updates the current sandbox state. Called once per render
// so state-dependent commands can appear/disappear immediately.
func (s *slashSuggester) SetJailed(jailed bool) { s.jailed = jailed }

// SetLlamaConfigured shows the management command only when a router login is
// available.
func (s *slashSuggester) SetLlamaConfigured(configured bool) { s.llamaConfigured = configured }

// allCatalog returns slashCatalog plus the current extra commands
// (extension-registered) with a header divider between the two
// groups. Extra entries are only kept if they don't collide with
// a built-in name; the built-in always wins.
func (s *slashSuggester) allCatalog() []slashCommand {
	base := s.baseCatalog()
	if len(s.extra) == 0 {
		return base
	}
	out := make([]slashCommand, 0, len(base)+len(s.extra)+1)
	out = append(out, base...)
	var kept []slashCommand
	for _, c := range s.extra {
		dup := false
		for _, b := range base {
			if strings.EqualFold(b.Name, c.Name) {
				dup = true
				break
			}
		}
		if !dup {
			kept = append(kept, c)
		}
	}
	if len(kept) > 0 {
		out = append(out, slashCommand{Header: true, Name: "extensions"})
		out = append(out, kept...)
	}
	return out
}

// baseCatalog returns the built-in commands visible for the current
// interactive state.
func (s *slashSuggester) baseCatalog() []slashCommand {
	hide := "/unjail"
	if s.jailed {
		hide = "/jail"
	}
	out := make([]slashCommand, 0, len(slashCatalog)-1)
	for _, c := range slashCatalog {
		if c.Name == hide || (c.Name == "/llama" && !s.llamaConfigured) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// looksLikeSlashCommand reports whether text is an attempt at a slash
// command (valid or not). Returns true for things like "/foo" or
// "/bar baz" but false for paths ("/Users/example/...") and regexes
// ("/foo.bar/") so those can be sent to the model as-is.
//
// The head after "/" must be a single simple word: only letters,
// digits, hyphens, and underscores. The /skill:<name> form additionally
// permits one colon. Paths, regexes, and URLs are still excluded.
func looksLikeSlashCommand(text string) bool {
	head, _ := splitSlash(text)
	if len(head) < 2 || head[0] != '/' {
		return false
	}
	head = head[1:]
	if strings.HasPrefix(strings.ToLower(head), "skill:") {
		head = head[len("skill:"):]
		if head == "" {
			return true
		}
	}
	for _, r := range head {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') &&
			(r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// isKnownSlashCommand reports whether text's head matches a registered
// slash command name in slashCatalog or hiddenSlashCommands. Extension
// commands are looked up by the attached session instead.
func isKnownSlashCommand(text string) bool {
	head, _ := splitSlash(text)
	if isSkillCommand(head) {
		return true
	}
	for _, c := range slashCatalog {
		if strings.EqualFold(c.Name, head) {
			return true
		}
	}
	for _, h := range hiddenSlashCommands {
		if strings.EqualFold(h, head) {
			return true
		}
	}
	return false
}

// hiddenSlashCommands are dispatchable but intentionally absent from
// the autocomplete popup, /help, and the README. Used for commands
// driven by extensions or by other internal flows where surfacing
// the verb to humans would be confusing or premature.
var hiddenSlashCommands = []string{
	"/cd",
}

func newSlashSuggester() *slashSuggester { return &slashSuggester{} }

// matches returns the commands whose name has input as a prefix.
// If input is just "/", everything is shown.
func (s *slashSuggester) matches(input string) []slashCommand {
	if input == "" || !strings.HasPrefix(input, "/") {
		return nil
	}
	matchPrefix := strings.ToLower(input)
	// /session exposes its actions after the first space.
	if strings.HasPrefix(matchPrefix, "/session ") {
		var out []slashCommand
		for _, c := range sessionSlashCommands {
			if strings.HasPrefix(strings.ToLower(c.Name), matchPrefix) {
				out = append(out, c)
			}
		}
		return out
	}
	// Any other command: a space means the user has moved on to its arguments.
	input = strings.TrimRight(input, " ")
	if strings.ContainsRune(input, ' ') {
		return nil
	}
	matchPrefix = strings.ToLower(input)
	catalog := s.allCatalog()
	if strings.HasPrefix(matchPrefix, skillCommandPrefix) {
		catalog = s.skills
	}
	var out []slashCommand
	for _, c := range catalog {
		if c.Header {
			// Headers ride along whenever there's at least one
			// matching command from their group; we drop trailing
			// orphan headers below.
			out = append(out, c)
			continue
		}
		if strings.HasPrefix(strings.ToLower(c.Name), matchPrefix) {
			out = append(out, c)
		}
	}
	out = pruneOrphanHeaders(out)
	// Prefer an exact command over longer commands sharing its prefix.
	for _, c := range out {
		if !c.Header && strings.EqualFold(c.Name, input) {
			return []slashCommand{c}
		}
	}
	return out
}

// pruneOrphanHeaders removes header rows that have no commands
// after them (i.e. the next non-header is missing or another
// header). Keeps the popup clean when the input filters out a whole
// group.
func pruneOrphanHeaders(in []slashCommand) []slashCommand {
	out := make([]slashCommand, 0, len(in))
	for i, c := range in {
		if c.Header {
			nextReal := false
			for j := i + 1; j < len(in); j++ {
				if !in[j].Header {
					nextReal = true
					break
				}
			}
			if !nextReal {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// clampCursor keeps the cursor inside the current match list and
// nudges it past any header row so navigation never lands on one.
func (s *slashSuggester) clampCursor(n int) {
	if n <= 0 {
		s.cursor = 0
		return
	}
	if s.cursor < 0 {
		s.cursor = 0
	}
	if s.cursor >= n {
		s.cursor = n - 1
	}
}

// Up / Down navigate the suggestion list, skipping header rows in
// either direction so the cursor only ever lands on selectable
// commands.
func (s *slashSuggester) Up() {
	s.skipHeader(-1)
}
func (s *slashSuggester) Down() {
	s.skipHeader(+1)
}

func (s *slashSuggester) PageUp() {
	if len(s.lastMatches) == 0 {
		return
	}
	s.cursor -= slashSuggestPageSize
	if s.cursor < 0 {
		s.cursor = 0
	}
	if s.lastMatches[s.cursor].Header {
		s.skipHeader(+1)
	}
}

func (s *slashSuggester) PageDown() {
	if len(s.lastMatches) == 0 {
		return
	}
	s.cursor += slashSuggestPageSize
	if s.cursor >= len(s.lastMatches) {
		s.cursor = len(s.lastMatches) - 1
	}
	if s.lastMatches[s.cursor].Header {
		s.skipHeader(-1)
	}
}

// skipHeader moves the cursor by step, then keeps moving in the same
// direction across header rows until it lands on a real command (or
// hits the edge, in which case it bounces back to the nearest real
// row).
func (s *slashSuggester) skipHeader(step int) {
	list := s.lastMatches
	n := len(list)
	if n == 0 {
		return
	}
	s.cursor += step
	for s.cursor >= 0 && s.cursor < n && list[s.cursor].Header {
		s.cursor += step
	}
	if s.cursor < 0 {
		// Bounce: find the first non-header from the top.
		for i, c := range list {
			if !c.Header {
				s.cursor = i
				return
			}
		}
		s.cursor = 0
	}
	if s.cursor >= n {
		// Bounce: find the last non-header.
		for i := n - 1; i >= 0; i-- {
			if !list[i].Header {
				s.cursor = i
				return
			}
		}
		s.cursor = n - 1
	}
}

// Active reports whether the popup is visible for the given input.
func (s *slashSuggester) Active(input string) bool {
	return len(s.matches(input)) > 0
}

// Selection returns the currently highlighted command for input, or "".
// Headers are never returned even if the cursor index would point at
// one; the cursor is moved forward to the next real command.
func (s *slashSuggester) Selection(input string) string {
	m := s.matches(input)
	if len(m) == 0 {
		return ""
	}
	s.clampCursor(len(m))
	if m[s.cursor].Header {
		for i := s.cursor + 1; i < len(m); i++ {
			if !m[i].Header {
				s.cursor = i
				break
			}
		}
	}
	if m[s.cursor].Header {
		return ""
	}
	return m[s.cursor].Name
}

// Render returns the popup lines or nil.
func (s *slashSuggester) Render(input string, th tui.Theme, width int) []string {
	m := s.matches(input)
	if len(m) == 0 {
		return nil
	}
	s.lastMatches = m
	s.clampCursor(len(m))
	// Snap cursor off any header (e.g. after a filter change put it on one).
	if s.cursor >= 0 && s.cursor < len(m) && m[s.cursor].Header {
		for i := s.cursor + 1; i < len(m); i++ {
			if !m[i].Header {
				s.cursor = i
				break
			}
		}
	}
	// Compute the widest command name across the whole match list
	// (built-ins + extension-contributed) so every row's description
	// starts at the same x-position. A minimum keeps short lists
	// from collapsing the descriptions into the name column.
	nameWidth := 10
	for _, c := range m {
		if c.Header {
			continue
		}
		if n := len(c.Name); n > nameWidth {
			nameWidth = n
		}
	}
	var lines []string
	for i := 0; i < len(m); i++ {
		c := m[i]
		if c.Header {
			// Breathing room around group dividers — a blank row
			// before AND after makes the boundary read at a glance.
			lines = append(lines, "")
			rule := strings.Repeat("─", width)
			label := "── " + c.Name + " "
			// runewidth, not len: the leading "── " glyphs are multi-byte,
			// so byte-length padding leaves the rule short of the right edge.
			if lw := runewidth.StringWidth(label); lw < width {
				rule = label + strings.Repeat("─", width-lw)
			}
			lines = append(lines, th.FGColor(th.Muted, rule))
			lines = append(lines, "")
			continue
		}
		name := c.Name
		if len(name) < nameWidth {
			name = name + strings.Repeat(" ", nameWidth-len(name))
		}
		plain := "  " + name + "  " + c.Desc
		if i == s.cursor {
			lines = append(lines, th.PadHighlight(plain, width))
		} else {
			lines = append(lines, th.FGColor(th.Muted, plain))
		}
	}
	// Blank row before the hint visually detaches it from the
	// command list and groups it with its trailing blank.
	lines = append(lines, "")
	lines = append(lines, th.FGColor(th.Muted, "  ↑/↓ navigate - tab complete - enter run"))
	// Blank row after the hint separates the popup from the status
	// bar / editor below it.
	lines = append(lines, "")
	return lines
}

// Reset puts the cursor back to the first match. Call this whenever the
// input changes in a way that reshapes the match list.
func (s *slashSuggester) Reset() { s.cursor = 0 }

// Clone returns a copy the render goroutine can use while the input loop
// keeps the original. Slices are replaced, never mutated in place, so a
// shallow copy is independent.
func (s *slashSuggester) Clone() *slashSuggester {
	c := *s
	return &c
}
