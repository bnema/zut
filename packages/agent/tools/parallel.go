package tools

import "github.com/bnema/zut/packages/core"

// Tools listed here only read, so calls requested together run concurrently.
// Every other tool runs alone, in call order.
var (
	_ core.ParallelTool = (*ReadTool)(nil)
	_ core.ParallelTool = (*GrepTool)(nil)
	_ core.ParallelTool = (*GlobTool)(nil)
	_ core.ParallelTool = (*WebSearchTool)(nil)
	_ core.ParallelTool = (*WebOpenTool)(nil)
	_ core.ParallelTool = (*WebClickTool)(nil)
	_ core.ParallelTool = (*WebFindTool)(nil)
)

// ParallelSafe implements core.ParallelTool.
func (*ReadTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*GrepTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*GlobTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*WebSearchTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*WebOpenTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*WebClickTool) ParallelSafe() bool { return true }

// ParallelSafe implements core.ParallelTool.
func (*WebFindTool) ParallelSafe() bool { return true }
