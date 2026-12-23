package tui

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Appearance query and DEC mode 2031 control sequences.
const (
	SeqQueryColorScheme = "\x1b[?996n"
	SeqQueryMode2031    = "\x1b[?2031$p"
	SeqEnableMode2031   = "\x1b[?2031h"
	SeqDisableMode2031  = "\x1b[?2031l"
)

// SeqQueryKittyGraphics is the standard Kitty graphics support query: a 1x1
// image that is checked but not stored. A supporting terminal replies
// "ESC _ G i=31;OK ESC \\", or another message after ";" on error. Many other
// terminals reply nothing.
const SeqQueryKittyGraphics = "\x1b_Gi=" + kittyQueryID + ",s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"

const (
	kittyQueryID = "31"
	// kittyReplyPrefix follows ESC in a reply to SeqQueryKittyGraphics.
	kittyReplyPrefix = "_Gi=" + kittyQueryID
	kittyReplyLimit  = 512
	replyLookahead   = 50 * time.Millisecond
	// kittyReplyLookahead applies once "ESC _ G" was read, which typing is
	// unlikely to produce: a reply split by a slow link is still recognised.
	kittyReplyLookahead = time.Second
)

// AppearanceQuery returns the complete profile query used at startup and on a
// replacement generation. The ANSI palette is requested in one OSC 4 batch.
func AppearanceQuery() string {
	var b strings.Builder
	b.WriteString(SeqQueryColorScheme)
	b.WriteString("\x1b]10;?\a\x1b]11;?\a\x1b]4;")
	for slot := 0; slot < 16; slot++ {
		if slot > 0 {
			b.WriteByte(';')
		}
		b.WriteString(strconv.Itoa(slot))
		b.WriteString(";?")
	}
	b.WriteByte('\a')
	return b.String()
}

// SchemeEvent is a reported terminal color-scheme preference. Solicited is
// true only for the reply to a query initiated by zut.
type SchemeEvent struct {
	Light     bool
	Solicited bool
}

// ColorEvent is one default foreground/background or ANSI-palette reply.
type ColorEvent struct {
	Kind  int // 10 foreground, 11 background, 4 palette
	Slot  int
	Color TerminalColor
}

// ModeReportEvent is a DECRQM response. Status follows the terminal protocol:
// 1/3 set, 2 reset, 0/4 unsupported or permanently reset.
type ModeReportEvent struct {
	Mode   int
	Status int
}

// GraphicsEvent is the reply to SeqQueryKittyGraphics.
type GraphicsEvent struct{ OK bool }

// InputEvent is emitted by the appearance-aware input path. Exactly one field
// is set. Key bytes that do not form an accepted protocol reply remain keys.
type InputEvent struct {
	Key      *Key
	Scheme   *SchemeEvent
	Color    *ColorEvent
	Mode     *ModeReportEvent
	Graphics *GraphicsEvent
}

// AppearanceParser controls which terminal replies may be consumed. Keeping
// the gate here prevents OSC-looking editor input from disappearing unless zut
// actively issued a matching query, while 997 notifications are accepted only
// after notification support is known.
type AppearanceParser struct {
	mu            sync.RWMutex
	pendingColors bool
	pendingScheme bool
	notifications bool
	// pendingGraphics stays set until the reply arrives, however late.
	// graphicsLookahead only covers the period in which it is likely.
	pendingGraphics   bool
	graphicsLookahead bool
}

// ExpectGraphicsReply permits one reply to SeqQueryKittyGraphics.
func (p *AppearanceParser) ExpectGraphicsReply() {
	p.mu.Lock()
	p.pendingGraphics = true
	p.graphicsLookahead = true
	p.mu.Unlock()
}

// EndGraphicsLookahead stops waiting longer after ESC for the graphics reply.
// A reply that arrives later is still consumed.
func (p *AppearanceParser) EndGraphicsLookahead() {
	p.mu.Lock()
	p.graphicsLookahead = false
	p.mu.Unlock()
}

func (p *AppearanceParser) acceptsGraphics() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pendingGraphics
}

func (p *AppearanceParser) awaitsGraphics() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.graphicsLookahead
}

func (p *AppearanceParser) consumeGraphics() {
	p.mu.Lock()
	p.pendingGraphics = false
	p.graphicsLookahead = false
	p.mu.Unlock()
}

func (p *AppearanceParser) SetPendingColors(pending bool) {
	p.mu.Lock()
	p.pendingColors = pending
	p.mu.Unlock()
}

func (p *AppearanceParser) SetNotifications(enabled bool) {
	p.mu.Lock()
	p.notifications = enabled
	p.mu.Unlock()
}

// SetPendingScheme permits one solicited 997 response and marks it so the
// event loop does not mistake it for a new terminal notification.
func (p *AppearanceParser) SetPendingScheme(pending bool) {
	p.mu.Lock()
	p.pendingScheme = pending
	p.mu.Unlock()
}

func (p *AppearanceParser) acceptsColors() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pendingColors
}

