package daemon

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Git metadata is read from the files of a checkout; no Git process is started.

const (
	// maxMetadataBytes bounds one metadata file read.
	maxMetadataBytes = 64 << 10
	// maxGitTarget bounds a path named by a metadata file.
	maxGitTarget = 4096
)

var errGitMetadata = errors.New("invalid git metadata")

// gitMetadata is what the disk says about a path.
type gitMetadata struct {
	// dir is the path itself, resolved when it exists.
	dir string
	// worktree is false when there is, for certain, no worktree there; the
	// other fields are then empty.
	worktree bool
	root     string
	common   string // common Git directory, the project identity
	project  string // directory of the project
	name     string // short project name
	branch   string // "" when detached or unknown
}

// gitReader reads Git metadata. A read may block for as long as the file
// system does.
type gitReader interface {
	// ReadGit describes the worktree rooted at path, or with search the one of
	// the nearest .git at or above it. An error means the answer is unknown.
	ReadGit(path string, search bool) (gitMetadata, error)
}

// diskGit is the gitReader of the local file system.
type diskGit struct{}

func (diskGit) ReadGit(path string, search bool) (gitMetadata, error) {
	dir := filepath.Clean(path)
	if search {
		resolved, err := filepath.EvalSymlinks(dir)
		switch {
		case err == nil:
			dir = resolved
		case !absent(err):
			return gitMetadata{}, err
		}
	}
	none := gitMetadata{dir: dir}
	root := dir
	for {
		_, err := os.Lstat(filepath.Join(root, ".git"))
		if err == nil {
			break
		}
		if !absent(err) {
			return none, err
		}
		parent := filepath.Dir(root)
		if !search || parent == root {
			// A root that is a file now is not a confirmed removal.
			if !search && !errors.Is(err, fs.ErrNotExist) {
				return none, err
			}
			return none, nil
		}
		root = parent
	}
	m, err := openWorktree(root)
	if errors.Is(err, fs.ErrNotExist) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	m.dir = dir
	return m, nil
}

// absent reports that a path does not exist, possibly because a parent of it
// is a file.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// openWorktree reads the worktree rooted at root. fs.ErrNotExist means that it
// is gone.
func openWorktree(root string) (gitMetadata, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return gitMetadata{}, err
	}
	dotGit := filepath.Join(root, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return gitMetadata{}, err
	}
	gitDir := dotGit
	if !info.IsDir() {
		content, err := readSmall(dotGit)
		if err != nil {
			return gitMetadata{}, err
		}
		target, ok := strings.CutPrefix(content, "gitdir:")
		if !ok {
			return gitMetadata{}, errGitMetadata
		}
		if gitDir, err = joinGitPath(root, target); err != nil {
			return gitMetadata{}, err
		}
	}
	if gitDir, err = filepath.EvalSymlinks(gitDir); err != nil {
		return gitMetadata{}, err
	}
	common := gitDir
	target, err := readSmall(filepath.Join(gitDir, "commondir"))
	switch {
	case err == nil && target != "":
		if common, err = joinGitPath(gitDir, target); err != nil {
			return gitMetadata{}, err
		}
		if common, err = filepath.EvalSymlinks(common); err != nil {
			return gitMetadata{}, err
		}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return gitMetadata{}, err
	}
	m := gitMetadata{worktree: true, root: root, common: common}
	if m.branch, err = headBranch(gitDir); err != nil {
		return gitMetadata{}, err
	}
	if m.project, m.name, err = projectRoot(common); err != nil {
		return gitMetadata{}, err
	}
	return m, nil
}

// headBranch returns the checked-out branch, or the one being rebased, or ""
// when detached or malformed. An error means that it could not be read.
func headBranch(gitDir string) (string, error) {
	head, err := readOptional(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(head, "ref:") {
		return rebasedBranch(gitDir)
	}
	name, ok := strings.CutPrefix(head, "ref: refs/heads/")
	// Reftable repositories keep a placeholder in HEAD.
	if !ok || name == ".invalid" {
		return "", nil
	}
	return name, nil
}

// rebasedBranch returns the branch of a rebase in progress, which detaches
// HEAD until it ends, or "".
func rebasedBranch(gitDir string) (string, error) {
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		ref, err := readOptional(filepath.Join(gitDir, state, "head-name"))
		if err != nil {
			return "", err
		}
		if len(ref) > maxGitTarget || strings.ContainsAny(ref, "\x00\n\r") {
			continue
		}
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return name, nil
		}
	}
	return "", nil
}

// projectRoot returns the directory and short name of the project whose common
// Git directory is common.
func projectRoot(common string) (root, name string, err error) {
	if filepath.Base(common) == ".git" {
		root = filepath.Dir(common)
	} else {
		root = common
		// A submodule's Git directory points back to its checkout.
		config, err := readOptional(filepath.Join(common, "config"))
		if err != nil {
			return "", "", err
		}
		if dir, err := joinGitPath(common, coreWorktree(config)); err == nil {
			resolved, err := filepath.EvalSymlinks(dir)
			switch {
			case err == nil:
				root = resolved
			case !absent(err):
				return "", "", err
			}
		}
	}
	return root, strings.TrimSuffix(filepath.Base(root), ".git"), nil
}

// coreWorktree returns core.worktree from the content of a Git config file, or
// "".
func coreWorktree(content string) string {
	core := false
	lines := bufio.NewScanner(strings.NewReader(content))
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if strings.HasPrefix(line, "[") {
			core = strings.EqualFold(line, "[core]")
			continue
		}
		if key, value, ok := strings.Cut(line, "="); core && ok && strings.EqualFold(strings.TrimSpace(key), "worktree") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// readOptional is readSmall for a file that may be missing or not a regular
// one, which reads as empty. Other errors mean that the content is unknown.
func readOptional(path string) (string, error) {
	content, err := readSmall(path)
	if err != nil && (absent(err) || errors.Is(err, errGitMetadata)) {
		return "", nil
	}
	return content, err
}

// readSmall returns the trimmed start of a regular file.
func readSmall(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errGitMetadata
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// joinGitPath resolves a path written in a Git metadata file under base,
// refusing one that no file system path can be.
func joinGitPath(base, target string) (string, error) {
	target = filepath.FromSlash(strings.TrimSpace(target))
	if target == "" || len(target) > maxGitTarget || strings.ContainsAny(target, "\x00\n\r") {
		return "", errGitMetadata
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target), nil
	}
	return filepath.Join(base, target), nil
}
