package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mr-review/internal/testutil"
)

// A worktree whose creation was cut short is created again: with half of the files missing it would look like a mass
// deletion and end up in a commit. A review worktree in that state can be removed.
func TestUnfinishedWorktreeIsRecreated(t *testing.T) {
	tmp := t.TempDir()
	root := testutil.GitRepo(t, filepath.Join(tmp, "project"))
	m := &Manager{Root: root, Dir: filepath.Join(tmp, "worktrees"), BaseBranch: "develop"}
	ctx, quiet := context.Background(), func(string) {}
	path, err := m.Prepare(ctx, "task-1", quiet)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := m.git(ctx, path, "ls-files")
	tracked := strings.Fields(files)
	cut := func(path string) {
		t.Helper()
		gitDir, _ := m.git(ctx, path, "rev-parse", "--absolute-git-dir")
		if err := os.WriteFile(filepath.Join(strings.TrimSpace(gitDir), "locked"), []byte("initializing"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, f := range tracked {
			_ = os.Remove(filepath.Join(path, f))
		}
	}
	cut(path)
	if m.State(ctx, path).Dirty == 0 {
		t.Fatal("the fixture must look like a deletion")
	}
	if _, err := m.Prepare(ctx, "task-1", quiet); err != nil {
		t.Fatal(err)
	}
	if st := m.State(ctx, path); st.Dirty != 0 || m.unfinished(path) {
		t.Fatalf("%+v", st)
	}

	sha := m.Head(ctx, path)
	review, err := m.PrepareDetached(ctx, "p!1", "develop", sha, quiet)
	if err != nil {
		t.Fatal(err)
	}
	cut(review)
	if removed, err := m.RemoveIf(ctx, review, nil); !removed || err != nil || m.Exists(review) {
		t.Fatalf("%v %v", removed, err)
	}
}
