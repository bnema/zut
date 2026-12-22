package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const codemodeSnippetMax = 256 * 1024
const codemodeSnippetHeader = "# zut-snippet: "

var codemodeSnippetName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

type codemodeSnippetInfo struct {
	Name        string `json:"name"`
	Scope       string `json:"scope,omitempty"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

const (
	codemodeScopeProject = "project"
	codemodeScopeGlobal  = "global"
)

// codemodeSnippetStore keeps global snippets in one directory and each
// project's snippets in a subdirectory of it. Lookups prefer the project.
type codemodeSnippetStore struct {
	home    func() string
	sandbox *Sandbox
	// project names the project directory; it is resolved on first use.
	project func() string
}

// codemodeProjectID identifies the repository owning cwd, so its worktrees
// share snippets, or cwd itself outside a repository.
func codemodeProjectID(ctx context.Context, cwd string) func() string {
	return sync.OnceValue(func() string {
		root := cwd
		if dir, err := createWorktreeGitOutput(ctx, cwd, "rev-parse", "--git-common-dir"); err == nil {
			root = resolvePath(cwd, dir)
		}
		if resolved, err := canonical(root); err == nil {
			root = resolved
		}
		return worktreeRepoID(root)
	})
}

func (s *codemodeSnippetStore) open(scope string, create bool) (*os.Root, error) {
	if s == nil || s.home == nil {
		return nil, errors.New("snippet storage unavailable")
	}
	if err := CodemodeAdmission(s.sandbox); err != nil {
		return nil, err
	}
	home := s.home()
	if home == "" {
		return nil, errors.New("snippet home unavailable")
	}
	if create {
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	parts := []string{"codemode", "snippets"}
	if scope == codemodeScopeProject {
		parts = append(parts, s.project())
	}
	for _, part := range parts {
		if create {
			if err := root.Mkdir(part, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				root.Close()
				return nil, err
			}
		}
		info, err := root.Lstat(part)
		if err != nil {
			root.Close()
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, errors.New("snippet directory must not be a symlink")
		}
		next, err := root.OpenRoot(part)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = next
		if create {
			dir, err := root.Open(".")
			if err != nil {
				root.Close()
				return nil, err
			}
			chmodErr := dir.Chmod(0700)
			dir.Close()
			if chmodErr != nil {
				root.Close()
				return nil, chmodErr
			}
		}
	}
	return root, nil
}

func readCodemodeSnippet(root *os.Root, name string) (codemodeSnippetInfo, string, error) {
	var info codemodeSnippetInfo
	if !codemodeSnippetName.MatchString(name) {
		return info, "", errors.New("invalid snippet name")
	}
	filename := name + ".py"
	stat, err := root.Lstat(filename)
	if err != nil {
		return info, "", err
	}
	if !stat.Mode().IsRegular() {
		return info, "", errors.New("snippet must be a regular file")
	}
	f, err := root.Open(filename)
	if err != nil {
		return info, "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, codemodeSnippetMax+8193))
	if err != nil {
		return info, "", err
	}
	header, code, found := bytes.Cut(raw, []byte("\n"))
	if !found || !bytes.HasPrefix(header, []byte(codemodeSnippetHeader)) || len(header) > 8192 || len(code) > codemodeSnippetMax {
		return info, "", errors.New("invalid or oversized snippet")
	}
	if err := json.Unmarshal(header[len(codemodeSnippetHeader):], &info); err != nil {
		return info, "", err
	}
	info.Name = name
	return info, string(code), nil
}

// list returns both scopes; a project snippet hides a global one of that name.
func (s *codemodeSnippetStore) list() ([]codemodeSnippetInfo, []string, error) {
	entries, warnings, err := s.listScope(codemodeScopeProject)
	if err != nil {
		return nil, nil, err
	}
	global, globalWarnings, err := s.listScope(codemodeScopeGlobal)
	if err != nil {
		return nil, nil, err
	}
	for _, info := range global {
		if !slices.ContainsFunc(entries, func(e codemodeSnippetInfo) bool { return e.Name == info.Name }) {
			entries = append(entries, info)
		}
	}
	warnings = append(warnings, globalWarnings...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	sort.Strings(warnings)
	return entries, warnings, nil
}

func (s *codemodeSnippetStore) listScope(scope string) ([]codemodeSnippetInfo, []string, error) {
	entries := []codemodeSnippetInfo{}
	warnings := []string{}
	root, err := s.open(scope, false)
	if errors.Is(err, os.ErrNotExist) {
		return entries, warnings, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	files, err := dir.ReadDir(-1)
	if err != nil {
		return nil, nil, err
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".py") {
			continue
		}
		info, _, err := readCodemodeSnippet(root, strings.TrimSuffix(file.Name(), ".py"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipping snippet %q: %v", file.Name(), err))
			continue
		}
		info.Scope = scope
		entries = append(entries, info)
	}
	return entries, warnings, nil
}

func (s *codemodeSnippetStore) save(scope, name, code, description string) error {
	if scope != codemodeScopeProject && scope != codemodeScopeGlobal {
		return errors.New("snippet scope must be project or global")
	}
	if strings.TrimSpace(description) == "" {
		return errors.New("snippet description is required: say what it does and which inputs it takes")
	}
	if !codemodeSnippetName.MatchString(name) {
		return errors.New("invalid snippet name (use 1-64 letters, digits, _, . or -)")
	}
	if len(code) > codemodeSnippetMax {
		return errors.New("snippet exceeds 256 KiB")
	}
	if len(description) > 1024 {
		return errors.New("snippet description exceeds 1024 bytes")
	}
	root, err := s.open(scope, true)
	if err != nil {
		return err
	}
	defer root.Close()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	info := codemodeSnippetInfo{Name: name, Description: description, CreatedAt: now, UpdatedAt: now}
	old, _, err := readCodemodeSnippet(root, name)
	if err == nil {
		info.CreatedAt = old.CreatedAt
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	header, _ := json.Marshal(info)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	temp := ".tmp-" + hex.EncodeToString(random[:])
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := fmt.Fprintf(f, "%s%s\n%s", codemodeSnippetHeader, header, code)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return root.Rename(temp, name+".py")
}

// find opens the scope holding name, preferring the project.
func (s *codemodeSnippetStore) find(name string) (*os.Root, string, error) {
	for _, scope := range []string{codemodeScopeProject, codemodeScopeGlobal} {
		root, err := s.open(scope, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		_, code, err := readCodemodeSnippet(root, name)
		if err == nil {
			return root, code, nil
		}
		root.Close()
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("snippet %q: %w", name, os.ErrNotExist)
}

func (s *codemodeSnippetStore) read(name string) (string, error) {
	root, code, err := s.find(name)
	if err != nil {
		return "", err
	}
	root.Close()
	return code, nil
}

func (s *codemodeSnippetStore) delete(name string) error {
	root, _, err := s.find(name)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(name + ".py")
}