func (p *AppearanceParser) acceptsNotifications() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.notifications
}

func (p *AppearanceParser) consumeScheme() (solicited bool, accepted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingScheme {
		p.pendingScheme = false
		return true, true
	}
	return false, p.notifications
}

// ParseAppearanceOSC parses one complete BEL/ST-terminated OSC sequence.
// Combined OSC 4 responses produce one ColorEvent for every valid pair.
func ParseAppearanceOSC(raw []byte) []ColorEvent {
	s := strings.TrimSuffix(string(raw), "\a")
	s = strings.TrimSuffix(s, "\x1b\\")
	if !strings.HasPrefix(s, "\x1b]") {
		return nil
	}
	body := strings.TrimPrefix(s, "\x1b]")
	parts := strings.Split(body, ";")
	if len(parts) < 2 {
		return nil
	}
	kind, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil
	}
	switch kind {
	case 10, 11:
		color, ok := parseTerminalRGB(strings.Join(parts[1:], ";"))
		if !ok {
			return nil
		}
		return []ColorEvent{{Kind: kind, Slot: -1, Color: color}}
	case 4:
		var events []ColorEvent
		for idx := 1; idx+1 < len(parts); idx += 2 {
			slot, err := strconv.Atoi(parts[idx])
			if err != nil || slot < 0 || slot >= 16 {
				continue
			}
			color, ok := parseTerminalRGB(parts[idx+1])
			if ok {
				events = append(events, ColorEvent{Kind: 4, Slot: slot, Color: color})
			}
		}
		return events
	default:
		return nil
	}
}

// ParseAppearanceCSI parses the two runtime CSI response families used by
// terminal-owned themes: current scheme (997) and mode ownership (DECRQM).
func ParseAppearanceCSI(raw []byte) (scheme *SchemeEvent, mode *ModeReportEvent) {
	s := string(raw)
	if !strings.HasPrefix(s, "\x1b[") {
		return nil, nil
	}
	body := strings.TrimPrefix(s, "\x1b[")
	if strings.HasPrefix(body, "?997;") && strings.HasSuffix(body, "n") {
		value, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(body, "?997;"), "n"))
		if err == nil && (value == 1 || value == 2) {
			return &SchemeEvent{Light: value == 2}, nil
		}
	}
	if strings.HasPrefix(body, "?2031;") && strings.HasSuffix(body, "$y") {
		value, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(body, "?2031;"), "$y"))
		if err == nil {
			return nil, &ModeReportEvent{Mode: 2031, Status: value}
		}
	}
	return nil, nil
}

// AppearanceSource filters accepted terminal appearance replies before they
// reach Reader. It deliberately leaves bracketed-paste payload opaque.
type AppearanceSource struct {
	read   func() (byte, error)
	peek   func(time.Duration) (byte, bool, error)
	parser *AppearanceParser
	emit   func(InputEvent)

	pending []byte
	// replay holds bytes given back to be parsed again, from an ESC that may
	// start a reply. It is read after pending and before the terminal.
	replay    []byte
	inPaste   bool
	pasteTail []byte
}

func NewAppearanceSource(read func() (byte, error), peek func(time.Duration) (byte, bool, error), parser *AppearanceParser, emit func(InputEvent)) *AppearanceSource {
	return &AppearanceSource{read: read, peek: peek, parser: parser, emit: emit}
}

func (s *AppearanceSource) ReadByte() (byte, error) {
	if len(s.pending) > 0 {
		b := s.pending[0]
		s.pending = s.pending[1:]
		return b, nil
	}
	for {
		b, err := s.readRaw()
		if err != nil || b != '\x1b' || s.inPaste || s.peek == nil {
			s.trackPaste(b)
			return b, err
		}
		lookahead := time.Millisecond
		if s.parser != nil && (s.parser.acceptsColors() || s.parser.acceptsNotifications() || s.parser.awaitsGraphics()) {
			lookahead = replyLookahead
		}
		next, ok, err := s.peekRaw(lookahead)
		if err == nil && ok && next == '_' && s.parser != nil && s.parser.acceptsGraphics() {
			consumed, err := s.readGraphicsReply()
			if err != nil {
				return 0, err
			}
			if consumed {
				if len(s.pending) > 0 {
					return s.ReadByte()
				}
				continue
			}
			return b, nil
		}
		if err != nil || !ok || (next != ']' && next != '[') {
			if ok {
				s.giveBack([]byte{next})
			}
			return b, err
		}
		raw := []byte{'\x1b', next}
		if next == ']' {
			sequence, err := s.readOSC(raw)
			if err != nil {
				return 0, err
			}
			if events := ParseAppearanceOSC(sequence); len(events) != 0 && s.parser != nil && s.parser.acceptsColors() {
				for _, event := range events {
					e := event
					s.emit(InputEvent{Color: &e})
				}
				continue
			}
			s.pending = append(s.pending, sequence[1:]...)
			return '\x1b', nil
		}
		sequence, err := s.readCSI(raw)
		if err != nil {
			return 0, err
		}
		if bytes.Equal(sequence, []byte("\x1b[200~")) {
			s.inPaste = true
		}
		scheme, mode := ParseAppearanceCSI(sequence)
		if scheme != nil && s.parser != nil {
			if solicited, accepted := s.parser.consumeScheme(); accepted {
				scheme.Solicited = solicited
				s.emit(InputEvent{Scheme: scheme})
				continue
			}
		}
		if mode != nil {
			s.emit(InputEvent{Mode: mode})
			continue
		}
		s.pending = append(s.pending, sequence[1:]...)
		return '\x1b', nil
	}
}

