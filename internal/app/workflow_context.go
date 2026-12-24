package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mr-review/internal/db"
	"mr-review/internal/prompts"
	"mr-review/internal/runner"
	"mr-review/internal/skill"
)

// What the stages of a process hand to each other, and the glue between a process and its runs.

// maxKnowledgeFiles caps the earlier plans named to the planning agent.
const maxKnowledgeFiles = 12

// workflowBrief is the context of a process for the run of one of its stages ("" for a run started by hand). It is
// built when the run starts, so answers and requirements added while it was queued are in it. Only what the stage
// needs: the reviewer does not get the implementer's opinion of the work.
func (s *Service) workflowBrief(run *db.Run) string {
	wf, _ := s.DB.WorkflowOfRun(run.ID)
	if wf == nil {
		return ""
	}
	var b strings.Builder
	section := func(title, text string) {
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&b, "### %s\n%s\n\n", title, text)
		}
	}
	issue, _ := s.DB.GetIssue(wf.IssueID)
	if issue != nil {
		section("Developer's instructions", issue.AgentNotes)
	}
	events, _ := s.DB.WorkflowEvents(wf.ID)
	var added, answers strings.Builder
	aside := ""
	for _, e := range events {
		switch {
		case e.Kind == "aside":
			aside = firstLine(e.Detail)
		case e.Kind == "context" && e.Actor == "user":
			fmt.Fprintf(&added, "- %s\n", e.Detail)
		case e.Kind == "answer":
			fmt.Fprintf(&answers, "- Q: %s\n  A: %s\n", e.Title, e.Detail)
		}
	}
	section("Requirements and remarks the developer added later (they override the description and the plan)", added.String())
	section("Questions already answered by the developer (do not ask them again)", answers.String())

	step := s.lastStep(wf.ID, wf.Stage)
	cause := wf.Cause
	if step != nil && step.Cause != "" {
		cause = step.Cause
	}
	plans, _ := s.DB.WorkflowPlans(wf.ID)
	switch wf.Stage {
	case db.StagePlan:
		if len(plans) > 0 {
			section("Why the task is planned again", firstOf(wf.CauseNote, "the developer restarted the planning"))
			section(fmt.Sprintf("Previous plan (version %d) — revise it, keep what still holds", plans[0].Version), plans[0].Body)
		}
		if issue != nil {
			section("Earlier research and plans of the project", s.knowledgeOf(issue, run.ID))
		}
	case db.StageImplement:
		if len(plans) > 0 {
			section(fmt.Sprintf("Plan (version %d) — implement it; where the code proves it wrong, adapt and report the difference in `plan_changes`", plans[0].Version), plans[0].Body)
		}
		s.fixBrief(wf, cause, section)
		section("Report", "`summary` describes the whole solution as it now stands on the branch, for someone who reads only it (it becomes the MR description): "+
			"not what this round changed and nothing about earlier runs. What this round did goes to `changes`, `decisions` and `results`.")
	case db.StageReview:
		if len(plans) > 0 {
			section(fmt.Sprintf("Plan (version %d), with the criteria of done", plans[0].Version), plans[0].Body)
		}
		section("New files the implementation left without mentioning them: NOT in the branch. Usually by-products; report a finding if the change needs one of them", aside)
		if run.Kind == db.KindReviewVerify {
			section("What the implementing agent says about the earlier findings (claims, not facts: check them)", s.fixClaims(wf.ID))
		}
	case db.StageTest:
		section("Stand", "The developer asked for this check on the stand when starting the process: using the project's stand skill is allowed. "+
			"The implementation is committed; do not change it. Put new files (the emulation script, fixtures) into the worktree: the dashboard moves them out afterwards.")
		if len(plans) > 0 {
			section(fmt.Sprintf("Plan (version %d), with the scenarios to test", plans[0].Version), plans[0].Body)
		}
		if step := s.lastStep(wf.ID, db.StageReview); step != nil {
			reviewRun, _ := s.DB.GetRun(step.RunID)
			section("Requirements the review could not confirm in its environment: check them here", requirementLines(unverified(requirementsOf(reviewRun))))
		}
		section("What an earlier check of this task found (check these again first)", s.previousDefects(wf.ID, run.ID))
	case db.StageSync:
		section("Why the inputs deserve a look", wf.CauseNote)
		if len(plans) > 0 {
			section(fmt.Sprintf("Plan (version %d) the implementation followed — what the solution relied on", plans[0].Version), plans[0].Body)
		}
		if impl := s.lastImplementation(wf.ID); impl != nil {
			section("The solution as the implementation described it", implementReportOf(impl).Summary)
		}
	}
	return strings.TrimSpace(b.String())
}

