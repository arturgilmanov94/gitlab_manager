package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"mr-review/internal/config"
	"mr-review/internal/db"
	"mr-review/internal/runner"
	"mr-review/internal/testutil"
)

// stageOf tells which stage a fake agent was called for.
func stageOf(req runner.Request) string {
	switch p := req.Prompt; {
	case strings.Contains(p, "Mode: PLAN"):
		return db.StagePlan
	case strings.Contains(p, "Mode: IMPLEMENT"):
		return db.StageImplement
	case strings.Contains(p, "Mode: FULL REVIEW"), strings.Contains(p, "Mode: VERIFY"):
		return db.StageReview
	case strings.Contains(p, "Mode: STAND TEST"):
		return db.StageTest
	case strings.Contains(p, "Mode: SYNC"):
		return db.StageSync
	}
	return "?"
}

// team is a fake agent for every stage; a stage's answers are taken in order, the last one repeats.
type team struct {
	mu      sync.Mutex
	calls   []runner.Request
	replies map[string][]func(ctx context.Context, req runner.Request) (map[string]any, error)
	n       atomic.Int64
}

type reply = func(ctx context.Context, req runner.Request) (map[string]any, error)

func (tm *team) on(stage string, replies ...reply) { tm.replies[stage] = replies }

func (tm *team) run(ctx context.Context, req runner.Request) (map[string]any, error) {
	stage := stageOf(req)
	tm.mu.Lock()
	tm.calls = append(tm.calls, req)
	list := tm.replies[stage]
	if len(list) == 0 {
		tm.mu.Unlock()
		return nil, fmt.Errorf("unexpected stage %s", stage)
	}
	next := list[0]
	if len(list) > 1 {
		tm.replies[stage] = list[1:]
	}
	tm.mu.Unlock()
	return next(ctx, req)
}

func (tm *team) stages() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	var out []string
	for _, c := range tm.calls {
		out = append(out, stageOf(c))
	}
	return strings.Join(out, " ")
}

func (tm *team) call(i int) runner.Request {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.calls[i]
}

func says(out map[string]any) reply {
	return func(context.Context, runner.Request) (map[string]any, error) { return out, nil }
}

func fails(message string) reply {
	return func(context.Context, runner.Request) (map[string]any, error) { return nil, errors.New(message) }
}

// hangs works until it is stopped.
func hangs(ctx context.Context, _ runner.Request) (map[string]any, error) {
	<-ctx.Done()
	return nil, runner.ErrCancelled
}

func planned() map[string]any {
	return map[string]any{"summary": "Export only CSV", "approach": "Stream the rows", "steps": []any{"one", "two"}, "files": []any{map[string]any{"path": "a.php", "change": "x"}},
		"risks": []any{}, "acceptance": []any{"the file downloads"}, "test_scenarios": []any{"download -> file"}, "assumptions": []any{"UTF-8"}, "questions": []any{}, "estimate": "S", "ask": []any{}}
}

// implemented changes a file each time, like a real round of work.
func (tm *team) implemented(extra map[string]any) reply {
	return func(_ context.Context, req runner.Request) (map[string]any, error) {
		n := tm.n.Add(1)
		if err := os.WriteFile(filepath.Join(req.Dir, "code.txt"), fmt.Appendf(nil, "round %d\n", n), 0o644); err != nil {
			return nil, err
		}
		out := map[string]any{"summary": fmt.Sprintf("Implemented, round %d", n), "tests": "phpunit ok", "todo": []any{}, "self_review": "SELF-PRAISE", "commit_message": fmt.Sprintf("work %d", n),
			"commits": []any{}, "changes": []any{}, "decisions": []any{}, "plan_changes": []any{}, "replan": "", "results": []any{}, "ask": []any{}}
		for k, v := range extra {
			out[k] = v
		}
		return out, nil
	}
}

func finding(severity, title string) map[string]any {
	return map[string]any{"severity": severity, "category": "bug", "file": "code.txt", "line": 1.0, "title": title, "description": "d", "suggestion": "", "comment": ""}
}

func reviewed(findings ...any) map[string]any {
	if findings == nil {
		findings = []any{}
	}
	return map[string]any{"summary": "Reviewed", "verdict": "approve", "reviewed_sha": "whatever the agent says", "findings": findings, "unresolved_discussions": []any{},
		"requirements": []any{map[string]any{"requirement": "the file downloads", "status": "met", "note": "code.txt:1"}}}
}

func tested(checks ...any) map[string]any {
	if checks == nil {
		checks = []any{check("main", "passed", "none")}
	}
	return map[string]any{"summary": "Tested", "version_confirmed": true, "version_evidence": "sha1 match", "checks": checks, "problems": []any{}, "deployed": []any{"code.txt"},
		"tests": "ok", "script_path": "smoke.php", "script_output": "ok", "changes": []any{}, "todo": []any{}, "commit_message": "", "ask": []any{}}
}

func check(kind, status, cause string) map[string]any {
	return map[string]any{"type": kind, "scenario": kind + " scenario", "expected": "works", "actual": status, "status": status, "cause": cause, "evidence": "log"}
}

// newTeam is a service with a stand, whose agents all succeed unless a test says otherwise.
func newTeam(t *testing.T, change func(*config.Settings)) (*Service, *testutil.FakeGitLab, *team) {
	t.Helper()
	settings, root := testutil.Settings(t)
	testutil.AddProjectSkill(t, root, "my-stand", "dev stand access")
	if change != nil {
		change(settings)
	}
	svc, gl, fr := newServiceWith(t, settings)
	tm := &team{replies: map[string][]reply{}}
	tm.on(db.StagePlan, says(planned()))
	tm.on(db.StageImplement, tm.implemented(nil))
	tm.on(db.StageReview, says(reviewed()))
	tm.on(db.StageTest, says(tested()))
	fr.Reply = tm.run
	old := retryDelays
	retryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { retryDelays = old })
	return svc, gl, tm
}

func localTask(t *testing.T, svc *Service) int64 {
	t.Helper()
	issue, err := svc.CreateLocalTask(0, "CSV export", "Only the CSV path")
	if err != nil {
		t.Fatal(err)
	}
	return issue.ID
}

