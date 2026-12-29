import os
import sys
import json
import types
import traceback
import threading
import difflib
import shlex


class CodemodeError(Exception):
    def __init__(self, kind, message):
        self.kind = kind
        super().__init__(message)


class ToolDenied(CodemodeError):
    pass


class ToolResult:
    def __init__(self, value):
        self.id = value["id"]
        self.text = value["text"]
        self.data = value["data"]
        self.is_error = value["is_error"]

    def __repr__(self):
        preview = self.text[:80] + ("…" if len(self.text) > 80 else "")
        return f"ToolResult(id={self.id!r}, is_error={self.is_error!r}, text={preview!r})"

    def __str__(self):
        return self.text

    def __bool__(self):
        return not self.is_error


class ToolError(Exception):
    def __init__(self, result):
        self.result = result
        self.kind = "tool_error"
        super().__init__(result.text)


_handles = [int(v) for v in os.environ["ZUT_CODEMODE_FDS"].split(",")]
if os.name == "nt":
    import msvcrt
    _fds = [msvcrt.open_osfhandle(_handles[0], os.O_WRONLY),
            msvcrt.open_osfhandle(_handles[1], os.O_RDONLY)]
else:
    _fds = _handles
for _fd in _fds:
    os.set_inheritable(_fd, False)
_requests = os.fdopen(_fds[0], "w", buffering=1, encoding="utf-8")
_responses = os.fdopen(_fds[1], "r", encoding="utf-8")

_rpc_lock = threading.Lock()


def _rpc(method, params):
    request = json.dumps({"method": method, "params": params})
    if len(request.encode("utf-8")) > 8 * 1024 * 1024:
        raise CodemodeError("limit", "request exceeds 8 MiB")
    with _rpc_lock:
        try:
            _requests.write(request + "\n")
            _requests.flush()
            line = _responses.readline()
        except (OSError, ValueError) as error:
            raise CodemodeError("bad_request", "codemode bridge closed: " + str(error)) from error
    if not line:
        raise CodemodeError("closed", "codemode host disconnected")
    reply = json.loads(line)
    if "error" in reply:
        error = reply["error"]
        cls = ToolDenied if error["kind"] == "denied" else CodemodeError
        raise cls(error["kind"], error["message"])
    return reply["result"]


# Directory chosen with cd(); None keeps the session directory. Tools run in the
# host process, so their arguments are rewritten instead of relying on chdir.
_cwd = None
_PATH_TOOLS = {"read", "write", "edit", "grep", "glob", "ast", "lsp"}


def _in_cwd(name, args):
    name = name.lower()
    wanted = "command" if name == "bash" else "path"
    if _cwd is None or (name != "bash" and name not in _PATH_TOOLS):
        return args
    # Tools match argument names case-insensitively.
    keys = [key for key in args if key.lower() == wanted]
    if len(keys) > 1:
        raise ValueError("conflicting arguments: " + ", ".join(keys))
    if not keys:
        return dict(args, path=_cwd) if name in ("grep", "glob") else args
    key, value = keys[0], args[keys[0]]
    if not isinstance(value, str):
        return args
    if name == "bash":
        # Written into the command so confirmations show the directory.
        if os.name == "nt":
            return dict(args, **{key: 'cd /d "' + _cwd + '" || exit 1 & ' + value})
        return dict(args, **{key: "cd " + shlex.quote(_cwd) + " || exit\n" + value})
    if name == "lsp" and value == "*":
        return args  # The whole workspace, not a path.
    return dict(args, **{key: os.path.join(_cwd, value)})


def cd(path):
    """Run later zut calls and Python file access in path."""
    global _cwd
    target = os.path.abspath(os.path.expanduser(path))
    if os.name == "nt" and ("%" in target or target.startswith("\\\\")):
        raise ValueError("cmd cannot change to this directory: " + target)
    os.chdir(target)
    _cwd = os.getcwd()
    _rpc("cd", {"path": _cwd})
    return _cwd


