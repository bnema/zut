package core

import (
	"context"
	"errors"
	"path/filepath"
)

// SessionLink is the header data that links session files into versions of
// one session.
type SessionLink struct {
	Path, ID, Parent string
	// Hidden marks a /session tree branch: a version of its parent's session.
	// A voluntary fork also has a Parent but is its own session.
	Hidden bool
}

// GroupSessionVersions links each file to the version it was branched from.
// parent[i] is an index in links, or -1 for the root of a session and for a
// branch whose parent file is missing. Files with equal group values are
// versions of one session: the group is the root's index, or a value of at
// least len(links) shared by the branches of one missing parent.
//
// Damaged input stays deterministic: the smallest path owns a duplicate ID,
// and a cycle is cut at its smallest path.
func GroupSessionVersions(links []SessionLink) (parent, group []int) {
	byID := make(map[string]int, len(links))
	for i, l := range links {
		if l.ID == "" {
			continue
		}
		if old, ok := byID[l.ID]; !ok || l.Path < links[old].Path {
			byID[l.ID] = i
		}
	}
	parent, group = make([]int, len(links)), make([]int, len(links))
	missing := make(map[string]int)
	for i, l := range links {
		parent[i], group[i] = -1, i
		if !l.Hidden || l.Parent == "" {
			continue
		}
		if p, ok := byID[l.Parent]; ok {
			parent[i] = p
			continue
		}
		if _, ok := missing[l.Parent]; !ok {
			missing[l.Parent] = len(links) + len(missing)
		}
		group[i] = missing[l.Parent]
	}

	// Walk up from each file. walk[i] is the walk that first reached i: a
	// file met twice in one walk closes a cycle.
	walk := make([]int, len(links))
	for start := range links {
		cur := start
		for cur >= 0 && walk[cur] == 0 {
			walk[cur] = start + 1
			cur = parent[cur]
		}
		if cur < 0 || walk[cur] != start+1 {
			continue
		}
		cut := cur
		for i := parent[cur]; i != cur; i = parent[i] {
			if links[i].Path < links[cut].Path {
				cut = i
			}
		}
		parent[cut] = -1
	}
	for i := range links {
		root := i
		for parent[root] >= 0 {
			root = parent[root]
		}
		group[i] = group[root]
	}
	return parent, group
}

// ManagedSessionVersions reads the session file headers under root and returns
// the paths of every version of the session at path, including path itself.
// Hosts use it before a destructive action, when a cached list may miss a
// branch created since.
func ManagedSessionVersions(ctx context.Context, root, path string) ([]string, error) {
	var links []SessionLink
	target := -1
	path = filepath.Clean(path)
	err := walkManagedStoreHeaders(ctx, root, func(p string, meta SessionMeta) {
		if filepath.Clean(p) == path {
			target = len(links)
		}
		links = append(links, SessionLink{Path: p, ID: meta.ID, Parent: meta.Parent, Hidden: meta.HideFromSessions})
	})
	if err != nil {
		return nil, err
	}
	if target < 0 {
		return nil, errors.New("managed session: file not found")
	}
	_, group := GroupSessionVersions(links)
	var versions []string
	for i, l := range links {
		if group[i] == group[target] {
			versions = append(versions, l.Path)
		}
	}
	return versions, nil
}
