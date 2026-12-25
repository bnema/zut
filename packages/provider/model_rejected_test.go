package provider

import (
	"errors"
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
	if IsModelRejectedError(errors.New("openai: http 404: not found"), "") {
		t.Error("a 404 without a model name says nothing about the model")
	}
}