func start(t *testing.T, svc *Service, issueID int64, opts WorkflowOptions) {
	t.Helper()
	if _, err := svc.StartWorkflow(issueID, opts); err != nil {
		t.Fatal(err)
	}
}

// waitState waits until the process is in a state; on a timeout it prints the history. Delayed attempts are due at once
// in the tests, so it also does what the timer does.
func waitState(t *testing.T, svc *Service, issueID int64, state string) *WorkflowView {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		v := svc.WorkflowView(issueID)
		if v != nil && v.State() == state && (state != db.WorkflowRunning || v.Run != nil && v.Run.Status == db.StatusRunning) {
			return v
		}
		if time.Now().After(deadline) {
			var log strings.Builder
			for i := len(v.Events) - 1; i >= 0; i-- {
				fmt.Fprintf(&log, "%s | %s | %s | %s\n", v.Events[i].Kind, v.Events[i].Stage, v.Events[i].Title, v.Events[i].Detail)
			}
			t.Fatalf("want %s, got %s at %s (%s)\n%s", state, v.State(), v.Workflow.Stage, v.Note, log.String())
		}
		svc.CheckWorkflows()
		time.Sleep(10 * time.Millisecond)
	}
}

func (v *WorkflowView) stage(key string) StageView {
	for _, s := range v.Stages {
		if s.Key == key {
			return s
		}
	}
	return StageView{}
}

// One start takes a GitLab task through every stage: separate sessions, the right modes, the review and the stand on
// exactly the implemented commit, and nothing written to GitLab.
func TestWorkflowRunsEveryStageByItself(t *testing.T) {
	svc, gl, tm := newTeam(t, nil)
	issue, err := svc.AddIssue("#7")
	if err != nil {
		t.Fatal(err)
	}
	tm.on(db.StageTest, func(_ context.Context, req runner.Request) (map[string]any, error) {
		_ = os.WriteFile(filepath.Join(req.Dir, "smoke.php"), []byte("<?php\n"), 0o644)
		return tested(check("main", "passed", "none"), check("edge", "blocked", "data")), nil
	})
	start(t, svc, issue.ID, WorkflowOptions{Notes: "keep the old API"})
	v := waitState(t, svc, issue.ID, db.WorkflowDone)
	if tm.stages() != "plan implement review test" {
		t.Fatalf("%s", tm.stages())
	}
	path := svc.Worktrees.Path(issue.Ref())
	for i, mode := range []runner.Mode{runner.ModeReadOnly, runner.ModeEdit, runner.ModeReadOnly, runner.ModeEdit} {
		req := tm.call(i)
		if req.Mode != mode || req.Dir != path || req.ResumeSessionID != "" {
			t.Errorf("stage %d: mode %s dir %s resume %q", i, req.Mode, req.Dir, req.ResumeSessionID)
		}
		if !strings.Contains(req.Prompt, "keep the old API") {
			t.Errorf("stage %d does not know the developer's instructions", i)
		}
		if i > 0 && !strings.Contains(req.Prompt, "Stream the rows") {
			t.Errorf("stage %d does not know the plan", i)
		}
	}
	review := tm.call(2)
	if review.Agent != "mr-review" || !strings.Contains(review.Prompt, "There is NO merge request yet") || !strings.Contains(review.Prompt, "+round 1") || strings.Contains(review.Prompt, "SELF-PRAISE") {
		t.Fatalf("the project's review agent gets the diff and not the implementer's opinion: %q\n%s", review.Agent, review.Prompt)
	}
	head := gitT(t, path, "rev-parse", "HEAD")
	for _, st := range v.Steps {
		if st.Stage != db.StagePlan && st.HeadSHA != head {
			t.Errorf("%s was about %s, the branch is on %s", st.Stage, st.HeadSHA, head)
		}
	}
	// The emulation script left the workspace and is kept as an artifact.
	if out := gitT(t, path, "status", "--short"); strings.Contains(out, "smoke.php") {
		t.Fatalf("workspace is not clean: %s", out)
	}
	if _, err := os.Stat(filepath.Join(svc.artifactsDir(v.ID, v.TestRun.ID), "files", "smoke.php")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Implemented, round 1", "✓ the file downloads", "Stream the rows", "edge scenario — не проверено (нет тестовых данных)", issue.Ref()} {
		if !strings.Contains(v.Summary, want) {
			t.Errorf("no %q in the summary:\n%s", want, v.Summary)
		}
	}
	if v.Done != 4 || v.stage(db.StageTest).State != "passed" {
		t.Fatalf("%+v", v.Stages)
	}
	if got, _ := svc.DB.GetIssue(issue.ID); got.Stage != "implemented" {
		t.Fatalf("stage %q", got.Stage)
	}
	for _, c := range gl.CallsCopy() {
		if strings.Contains(strings.ToLower(c), "create") {
			t.Fatalf("the process must not write to GitLab: %s", c)
		}
	}
	// What is left to the developer is ready: a clean branch and the text of the MR.
	p, err := svc.PushPreviewFor(v.ImplementRun.ID)
	if err != nil || !p.Ready || !strings.Contains(p.Body, "Implemented, round 1") {
		t.Fatalf("%+v %v", p, err)
	}
}

// A blocking question of the agent stops the process, the answer continues the same session and is known to every
// later stage; a restart of the dashboard in between changes nothing.
func TestWorkflowWaitsForAnswers(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	asks := planned()
	asks["ask"] = []any{map[string]any{"question": "Which separator?", "options": []any{";", ","}, "why": "the task is silent"}}
	asks["steps"] = []any{}
	finished := make(chan struct{})
	tm.on(db.StagePlan, says(asks))
	tm.replies["?"] = []reply{func(context.Context, runner.Request) (map[string]any, error) { close(finished); return planned(), nil }}
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, "waiting")
	if len(v.Questions) != 1 || v.Questions[0].Question != "Which separator?" || v.stage(db.StagePlan).State != "waiting" {
		t.Fatalf("%+v", v)
	}
	svc.Recover()
	svc.CheckWorkflows()
	if v = waitState(t, svc, id, "waiting"); v.stage(db.StagePlan).Attempts != 1 {
		t.Fatal("waiting survives a restart")
	}
	if err := svc.Answer(v.Run.ID, map[int64]string{v.Questions[0].ID: "semicolon"}); err != nil {
		t.Fatal(err)
	}
	<-finished
	v = waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan ? implement review test" || tm.call(1).ResumeSessionID == "" {
		t.Fatalf("%s", tm.stages())
	}
	for i := 2; i < 5; i++ {
		if !strings.Contains(tm.call(i).Prompt, "semicolon") {
			t.Errorf("stage %d does not know the answer", i)
		}
	}
	if len(v.Decisions) != 1 || v.Decisions[0].Title != "Which separator?" || v.Decisions[0].Detail != "semicolon" {
		t.Fatalf("%+v", v.Decisions)
	}
}

