package provider

import (
	"regexp"
	"strings"
)

// notFoundStatus is a 404 reported as the status of a response.
var notFoundStatus = regexp.MustCompile(`(?:^|\b(?:http|status|response)[ :(\[=]+(?:code[ :=]+)?)404\b`)

// identifierAfter tells that a match is only the start of a longer model id or
// path. Punctuation alone does not extend an id.
var identifierAfter = regexp.MustCompile(`^[._:/-]*[a-z0-9]`)

// extendsIdentifier is identifierAfter for the text ahead of a match. It reads
// back from the end only, as error bodies can be large and full of matches.
func extendsIdentifier(before string) bool {
	if strings.HasSuffix(before, "/") {
		return true
	}
	i := len(before) - 1
	for i >= 0 && strings.IndexByte("._:-", before[i]) >= 0 {
		i--
	}
	return i >= 0 && (before[i] >= 'a' && before[i] <= 'z' || before[i] >= '0' && before[i] <= '9')
}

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
		// "models/<id>" ends the resource name of a model, as Google words it,
		// however long the name before it is.
		before := text[:start]
		if (strings.HasSuffix(before, "models/") || !extendsIdentifier(before)) && !identifierAfter.MatchString(text[start+len(model):]) {
			return true
		}
		from = start + 1
	}
}
