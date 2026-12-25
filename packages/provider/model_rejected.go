package provider

import (
	"regexp"
	"strings"
)

// notFoundStatus is a 404 reported as the status of a response.
var notFoundStatus = regexp.MustCompile(`(?:^|\b(?:http|status|response)[ :(\[=]+(?:code[ :=]+)?)404\b`)

var (
	// identifierBefore and identifierAfter tell that a match is only a part of
	// a longer model id or path. Punctuation alone does not extend an id.
	identifierBefore = regexp.MustCompile(`(?:[a-z0-9][._:-]*|/)$`)
	identifierAfter  = regexp.MustCompile(`^[._:/-]*[a-z0-9]`)
)

// IsModelRejectedError reports whether err clearly says that the provider
// will not serve model: a model error code, or a 404 naming it. Another model
// is then the remedy.
func IsModelRejectedError(err error, model string) bool {
	if err == nil || IsStopError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "model_not_found") || strings.Contains(msg, "model_not_supported") {
		return true
	}
	status := notFoundStatus.FindStringIndex(msg)
	// Before the status come the provider name and the endpoint.
	return model != "" && status != nil && namesModel(msg[status[1]:], strings.ToLower(model))
}

// namesModel reports whether text names model itself.
func namesModel(text, model string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], model)
		if i < 0 {
			return false
		}
		start := from + i
		// "models/<id>" is the resource name of a model, as Google words it.
		before := text[:start]
		if rest, ok := strings.CutSuffix(before, "models/"); ok {
			before = rest
		}
		if !identifierBefore.MatchString(before) && !identifierAfter.MatchString(text[start+len(model):]) {
			return true
		}
		from = start + 1
	}
}