// Blocking findings return the task to the implementation with their text; the repeated review checks each of them
// and the new commits. LOW does not block and ends up in the summary.
func TestWorkflowReviewReturnsToImplementation(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageReview, says(reviewed(finding("HIGH", "Null deref"), finding("LOW", "Naming"))),
		func(_ context.Context, req runner.Request) (map[string]any, error) {
			v := svc.WorkflowView(id)
			var verified []any
			for _, f := range v.Findings {
				status := "fixed"
				if f.Severity == "LOW" {
					status = "open"
				}
				verified = append(verified, map[string]any{"finding_id": f.ID, "status": status, "note": "checked"})
			}
			return map[string]any{"summary": "Verified", "verdict": "approve", "reviewed_sha": "x", "verified": verified, "new_findings": []any{}, "unresolved_discussions": []any{},
				"requirements": []any{map[string]any{"requirement": "the file downloads", "status": "met", "note": ""}}}, nil
		})
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review implement review test" {
		t.Fatalf("%s", tm.stages())
	}
	fix, verify := tm.call(3).Prompt, tm.call(4).Prompt
	if !strings.Contains(fix, "Null deref") || !strings.Contains(fix, "The code review returned the task") || tm.call(3).ResumeSessionID == "" {
		t.Fatalf("%s", fix)
	}
	if !strings.Contains(verify, "Mode: VERIFY") || !strings.Contains(verify, "Null deref") || !strings.Contains(verify, "+round 2") {
		t.Fatalf("%s", verify)
	}
	if !strings.Contains(v.Summary, "Null deref (HIGH, ревью)") || !strings.Contains(v.Summary, "[LOW] Naming") {
		t.Fatalf("%s", v.Summary)
	}
}

// An unmet requirement blocks like a finding even when the agent approves.
func TestWorkflowUnmetRequirementBlocks(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	gap := reviewed()
	gap["requirements"] = []any{map[string]any{"requirement": "Excel too", "status": "missing", "note": "no code"}}
	tm.on(db.StageReview, says(gap), says(withVerify()))
	start(t, svc, id, WorkflowOptions{})
	waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review implement review test" || !strings.Contains(tm.call(3).Prompt, "Excel too [missing]") {
		t.Fatalf("%s", tm.stages())
	}
}

// What the review cannot confirm where it runs (tests do not start in the workspace) does not send the task back: it is
// handed to the stand, and without a stand it stays a limitation.
func TestWorkflowUnverifiedRequirement(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	open := reviewed()
	open["requirements"] = []any{map[string]any{"requirement": "phpunit passes", "status": "unverified", "note": "no vendor here"}}
	tm.on(db.StageReview, says(open))
	id := localTask(t, svc)
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review test" || !strings.Contains(tm.call(3).Prompt, "phpunit passes [unverified]") || !strings.Contains(v.Summary, "? phpunit passes") {
		t.Fatalf("%s\n%s", tm.stages(), v.Summary)
	}
	second := localTask(t, svc)
	start(t, svc, second, WorkflowOptions{SkipTest: true})
	if v = waitState(t, svc, second, db.WorkflowDone); !strings.Contains(v.Summary, "не подтверждено: phpunit passes (no vendor here)") {
		t.Fatalf("%s", v.Summary)
	}
}

// The implementation declines to change anything and the review insists: the developer is asked at once, the rest of
// the rounds is not spent.
func TestWorkflowDisagreementAsksAtOnce(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageReview, says(reviewed(finding("HIGH", "Null deref"))), says(withVerify()))
	tm.on(db.StageImplement, tm.implemented(nil), says(map[string]any{"summary": "Nothing to change"}))
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowBlocked)
	if tm.stages() != "plan implement review implement review" || v.Reason != blockLimit || !strings.Contains(v.Note, "не стал ничего менять") {
		t.Fatalf("%s %+v", tm.stages(), v.Workflow)
	}
	for _, f := range v.Findings {
		_ = svc.SetFindingStatus(f.ID, "false_positive")
	}
	if err := svc.ResumeWorkflow(id); err != nil {
		t.Fatal(err)
	}
	waitState(t, svc, id, db.WorkflowDone)
}

func withVerify() map[string]any {
	out := reviewed()
	delete(out, "findings")
	out["verified"], out["new_findings"] = []any{}, []any{}
	return out
}

// The loop of fixes is bounded: the process stops, tells why, and goes on once the developer dismissed the finding.
func TestWorkflowStopsEndlessFixing(t *testing.T) {
	svc, _, tm := newTeam(t, func(s *config.Settings) { s.WorkflowMaxRounds = 2 })
	id := localTask(t, svc)
	tm.on(db.StageReview, says(reviewed(finding("HIGH", "Null deref"))), says(withVerify())) // verify: the finding is never addressed
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowBlocked)
	if tm.stages() != "plan implement review implement review implement review" || v.Reason != blockLimit || v.Blocking != 1 {
		t.Fatalf("%s %+v", tm.stages(), v.Workflow)
	}
	for range 3 {
		svc.CheckWorkflows()
	}
	time.Sleep(50 * time.Millisecond)
	if strings.Count(tm.stages(), " ") != 6 {
		t.Fatal("a blocked process starts nothing")
	}
	for _, f := range v.Findings {
		if err := svc.SetFindingStatus(f.ID, "ignored"); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.ResumeWorkflow(id); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, id, db.WorkflowDone)
	if len(v.Decisions) != 2 || v.Decisions[0].Detail != "[HIGH] Null deref" || !strings.Contains(v.Summary, "Замечание решено не исправлять: [HIGH] Null deref") {
		t.Fatalf("dismissing a finding is the developer's decision: %+v", v.Decisions)
	}
	if !strings.HasSuffix(tm.stages(), "review test") || !strings.Contains(v.Summary, "не исправлялось по вашему решению") {
		t.Fatalf("%s\n%s", tm.stages(), v.Summary)
	}
}

