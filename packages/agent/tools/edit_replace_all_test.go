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

func TestEditBoundsExpansionAndDiff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x\n", 40_000)), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &EditTool{CWD: dir}
	edit := func(replacement string) error {
		args, _ := json.Marshal(editArgs{Path: "a.txt", Edits: []editOp{{OldText: "x", NewText: replacement, ReplaceAll: true}}})
		_, err := tool.Execute(context.Background(), args, nil)
		return err
	}
	if err := edit(strings.Repeat("y", 1024)); err == nil || !strings.Contains(err.Error(), "would exceed") {
		t.Fatalf("error = %v", err)
	}
	if err := edit("y"); err != nil { // A full line-by-line table would need gigabytes.
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != strings.Repeat("y\n", 40_000) {
		t.Fatal("unexpected content")
	}
}

func TestCountLineChanges(t *testing.T) {
	for _, tc := range []struct {
		before, after  string
		added, removed int
	}{
		{"", "a\nb\n", 2, 0},
		{"a\nb\nc\n", "", 0, 3},
		{"a\r\nb\r\n", "a\nx\n", 1, 1},
		{"a\nb\nc\nd\n", "a\nc\ny\nd\n", 1, 1},
		{"same\n", "same\n", 0, 0},
	} {
		if added, removed := countLineChanges(tc.before, tc.after); added != tc.added || removed != tc.removed {
			t.Errorf("%q -> %q: +%d -%d, want +%d -%d", tc.before, tc.after, added, removed, tc.added, tc.removed)
		}
	}
}