class ShellResult:
    def __init__(self, result, tail):
        data = result.data or {}
        self.code = data.get("exit_code", -1)
        self.timed_out = data.get("timed_out", False)
        # Without data the command never ran; keep the tool's explanation.
        self.output = data.get("output", result.text)
        self.truncated = data.get("truncated", False)
        if self.truncated:
            self.output += "\n... [output truncated] ...\n"
        self.output += data.get("tail", "")
        self._tail = tail

    def __bool__(self):
        return self.code == 0 and not self.timed_out

    def __str__(self):
        lines = self.output.rstrip("\n").split("\n")
        if self._tail is not None and len(lines) > self._tail:
            hidden = len(lines) - self._tail
            lines = ["... (%d earlier lines)" % hidden] + lines[hidden:]
        status = "timed out" if self.timed_out else "exit " + str(self.code)
        return "\n".join(lines + ["[" + status + "]"]).lstrip("\n")

    __repr__ = __str__


def sh(command, timeout=120, tail=None):
    """Run a shell command. A non-zero exit is returned, not raised."""
    if tail is not None and tail < 1:
        raise ValueError("tail must be at least 1")
    return ShellResult(call("bash", check=False, command=command, timeout=timeout), tail)


def edit(files):
    """Apply {path: [(old, new) or (old, new, "all")]} after checking every file."""
    request = []
    for path, pairs in files.items():
        edits = []
        for pair in pairs:
            if isinstance(pair, str) or len(pair) not in (2, 3) or (len(pair) == 3 and pair[2] != "all"):
                raise ValueError(str(path) + ': each edit must be (old, new) or (old, new, "all")')
            if not isinstance(pair[0], str) or not isinstance(pair[1], str):
                raise ValueError(str(path) + ": old and new must be strings")
            edits.append({"oldText": pair[0], "newText": pair[1], "replaceAll": len(pair) == 3})
        path = os.fspath(path)
        request.append({"path": path if _cwd is None else os.path.join(_cwd, path), "edits": edits})
    return [ToolResult(value) for value in _rpc("edit_files", {"files": request})]


def call(name, /, check=True, **args):
    result = ToolResult(_rpc("call", {"name": name, "args": _in_cwd(name, args)}))
    if check and result.is_error:
        raise ToolError(result)
    return result


def parallel(calls, check=True):
    """Run read-only calls at once: [(name, {args}), ...]. Results keep the order."""
    request = [{"name": name, "args": _in_cwd(name, dict(args))} for name, args in calls]
    results = []
    for reply in _rpc("parallel", {"calls": request}):
        if "error" in reply:
            error = reply["error"]
            cls = ToolDenied if error["kind"] == "denied" else CodemodeError
            raise cls(error["kind"], error["message"])
        results.append(ToolResult(reply["result"]))
    for result in results:
        if check and result.is_error:
            raise ToolError(result)
    return results


class _Tools:
    def __getattr__(self, name, /):
        if name.startswith("__"):
            raise AttributeError(name)
        return lambda check=True, **args: call(name, check=check, **args)

    def __getitem__(self, name, /):
        return self.__getattr__(name)

    def __dir__(self):
        return _rpc("list", {})


class _MCP:
    def __init__(self, server=None):
        self.__zut_server__ = server

    def __dir__(self):
        namespaces = _rpc("namespaces", {})
        return sorted(namespaces if self.__zut_server__ is None else namespaces.get(self.__zut_server__, {}))

    def __getattr__(self, name, /):
        if name.startswith("__"):
            raise AttributeError(name)
        namespaces = _rpc("namespaces", {})
        entries = namespaces if self.__zut_server__ is None else namespaces.get(self.__zut_server__, {})
        if name not in entries:
            suggestions = difflib.get_close_matches(name, entries, n=3)
            message = f"unknown MCP {'server' if self.__zut_server__ is None else 'method'} {name!r}"
            if suggestions:
                message += "; did you mean: " + ", ".join(suggestions) + "?"
            raise AttributeError(message)
        if self.__zut_server__ is None:
            return _MCP(name)
        canonical = entries[name]
        def invoke(check=True, **args):
            return call(canonical, check=check, **args)
        invoke.__name__ = canonical
        invoke._zut_tool_name = canonical
        return invoke