// A defect on the stand goes back through the implementation and a new review; the next check knows what failed.
func TestWorkflowStandDefectGoesBack(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageReview, says(reviewed()), says(withVerify()))
	tm.on(db.StageTest, says(tested(check("main", "failed", "defect"))), says(tested()))
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review test implement review test" {
		t.Fatalf("%s", tm.stages())
	}
	if !strings.Contains(tm.call(4).Prompt, "main scenario") || !strings.Contains(tm.call(6).Prompt, "What an earlier check of this task found") {
		t.Fatal("the defect must reach the fix and the next check")
	}
	if !strings.Contains(v.Summary, "main scenario: ожидалось") {
		t.Fatalf("%s", v.Summary)
	}
}

// A stand that proved nothing is not a passed test: the process stops with the reason; the developer may retry or skip.
func TestWorkflowUnverifiedStandBlocks(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageTest, says(tested(check("main", "blocked", "access"))))
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowBlocked)
	if v.Reason != blockUnverified || !strings.Contains(v.Note, "нет доступа") || v.Summary != "" {
		t.Fatalf("%+v", v.Workflow)
	}
	if err := svc.ResumeWorkflow(id); err != nil { // access is still missing
		t.Fatal(err)
	}
	testutil.WaitFor(t, func() bool { return strings.Count(tm.stages(), "test") == 2 })
	waitState(t, svc, id, db.WorkflowBlocked)
	if err := svc.SkipTest(id); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, id, db.WorkflowDone)
	if !strings.Contains(v.Summary, "На стенде не проверялось") || v.stage(db.StageTest).State != "skipped" {
		t.Fatalf("%s", v.Summary)
	}
}

// The agent may not change the solution while testing it: such a result does not count and the code is put back.
func TestWorkflowTestMustNotChangeCode(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageTest, func(_ context.Context, req runner.Request) (map[string]any, error) {
		return tested(), os.WriteFile(filepath.Join(req.Dir, "code.txt"), []byte("made it pass\n"), 0o644)
	}, says(tested()))
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review test test" {
		t.Fatalf("%s", tm.stages())
	}
	if raw, _ := os.ReadFile(filepath.Join(svc.Worktrees.Path(v.Branch), "code.txt")); string(raw) != "round 1\n" {
		t.Fatalf("%s", raw)
	}
}

// A failed stage is tried again; after the last attempt the process stops with the error and can be continued.
func TestWorkflowRetriesThenBlocks(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageImplement, fails("API overloaded"), tm.implemented(nil))
	start(t, svc, id, WorkflowOptions{})
	waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement implement review test" || !strings.Contains(tm.call(2).Prompt, "the run was cut short") {
		t.Fatalf("%s", tm.stages())
	}
	second := localTask(t, svc)
	tm.on(db.StagePlan, fails("API overloaded"), fails("API overloaded"), fails("API overloaded"), says(planned()))
	start(t, svc, second, WorkflowOptions{})
	v := waitState(t, svc, second, db.WorkflowBlocked)
	if v.Reason != blockError || !strings.Contains(v.Note, "API overloaded") || v.stage(db.StagePlan).Attempts != 3 {
		t.Fatalf("%+v", v.Workflow)
	}
	if err := svc.ResumeWorkflow(second); err != nil {
		t.Fatal(err)
	}
	waitState(t, svc, second, db.WorkflowDone)
}

// The dashboard dies in the middle of every stage in turn: the next process continues that stage in the same agent
// session and brings the task to the end, without a stage lost or done twice.
func TestWorkflowSurvivesRestartInEveryStage(t *testing.T) {
	for _, stage := range []string{db.StagePlan, db.StageImplement, db.StageReview, db.StageTest} {
		t.Run(stage, func(t *testing.T) {
			svc, _, tm := newTeam(t, nil)
			id := localTask(t, svc)
			good := tm.replies[stage]
			tm.on(stage, append([]reply{hangs}, good...)...)
			start(t, svc, id, WorkflowOptions{})
			testutil.WaitFor(t, func() bool {
				v := svc.WorkflowView(id)
				return v.Workflow.Stage == stage && strings.HasSuffix(tm.stages(), stage) && v.Run != nil && v.Run.SessionID != ""
			})
			svc.Shutdown()
			calls := tm.stages()
			time.Sleep(30 * time.Millisecond)
			if tm.stages() != calls {
				t.Fatal("nothing is started while the dashboard stops")
			}

			next := New(svc.Settings, svc.DB, svc.GitLab, []runner.Runner{svc.Runners["claude"]})
			t.Cleanup(next.Shutdown)
			next.Recover()
			next.ResumeQueue()
			waitState(t, next, id, db.WorkflowDone)
			var want []string
			for _, s := range db.WorkflowStages {
				want = append(want, s.Key)
				if s.Key == stage {
					want = append(want, s.Key)
				}
			}
			if tm.stages() != strings.Join(want, " ") {
				t.Fatalf("%s", tm.stages())
			}
			again := tm.call(db.StageIndex(stage) + 1)
			if again.ResumeSessionID == "" || !strings.Contains(again.Prompt, "the run was cut short") {
				t.Fatalf("the stage goes on in its session: %q", again.ResumeSessionID)
			}
		})
	}
}

// A hard kill leaves runs «running» and may leave a step without its run: both are picked up.
func TestWorkflowRecoversFromKill(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	start(t, svc, id, WorkflowOptions{})
	waitState(t, svc, id, db.WorkflowDone)
	wf, _ := svc.DB.WorkflowOfIssue(id)
	// As if the process died right after opening a step for a new review.
	if err := svc.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, StaleFrom: db.StageReview, Set: map[string]any{"status": db.WorkflowRunning, "stage": db.StageReview}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DB.OpenWorkflowStep(wf.ID, db.StageReview, "next"); err != nil {
		t.Fatal(err)
	}
	tm.on(db.StageReview, says(withVerify()))
	waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review test review test" {
		t.Fatalf("%s", tm.stages())
	}
}

