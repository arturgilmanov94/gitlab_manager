package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mr-review/internal/db"
	"mr-review/internal/runner"
)

func synced(extra map[string]any) map[string]any {
	out := map[string]any{"summary": "Merged develop", "conflicts": []any{}, "changes": []any{}, "tests": "phpunit ok", "inputs": []any{}, "todo": []any{}, "commit_message": "", "ask": []any{}}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// baseMoves puts a commit on origin/develop, like a colleague's merge after the task was done.
func baseMoves(t *testing.T, svc *Service, file, content string) string {
	t.Helper()
	root := svc.Settings.ProjectRoot
	if err := os.WriteFile(filepath.Join(root, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, root, "add", file)
	gitT(t, root, "commit", "-q", "-m", "base: "+file)
	gitT(t, root, "push", "-q", "origin", "develop")
	return gitT(t, root, "rev-parse", "HEAD")
}

func doneTask(t *testing.T, svc *Service, tm *team) (*db.Issue, *WorkflowView) {
	t.Helper()
	tm.on(db.StageTest, says(with(tested(check("main", "passed", "none")), wants("draft", nil))))
	issue, err := svc.AddIssue("#7")
	if err != nil {
		t.Fatal(err)
	}
	start(t, svc, issue.ID, WorkflowOptions{})
	return issue, waitState(t, svc, issue.ID, db.WorkflowDone)
}

// «Актуализировать» merges the fresh base into a finished task, keeps the pushed history and updates its MR with an
// ordinary push; the review and the stand are not repeated, the changed inputs are shown.
func TestWorkflowSyncMergesBaseAndPushes(t *testing.T) {
	svc, gl, tm := newTeam(t, nil)
	gl.KeepCreated = true
	issue, v := doneTask(t, svc, tm)
	before := v.Steps[0].HeadSHA
	base := baseMoves(t, svc, "base.txt", "from a colleague\n")
	tm.on(db.StageSync, says(synced(map[string]any{"inputs": []any{
		map[string]any{"source": "описание задачи", "change": "просят ещё XLSX", "impact": "major", "recommendation": "отправить на доработку"},
		map[string]any{"source": "develop", "change": "ничего", "impact": "none", "recommendation": ""},
	}})))
	if err := svc.Actualize(issue.ID); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowDone)
	if got := tm.stages(); got != "plan implement review test sync" {
		t.Fatalf("only the sync runs: %s", got)
	}
	req := tm.call(4)
	if req.Mode != runner.ModeEdit || req.ResumeSessionID != "" || !strings.Contains(req.Prompt, "without conflicts") || !strings.Contains(req.Prompt, "Stream the rows") || strings.HasPrefix(req.Prompt, "/") {
		t.Fatalf("a fresh editing session that knows the merge and the plan, without the implementation skill:\n%s", req.Prompt)
	}
	path := svc.Worktrees.Path(v.Branch)
	head := gitT(t, path, "rev-parse", "HEAD")
	if gitT(t, path, "rev-parse", "HEAD^1") != before || gitT(t, path, "rev-parse", "HEAD^2") != base {
		t.Fatalf("a merge commit of the branch and the base, history kept")
	}
	if !strings.Contains(gitT(t, path, "log", "-1", "--format=%s"), "Merge remote-tracking branch 'origin/develop'") {
		t.Fatal(gitT(t, path, "log", "-1", "--format=%s"))
	}
	remote := strings.Fields(gitT(t, svc.Settings.ProjectRoot, "ls-remote", "origin", "refs/heads/"+v.Branch))[0]
	if remote != head || gl.CreatedMRs != 1 {
		t.Fatalf("the branch of the MR is pushed, no second MR: %s %s %d", remote, head, gl.CreatedMRs)
	}
	if v.Sync == nil || v.Sync.Status != db.StepPassed || !strings.Contains(v.Sync.Note, "конфликтов: 0") || len(v.SyncInputs) != 1 || !strings.Contains(v.SyncInputs[0].Title, "существенно") {
		t.Fatalf("%+v %+v", v.Sync, v.SyncInputs)
	}
	if v.Workflow.Stage != db.StageDone || v.stage(db.StageSync).State != "passed" || v.Done != 4 || v.Total != 4 {
		t.Fatalf("%s %+v", v.Workflow.Stage, v.Stages)
	}
	// Up to date now: a second sync merges nothing and pushes nothing.
	tm.on(db.StageSync, says(synced(nil)))
	if err := svc.Actualize(issue.ID); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowDone)
	if !strings.Contains(tm.call(5).Prompt, "already contains") || gitT(t, path, "rev-parse", "HEAD") != head || !strings.Contains(v.Sync.Note, "то же самое") {
		t.Fatalf("%s", v.Sync.Note)
	}
}

