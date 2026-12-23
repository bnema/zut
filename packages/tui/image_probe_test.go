package tui

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppearanceSourceGraphicsReply(t *testing.T) {
	const ok = "\x1b_Gi=31;OK\x1b\\"
	typed := func(r rune) Key { return Key{Kind: KeyRune, Rune: r} }
	alt := func(r rune) Key { return Key{Kind: KeyRune, Rune: r, Alt: true} }
	yes, no := []bool{true}, []bool{false}
	around := []Key{typed('a'), typed('b')}

	for _, tc := range []struct {
		name    string
		input   string
		gap     time.Duration // delay before each byte that is peeked
		settled bool          // the lookahead period is over
		keys    []Key
		replies []bool
	}{
		{name: "ok", input: "a" + ok + "b", keys: around, replies: yes},
		{name: "ok byte by byte", input: "a" + ok + "b", gap: 10 * time.Millisecond, keys: around, replies: yes},
		{name: "ok after the lookahead period", input: "a" + ok + "b", settled: true, keys: around, replies: yes},
		{name: "ok with extra key", input: "\x1b_Gi=31,p=1;OK\x1b\\", keys: nil, replies: yes},
		{name: "error reply", input: "a\x1b_Gi=31;ENOTSUPPORTED:no\x1b\\b", keys: around, replies: no},
		{name: "oversized reply is bounded", input: "\x1b_Gi=31;" + strings.Repeat("x", kittyReplyLimit-1), keys: nil},
		{name: "truncated reply keeps the next key", input: "\x1b_Gi=31;OK\x1b[Ab", keys: []Key{{Kind: KeyUp}, typed('b')}},
		{name: "wrong id", input: "\x1b_Gi=7;OK", keys: []Key{alt('_'), typed('G'), typed('i'), typed('='), typed('7'), typed(';'), typed('O'), typed('K')}},
		{name: "longer id", input: "\x1b_Gi=310", keys: []Key{alt('_'), typed('G'), typed('i'), typed('='), typed('3'), typed('1'), typed('0')}},
		{name: "alt underscore alone", input: "\x1b_", keys: []Key{alt('_')}},
		{name: "alt underscore then keys", input: "a\x1b_b", keys: []Key{typed('a'), alt('_'), typed('b')}},
		{name: "alt underscore then reply", input: "\x1b_" + ok + "b", keys: []Key{alt('_'), typed('b')}, replies: yes},
		{name: "partial prefix then reply", input: "\x1b_G" + ok, keys: []Key{alt('_'), typed('G')}, replies: yes},
		{name: "escape then reply", input: "\x1b" + ok, keys: []Key{{Kind: KeyEsc}}, replies: yes},
		{name: "paste stays opaque", input: "\x1b[200~" + ok + "\x1b[201~", keys: []Key{{Kind: KeyPaste, Paste: ok}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &appearanceBytes{data: []byte(tc.input), minPeek: tc.gap}
			parser := &AppearanceParser{}
			parser.ExpectGraphicsReply()
			if tc.settled {
				parser.EndGraphicsLookahead()
			}
			var replies []bool
			source := NewAppearanceSource(input.read, input.peek, parser, func(event InputEvent) {
				require.NotNil(t, event.Graphics)
				replies = append(replies, event.Graphics.OK)
			})
			// The same chain as interactive mode.
			reader := NewReader(source.ReadByte)
			var keys []Key
			for {
				key, err := reader.Read()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				keys = append(keys, key)
			}
			assert.Equal(t, tc.keys, keys)
			assert.Equal(t, tc.replies, replies)
		})
	}
}

func TestAppearanceSourceGraphicsReplySplitByDelay(t *testing.T) {
	const reply = "\x1b_Gi=31;OK\x1b\\"
	input := &appearanceBytes{data: []byte(reply)}
	// Every byte after "ESC _ G" arrives 200ms late.
	peek := func(timeout time.Duration) (byte, bool, error) {
		if len(input.data) <= len(reply)-len("\x1b_G") && timeout < 200*time.Millisecond {
			return 0, false, nil
		}
		return input.peek(timeout)
	}
	parser := &AppearanceParser{}
	parser.ExpectGraphicsReply()
	var events []InputEvent
	source := NewAppearanceSource(input.read, peek, parser, func(event InputEvent) { events = append(events, event) })
	_, err := source.ReadByte()
	require.ErrorIs(t, err, io.EOF, "no reply byte may reach the key reader")
	require.Len(t, events, 1)
	assert.True(t, events[0].Graphics.OK)
}