// An agent a crashed dashboard left behind is stopped before its stage starts again; a process that only got the same
// pid (it works elsewhere) is not touched.
func TestRecoverStopsLeftAgents(t *testing.T) {
	svc, _, _ := newTeam(t, nil)
	id := localTask(t, svc)
	alive := func(cmd *exec.Cmd) bool { return syscall.Kill(cmd.Process.Pid, 0) == nil }
	begin := func(dir string) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmd.Dir, cmd.SysProcAttr = dir, &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd
	}
	for _, own := range []bool{true, false} {
		work, elsewhere := t.TempDir(), t.TempDir()
		dir := work
		if !own {
			dir = elsewhere
		}
		cmd := begin(dir)
		runID, err := svc.DB.CreateRun(db.Run{Kind: db.KindImplement, IssueID: &id, Runner: "claude", WorkDir: work})
		if err != nil {
			t.Fatal(err)
		}
		_ = svc.DB.UpdateRun(runID, map[string]any{"status": db.StatusRunning, "agent_pid": cmd.Process.Pid})
		svc.Recover()
		time.Sleep(50 * time.Millisecond)
		if alive(cmd) == own {
			t.Fatalf("own=%v alive=%v", own, alive(cmd))
		}
		if status(svc, runID) != db.StatusFailed {
			t.Fatal(status(svc, runID))
		}
	}
}

// Repeated and simultaneous events never start a stage twice.
func TestWorkflowDuplicateEvents(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	var wg sync.WaitGroup
	var started atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.StartWorkflow(id, WorkflowOptions{}); err == nil {
				started.Add(1)
			}
		}()
	}
	wg.Wait()
	if started.Load() != 1 {
		t.Fatalf("%d processes started", started.Load())
	}
	stop := make(chan struct{})
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					wf, _ := svc.DB.WorkflowOfIssue(id)
					svc.advance(wf.ID)
					svc.CheckWorkflows()
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	waitState(t, svc, id, db.WorkflowDone)
	close(stop)
	wg.Wait()
	if tm.stages() != "plan implement review test" {
		t.Fatalf("%s", tm.stages())
	}
}

// Several tasks run at the same time, each in its own workspace; the shared stand serves one of them at a time.
func TestWorkflowsInParallelShareOneStand(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	var onStand, most atomic.Int64
	tm.on(db.StageTest, func(context.Context, runner.Request) (map[string]any, error) {
		if n := onStand.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(60 * time.Millisecond)
		onStand.Add(-1)
		return tested(), nil
	})
	var ids []int64
	for range 4 {
		ids = append(ids, localTask(t, svc))
	}
	for _, id := range ids {
		start(t, svc, id, WorkflowOptions{})
	}
	for _, id := range ids {
		waitState(t, svc, id, db.WorkflowDone)
	}
	if most.Load() != 1 || strings.Count(tm.stages(), "test") != 4 || strings.Count(tm.stages(), "implement") != 4 {
		t.Fatalf("%d on the stand at once; %s", most.Load(), tm.stages())
	}
}

// Pause stops the agent and nothing goes on by itself; resume continues the stage in its session. «Остановить» on the
// session page is the same pause. Manual work is refused while the process runs and allowed on a pause.
func TestWorkflowPauseResumeCancel(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageImplement, hangs, hangs, tm.implemented(nil))
	start(t, svc, id, WorkflowOptions{})
	testutil.WaitFor(t, func() bool { return strings.HasSuffix(tm.stages(), "implement") })
	if _, err := svc.StartPlan(id, "", "", 0, ""); err == nil || !strings.Contains(err.Error(), "ведёт процесс") {
		t.Fatalf("%v", err)
	}
	if err := svc.PauseWorkflow(id); err != nil {
		t.Fatal(err)
	}
	quiet := func(want string) {
		t.Helper()
		testutil.WaitFor(t, func() bool { active, _ := svc.DB.ActiveRunForIssue(id); return active == nil })
		svc.CheckWorkflows()
		time.Sleep(40 * time.Millisecond)
		if tm.stages() != want {
			t.Fatalf("%s", tm.stages())
		}
	}
	quiet("plan implement")
	if err := svc.ResumeWorkflow(id); err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, func() bool { return tm.stages() == "plan implement implement" })
	v := waitState(t, svc, id, db.WorkflowRunning)
	if tm.call(2).ResumeSessionID == "" || !svc.Cancel(v.Run.ID) {
		t.Fatal("continue the session, then stop it from its page")
	}
	if v = waitState(t, svc, id, db.WorkflowPaused); v.stage(db.StageImplement).State != "pending" {
		t.Fatalf("%+v", v.Stages)
	}
	quiet("plan implement implement")
	next, err := svc.Retry(v.Steps[0].RunID)
	if err != nil || next == v.Steps[0].RunID {
		t.Fatalf("%d %v", next, err)
	}
	waitState(t, svc, id, db.WorkflowDone)
	if err := svc.CancelWorkflow(id); err == nil {
		t.Fatal("a finished process is not cancelled")
	}

	second := localTask(t, svc)
	tm.on(db.StagePlan, hangs, says(planned()))
	calls := strings.Count(tm.stages(), " ")
	start(t, svc, second, WorkflowOptions{})
	testutil.WaitFor(t, func() bool { return strings.Count(tm.stages(), " ") > calls }) // the agent itself is at work
	if err := svc.CancelWorkflow(second); err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, func() bool { active, _ := svc.DB.ActiveRunForIssue(second); return active == nil })
	if v = waitState(t, svc, second, db.WorkflowCancelled); v.Run != nil {
		t.Fatalf("%+v", v.Run)
	}
	start(t, svc, second, WorkflowOptions{}) // a new process may start after it
	waitState(t, svc, second, db.WorkflowDone)
}

