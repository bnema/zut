package provider

// ToolActivity is display-only metadata about the nested calls a tool ran. It
// is persisted with the tool result and never sent to a model.
type ToolActivity struct {
	// Dir is the directory the program chose, if it left the session's.
	Dir   string     `json:"dir,omitempty"`
	Steps []ToolStep `json:"steps,omitempty"`
	// Omitted counts steps dropped to keep the record bounded.
	Omitted int `json:"omitted,omitempty"`
	// Untracked reports that the program also appeared to write files or start
	// processes itself, so Steps may not describe everything it did.
	Untracked bool `json:"untracked,omitempty"`
	// Error is why the program stopped, unless the last step already shows it.
	Error string `json:"error,omitempty"`
}

// ToolStep describes one finished nested call.
type ToolStep struct {
	Name string `json:"name"`
	// Target is the path, command, or query the call acted on.
	Target  string `json:"target,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Denied  bool   `json:"denied,omitempty"`
	// Reverted marks a change that was undone when its trial ended.
	Reverted   bool  `json:"reverted,omitempty"`
	DurationMS int64 `json:"duration_ms,omitempty"`
	// ExitCode is set for calls that ran a process.
	ExitCode *int `json:"exit_code,omitempty"`
	Added    int  `json:"added,omitempty"`
	Removed  int  `json:"removed,omitempty"`
	// Diff is the bounded change made by the call.
	Diff string `json:"diff,omitempty"`
	// Output is the bounded end of a failed call's output.
	Output string `json:"output,omitempty"`
}
