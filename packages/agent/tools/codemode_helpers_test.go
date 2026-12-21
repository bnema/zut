package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCodemodeRealPythonHelpers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	dir := t.TempDir()
	work := filepath.Join(dir, "work tree")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"a.txt": "one\n", "b.txt": "two two\n"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tool := &CodemodeTool{CWD: dir, Env: os.Environ(), Interpreter: codemodePython(t)}
	code := `
assert zut.sh("ls").output.strip() == "work tree"
zut.cd("work tree")
assert zut.tools.read(path="a.txt").data["lines"][0] == "one"
assert len(zut.tools.glob(pattern="*.txt").data) == 2

r = zut.sh("pwd; printf '1\\n2\\n3\\n4\\n5\\n'; exit 3", tail=2)
assert not r and r.code == 3, r
assert "work tree" in r.output
assert str(r) == "... (4 earlier lines)\n4\n5\n[exit 3]", str(r)
assert zut.sh("true")

try:
    zut.edit({"a.txt": [("one", "1")], "b.txt": [("two", "2")]})
    raise SystemExit("ambiguous edit accepted")
except zut.CodemodeError as e:
    assert e.kind == "edit_invalid", e.kind
assert open("a.txt").read() == "one\n"

results = zut.edit({"a.txt": [("one", "1")], "b.txt": [("two", "2", "all")]})
assert len(results) == 2 and "+1" in results[0].text
assert open("a.txt").read() == "1\n" and open("b.txt").read() == "2 2\n"

zut.call("WRITE", Path="c.txt", content="c")
assert open("c.txt").read() == "c"
try:
    zut.call("write", path="c.txt", Path="d.txt", content="")
    raise SystemExit("conflicting arguments accepted")
except ValueError:
    pass
long = zut.sh("i=0; while [ $i -lt 9000 ]; do echo line $i; i=$((i+1)); done; echo THE END", tail=3)
assert long.truncated and "THE END" in str(long) and "line 8999" in str(long), str(long)

for bad in [("x", None), ("x",), ("x", "y", "some"), "xy"]:
    try:
        zut.edit({"a.txt": [bad]})
        raise SystemExit("bad edit accepted")
    except ValueError:
        pass
`
	result := runCodemodeAgent(t, tool, code, 15, nil,
		&BashTool{CWD: dir, Env: os.Environ()}, &ReadTool{CWD: dir}, &EditTool{CWD: dir}, &WriteTool{CWD: dir})
	if result.IsError {
		t.Fatal(codemodeOutput(t, result))
	}
}