// fixBrief tells the implementation what to fix and why it was sent back.
func (s *Service) fixBrief(wf *db.Workflow, cause string, section func(title, text string)) {
	switch cause {
	case db.StageReview:
		step := s.lastStep(wf.ID, db.StageReview)
		if step == nil {
			return
		}
		var picked []prompts.CheckedFinding
		for _, f := range s.openFindings(step.RunID) {
			picked = append(picked, prompts.CheckedFinding{ID: f.ID, Severity: f.Severity, Category: f.Category, File: f.File, Line: f.Line, Title: f.Title, Description: f.Description, Suggestion: f.Suggestion})
		}
		if len(picked) > 0 {
			raw, _ := json.MarshalIndent(picked, "", "  ")
			section("The code review returned the task. Findings (JSON). First verify each against the code; fix the confirmed ones — CRITICAL/HIGH/MEDIUM are required, LOW/INFO when the fix is small — "+
				"and answer every one in `results`", string(raw))
		}
		reviewRun, _ := s.DB.GetRun(step.RunID)
		section("Requirements the review found unmet", requirementLines(unmet(requirementsOf(reviewRun))))
	case db.StageTest:
		if step := s.lastStep(wf.ID, db.StageTest); step != nil {
			section("The check on the stand found defects: find the cause of each and fix it", s.testFailures(step.RunID))
		}
	case "rework":
		section("The developer returned the task for rework", wf.CauseNote)
	case "plan":
		section("Note", "The developer edited the plan after the implementation had started: bring the code in line with it.")
	}
}

func requirementLines(list []Requirement) string {
	var b strings.Builder
	for _, r := range list {
		fmt.Fprintf(&b, "- %s [%s]: %s\n", r.Requirement, r.Status, r.Note)
	}
	return b.String()
}

func (s *Service) testFailures(runID int64) string {
	run, _ := s.DB.GetRun(runID)
	rep := TestReportOf(run)
	var b strings.Builder
	for _, c := range rep.Checks {
		if c.Status != "passed" {
			fmt.Fprintf(&b, "- [%s, %s] %s\n  expected: %s\n  actual: %s\n  evidence: %s\n", c.Status, firstOf(c.Cause, "none"), c.Scenario, c.Expected, c.Actual, c.Evidence)
		}
	}
	for _, p := range rep.Problems {
		fmt.Fprintf(&b, "- [%s, %s] %s: %s\n", p.Severity, p.Cause, p.Title, p.Description)
	}
	return b.String()
}

// previousDefects is what the previous finished stand run of the process did not pass.
func (s *Service) previousDefects(workflowID, runID int64) string {
	steps, _ := s.DB.WorkflowSteps(workflowID)
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Stage == db.StageTest && steps[i].RunID != 0 && steps[i].RunID != runID && (steps[i].Status == db.StepReturned || steps[i].Status == db.StepFailed) {
			return s.testFailures(steps[i].RunID)
		}
	}
	return ""
}

// fixClaims are the implementation's answers to the findings of the last review.
func (s *Service) fixClaims(workflowID int64) string {
	step := s.lastStep(workflowID, db.StageImplement)
	if step == nil {
		return ""
	}
	run, _ := s.DB.GetRun(step.RunID)
	var b strings.Builder
	for _, r := range implementReportOf(run).Results {
		fmt.Fprintf(&b, "- finding %d: %s — %s\n", r.FindingID, r.Status, r.Note)
	}
	return b.String()
}

// knowledgeOf names what the project already knows about the task: exported plans and research files that mention its
// number, and results of the analyses started by hand. The agent reads the files itself.
func (s *Service) knowledgeOf(issue *db.Issue, runID int64) string {
	var b strings.Builder
	dir := s.PlansDir()
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		number, found := strconv.FormatInt(issue.IID, 10), 0
		for _, e := range entries {
			if !issue.Local() && strings.Contains(e.Name(), number) && found < maxKnowledgeFiles {
				found++
				fmt.Fprintf(&b, "- %s (about this task)\n", filepath.Join(dir, e.Name()))
			}
		}
		fmt.Fprintf(&b, "- %s holds plans and research of other tasks: look by file name for ones that concern the same functionality\n", dir)
	}
	runs, _ := s.DB.ListRunsForIssue(issue.ID)
	for _, r := range runs {
		if r.ID != runID && r.Kind == db.KindPlan && r.Status == db.StatusDone && r.WorkflowStepID == nil {
			fmt.Fprintf(&b, "- an earlier analysis of this task (check it against the code):\n%s\n", taskPlanOf(&r.Run).body())
			break
		}
	}
	return b.String()
}