func TestAppearanceSourceTruncatedGraphicsReply(t *testing.T) {
	const truncated = "\x1b_Gi=31;O"
	ctrlC, esc := Key{Kind: KeyCtrlC}, Key{Kind: KeyEsc}
	a := Key{Kind: KeyRune, Rune: 'a'}
	for _, tc := range []struct {
		name string
		// chunks are separated by a silence longer than any lookahead.
		chunks []string
		keys   []Key
	}{
		{name: "silence then ctrl+c then esc", chunks: []string{truncated, "\x03", "\x1b"}, keys: []Key{ctrlC, esc}},
		{name: "silence then text", chunks: []string{truncated, "a"}, keys: []Key{a}},
		{name: "control byte without silence", chunks: []string{truncated + "\x03a"}, keys: []Key{ctrlC, a}},
		{name: "esc then silence", chunks: []string{truncated + "\x1b", "a"}, keys: []Key{esc, a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &appearanceBytes{}
			chunks := tc.chunks
			read := func() (byte, error) {
				if len(input.data) == 0 && len(chunks) > 0 {
					input.data, chunks = []byte(chunks[0]), chunks[1:]
				}
				return input.read()
			}
			peek := func(timeout time.Duration) (byte, bool, error) {
				return input.peek(timeout) // false at the end of a chunk
			}
			parser := &AppearanceParser{}
			parser.ExpectGraphicsReply()
			source := NewAppearanceSource(read, peek, parser, func(event InputEvent) {
				t.Errorf("unexpected event %#v", event)
			})
			// The key reader sees the same silences as the source.
			var keys []Key
			reader := NewReaderWithPeek(source.ReadByte, func(time.Duration) (byte, bool, error) { return 0, false, nil })
			for {
				key, err := reader.Read()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				keys = append(keys, key)
			}
			assert.Equal(t, tc.keys, keys)
		})
	}
}

func TestAppearanceSourceIgnoresUnrequestedGraphicsReply(t *testing.T) {
	const reply = "\x1b_Gi=31;OK\x1b\\"
	input := &appearanceBytes{data: []byte(reply)}
	source := NewAppearanceSource(input.read, input.peek, &AppearanceParser{}, func(event InputEvent) {
		t.Errorf("unexpected event %#v", event)
	})
	var got []byte
	for {
		b, err := source.ReadByte()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		got = append(got, b)
	}
	assert.Equal(t, reply, string(got))
}

func TestResolveImageProtocol(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		override, term, program, window, herd string
		probe                                 bool
		without, confirmed                    ImageProtocol
	}{
		{name: "unknown", term: "xterm-256color", probe: true, confirmed: ImageProtocolKitty},
		{name: "no TERM", probe: true, confirmed: ImageProtocolKitty},
		{name: "explicit auto", override: "auto", term: "xterm", probe: true, confirmed: ImageProtocolKitty},
		{name: "dumb", term: "dumb"},
		{name: "linux console", term: "linux"},
		{name: "override placeholder", override: "placeholder", term: "xterm"},
		{name: "override off", override: "off", term: "xterm"},
		{name: "override kitty", override: "kitty", term: "xterm", without: ImageProtocolKitty, confirmed: ImageProtocolKitty},
		{name: "override iterm", override: "iterm", term: "xterm", without: ImageProtocolITerm2, confirmed: ImageProtocolITerm2},
		{name: "vscode", term: "xterm", program: "vscode"},
		{name: "herdr", term: "xterm", herd: "1"},
		{name: "vscode with kitty window", program: "vscode", window: "1"},
		{name: "herdr with ghostty", program: "ghostty", window: "1", herd: "1"},
		{name: "forced kitty inside herdr", override: "kitty", program: "ghostty", herd: "1", without: ImageProtocolKitty, confirmed: ImageProtocolKitty},
		{name: "iTerm.app", term: "xterm", program: "iTerm.app"},
		{name: "WezTerm", term: "xterm", program: "WezTerm", without: ImageProtocolITerm2, confirmed: ImageProtocolITerm2},
		{name: "kitty window", term: "xterm", window: "1", without: ImageProtocolKitty, confirmed: ImageProtocolKitty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ZUT_INLINE_IMAGES", tc.override)
			t.Setenv("TERM", tc.term)
			t.Setenv("TERM_PROGRAM", tc.program)
			t.Setenv("KITTY_WINDOW_ID", tc.window)
			t.Setenv("HERDR_ENV", tc.herd)
			assert.Equal(t, tc.probe, ImageProbeUseful())
			assert.Equal(t, tc.without, ResolveImageProtocol(false))
			assert.Equal(t, tc.confirmed, ResolveImageProtocol(true))
		})
	}
}