class SearchResults(list):
    def __init__(self, value):
        super().__init__(value["results"])
        self.total = value["total"]
        self.truncated = value["truncated"]
        self.warnings = value.get("warnings", [])


def search(query, limit=10):
    return SearchResults(_rpc("search", {"query": query, "limit": limit}))


def describe(name):
    return _rpc("describe", {"name": name})


def help(name):
    if callable(name):
        canonical = getattr(name, "_zut_tool_name", None)
        if not isinstance(canonical, str):
            raise TypeError("help expects a tool name or zut.mcp callable")
        details = describe(canonical)
        name.__doc__ = details["signature"] + "\n" + details["description"]
    else:
        details = describe(name)
    print(details["signature"])
    print(details["description"])


class trial:
    """Undo file changes made through zut when the block ends."""

    def __enter__(self):
        _rpc("trial_begin", {})
        return self

    def __exit__(self, *_error):
        _rpc("trial_end", {})
        return False


def save_snippet(name, code=None, description="", scope="project"):
    return _rpc("save_snippet", {"name": name, "code": code, "description": description, "scope": scope})


class Snippets(list):
    def __init__(self, value):
        super().__init__(value["results"])
        self.warnings = value["warnings"]


def snippets():
    return Snippets(_rpc("snippets", {}))


def snippet(name):
    return _rpc("snippet", {"name": name})


def delete_snippet(name):
    return _rpc("delete_snippet", {"name": name})


def run_snippet(name, /, **inputs):
    namespace = {key: value for key, value in inputs.items() if key != "result"}
    namespace.update({"__name__": "__codemode_snippet__", "zut": zut, "inputs": inputs})
    exec(compile(snippet(name), "<snippet:" + name + ">", "exec"), namespace)
    return namespace.get("result")


def result(value):
    _rpc("result", {"value": value})


zut = types.ModuleType("zut")
for _name in ("call", "parallel", "cd", "sh", "edit", "trial", "ShellResult", "search", "describe", "help", "result", "ToolResult", "ToolDenied",
              "ToolError", "CodemodeError", "SearchResults", "save_snippet", "snippets",
              "snippet", "delete_snippet", "run_snippet"):
    setattr(zut, _name, globals()[_name])
zut.tools = _Tools()
zut.mcp = _MCP()
sys.modules["zut"] = zut
_code = _rpc("init", {})["code"]
os.environ.pop("ZUT_CODEMODE_FDS", None)
_prelude_filename = sys._getframe().f_code.co_filename
try:
    exec(compile(_code, "<codemode>", "exec"), {"__name__": "__main__", "zut": zut})
except (SystemExit, KeyboardInterrupt):
    raise
except BaseException as _error:
    # TracebackException preserves exception chaining and imported-code frames.
    # Filter only this prelude's frames, including those in causes/contexts.
    _formatted = traceback.TracebackException.from_exception(_error)
    _pending = [_formatted]
    while _pending:
        _exception = _pending.pop()
        _exception.stack = traceback.StackSummary.from_list([
            frame for frame in _exception.stack
            if frame.filename != _prelude_filename
        ])
        if _exception.__cause__ is not None:
            _pending.append(_exception.__cause__)
        if _exception.__context__ is not None:
            _pending.append(_exception.__context__)
    sys.stderr.write("".join(_formatted.format(chain=True)))
    try:
        _rpc("exception", {"message": type(_error).__name__ + ": " + str(_error)[:400],
                           "nested": isinstance(_error, (ToolError, ToolDenied))})
    except Exception:
        pass  # The traceback above already reports the failure.
    sys.exit(1)