// prepareTaskReview sets up the review of a task branch: the project's review skill, read-only in the task's
// worktree, with the diff taken from git. It returns the findings of the base review.
func (s *Service) prepareTaskReview(ctx context.Context, run *db.Run, req *runner.Request, sk *skill.Skill, logln func(string)) ([]db.Finding, error) {
	issue, _ := s.DB.GetIssue(derefID(run.IssueID))
	if issue == nil {
		return nil, fmt.Errorf("issue disappeared")
	}
	_ = s.DB.AddRunEvent(run.ID, "workspace", "worktree", run.Branch)
	path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}
	if head := s.Worktrees.Head(ctx, path); head != run.HeadSHA {
		return nil, fmt.Errorf("ветка %s сейчас на %s, а ревью начато для %s", run.Branch, shortSHA(head), shortSHA(run.HeadSHA))
	}
	req.Dir, req.Mode, req.ProtectDirs = path, runner.ModeReadOnly, protectDirs(s.Settings.ProjectRoot, path)
	req.SessionName = fmt.Sprintf("review #%d run %d", issue.IID, run.ID)
	pi := s.promptIssue(issue)
	pi.Brief = s.workflowBrief(run)
	branch := prompts.TaskBranch{Name: run.Branch, Base: s.Settings.BaseBranch, HeadSHA: run.HeadSHA, Context: &prompts.MRContext{Worktree: path, Local: true}}
	files, diff, err := s.Worktrees.BranchDiff(ctx, path)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		branch.Context.Files = append(branch.Context.Files, prompts.FileChange{Path: f.Path, Change: f.Status})
	}
	if max := s.Settings.PrefetchMaxDiffChars; max > 0 && len(diff) <= max {
		branch.Context.Diff = strings.TrimSpace(diff)
	} else {
		branch.Context.DiffTruncated = true
	}
	if run.Kind != db.KindReviewVerify || run.BaseRunID == nil {
		req.Prompt, req.Schema = prompts.TaskReview(pi, branch, sk), prompts.TaskReviewSchema
		return nil, nil
	}
	base, _ := s.DB.GetRun(*run.BaseRunID)
	if base == nil {
		return nil, fmt.Errorf("the review to compare with is gone")
	}
	all, _ := s.DB.ListFindings(base.ID)
	var previous []db.Finding
	for _, f := range all {
		if f.Status == "open" || rejected(f.Status) {
			previous = append(previous, f)
		}
		if rejected(f.Status) {
			branch.Rejected = append(branch.Rejected, prompts.RejectedFinding{Status: f.Status, Severity: f.Severity, File: f.File, Line: f.Line, Title: f.Title})
		}
	}
	req.Prompt, req.Schema = prompts.TaskVerify(pi, branch, sk, base.HeadSHA, toPrev(previous)), prompts.TaskVerifySchema
	// The reviewer's own session, while it is cached: it knows the change and has not seen the implementer's.
	if base.SessionID != "" && base.Runner == run.Runner && base.WorkDir == path && s.sessionWarm(base.SessionID) && base.ContextPct() < resumeContextFull {
		req.ResumeSessionID, req.Agent = base.SessionID, ""
		logln(fmt.Sprintf("continuing the review session of run #%d", base.ID))
	}
	return previous, nil
}

// storeFixResults puts the implementation's answers on the findings it was given.
func (s *Service) storeFixResults(run *db.Run, rep implementReport) {
	allowed := map[int64]bool{}
	for _, id := range run.SelectionOf().Findings {
		allowed[id] = true
	}
	for _, r := range rep.Results {
		// A finding the developer dismissed while the agent was working stays dismissed.
		if f, _ := s.DB.GetFinding(r.FindingID); f == nil || f.Status != "open" {
			continue
		}
		if allowed[r.FindingID] && (r.Status == "fixed" || r.Status == "not_confirmed") {
			_ = s.DB.SetFindingCheck(r.FindingID, r.Status, r.Note, run.ID)
		}
	}
}

func selectionJSON(sel db.Selection) string {
	raw, _ := json.Marshal(sel)
	return string(raw)
}