// The developer steps in: a new requirement, an edited plan, a changed description and remarks after the end put
// exactly the dependent results out of date.
func TestWorkflowDeveloperStepsIn(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageReview, says(reviewed()), says(withVerify()))
	start(t, svc, id, WorkflowOptions{})
	waitState(t, svc, id, db.WorkflowDone)

	if err := svc.ReworkTask(id, "add a header row"); err != nil {
		t.Fatal(err)
	}
	v := waitState(t, svc, id, db.WorkflowDone)
	if !strings.Contains(v.Summary, "Implemented, round 2") || !strings.Contains(v.Summary, "- add a header row") || !strings.Contains(v.Summary, "- Stream the rows") || strings.Contains(v.Summary, "- UTF-8") {
		t.Fatalf("the summary tells what holds now: %s", v.Summary)
	}
	if tm.stages() != "plan implement review test implement review test" || !strings.Contains(tm.call(4).Prompt, "add a header row") || !strings.Contains(tm.call(5).Prompt, "add a header row") {
		t.Fatalf("%s", tm.stages())
	}

	if err := svc.SavePlan(id, "## Шаги\n\n1. My own step"); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, id, db.WorkflowDone)
	if !strings.HasSuffix(tm.stages(), "test implement review test") || !strings.Contains(tm.call(7).Prompt, "My own step") || strings.Contains(tm.call(7).Prompt, "Stream the rows") {
		t.Fatalf("%s", tm.stages())
	}
	if v.Plan.Author != "user" || v.Plan.Version != 2 {
		t.Fatalf("%+v", v.Plan)
	}

	tm.on(db.StageReview, says(reviewed()))
	if err := svc.EditLocalTask(id, "CSV export", "CSV and Excel"); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartStage(id, db.StageReview); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, id, db.WorkflowDone)
	if !strings.HasSuffix(tm.stages(), "test plan implement review test") {
		t.Fatalf("a changed description is planned again: %s", tm.stages())
	}
	if last := tm.call(12).Prompt; !strings.Contains(last, "Mode: FULL REVIEW") {
		t.Fatal("after planning again the review reads everything")
	}
	if v.stage(db.StagePlan).State != "passed" || v.Plan.Version != 3 {
		t.Fatalf("%+v", v.Stages)
	}

	if err := svc.AddContext(id, "and TSV", db.StagePlan); err != nil {
		t.Fatal(err)
	}
	waitState(t, svc, id, db.WorkflowDone)
	if !strings.HasSuffix(tm.stages(), "test plan implement review test") || !strings.Contains(tm.call(14).Prompt, "and TSV") {
		t.Fatalf("%s", tm.stages())
	}
}

// Ticking a checklist item is not a new requirement.
func TestRequirementsHash(t *testing.T) {
	a := &db.Issue{Title: "T", Description: "- [ ] one\n- [ ] two"}
	b := &db.Issue{Title: "T", Description: "- [x] one\n- [ ]  two\n"}
	c := &db.Issue{Title: "T", Description: "- [x] one\n- [ ] three"}
	if requirementsHash(a) != requirementsHash(b) || requirementsHash(a) == requirementsHash(c) {
		t.Fatal("hash")
	}
}

// The implementation finds the plan unworkable: the task is planned again with the reason, a bounded number of times.
func TestWorkflowReplans(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageImplement, tm.implemented(map[string]any{"replan": "there is no such table"}), tm.implemented(map[string]any{"plan_changes": []any{map[string]any{"change": "Used a view", "reason": "faster"}}}))
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement plan implement review test" || !strings.Contains(tm.call(2).Prompt, "there is no such table") {
		t.Fatalf("%s", tm.stages())
	}
	if v.Plan.Version != 3 || !strings.Contains(v.Plan.Body, "Used a view. Причина: faster") {
		t.Fatalf("%+v", v.Plan)
	}
	second := localTask(t, svc)
	tm.on(db.StageImplement, tm.implemented(map[string]any{"replan": "never works"}))
	start(t, svc, second, WorkflowOptions{})
	if v = waitState(t, svc, second, db.WorkflowBlocked); v.Reason != blockReplan {
		t.Fatalf("%+v", v.Workflow)
	}
}

// No changes in the branch: nothing to review, the developer decides.
func TestWorkflowNoChanges(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageImplement, says(map[string]any{"summary": "Nothing to do"}))
	start(t, svc, id, WorkflowOptions{})
	if v := waitState(t, svc, id, db.WorkflowBlocked); v.Reason != blockNoChanges || tm.stages() != "plan implement" {
		t.Fatalf("%+v %s", v.Workflow, tm.stages())
	}
}

// Without a stand skill the stage is skipped and the summary says that nothing was tested there. A ready plan of a
// manual analysis starts the process from the implementation.
func TestWorkflowWithoutStandFromReadyPlan(t *testing.T) {
	settings, _ := testutil.Settings(t)
	svc, _, fr := newServiceWith(t, settings)
	tm := &team{replies: map[string][]reply{}}
	tm.on(db.StagePlan, says(planned()))
	tm.on(db.StageImplement, tm.implemented(nil))
	tm.on(db.StageReview, says(reviewed()))
	fr.Reply = tm.run
	id := localTask(t, svc)
	planID, err := svc.StartPlan(id, "", "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, func() bool { return status(svc, planID) == db.StatusDone })
	start(t, svc, id, WorkflowOptions{PlanRunID: planID})
	v := waitState(t, svc, id, db.WorkflowDone)
	if tm.stages() != "plan implement review" || !strings.Contains(v.Summary, "На стенде не проверялось") || v.stage(db.StagePlan).State != "passed" {
		t.Fatalf("%s %+v", tm.stages(), v.Stages)
	}
}

// GitLab does not answer: the stored task is used and the process goes on.
func TestWorkflowWithoutGitLab(t *testing.T) {
	svc, gl, _ := newTeam(t, nil)
	issue, err := svc.AddIssue("#7")
	if err != nil {
		t.Fatal(err)
	}
	delete(gl.Issues, 7) // every read fails now
	start(t, svc, issue.ID, WorkflowOptions{})
	waitState(t, svc, issue.ID, db.WorkflowDone)
}

func TestJudgeTest(t *testing.T) {
	pass := TestCheck{Type: "main", Status: "passed"}
	for name, c := range map[string]struct {
		rep  TestReport
		want string
	}{
		"nothing executed":       {TestReport{VersionConfirmed: true}, testUnverified},
		"only a smoke check":     {TestReport{VersionConfirmed: true, Checks: []TestCheck{{Type: "smoke", Status: "passed"}}}, testUnverified},
		"unknown version":        {TestReport{Checks: []TestCheck{pass}}, testUnverified},
		"main passed":            {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass}}, testPassed},
		"edge not checked":       {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass, {Type: "edge", Status: "blocked", Cause: "data"}}}, testPassed},
		"second main blocked":    {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass, {Type: "main", Status: "blocked", Cause: "access"}}}, testUnverified},
		"failed without a cause": {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass, {Type: "edge", Status: "failed", Cause: "none"}}}, testDefects},
		"failed by environment":  {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass, {Type: "smoke", Status: "failed", Cause: "environment"}}}, testPassed},
		"defect as a problem":    {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass}, Problems: []TestProblem{{Severity: "HIGH", Cause: "defect"}}}, testDefects},
		"cosmetic problem":       {TestReport{VersionConfirmed: true, Checks: []TestCheck{pass}, Problems: []TestProblem{{Severity: "LOW", Cause: "defect"}}}, testPassed},
	} {
		if got := JudgeTest(c.rep); got.Outcome != c.want {
			t.Errorf("%s: %s, want %s (%v)", name, got.Outcome, c.want, got.Why)
		}
	}
}

