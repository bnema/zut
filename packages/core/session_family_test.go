package core

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestManagedSessionVersions(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	newSession := func() string {
		t.Helper()
		s, err := NewSession(root, cwd, "p", "m", "v")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "work"}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return s.Path
	}
	branch := func(parent string, hidden bool) string {
		t.Helper()
		create := BranchSession
		if hidden {
			create = BranchSessionHidden
		}
		path, err := create(parent, root, cwd, "v", 1)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(path string, want ...string) {
		t.Helper()
		got, err := ManagedSessionVersions(context.Background(), root, path)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("versions of %s = %q, want %q", path, got, want)
		}
	}

	parent, other := newSession(), newSession()
	first := branch(parent, true)
	second := branch(first, true)
	sibling := branch(parent, true)
	fork := branch(parent, false)
	forkBranch := branch(fork, true)
	for _, path := range []string{parent, first, second, sibling} {
		check(path, parent, first, second, sibling)
	}
	check(fork, fork, forkBranch)
	check(other, other)

	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	check(second, first, second, sibling)
	if _, err := ManagedSessionVersions(context.Background(), root, parent); err == nil {
		t.Fatal("missing file reported versions")
	}
}
