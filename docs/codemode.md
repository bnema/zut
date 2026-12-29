# Codemode (experimental)

`codemode` runs a Python program that calls `zut` tools and combines their results in one invocation. Enable it for new sessions via `/settings` or `$ZUT_HOME/config.json`:

```json
{"experimental": {"codemode": true}}
```

Requires Python 3.8+ (same discovery and `python_interpreter` setting as `python`). Arguments: `title` (shown to the user), `code`, and `timeout` in seconds.

## Python API

`zut` is preloaded:

| Call | Behavior |
|---|---|
| `zut.edit({path: [(old, new), (old, new, "all")]})` | Checks every edit before the first write; a later refusal or write failure stops there and names the files already changed |
| `zut.sh(command, timeout=120, tail=None)` | Runs `bash`; returns `.code`, `.output`, `.truncated`, `.timed_out`; falsy on a nonzero exit instead of raising. A denied call raises `zut.ToolDenied` |
| `zut.cd(path)` | Sets the directory for Python file access, `zut.sh`, `zut.edit`, and the file and search tools |
| `with zut.trial():` | Restores files changed by `edit`, `write`, and `ast` when the block ends; files changed only by shell commands or direct Python writes stay changed |
| `zut.call(name, check=True, **args)`, `zut.tools.<name>(**args)` | Calls a tool; returns `.text`, `.data`, `.is_error`, `.id` |
| `zut.parallel([(name, args_dict), ...], check=True)` | Runs read-only calls (`read`, `grep`, `glob`, `web_search`, `web_open`, `web_click`, `web_find`) at the same time, 8 at once; returns results in order. Any other tool refuses the whole list before anything runs; a failed call does not stop the others. All results together are limited to 8 MiB |
| `zut.search(query, limit=10)`, `zut.describe(name)` | Finds tools and snippets; returns a tool's description and schema |
| `zut.result(value)` | Sets the JSON result printed after the program output |
| `zut.save_snippet(name, code=None, description=..., scope="project")` | Saves a snippet, by default the current program; `scope="global"` shares it across repositories |
| `zut.run_snippet(name, **inputs)` | Runs a snippet with its inputs as variables; returns its `result` variable |
| `zut.snippets()`, `zut.snippet(name)`, `zut.delete_snippet(name)` | Lists, reads, or removes snippets |

Errors: `zut.ToolDenied`, `zut.ToolError` (`.result`), `zut.CodemodeError` (`.kind`).

```python
a, b = zut.parallel([("read", {"path": "go.mod"}), ("grep", {"pattern": "TODO", "path": "."})])

r = zut.tools.glob(pattern="*.go")
zut.result({"go_files": len(r.data)})
```

## Limits and access

- A nested confirmation counts against the codemode `timeout`. When the timeout ends, the prompt is withdrawn, the call is refused without running, and no "always allow" choice is kept. Top-level confirmations wait as long as needed.
- A nested call that fails after the program was stopped is reported by tool name and status only, because the program never printed its output. Built-in tools may add what they could not clean up.
- Nested calls pass through normal guards and confirmations. `codemode`, `ask_user_question`, `plan`, `rules`, `update_goal`, `schedule`, and `advisor` are not callable; `subagent` allows only `status`, `sessions` only `list` and `tree`.
- Per run: 200 nested calls (at most 100 kept as steps), 1 MiB of text per call, 256 KiB JSON result, and 50 KiB / 2,000 lines of printed output.
- Not a sandbox: same host access as `python`. Unavailable while jailed, with restricted permissions, in packaged agents, or under `--orchestrate`.
- Subagents get it when the parent session has it and their tools include `bash`, `edit`, and `write`. They run without per-call confirmation, and their MCP tools stay directly callable. For the main session, see [MCP deferral](mcp.md#selection-codemode-and-subagents).

## Recorded steps

The TUI summarizes a finished program; `ctrl+o` expands its recorded steps with durations, line changes, and diffs, plus code and output. Only calls made through `zut` are steps. When a program appears to write files or start processes with plain Python, the expanded view warns that the list may omit them, and the result reminds the model to use `zut` calls. Steps are never sent to the model, but they are saved in session files and exports. They can contain paths, commands, diffs, and failed output: review an export before sharing it.