// By-products of the implementation stay out of the branch: what the report names and changes of tracked files are
// committed, other new files are kept with the task and named to the reviewer.
func TestWorkflowSetsByProductsAside(t *testing.T) {
	svc, _, tm := newTeam(t, nil)
	id := localTask(t, svc)
	good := tm.implemented(map[string]any{"commits": []any{map[string]any{"message": "feat: code", "paths": []any{"code.txt"}}}, "changes": []any{map[string]any{"path": "lib/", "description": "new"}}})
	tm.on(db.StageImplement, func(ctx context.Context, req runner.Request) (map[string]any, error) {
		for name, text := range map[string]string{"lib/new.txt": "wanted", "__pycache__/x.pyc": "junk", "CLAUDE.md": "changed\n"} {
			_ = os.MkdirAll(filepath.Dir(filepath.Join(req.Dir, name)), 0o755)
			_ = os.WriteFile(filepath.Join(req.Dir, name), []byte(text), 0o644)
		}
		return good(ctx, req)
	})
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	path := svc.Worktrees.Path(v.Branch)
	files := gitT(t, path, "diff", "--name-only", "origin/develop...HEAD")
	if files != "CLAUDE.md\ncode.txt\nlib/new.txt" {
		t.Fatalf("%s", files)
	}
	if raw, err := os.ReadFile(filepath.Join(svc.artifactsDir(v.ID, v.ImplementRun.ID), "files", "__pycache__", "x.pyc")); err != nil || string(raw) != "junk" {
		t.Fatalf("%s %v", raw, err)
	}
	if !strings.Contains(tm.call(2).Prompt, "__pycache__/x.pyc") {
		t.Fatal("the reviewer is told")
	}
}

// The push went through and creating the MR failed: the MR can still be created; once there is one, nothing is offered.
func TestShipAfterFailedMR(t *testing.T) {
	svc, gl, _ := newTeam(t, nil)
	id := localTask(t, svc)
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowDone)
	if _, err := svc.Push(v.ImplementRun.ID); err != nil {
		t.Fatal(err)
	}
	p, err := svc.PushPreviewFor(v.ImplementRun.ID)
	if err != nil || !p.Ready || !p.MRMissing {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := svc.PushAndDraftMR(v.ImplementRun.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	gl.Lock()
	payload := testutil.MRPayload(77, "sha")
	payload["source_branch"] = v.Branch
	gl.MRs[77] = payload
	gl.Unlock()
	if _, err := svc.AddMR("!77"); err != nil {
		t.Fatal(err)
	}
	if p, _ = svc.PushPreviewFor(v.ImplementRun.ID); p.Ready || p.MRMissing {
		t.Fatalf("%+v", p)
	}
}

func wants(mr string, extra map[string]any) map[string]any {
	d := map[string]any{"mr": mr, "target_branch": "", "title": "", "note": ""}
	for k, v := range extra {
		d[k] = v
	}
	return map[string]any{"delivery": d}
}

func with(out, extra map[string]any) map[string]any {
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// A finished task ends with a draft MR and its link; a rework adds commits to the same MR.
func TestWorkflowEndsWithDraftMR(t *testing.T) {
	svc, gl, tm := newTeam(t, nil)
	gl.KeepCreated = true
	tm.on(db.StageReview, says(reviewed()), says(withVerify()))
	tm.on(db.StageTest, says(with(tested(check("main", "passed", "none"), check("edge", "blocked", "data")), wants("draft", nil))))
	issue, err := svc.AddIssue("#7")
	if err != nil {
		t.Fatal(err)
	}
	start(t, svc, issue.ID, WorkflowOptions{})
	v := waitState(t, svc, issue.ID, db.WorkflowDone)
	link := "https://gitlab.example.com/group/sub/project/-/merge_requests/100"
	if v.MRURL != link || !strings.Contains(v.Summary, link) || gl.CreatedMRs != 1 {
		t.Fatalf("%q %d\n%s", v.MRURL, gl.CreatedMRs, v.Summary)
	}
	for _, want := range []string{"|group/sub/project#7|develop|Draft: group/sub/project#7 Task 7|Closes #7", "Implemented, round 1", "edge scenario — не проверено"} {
		if !strings.Contains(gl.CreatedMR, want) {
			t.Fatalf("no %q in %s", want, gl.CreatedMR)
		}
	}
	root := svc.Settings.ProjectRoot
	head := func() string { return strings.Fields(gitT(t, root, "ls-remote", "origin", "refs/heads/"+v.Branch))[0] }
	if head() != v.Steps[0].HeadSHA {
		t.Fatal("exactly the tested commit is pushed")
	}
	if got, _ := svc.DB.GetIssue(issue.ID); got.Stage != "review" {
		t.Fatalf("stage %q", got.Stage)
	}
	if err := svc.ReworkTask(issue.ID, "add a header"); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, issue.ID, db.WorkflowDone)
	if gl.CreatedMRs != 1 || v.MRURL != link || head() != v.Steps[0].HeadSHA || v.stage(db.StageImplement).Attempts != 2 {
		t.Fatalf("%d %q", gl.CreatedMRs, v.MRURL)
	}
}

// What the task or the developer say about the MR is followed; in doubt no MR is made and the reason is told.
func TestWorkflowWithoutMR(t *testing.T) {
	for name, c := range map[string]struct {
		delivery map[string]any
		why      string
	}{
		"not needed":     {wants("none", map[string]any{"note": "проверочная задача"}), "проверочная задача"},
		"another target": {wants("draft", map[string]any{"target_branch": "rc"}), "MR просили в rc"},
		"unknown":        {map[string]any{}, "не передали"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, gl, tm := newTeam(t, nil)
			tm.on(db.StageTest, says(with(tested(), c.delivery)))
			id := localTask(t, svc)
			start(t, svc, id, WorkflowOptions{})
			v := waitState(t, svc, id, db.WorkflowDone)
			if v.MRURL != "" || !strings.Contains(v.MRNote, c.why) || gl.CreatedMRs != 0 {
				t.Fatalf("%q %q", v.MRURL, v.MRNote)
			}
			if out := gitT(t, svc.Settings.ProjectRoot, "ls-remote", "origin", "refs/heads/"+v.Branch); out != "" {
				t.Fatalf("nothing is pushed: %s", out)
			}
		})
	}
	// A remark made while the last agent was already working is something no agent has read.
	svc, gl, tm := newTeam(t, nil)
	id := localTask(t, svc)
	tm.on(db.StageTest, func(context.Context, runner.Request) (map[string]any, error) {
		time.Sleep(1100 * time.Millisecond) // timestamps are in seconds
		return with(tested(), wants("draft", nil)), svc.AddContext(id, "MR не нужен", "")
	})
	start(t, svc, id, WorkflowOptions{})
	if v := waitState(t, svc, id, db.WorkflowDone); v.MRURL != "" || !strings.Contains(v.MRNote, "добавили уточнение") || gl.CreatedMRs != 0 {
		t.Fatalf("%q %q", v.MRURL, v.MRNote)
	}
}

