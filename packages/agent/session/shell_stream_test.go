package session

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// While a flush is queued, further chunks only buffer; the one flush
// publishes them together and the next chunk queues a new flush.
func TestShellStreamCoalescesUntilDrained(t *testing.T) {
	s := &shellStream{remaining: MaxShellContextBytes}
	require.True(t, s.add("a\n"), "first chunk queues a flush")
	for range 100 {
		require.False(t, s.add("b\n"), "a queued flush absorbs later chunks")
	}
	require.Equal(t, "a\n"+strings.Repeat("b\n", 100), s.drain())
	require.True(t, s.add("c\n"), "after a drain the next chunk queues again")
	require.Equal(t, "c\n", s.drain())
	require.Empty(t, s.drain())
}

// A chunk holding only part of a rune queues nothing until it completes.
func TestShellStreamHoldsPartialRune(t *testing.T) {
	euro := "€"
	s := &shellStream{remaining: MaxShellContextBytes}
	require.False(t, s.add(euro[:2]))
	require.Empty(t, s.drain())
	require.True(t, s.add(euro[2:]))
	require.Equal(t, euro, s.drain())
	require.True(t, s.add("x"+euro[:1]), "the complete prefix is flushable")
	s.finish()
	require.Equal(t, "x\uFFFD", s.drain(), "finish flushes an unfinishable rune as U+FFFD")
}

func TestShellStreamReplacesInvalidUTF8BeforeApplyingBudget(t *testing.T) {
	s := &shellStream{remaining: 5}
	require.True(t, s.add("a\xffbX"))
	got := s.drain()
	require.True(t, utf8.ValidString(got))
	require.Equal(t, "a\uFFFDb", got)
	require.False(t, s.add("more"))
}
