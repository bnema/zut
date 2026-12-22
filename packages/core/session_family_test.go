package core

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestGroupSessionVersions(t *testing.T) {
	hidden := func(path, id, parent string) SessionLink {
		return SessionLink{Path: path, ID: id, Parent: parent, Hidden: true}
	}
	root := func(path, id string) SessionLink { return SessionLink{Path: path, ID: id} }
	for _, tc := range []struct {
		name          string
		links         []SessionLink
		parent, group []int
	}{
		{"branch of a branch", []SessionLink{root("a", "A"), hidden("b", "B", "A"), hidden("c", "C", "B")}, []int{-1, 0, 1}, []int{0, 0, 0}},
		{"voluntary fork is a root", []SessionLink{root("a", "A"), {Path: "b", ID: "B", Parent: "A"}, hidden("c", "C", "B")}, []int{-1, -1, 1}, []int{0, 1, 1}},
		{"same missing parent", []SessionLink{hidden("a", "A", "X"), hidden("b", "B", "X"), hidden("c", "C", "Y"), hidden("d", "D", "A")}, []int{-1, -1, -1, 0}, []int{4, 4, 5, 4}},
		{"smallest path owns a duplicate ID", []SessionLink{root("z", "A"), root("a", "A"), hidden("c", "C", "A")}, []int{-1, -1, 1}, []int{0, 1, 1}},
		{"cycle cut at its smallest path", []SessionLink{hidden("c", "C", "B"), hidden("b", "B", "D"), hidden("d", "D", "C"), hidden("a", "A", "C")}, []int{1, -1, 0, 0}, []int{1, 1, 1, 1}},
		{"own parent", []SessionLink{hidden("a", "A", "A")}, []int{-1}, []int{0}},
		{"no ID", []SessionLink{{Path: "a"}, {Path: "b"}, hidden("c", "", "")}, []int{-1, -1, -1}, []int{0, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, group := GroupSessionVersions(tc.links)
			if !slices.Equal(parent, tc.parent) || !slices.Equal(group, tc.group) {
				t.Fatalf("parent=%v group=%v, want %v %v", parent, group, tc.parent, tc.group)
			}
		})
	}
}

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
