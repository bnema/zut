package core

import (
	"context"
	"errors"
	"path/filepath"
)

// ManagedSessionVersions reads the session file headers under root and returns
// the paths of every version of the session at path, including path itself.
// Versions are linked by hidden /session tree branches only: a voluntary fork
// is its own session. Hidden branches whose parent file is gone belong
// together when they name the same parent. Hosts use it before a destructive
// action, when a cached list may miss a branch created since.
func ManagedSessionVersions(ctx context.Context, root, path string) ([]string, error) {
	type header struct {
		path, parent string
		hidden       bool
	}
	var headers []header
	byID := make(map[string]int)
	target := -1
	path = filepath.Clean(path)
	err := walkManagedStoreHeaders(ctx, root, func(p string, meta SessionMeta) {
		if filepath.Clean(p) == path {
			target = len(headers)
		}
		// Files are visited in path order: the smallest path owns a
		// duplicate ID.
		if _, ok := byID[meta.ID]; !ok {
			byID[meta.ID] = len(headers)
		}
		headers = append(headers, header{path: p, parent: meta.Parent, hidden: meta.HideFromSessions})
	})
	if err != nil {
		return nil, err
	}
	if target < 0 {
		return nil, errors.New("managed session: file not found")
	}

	// Union each hidden branch with its parent; branches of a missing parent
	// share one extra node.
	group := make([]int, len(headers))
	for i := range group {
		group[i] = i
	}
	find := func(i int) int {
		for group[i] != i {
			group[i] = group[group[i]]
			i = group[i]
		}
		return i
	}
	for i, h := range headers {
		if !h.hidden || h.parent == "" {
			continue
		}
		parent, ok := byID[h.parent]
		if !ok {
			parent = len(group)
			group = append(group, parent)
			byID[h.parent] = parent
		}
		group[find(i)] = find(parent)
	}
	var versions []string
	for i, h := range headers {
		if find(i) == find(target) {
			versions = append(versions, h.path)
		}
	}
	return versions, nil
}
