package worktree

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Operations of the task process on a task's worktree (docs/WORKFLOW.md).

// FileChange is one changed file of a branch.
type FileChange struct{ Status, Path string }

// BranchDiff returns what the branch changes against origin/BaseBranch (merge base): the files and the unified diff.
func (m *Manager) BranchDiff(ctx context.Context, path string) ([]FileChange, string, error) {
	span := "origin/" + m.BaseBranch + "...HEAD"
	names, err := m.git(ctx, path, "diff", "--name-status", "--no-color", "--no-ext-diff", span)
	if err != nil {
		return nil, "", err
	}
	var files []FileChange
	for _, line := range strings.Split(strings.TrimSpace(names), "\n") {
		if status, file, ok := strings.Cut(line, "\t"); ok {
			files = append(files, FileChange{Status: status, Path: strings.ReplaceAll(file, "\t", " -> ")})
		}
	}
	diff, err := m.git(ctx, path, "diff", "--no-color", "--no-ext-diff", span)
	return files, diff, err
}

// MoveOutChanges empties the worktree of uncommitted work, keeping all of it in dest: changes of tracked files as
// changes.patch, new files under files/. Nothing is removed from the worktree before its copy is written. It returns
// the paths of the new files and whether tracked files had been changed.
func (m *Manager) MoveOutChanges(ctx context.Context, path, dest string) (added []string, trackedChanged bool, err error) {
	defer m.lockPath(path)()
	spec := m.linkedPathspec(path)
	// An index left by an earlier `git add` would hide new files from ls-files: only the index is reset, no file changes.
	if _, err := m.git(ctx, path, "reset", "--quiet"); err != nil {
		return nil, false, err
	}
	patch, err := m.git(ctx, path, append([]string{"diff", "--binary", "--no-color", "--no-ext-diff", "HEAD"}, spec...)...)
	if err != nil {
		return nil, false, err
	}
	list, err := m.git(ctx, path, append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, spec...)...)
	if err != nil {
		return nil, false, err
	}
	for _, name := range strings.Split(list, "\x00") {
		if name != "" {
			added = append(added, name)
		}
	}
	trackedChanged = strings.TrimSpace(patch) != ""
	if !trackedChanged && len(added) == 0 {
		return nil, false, nil
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, false, err
	}
	if trackedChanged {
		if err := os.WriteFile(filepath.Join(dest, "changes.patch"), []byte(patch), 0o644); err != nil {
			return nil, false, err
		}
	}
	for _, name := range added {
		if err := copyFile(filepath.Join(path, name), filepath.Join(dest, "files", name)); err != nil {
			return nil, false, err
		}
	}
	for _, name := range added {
		if err := os.Remove(filepath.Join(path, name)); err != nil {
			return nil, false, err
		}
	}
	if trackedChanged {
		if _, err := m.git(ctx, path, append([]string{"checkout", "--quiet", "HEAD"}, spec...)...); err != nil {
			return nil, false, err
		}
	}
	return added, trackedChanged, nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(src); err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// IsAncestor reports whether commit is in the history of the worktree's HEAD (false after a rebase or amend).
func (m *Manager) IsAncestor(ctx context.Context, path, commit string) bool {
	if commit == "" {
		return false
	}
	_, err := m.git(ctx, path, "merge-base", "--is-ancestor", commit, "HEAD")
	return err == nil
}

// CommitTracked commits the changes of tracked files and those new files that wanted accepts; other new files stay
// uncommitted. Nothing to commit is not an error.
func (m *Manager) CommitTracked(ctx context.Context, path, message string, wanted func(name string) bool) error {
	if err := m.stage(ctx, path, wanted); err != nil {
		return err
	}
	if _, err := m.git(ctx, path, "diff", "--cached", "--quiet"); err == nil {
		return nil
	}
	_, err := m.git(ctx, path, "commit", "--quiet", "-m", message)
	return err
}

// stage adds the changes of tracked files and the new files wanted accepts to the index.
func (m *Manager) stage(ctx context.Context, path string, wanted func(name string) bool) error {
	spec := m.linkedPathspec(path)
	if _, err := m.git(ctx, path, append([]string{"add", "--update"}, spec...)...); err != nil {
		return err
	}
	list, err := m.git(ctx, path, append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, spec...)...)
	if err != nil {
		return err
	}
	var add []string
	for _, name := range strings.Split(list, "\x00") {
		if name != "" && wanted(name) {
			add = append(add, ":(literal)"+name)
		}
	}
	if len(add) > 0 {
		if _, err := m.git(ctx, path, append([]string{"add", "--"}, add...)...); err != nil {
			return err
		}
	}
	return nil
}
