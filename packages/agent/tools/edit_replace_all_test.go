package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditReplaceAll(t *testing.T) {
	for _, tc := range []struct {
		name, before, edits, want, wantErr string
	}{
		{"every occurrence", "foo bar foo\nfoo\n", `[{"oldText":"foo","newText":"x","replaceAll":true}]`, "x bar x\nx\n", ""},
		{"self-overlapping text", "aaaa", `[{"oldText":"aa","newText":"b","replaceAll":true}]`, "bb", ""},
		{"mixed with a single edit", "foo bar foo", `[{"oldText":"bar","newText":"y"},{"oldText":"foo","newText":"x","replaceAll":true}]`, "x y x", ""},
		{"CRLF is kept", "foo\r\nfoo\r\n", `[{"oldText":"foo\n","newText":"x\n","replaceAll":true}]`, "x\r\nx\r\n", ""},
		{"missing text", "bar", `[{"oldText":"foo","newText":"x","replaceAll":true}]`, "bar", "oldText not found"},
		{"overlap with another edit", "foo bar foo", `[{"oldText":"foo bar","newText":"y"},{"oldText":"foo","newText":"x","replaceAll":true}]`, "foo bar foo", "edits overlap"},
		{"default stays unique", "foo foo", `[{"oldText":"foo","newText":"x"}]`, "foo foo", "matches 2 times"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.txt")
			if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			tool := &EditTool{CWD: dir}
			_, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"a.txt","edits":`+tc.edits+`}`), nil)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != tc.want {
				t.Fatalf("content = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