// noteAnswers keeps the developer's answers in the history of the process; answering resumes a paused one.
func (s *Service) noteAnswers(run *db.Run, questions []db.Question, answers map[int64]string) {
	wf, _ := s.DB.WorkflowOfRun(run.ID)
	if wf == nil || !wf.Open() {
		return
	}
	t := db.Transition{WorkflowID: wf.ID}
	for _, q := range questions {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "answer", Actor: "user", Stage: wf.Stage, Title: q.Question, Detail: strings.TrimSpace(answers[q.ID]), RunID: &run.ID})
	}
	if wf.Status == db.WorkflowPaused {
		t.Set = freshStart(nil)
	}
	_ = s.DB.ApplyTransition(t)
}

// stopStage pauses the process whose current stage is runID: the developer pressed «Остановить» on the run itself.
func (s *Service) stopStage(issueID, runID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if _, run := s.openStep(wf.ID); wf.Status != db.WorkflowRunning || run == nil || run.ID != runID {
			return userErr("запуск #%d — не текущий этап процесса", runID)
		}
		return s.interrupt(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"status": db.WorkflowPaused, "note": "", "next_at": ""},
			Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: wf.Stage, Title: "Этап остановлен, процесс приостановлен", RunID: &runID}}}, "остановлено вами")
	})
}

// retryStage is «Повторить» on a run of a process: the process goes on, or the stage starts again.
func (s *Service) retryStage(run *db.Run) (int64, error) {
	wf, _ := s.DB.WorkflowOfRun(run.ID)
	newest, _ := s.DB.WorkflowOfIssue(*run.IssueID)
	if wf == nil || newest == nil || newest.ID != wf.ID {
		return 0, userErr("это запуск прошлого процесса: запустите новый в карточке задачи")
	}
	stage := ""
	steps, _ := s.DB.WorkflowSteps(wf.ID)
	for _, st := range steps {
		if st.RunID == run.ID {
			stage = st.Stage
		}
	}
	var err error
	switch {
	case wf.Status == db.WorkflowRunning:
		return 0, userErr("процесс уже идёт сам, этап «%s»", db.WorkflowStageLabel(wf.Stage))
	case wf.Open() && stage == wf.Stage:
		err = s.ResumeWorkflow(wf.IssueID)
	default:
		err = s.RestartStage(wf.IssueID, stage)
	}
	if err != nil {
		return 0, err
	}
	if _, next := s.openStep(wf.ID); next != nil {
		return next.ID, nil
	}
	if wf, _ = s.DB.GetWorkflow(wf.ID); wf != nil && wf.Note != "" {
		return 0, userErr("%s", wf.Note)
	}
	return run.ID, nil
}

// notifyWorkflow tells about the end or a stop of a process: "done" or "blocked".
func (s *Service) notifyWorkflow(issueID int64, event, detail string) {
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil || !s.telegram.Enabled() {
		return
	}
	head := "✓ Задача готова"
	switch event {
	case "blocked":
		head = "⚠ Процесс по задаче остановлен, нужно ваше решение"
	case "synced":
		head = "↻ Задача актуализирована"
	}
	text := head + fmt.Sprintf(": #%d", issue.IID)
	if !s.Settings.TelegramNoTitles {
		text += " «" + issue.Title + "»"
	}
	if detail != "" {
		text += "\n" + firstLine(detail)
	}
	text += fmt.Sprintf("\n%s/issue/%d", s.DashboardURL(), issue.ID)
	key := fmt.Sprintf("workflow %d %s %s %s", issueID, event, detail, db.Now())
	go func() {
		if _, err := s.telegram.Notify(key, text); err != nil {
			fmt.Printf("telegram: %v\n", err)
		}
	}()
}

// noteFindingStatus keeps the developer's decision about a finding of a process in its history.
func (s *Service) noteFindingStatus(findingID int64, status string) {
	f, _ := s.DB.GetFinding(findingID)
	if f == nil {
		return
	}
	wf, _ := s.DB.WorkflowOfRun(f.RunID)
	title := map[string]string{"ignored": "Замечание решено не исправлять", "false_positive": "Замечание признано ложным", "resolved": "Замечание отмечено решённым", "open": "Замечание снова открыто"}[status]
	if wf == nil || title == "" {
		return
	}
	_ = s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Events: []db.WorkflowEvent{{Kind: "decision", Actor: "user", Stage: db.StageReview, Title: title, Detail: fmt.Sprintf("[%s] %s", f.Severity, f.Title), RunID: &f.RunID}}})
}
