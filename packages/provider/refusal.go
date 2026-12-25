package provider

import (
	"errors"
	"strings"
)

// RefusalCategoryReasoningExtraction is the refusal category for which another
// model is not a remedy: only a different prompt is.
const RefusalCategoryReasoningExtraction = "reasoning_extraction"

// RefusalError reports that the provider's safety filter declined a request.
// The same request is usually declined again, so it is never retried as is.
// It matches with errors.As. Category and Explanation come from the provider
// and may be empty; Category can hold values unknown to zut.
type RefusalError struct {
	Provider    string
	StopReason  string // raw stop reason sent by the provider
	Category    string
	Explanation string
	RequestID   string
}

func (e *RefusalError) Error() string {
	var b strings.Builder
	b.WriteString(e.Provider + ": the provider's safety filter declined this request")
	explanation := strings.TrimRight(strings.TrimSpace(e.Explanation), ".")
	if e.Category != "" {
		b.WriteString(" (category: " + e.Category + ")")
	}
	if explanation != "" {
		b.WriteString(": " + explanation)
	}
	b.WriteString(". ")
	if e.Category == "" && explanation == "" {
		b.WriteString("The provider gave no reason. ")
	}
	if e.Category == RefusalCategoryReasoningExtraction {
		b.WriteString("Rephrase the request.")
	} else {
		b.WriteString("Switch model with /model or rephrase the request.")
	}
	b.WriteString(requestIDSuffix(e.RequestID))
	return b.String()
}

// StopReasonError reports an empty response whose stop reason explains no
// normal end: one zut does not know, or a full context window. It is not
// retried: nothing says another attempt would differ.
type StopReasonError struct {
	Provider   string
	StopReason string
	RequestID  string
}

func (e *StopReasonError) Error() string {
	return e.Provider + `: empty response with stop reason "` + e.StopReason + `"` + requestIDSuffix(e.RequestID)
}

func requestIDSuffix(id string) string {
	if id == "" {
		return ""
	}
	return " (request ID: " + id + ")"
}

// IsStopError reports whether err describes how a response ended: a refusal
// or an unexplained stop. Its text holds provider strings, which must not be
// read as another failure.
func IsStopError(err error) bool {
	var refusal *RefusalError
	var unknown *StopReasonError
	return errors.As(err, &refusal) || errors.As(err, &unknown)
}