// readGraphicsReply runs after "ESC _", which is also Alt+underscore. Until
// the reply prefix is complete every byte is awaited with a timeout (short for
// the first one, so Alt+underscore is not delayed), so a keypress is never held
// until the next one; a mismatch gives all bytes back.
// Once it matches, the reply is dropped whatever its outcome. A truncated reply
// ends at a silence or a control byte, so it cannot swallow later input.
func (s *AppearanceSource) readGraphicsReply() (consumed bool, err error) {
	raw := []byte{'_'}
	// One byte past the prefix: the separator that ends the image id.
	for len(raw) <= len(kittyReplyPrefix) {
		timeout := replyLookahead
		if len(raw) > 1 {
			timeout = kittyReplyLookahead
		}
		b, ok, err := s.peekRaw(timeout)
		if err != nil {
			return false, err
		}
		if !ok {
			s.giveBack(raw)
			return false, nil
		}
		raw = append(raw, b)
		var match bool
		if i := len(raw) - 1; i < len(kittyReplyPrefix) {
			match = b == kittyReplyPrefix[i]
		} else {
			match = b == ';' || b == ','
		}
		if !match {
			s.giveBack(raw)
			return false, nil
		}
	}
	body := raw[len(kittyReplyPrefix):]
	for len(body) < kittyReplyLimit {
		b, ok, err := s.peekRaw(kittyReplyLookahead)
		if err != nil {
			return false, err
		}
		if !ok {
			return true, nil
		}
		if b != '\x1b' {
			if b < 0x20 || b == 0x7f {
				s.replay = append([]byte{b}, s.replay...)
				return true, nil
			}
			body = append(body, b)
			continue
		}
		next, ok, err := s.peekRaw(kittyReplyLookahead)
		if err != nil {
			return false, err
		}
		if !ok {
			// Nothing completes the terminator: this ESC is a keypress.
			s.pending = append(s.pending, b)
			return true, nil
		}
		if next != '\\' {
			// Truncated reply: what follows is other input.
			s.replay = append([]byte{b, next}, s.replay...)
			return true, nil
		}
		_, message, _ := bytes.Cut(body, []byte(";"))
		s.parser.consumeGraphics()
		s.emit(InputEvent{Graphics: &GraphicsEvent{OK: string(message) == "OK"}})
		return true, nil
	}
	return true, nil
}

func (s *AppearanceSource) readRaw() (byte, error) {
	if len(s.replay) > 0 {
		b := s.replay[0]
		s.replay = s.replay[1:]
		return b, nil
	}
	return s.read()
}

func (s *AppearanceSource) peekRaw(timeout time.Duration) (byte, bool, error) {
	if len(s.replay) > 0 {
		b, err := s.readRaw()
		return b, true, err
	}
	return s.peek(timeout)
}

// giveBack returns bytes read ahead of an ESC. They are delivered as keys up
// to the next ESC, which is parsed again so that a reply following a keypress
// is still recognised.
func (s *AppearanceSource) giveBack(raw []byte) {
	end := bytes.IndexByte(raw, '\x1b')
	if end < 0 {
		end = len(raw)
	}
	s.pending = append(s.pending, raw[:end]...)
	s.replay = append(append([]byte(nil), raw[end:]...), s.replay...)
}

func (s *AppearanceSource) readOSC(raw []byte) ([]byte, error) {
	const limit = 4096
	for len(raw) < limit {
		b, err := s.readRaw()
		if err != nil {
			return raw, err
		}
		raw = append(raw, b)
		if b == '\a' || (len(raw) >= 2 && raw[len(raw)-2] == '\x1b' && b == '\\') {
			return raw, nil
		}
	}
	return raw, nil
}

func (s *AppearanceSource) readCSI(raw []byte) ([]byte, error) {
	const limit = 256
	for len(raw) < limit {
		b, err := s.readRaw()
		if err != nil {
			return raw, err
		}
		raw = append(raw, b)
		if b >= 0x40 && b <= 0x7e {
			return raw, nil
		}
	}
	return raw, nil
}

func (s *AppearanceSource) trackPaste(b byte) {
	if !s.inPaste {
		return
	}
	const end = "\x1b[201~"
	s.pasteTail = append(s.pasteTail, b)
	if len(s.pasteTail) > len(end) {
		s.pasteTail = s.pasteTail[1:]
	}
	if string(s.pasteTail) == end {
		s.inPaste = false
		s.pasteTail = nil
	}
}
