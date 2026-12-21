package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func TestCodemodeEditFiles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    string
		deny     string
		wantKind string
		wantText []string
		wantA    string
		wantB    string
		calls    int
	}{
		{"all files", `[{"path":"a","edits":[{"oldText":"one","newText":"1"}]},{"path":"b","edits":[{"oldText":"two","newText":"2","replaceAll":true}]}]`, "", "", nil, "1", "2 2", 2},
		{"every problem is reported before any write", `[{"path":"a","edits":[{"oldText":"one","newText":"1"}]},{"path":"b","edits":[{"oldText":"two","newText":"2"}]},{"path":"missing","edits":[{"oldText":"x","newText":"y"}]}]`, "", "edit_invalid", []string{"no file was changed", "b: edit 1: oldText matches 2 times", "missing: "}, "one", "two two", 0},
		{"same file twice", `[{"path":"a","edits":[{"oldText":"one","newText":"1"}]},{"path":"./a","edits":[{"oldText":"one","newText":"2"}]}]`, "", "edit_invalid", []string{"listed twice"}, "one", "two two", 0},
		{"refusal part-way names changed files", `[{"path":"a","edits":[{"oldText":"one","newText":"1"}]},{"path":"b","edits":[{"oldText":"two","newText":"2","replaceAll":true}]}]`, "b", "denied", []string{"b: refused", "already changed: a"}, "1", "two two", 2},
		{"no files", `[]`, "", "bad_request", []string{"at least one file"}, "one", "two two", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{"a": "one", "b": "two two"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			edit := &EditTool{CWD: dir}
			b := newCodemodeBridge(&bridgeTestInvoker{tools: core.NewRegistry(edit), invoke: func(ctx context.Context, _ string, raw json.RawMessage) core.NestedOutcome {
				var args editArgs
				if err := json.Unmarshal(raw, &args); err != nil {
					t.Fatal(err)
				}
				if args.Path == tc.deny {
					return core.NestedOutcome{Denied: true, Result: core.ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: "refused"}}}}
				}
				result, err := edit.Execute(ctx, raw, nil)
				if err != nil {
					t.Fatal(err)
				}
				return core.NestedOutcome{Result: result}
			}}, "")
			reply := b.handle(context.Background(), []byte(`{"method":"edit_files","params":{"files":`+tc.files+`}}`))
			if tc.wantKind == "" && reply.Error != nil || tc.wantKind != "" && (reply.Error == nil || reply.Error.Kind != tc.wantKind) {
				t.Fatalf("reply error = %+v, want kind %q", reply.Error, tc.wantKind)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(reply.Error.Message, want) {
					t.Errorf("message %q lacks %q", reply.Error.Message, want)
				}
			}
			for name, want := range map[string]string{"a": tc.wantA, "b": tc.wantB} {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(got) != want {
					t.Errorf("%s = %q, %v; want %q", name, got, err, want)
				}
			}
			if calls, _, _ := b.Counts(); calls != tc.calls {
				t.Errorf("calls = %d, want %d", calls, tc.calls)
			}
		})
	}
}
