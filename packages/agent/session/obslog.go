package session

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

// Session logging records only IDs, kinds, durations and error categories:
// never prompts, message text, tool arguments, notes or raw error strings,
// which can echo any of them. The provider's stop reason, refusal category and
// request ID are logged bounded and restricted, see logToken.

func (c *Controller) logger() *slog.Logger {
	if c.deps.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return c.deps.Logger
}

// errorCategory maps an error to a fixed, content-free label.
func errorCategory(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, core.ErrRepetitiveLoop) {
		return "repetitive_loop"
	}
	return provider.ErrorCategory(err)
}

// providerStopAttrs describes a refused or unexplained response. The
// explanation is content and is never logged.
func providerStopAttrs(err error) []any {
	var stopReason, category, requestID string
	var refusal *provider.RefusalError
	var unknown *provider.StopReasonError
	switch {
	case errors.As(err, &refusal):
		stopReason, category, requestID = refusal.StopReason, refusal.Category, refusal.RequestID
	case errors.As(err, &unknown):
		stopReason, requestID = unknown.StopReason, unknown.RequestID
	}
	var attrs []any
	for _, a := range [][2]string{{"stop_reason", stopReason}, {"refusal_category", category}, {"request_id", requestID}} {
		if a[1] != "" {
			attrs = append(attrs, a[0], logToken(a[1]))
		}
	}
	return attrs
}

// logTokenLimit bounds a provider-controlled log value.
const logTokenLimit = 128

// logToken bounds a provider-controlled string and replaces every character
// outside a safe ASCII set.
func logToken(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("_-.:", r):
			return r
		}
		return '_'
	}, s)
	// Every rune is now one byte.
	return s[:min(len(s), logTokenLimit)]
}

// logOrigin maps an input origin to a known constant; anything else logs as
// "other" so client-supplied strings never reach the log.
func logOrigin(o InputOrigin) string {
	switch o {
	case "":
		return "none"
	case InputOriginUser, InputOriginScheduler, InputOriginGoal, InputOriginExtension, InputOriginResident, InputOriginInterSession, InputOriginTelegram:
		return string(o)
	}
	return "other"
}
