package provider

import "encoding/json"

// ToolActivity is display-only metadata about the nested calls a tool ran. It
// is persisted with the tool result and never sent to a model.
type ToolActivity struct {
	Steps []ToolStep `json:"steps,omitempty"`
	// Files, Added, and Removed total the changes that remain, including those
	// of omitted steps.
	Files   int `json:"files,omitempty"`
	Added   int `json:"added,omitempty"`
	Removed int `json:"removed,omitempty"`
	// Omitted counts steps dropped to keep the record bounded, OmittedFailed
	// those among them that failed or were denied.
	Omitted       int `json:"omitted,omitempty"`
	OmittedFailed int `json:"omitted_failed,omitempty"`
	// Untracked reports that the program also appeared to write files or start
	// processes itself, so Steps may not describe everything it did.
	Untracked bool `json:"untracked,omitempty"`
	// Error is why the program stopped, unless the last step already shows it.
	Error string `json:"error,omitempty"`
	// Args are the executed arguments when a guard rewrote the call.
	Args json.RawMessage `json:"args,omitempty"`
}

// Empty reports whether there is nothing to display.
func (a *ToolActivity) Empty() bool {
	return a == nil || len(a.Steps) == 0 && a.Omitted == 0 && !a.Untracked && a.Error == "" && len(a.Args) == 0
}

// ToolStep describes one finished nested call.
type ToolStep struct {
	Name string `json:"name"`
	// Target is the path, command, or query the call acted on.
	Target string `json:"target,omitempty"`
	// Dir is the directory the program had chosen, if any.
	Dir     string `json:"dir,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Denied  bool   `json:"denied,omitempty"`
	// Reverted marks a change that was undone when its trial ended.
	Reverted   bool  `json:"reverted,omitempty"`
	DurationMS int64 `json:"duration_ms,omitempty"`
	// ExitCode is set for calls that ran a process.
	ExitCode *int `json:"exit_code,omitempty"`
	// Files counts the files the call changed. Added and Removed are zero when
	// the tool does not report line counts.
	Files   int `json:"files,omitempty"`
	Added   int `json:"added,omitempty"`
	Removed int `json:"removed,omitempty"`
	// Diff is the bounded change made by the call.
	Diff string `json:"diff,omitempty"`
	// Output is the bounded end of a failed call's output.
	Output string `json:"output,omitempty"`
}
