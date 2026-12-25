package provider

import (
	"errors"
	"strings"
	"testing"
)

func TestIsModelRejectedError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New(`github-copilot: http 400: {"error":{"code":"model_not_supported"}}`), true},
		{errors.New(`openai: MODEL_NOT_FOUND`), true},
		{errors.New(`anthropic: http 404: {"message":"model: My-Model"}`), true},
		{errors.New(`openai: http 404: page not found`), false},
		{errors.New(`openai: http 400: my-model rejects temperature`), false},
		{errors.New(`openai: http 500: my-model failed`), false},
		{&RefusalError{Provider: "anthropic", Explanation: "model_not_found"}, false},
	} {
		if got := IsModelRejectedError(tc.err, "my-model"); got != tc.want {
			t.Errorf("IsModelRejectedError(%v) = %v", tc.err, got)
		}
	}
	for _, tc := range []struct {
		model, message string
		want           bool
	}{
		{"kimi", "kimi: http 404: page not found", false},
		{"chat", `openai: http 404: no route for /v1/chat/completions`, false},
		{"chat", "openai: http 404: POST /chat not found", false},
		{"gpt-5", "openai: http 404: gpt-5-mini is unknown", false},
		{"gpt-5", "openai: http 404: gpt-5.1 is unknown", false},
		{"gpt-5", "openrouter: http 404: openai/gpt-5 is unknown", false},
		{"openai/gpt-5", `openrouter: http 404: {"message":"No endpoints found for openai/gpt-5."}`, true},
		{"openai/gpt-5", `openrouter: http 404: "openai/gpt-5"`, true},
		{"llama3:8b", "ollama: http 404: model 'llama3:8b' not found", true},
		{"my-model", "openai: http 404: unknown model my-model: check the name", true},
		{"my-model", "openai: http 404: not-my-model, my-model, gone", true},
		{"gemini-x", `google: http 404: {"message":"models/gemini-x is not found"}`, true},
		{"gemini-x", "google: http 404: /v1beta/models/gemini-x:generateContent", false},
		{"gemini-x", "vertex: http 404: projects/p/locations/us/publishers/google/models/gemini-x was not found", true},
		// Huge bodies full of near matches: a check that rescans the text for
		// each of them does not finish.
		{"my-model", "openai: http 404: " + strings.Repeat("xmy-model ", 100_000), false},
		{"my-model", "openai: http 404: " + strings.Repeat("xmy-model ", 100_000) + "my-model", true},
	} {
		if got := IsModelRejectedError(errors.New(tc.message), tc.model); got != tc.want {
			t.Errorf("IsModelRejectedError(%.200q, %q) = %v", tc.message, tc.model, got)
		}
	}
	if IsModelRejectedError(errors.New("openai: http 404: not found"), "") {
		t.Error("a 404 without a model name says nothing about the model")
	}
}
