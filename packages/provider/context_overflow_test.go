package provider

import (
	"errors"
	"testing"
)

func TestIsContextOverflowError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "http 413", err: errors.New("provider http 413: request rejected"), want: true},
		{name: "response 413", err: errors.New("provider response 413: request rejected"), want: true},
		{name: "HTTP status code 413", err: errors.New("provider request failed: HTTP status code: 413"), want: true},
		{name: "payload too large", err: errors.New("proxy rejected request: Payload Too Large"), want: true},
		{name: "request entity too large", err: errors.New("gateway: Request Entity Too Large"), want: true},
		{name: "numeric value is not HTTP 413", err: errors.New("provider http 400: max_tokens cannot exceed 41344"), want: false},
		{name: "unqualified numeric value is not HTTP 413", err: errors.New("max_tokens cannot exceed 413"), want: false},
		{name: "context error code", err: errors.New("context_length_exceeded"), want: true},
		{name: "maximum context length", err: errors.New("This model's maximum context length is 128000 tokens"), want: true},
		{name: "context window exceeded", err: errors.New("context window exceeded"), want: true},
		{name: "maximum input token count", err: errors.New("input token count exceeds the maximum number of tokens allowed"), want: true},
		{name: "maximum output token count", err: errors.New("max_tokens exceeds the maximum number of tokens allowed"), want: false},
		{name: "anthropic prompt too long", err: errors.New(`anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1003470 tokens > 1000000 maximum"}}`), want: true},
		{name: "anthropic input plus max_tokens", err: errors.New("anthropic invalid_request_error: input length and `max_tokens` exceed context limit: 990000 + 64000 > 1000000"), want: true},
		{name: "anthropic request too large", err: errors.New("anthropic request_too_large: Request exceeds the maximum size"), want: true},
		{name: "bedrock input too long", err: errors.New("ValidationException: Input is too long for requested model."), want: true},
		{name: "output limit only", err: errors.New("http 400: max_tokens must not exceed context limit"), want: false},
		{name: "rate limit on input size", err: errors.New("http 429: input is too long for the current per-minute allowance"), want: false},
		{name: "empty reply on full window", err: &StopReasonError{Provider: "anthropic", StopReason: "model_context_window_exceeded"}, want: true},
		{name: "other stop reason", err: &StopReasonError{Provider: "anthropic", StopReason: "prompt is too long"}, want: false},
		{name: "unrelated error", err: errors.New("rate limit exceeded"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsContextOverflowError(tt.err); got != tt.want {
				t.Fatalf("IsContextOverflowError(%q) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}