// GitLab fails while the MR is being made: the attempt is repeated without a second MR; when it keeps failing the
// developer decides. A branch somebody else moved is never overwritten.
func TestWorkflowMRFailures(t *testing.T) {
	svc, gl, tm := newTeam(t, nil)
	gl.KeepCreated, gl.FailCreateMR = true, true
	tm.on(db.StageTest, says(with(tested(), wants("draft", map[string]any{"title": "My title"}))))
	id := localTask(t, svc)
	start(t, svc, id, WorkflowOptions{})
	v := waitState(t, svc, id, db.WorkflowBlocked)
	if v.Workflow.Stage != db.StageDone || !strings.Contains(v.Note, "502") || v.stage(db.StageTest).State != "passed" {
		t.Fatalf("%+v", v.Workflow)
	}
	if !strings.HasPrefix(v.Branch, "alice/task-") {
		t.Fatalf("a local task's branch on the shared origin carries the developer's name: %s", v.Branch)
	}
	gl.Lock()
	gl.FailCreateMR = false
	gl.Unlock()
	if err := svc.ResumeWorkflow(id); err != nil {
		t.Fatal(err)
	}
	v = waitState(t, svc, id, db.WorkflowDone)
	if v.MRURL == "" || gl.CreatedMRs != 1 || !strings.Contains(gl.CreatedMR, "|Draft: My title|") || strings.Contains(gl.CreatedMR, "Closes") || tm.stages() != "plan implement review test" {
		t.Fatalf("%q %d %s", v.MRURL, gl.CreatedMRs, gl.CreatedMR)
	}

	second := localTask(t, svc)
	tm.on(db.StageTest, func(_ context.Context, req runner.Request) (map[string]any, error) {
		wf, _ := svc.DB.WorkflowOfIssue(second)
		gitT(t, req.Dir, "push", "-q", "origin", "HEAD:refs/heads/"+wf.Branch)
		other := filepath.Join(t.TempDir(), "other")
		gitT(t, t.TempDir(), "clone", "-q", "-b", wf.Branch, gitT(t, req.Dir, "remote", "get-url", "origin"), other)
		gitT(t, other, "commit", "-q", "--allow-empty", "-m", "a colleague")
		gitT(t, other, "push", "-q", "origin", wf.Branch)
		gitT(t, req.Dir, "commit", "-q", "--amend", "--allow-empty", "-m", "rewritten")
		return with(tested(), wants("draft", nil)), nil
	}, says(with(tested(), wants("draft", nil))))
	start(t, svc, second, WorkflowOptions{})
	v = waitState(t, svc, second, db.WorkflowBlocked)
	if v.Reason != blockMR || !strings.Contains(v.Note, "force push процесс не делает") || gl.CreatedMRs != 1 {
		t.Fatalf("%+v", v.Workflow)
	}
	if err := svc.FinishWithoutMR(second); err != nil {
		t.Fatal(err)
	}
	if v = waitState(t, svc, second, db.WorkflowDone); v.MRURL != "" || !strings.Contains(v.MRNote, "по вашему решению") {
		t.Fatalf("%+v", v.Workflow)
	}
}

func TestTaskFromText(t *testing.T) {
	long := strings.Repeat("слово ", 40)
	for _, c := range [][3]string{{"Export", "Export", ""}, {"# Export\n\nCSV only", "Export", "CSV only"}, {"  \n", "", ""}} {
		if title, desc := TaskFromText(c[0]); title != c[1] || desc != c[2] {
			t.Errorf("%q: %q %q", c[0], title, desc)
		}
	}
	if title, desc := TaskFromText(long); len([]rune(title)) > 120 || desc != strings.TrimSpace(long) {
		t.Errorf("%q %q", title, desc)
	}
}
