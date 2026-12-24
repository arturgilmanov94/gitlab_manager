package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// unfinished reports a worktree whose `git worktree add` was cut short (the run was stopped or the dashboard died while
// the files were being checked out): git keeps such a one locked with the reason «initializing». Its files are
// incomplete — everything missing would look like a deletion, so it must never be worked in or committed.
func (m *Manager) unfinished(path string) bool {
	raw, err := os.ReadFile(filepath.Join(path, ".git"))
	if err != nil {
		return false
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
	if !ok {
		return false
	}
	reason, err := os.ReadFile(filepath.Join(dir, "locked"))
	return err == nil && strings.TrimSpace(string(reason)) == "initializing"
}

// dropUnfinished removes an unfinished worktree so that it is created anew. The caller holds the lock of the path, so
// no `git worktree add` of the dashboard is at work on it. The branch, if it was created already, stays.
func (m *Manager) dropUnfinished(ctx context.Context, path string, log func(string)) error {
	if !m.unfinished(path) {
		return nil
	}
	log("worktree " + path + " was not finished (interrupted while being created): creating it again")
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.git(ctx, m.Root, "worktree", "remove", "--force", "--force", path)
	return err
}