// The agent resolves the conflicts and the dashboard commits the merge; what it cannot resolve is rolled back.
func TestWorkflowSyncConflicts(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	issue, v := doneTask(t, svc, tm)
	before := v.Steps[0].HeadSHA
	path := svc.Worktrees.Path(v.Branch)
	baseMoves(t, svc, "code.txt", "the base wrote this\n")

	// Not resolved: the merge is aborted, the branch is as before, the developer decides.
	tm.on(db.StageSync, says(synced(nil)))
	if err := svc.Actualize(issue.ID); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowBlocked)
	if !strings.Contains(tm.call(4).Prompt, "`code.txt`") || !strings.Contains(v.Note, "конфликты не разрешены: code.txt") || gitT(t, path, "rev-parse", "HEAD") != before {
		t.Fatalf("%s", v.Note)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("git", "-C", path, "rev-parse", "--verify", "--quiet", "MERGE_HEAD").CombinedOutput(); strings.TrimSpace(string(out)) != "" {
		t.Fatal("the merge is still in progress")
	}
	if err := svc.SkipSync(issue.ID); err != nil {
		t.Fatal(err)
	}
	if v = waitState(t, svc, issue.ID, db.WorkflowDone); v.Workflow.Stage != db.StageDone {
		t.Fatal(v.Workflow.Stage)
	}

	// Resolved by the agent: both sides kept, the merge committed by the dashboard.
	tm.on(db.StageSync, func(_ context.Context, req runner.Request) (map[string]any, error) {
		if err := os.WriteFile(filepath.Join(req.Dir, "code.txt"), []byte("the base wrote this\nround 1\n"), 0o644); err != nil {
			return nil, err
		}
		if out, err := exec.Command("git", "-C", req.Dir, "add", "code.txt").CombinedOutput(); err != nil {
			return nil, &UserError{string(out)}
		}
		return synced(map[string]any{"conflicts": []any{map[string]any{"path": "code.txt", "resolution": "both lines"}}}), nil
	})
	if err := svc.Actualize(issue.ID); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowDone)
	if gitT(t, path, "rev-parse", "HEAD^1") != before || gitT(t, path, "show", "HEAD:code.txt") != "the base wrote this\nround 1" || gitT(t, path, "status", "--short", "--untracked-files=no") != "" {
		t.Fatal(gitT(t, path, "log", "--oneline", "-3"))
	}
	remote := strings.Fields(gitT(t, svc.Settings.ProjectRoot, "ls-remote", "origin", "refs/heads/"+v.Branch))[0]
	if !strings.Contains(v.Sync.Note, "конфликтов: 1") || remote != gitT(t, path, "rev-parse", "HEAD") {
		t.Fatalf("the resolved merge goes to the MR's branch: %s", v.Sync.Note)
	}
}

// Conflict markers marked as resolved are not committed.
func TestWorkflowSyncRefusesMarkers(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	issue, v := doneTask(t, svc, tm)
	before := v.Steps[0].HeadSHA
	baseMoves(t, svc, "code.txt", "the base wrote this\n")
	tm.on(db.StageSync, func(_ context.Context, req runner.Request) (map[string]any, error) {
		_, _ = exec.Command("git", "-C", req.Dir, "add", "code.txt").CombinedOutput()
		return synced(nil), nil
	})
	if err := svc.Actualize(issue.ID); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowBlocked)
	if !strings.Contains(v.Note, "маркеры конфликта") || gitT(t, svc.Worktrees.Path(v.Branch), "rev-parse", "HEAD") != before {
		t.Fatalf("%s", v.Note)
	}
}

// Only a finished process is synced, and only on the developer's click.
func TestWorkflowSyncOnlyWhenDone(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	tm.on(db.StagePlan, hangs)
	id := localTask(t, svc)
	start(t, svc, id, WorkflowOptions{SkipTest: true})
	waitState(t, svc, id, db.WorkflowRunning)
	if err := svc.Actualize(id); err == nil || !strings.Contains(err.Error(), "законченную") {
		t.Fatalf("%v", err)
	}
	if err := svc.RestartStage(id, db.StageSync); err == nil {
		t.Fatal("restart of the sync is the same button")
	}
}
