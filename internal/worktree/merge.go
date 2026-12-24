package worktree

import (
	"context"
	"fmt"
	"strings"
)

// Merge of the base branch into a task branch («Актуализировать»): unlike Rebase it keeps the pushed history, so the
// branch goes to origin with an ordinary push. The dashboard starts the merge, the agent resolves what conflicts and
// the dashboard commits the result.

// Merge outcomes.
const (
	MergeUpToDate  = "up_to_date" // the branch already has the base commit
	MergeClean     = "merged"     // merged and committed without conflicts
	MergeConflicts = "conflicts"  // stopped with conflicts, the merge is in progress
	MergeResumed   = "resumed"    // a merge started earlier is still in progress
)

// MergeResult is what MergeBase did.
type MergeResult struct {
	Outcome   string
	BaseSHA   string   // the commit of origin/<base> that is merged
	Commits   int      // commits of the base the branch did not have
	Conflicts []string // files with conflicts (MergeConflicts, MergeResumed)
}

// FetchBase fetches origin/<base> and returns the commit it points to. A failure wraps ErrUnreachable.
func (m *Manager) FetchBase(ctx context.Context) (string, error) {
	if err := m.fetch(ctx, m.BaseBranch); err != nil {
		return "", fmt.Errorf("%v: %w", err, ErrUnreachable)
	}
	out, err := m.git(ctx, m.Root, "rev-parse", "origin/"+m.BaseBranch)
	return strings.TrimSpace(out), err
}

// MergeBase merges the base commit into the worktree's branch. Uncommitted changes are refused; a merge already in
// progress is not started again, its conflicts are reported. Conflicts leave the merge in progress for the agent.
func (m *Manager) MergeBase(ctx context.Context, path, baseSHA string) (MergeResult, error) {
	defer m.lockPath(path)()
	res := MergeResult{BaseSHA: baseSHA}
	if out, err := m.git(ctx, path, "rev-list", "--count", "HEAD.."+baseSHA); err == nil {
		fmt.Sscanf(strings.TrimSpace(out), "%d", &res.Commits)
	}
	if inProgress, conflicts := m.MergeState(ctx, path); inProgress {
		// The merge of an earlier attempt goes on: its commit, not a newer fetch, is what gets merged.
		if out, err := m.git(ctx, path, "rev-parse", "MERGE_HEAD"); err == nil {
			res.BaseSHA = strings.TrimSpace(out)
		}
		res.Outcome, res.Conflicts = MergeResumed, conflicts
		return res, nil
	}
	if m.IsAncestor(ctx, path, baseSHA) {
		res.Outcome = MergeUpToDate
		return res, nil
	}
	if st := m.State(ctx, path); st.Dirty > 0 {
		return res, fmt.Errorf("в workspace есть незакоммиченные изменения (%d файлов): слияние не начато", st.Dirty)
	}
	// The ref name, not the SHA: the merge commit then says «Merge remote-tracking branch 'origin/<base>'», as people write it.
	ref := "origin/" + m.BaseBranch
	if out, err := m.git(ctx, path, "rev-parse", ref); err != nil || strings.TrimSpace(out) != baseSHA {
		ref = baseSHA
	}
	if _, err := m.git(ctx, path, "merge", "--no-edit", ref); err != nil {
		inProgress, conflicts := m.MergeState(ctx, path)
		if inProgress && len(conflicts) > 0 {
			res.Outcome, res.Conflicts = MergeConflicts, conflicts
			return res, nil
		}
		if inProgress {
			_, _ = m.git(ctx, path, "merge", "--abort")
		}
		return res, fmt.Errorf("слияние с %s не прошло и отменено, ветка не изменена: %v", ref, err)
	}
	res.Outcome = MergeClean
	return res, nil
}

// MergeState reports whether a merge is in progress in the worktree and which files still have conflicts.
func (m *Manager) MergeState(ctx context.Context, path string) (inProgress bool, conflicts []string) {
	_, err := m.git(ctx, path, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	inProgress = err == nil
	if out, err := m.git(ctx, path, "diff", "--name-only", "--diff-filter=U"); err == nil {
		conflicts = strings.Fields(out)
	}
	return inProgress, conflicts
}

// AbortMerge cancels a merge in progress: the branch is back where it was before the merge.
func (m *Manager) AbortMerge(ctx context.Context, path string) error {
	defer m.lockPath(path)()
	_, err := m.git(ctx, path, "merge", "--abort")
	return err
}

// CommitMerge concludes a merge in progress with its own message: the changes of tracked files and the new files wanted
// accepts go into the merge commit. Files that still have conflicts are refused.
func (m *Manager) CommitMerge(ctx context.Context, path string, wanted func(name string) bool) error {
	defer m.lockPath(path)()
	if _, conflicts := m.MergeState(ctx, path); len(conflicts) > 0 {
		return fmt.Errorf("конфликты не разрешены: %s", strings.Join(conflicts, ", "))
	}
	if err := m.stage(ctx, path, wanted); err != nil {
		return err
	}
	// A file marked resolved can still hold the markers: such a merge is not committed.
	out, _ := m.git(ctx, path, "diff", "--cached", "--check")
	var marked []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "leftover conflict marker") {
			marked = append(marked, strings.SplitN(line, ":", 2)[0])
		}
	}
	if len(marked) > 0 {
		return fmt.Errorf("в файлах остались маркеры конфликта: %s", strings.Join(marked, ", "))
	}
	_, err := m.git(ctx, path, "commit", "--quiet", "--no-edit")
	return err
}
