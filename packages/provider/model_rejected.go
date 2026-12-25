package provider

import "strings"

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
	return model != "" && hasHTTPStatus(msg, "404") && strings.Contains(msg, strings.ToLower(model))
}
