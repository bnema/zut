package subagents

import "fmt"

// ContextUsage tells the parent how full a child's context window is, as of
// the child's last model response.
type ContextUsage struct {
	UsedTokens int `json:"used_tokens,omitempty"`
	MaxTokens  int `json:"max_tokens,omitempty"`
	Percent    int `json:"percent,omitempty"`
	// Compactions counts how often the transcript was replaced by a summary.
	Compactions int `json:"compactions"`
}

// NewContextUsage returns nil when there is nothing to report. The used size
// is left out while unknown, such as right after a compaction.
func NewContextUsage(used, contextMax, compactions int) *ContextUsage {
	known := used > 0 && contextMax > 0
	if !known && compactions == 0 {
		return nil
	}
	usage := &ContextUsage{MaxTokens: contextMax, Compactions: compactions}
	if known {
		// At least 1, so that a known size never drops the percentage from JSON.
		usage.UsedTokens, usage.Percent = used, max(1, used*100/contextMax)
	}
	return usage
}

func (u ContextUsage) String() string {
	size := "unknown"
	if u.UsedTokens > 0 {
		size = fmt.Sprintf("%d%% (%d/%d tokens)", u.Percent, u.UsedTokens, u.MaxTokens)
	}
	return fmt.Sprintf("%s, compactions: %d", size, u.Compactions)
}
