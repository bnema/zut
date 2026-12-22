package agent

import (
	"github.com/bnema/zut/packages/agent/mcp"
	"github.com/bnema/zut/packages/core"
)

// codemodeSystemAddendum stays conditional because /jail can change admission
// after this static prompt is assembled, just as it changes MCP deferral.
func codemodeSystemAddendum(reg core.Registry) string {
	if _, ok := reg["codemode"]; !ok {
		return ""
	}
	addendum := `[codemode]
When codemode is available (not jailed or permission-restricted), use it to change several files and test them in one call, to batch 3+ dependent tool calls (grep → read matches, glob → filter → read, repeated bash), or to post-process results in Python (filter, aggregate, diff). Return only a compact summary via zut.result(...)/print.
Use direct tools for a single read/edit/write or when you need to see output before deciding.
Always set title: the user sees it instead of the code.
Change files and run commands through zut, which records them as steps and applies configured guards:
- edit files: zut.edit, not open(..., "w") or write_text. It checks every file before writing; each old text must match exactly once unless the edit ends with "all".
- create or replace a file: zut.tools.write(path=..., content=...).
- run a command, including git, rm, and mv: zut.sh, not subprocess, os.system, or shutil.
Use plain Python to read and process data, not to replace a zut tool that is unavailable (see dir(zut.tools)).
Edit then test:
zut.cd(".worktrees/my-feature")
zut.edit({"a.go": [("old text", "new text")], "b.go": [("Foo", "Bar", "all")]})
print(zut.sh("go test ./...", tail=40))
To check that a test catches a bug, break the code inside "with zut.trial():"; zut edits are undone at the end.
Workflow: zut.search(query) → zut.describe(name) → zut.call(name, **args) / zut.tools.<name>(**args). ToolResult has .text/.data/.is_error.
Nested calls follow normal confirmations; not callable inside: ask_user_question, plan, rules, update_goal, schedule, advisor, codemode; subagent allows only status, sessions only list and tree.
Tiny non-MCP example (Python; after discovering/describing grep and read):
hits = zut.tools.grep(pattern="TODO", path=".").data
paths = list(dict.fromkeys(hit["path"] for hit in hits))[:3]
texts = [zut.tools.read(path=path).text for path in paths]
zut.result({"files": paths, "todo_lines": [line for text in texts for line in text.splitlines() if "TODO" in line]})`
	for _, tool := range reg {
		if mcp.IsTool(tool) && mcp.DeferralConfigured(tool) {
			addendum += "\nWhen codemode is available (not jailed or permission-restricted), MCP tools are not directly callable; reach them only through zut.mcp.<server>.<method>(**args) / zut.call inside codemode. Otherwise MCP tools remain directly callable."
			break
		}
	}
	return addendum
}
