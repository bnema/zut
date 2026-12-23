package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const ShellEscapeTimeoutSeconds = 600
const MaxShellContextBytes = 64 << 10

// RunShell reserves the session on the actor but executes outside it, so
// subscribers, cancellation and busy checks remain responsive.
func (c *Controller) RunShell(ctx context.Context, command string) (ShellResult, error) {
	if strings.TrimSpace(command) == "" || len(command) > MaxShellContextBytes {
		return ShellResult{}, errors.New("shell command is empty or exceeds size limit")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan func(), 1)
	var ag *core.Agent
	var rejected error
	// Admission must finish even if cancellation races the actor reservation.
	if err := c.call(context.WithoutCancel(ctx), func() {
		if rejected = ctx.Err(); rejected != nil {
			return
		}
		if c.shellCancel != nil || c.turnSeam.isBusy() || c.compactSeam.compacting() {
			rejected = ErrBusy
			return
		}
		if c.deps.ShellRunner == nil {
			rejected = errors.New("session shell runner unavailable")
			return
		}
		ag = c.turnSeam.currentAgent()
		if ag == nil {
			rejected = errors.New("session agent unavailable")
			return
		}
		c.shellCancel, c.shellDone = cancel, done
		c.cancelPrediction()
		c.publishTurnInfo()
	}); err != nil {
		return ShellResult{}, err
	}
	if rejected != nil {
		return ShellResult{}, rejected
	}
	stream := &shellStream{remaining: MaxShellContextBytes}
	res, runErr := c.deps.ShellRunner.RunShell(runCtx, command, func(chunk string) {
		if !stream.add(chunk) {
			return
		}
		// At most one flush is outstanding. It posts asynchronously so the
		// command keeps producing while it waits for the actor; everything
		// buffered by then goes out as one event. A post that fails (run
		// over) leaves the text for the final flush below, and a late one
		// finds the buffer empty and publishes nothing.
		go func() { _ = c.post(runCtx, func() { c.publishShellOutput(stream.drain()) }) }()
	})
	stream.finish()
	var output strings.Builder
	if runErr != nil {
		output.WriteString("$ " + command + "\n\n" + runErr.Error() + "\n\n[error]")
	} else {
		for _, content := range res.Content {
			if text, ok := content.(provider.TextBlock); ok {
				output.WriteString(text.Text)
			}
		}
	}
	cancelled := runCtx.Err() != nil
	if cancelled {
		output.WriteString("\n\n[cancelled]")
	}
	out := ShellResult{Output: output.String(), IsError: runErr != nil || res.IsError || cancelled, Cancelled: cancelled}
	if len(out.Output) > MaxShellContextBytes {
		const marker = "[shell output truncated]\n"
		out.Output = marker + strings.ToValidUTF8(out.Output[len(out.Output)-MaxShellContextBytes+len(marker):], "")
	}
	done <- func() {
		// Live output always precedes the appended context message.
		c.publishShellOutput(stream.drain())
		c.shellCancel, c.shellDone = nil, nil
		ag.AppendUserContext(out.Output, map[string]string{ShellEscapeMetaKey: "true"})
		msgs := ag.Messages()
		if c.deps.SessionStore != nil {
			c.deps.SessionStore.FlushSession()
		}
		c.publishAgent(core.EvUserMessage{Message: msgs[len(msgs)-1]})
		c.publishTurnInfo()
	}
	err := c.call(context.WithoutCancel(ctx), func() {
		(<-done)()
		select {
		case <-c.closeReq:
		default:
			if cancelled {
				c.endGoalWait()
			}
			c.drainQueued()
		}
	})
	return out, err
}

func (c *Controller) publishShellOutput(text string) {
	if text != "" {
		c.publish(EvShellOutput, ShellOutputEvent{Chunk: text})
	}
}

// shellStream buffers live shell output between actor flushes. Chunks are
// cut on rune boundaries: an incomplete trailing rune is held back for the
// next chunk, and the MaxShellContextBytes budget never splits a rune.
type shellStream struct {
	mu        sync.Mutex
	pending   strings.Builder
	carry     string // incomplete trailing rune of the previous chunk
	remaining int    // live output budget left, in bytes
	posted    bool   // a flush is queued and has not drained yet
}

// add buffers chunk and reports whether the caller must queue a flush.
func (s *shellStream) add(chunk string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remaining == 0 || chunk == "" {
		return false
	}
	text := s.carry + chunk
	s.carry = ""
	if cut := incompleteRuneStart(text); cut < len(text) {
		text, s.carry = text[:cut], text[cut:]
	}
	s.appendLocked(text)
	if s.pending.Len() == 0 || s.posted {
		return false
	}
	s.posted = true
	return true
}

// finish flushes a held-back partial rune once the command has ended. It
// can never complete, so it goes out as U+FFFD rather than invalid UTF-8.
func (s *shellStream) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.carry != "" && s.remaining > 0 {
		s.appendLocked(s.carry)
	}
	s.carry = ""
}

// appendLocked appends text within the budget, cutting at a rune boundary.
func (s *shellStream) appendLocked(text string) {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) > s.remaining {
		n := s.remaining
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n]
		s.remaining = 0
	} else {
		s.remaining -= len(text)
	}
	s.pending.WriteString(text)
}

// drain returns and clears the buffered text, allowing the next flush.
func (s *shellStream) drain() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.pending.String()
	s.pending.Reset()
	s.posted = false
	return text
}

// incompleteRuneStart returns the start of a trailing incomplete UTF-8
// sequence in text, or len(text) when text ends on a complete rune (or on
// bytes that can never become valid, which appendLocked sanitizes).
func incompleteRuneStart(text string) int {
	for i := len(text) - 1; i >= 0 && i >= len(text)-utf8.UTFMax+1; i-- {
		if utf8.RuneStart(text[i]) {
			if !utf8.FullRuneInString(text[i:]) {
				return i
			}
			break
		}
	}
	return len(text)
}
