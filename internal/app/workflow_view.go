package app

import (
	"context"
	"fmt"
	"strings"

	"mr-review/internal/db"
)

// What the pages show about a process, and its summary: both are put together from the stored results, no agent is
// asked to retell them.

// StageView is one stage of a process for the UI.
type StageView struct {
	Key, Label string
	State      string // pending | running | waiting | passed | returned | failed | stale | skipped
	Note       string
	Attempts   int
	Run        *db.Run // run of the newest attempt
}

// WorkflowView is everything the task card shows about a process.
type WorkflowView struct {
	*db.Workflow
	Stages       []StageView
	Done, Total  int
	Run          *db.Run // the run working now
	Waiting      bool    // that run waits for answers
	Questions    []db.Question
	Plan         *db.WorkflowPlan
	Plans        []db.WorkflowPlan
	Events       []db.WorkflowEvent // newest first
	Decisions    []db.WorkflowEvent // the developer's: answers, requirements, choices; oldest first
	Steps        []db.WorkflowStep  // newest first
	Findings     []db.Finding
	Blocking     int
	Requirements []Requirement
	ReviewRun    *db.Run
	Test         *TestReport
	TestVerdict  TestVerdict
	TestRun      *db.Run
	ImplementRun *db.Run // newest finished implementation: its workspace is pushed
	Commits      int
	Sync         *db.WorkflowStep   // newest attempt of «Актуализировать» (nil = never)
	SyncInputs   []db.WorkflowEvent // what the newest finished sync found changed in the inputs
}

// State is the one word the UI colours the process by.
func (v *WorkflowView) State() string {
	if v.Status == db.WorkflowRunning && v.Waiting {
		return "waiting"
	}
	return v.Status
}

func stageState(step *db.WorkflowStep, run *db.Run, waiting bool) string {
	switch step.Status {
	case db.StepOpen:
		if waiting {
			return "waiting"
		}
		return "running"
	case db.StepInterrupted:
		return "pending"
	}
	return step.Status
}

// WorkflowView returns the newest process of a task for its page (nil = the task has none).
func (s *Service) WorkflowView(issueID int64) *WorkflowView {
	if v := s.forIssue(issueID); v != s {
		return v.WorkflowView(issueID)
	}
	wf, _ := s.DB.WorkflowOfIssue(issueID)
	if wf == nil {
		return nil
	}
	v := &WorkflowView{Workflow: wf, Total: len(db.WorkflowStages)}
	steps, _ := s.DB.WorkflowSteps(wf.ID)
	runs := map[int64]*db.Run{}
	runOf := func(id int64) *db.Run {
		if id == 0 {
			return nil
		}
		if runs[id] == nil {
			runs[id], _ = s.DB.GetRun(id)
		}
		return runs[id]
	}
	if n := len(steps); n > 0 && steps[n-1].Status == db.StepOpen {
		if v.Run = runOf(steps[n-1].RunID); v.Run != nil && v.Run.Status == db.StatusWaiting {
			v.Waiting = true
			v.Questions, _ = s.DB.PendingQuestions(v.Run.ID)
		}
	}
	latest := map[string]*db.WorkflowStep{}
	attempts := map[string]int{}
	for i := range steps {
		latest[steps[i].Stage] = &steps[i]
		attempts[steps[i].Stage]++
	}
	plans, _ := s.DB.WorkflowPlans(wf.ID)
	for _, st := range db.WorkflowStages {
		view := StageView{Key: st.Key, Label: st.Label, State: "pending", Attempts: attempts[st.Key]}
		if step := latest[st.Key]; step != nil {
			view.Run, view.Note = runOf(step.RunID), step.Note
			view.State = stageState(step, view.Run, v.Waiting)
		} else if st.Key == db.StagePlan && len(plans) > 0 {
			view.State, view.Note = "passed", plans[len(plans)-1].Reason // started with a ready plan
		}
		if st.Key == db.StageTest && wf.SkipTest && view.State != "passed" {
			view.State, view.Note = "skipped", "без проверки на стенде"
		}
		if view.State == "passed" || view.State == "skipped" && wf.Status == db.WorkflowDone {
			v.Done++
		}
		v.Stages = append(v.Stages, view)
	}
	// The sync is not one of the stages the process goes through: it shows up once the developer started it.
	if step := latest[db.StageSync]; step != nil {
		view := StageView{Key: db.StageSync, Label: db.WorkflowStageLabel(db.StageSync), Attempts: attempts[db.StageSync], Note: step.Note}
		view.Run = runOf(step.RunID)
		view.State = stageState(step, view.Run, v.Waiting)
		v.Stages, v.Sync = append(v.Stages, view), step
	}
	if len(plans) > 0 {
		v.Plan, v.Plans = &plans[0], plans
	}
	events, _ := s.DB.WorkflowEvents(wf.ID)
	for i := len(events) - 1; i >= 0; i-- {
		v.Events = append(v.Events, events[i])
	}
	for _, e := range events {
		if e.Actor == "user" && e.Kind != "control" {
			v.Decisions = append(v.Decisions, e)
		}
		if e.Kind == "inputs" && v.Sync != nil && e.RunID != nil && *e.RunID == v.Sync.RunID {
			v.SyncInputs = append(v.SyncInputs, e)
		}
	}
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		v.Steps = append(v.Steps, st)
		run := runOf(st.RunID)
		if run == nil || run.Status != db.StatusDone {
			continue
		}
		switch {
		case st.Stage == db.StageReview && v.ReviewRun == nil:
			v.ReviewRun = run
			v.Findings, _ = s.DB.ListFindings(run.ID)
			v.Blocking = len(BlockingFindings(v.Findings))
			v.Requirements = requirementsOf(run)
		case st.Stage == db.StageTest && v.TestRun == nil:
			rep := TestReportOf(run)
			v.TestRun, v.Test, v.TestVerdict = run, &rep, JudgeTest(rep)
		case st.Stage == db.StageImplement && v.ImplementRun == nil:
			v.ImplementRun = run
		}
	}
	return v
}

// WorkflowBadge is the process of a task in a list.
type WorkflowBadge struct {
	db.Workflow
	State string // running | waiting | paused | blocked | done | cancelled
	Label string // stage
	Step  int    // number of the stage, 1-based
	Total int
	RunID int64
	Kind  string
}

// WorkflowBadges returns the newest process of every task, by task id.
func (s *Service) WorkflowBadges() map[int64]WorkflowBadge {
	list, _ := s.DB.LatestWorkflows()
	out := map[int64]WorkflowBadge{}
	for issueID, wf := range list {
		b := WorkflowBadge{Workflow: wf, State: wf.Status, Label: db.WorkflowStageLabel(wf.Stage), Total: len(db.WorkflowStages)}
		b.Step = min(db.StageIndex(wf.Stage)+1, b.Total)
		if wf.Open() {
			if _, run := s.openStep(wf.ID); run != nil {
				b.RunID, b.Kind = run.ID, run.Kind
				if run.Status == db.StatusWaiting && wf.Status == db.WorkflowRunning {
					b.State = "waiting"
				}
			}
		}
		out[issueID] = b
	}
	return out
}

// developerDecisions are the answers, requirements and choices of the developer, one line each.
func developerDecisions(events []db.WorkflowEvent) []string {
	var out []string
	for _, e := range events {
		switch {
		case e.Kind == "answer":
			out = append(out, e.Title+" — "+e.Detail)
		case e.Kind == "context":
			out = append(out, strings.Join(strings.Fields(e.Detail), " "))
		default:
			text := e.Title
			if e.Detail != "" {
				text += ": " + firstLine(e.Detail)
			}
			out = append(out, text)
		}
	}
	return out
}

// standingDecisions are the agents' decisions that still hold: the current approach and what was decided after the
// developer last changed the requirements or the plan — earlier ones may contradict the change. events: newest first.
func standingDecisions(events []db.WorkflowEvent) []string {
	approach := ""
	var out []string
	told := map[string]bool{} // every round of the implementation reports its decisions again
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		switch {
		case e.Actor == "user" && (e.Kind == "context" || e.Kind == "plan"):
			out, told = nil, map[string]bool{}
		case e.Kind != "decision" || e.Actor != "agent":
		case e.Stage == db.StagePlan && e.Title == approachTitle:
			approach = firstLine(e.Detail)
		case !told[e.Detail]:
			told[e.Detail] = true
			out = append(out, strings.Join(strings.Fields(e.Detail), " "))
		}
	}
	if approach != "" {
		out = append([]string{approach}, out...)
	}
	return out
}

// workflowSummary is the final report of a process.
func (s *Service) workflowSummary(ctx context.Context, wf *db.Workflow) string {
	v := s.WorkflowView(wf.IssueID)
	if v == nil {
		return ""
	}
	var b strings.Builder
	section := func(title, text string) {
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&b, "## %s\n\n%s\n\n", title, text)
		}
	}
	lines := func(items []string) string {
		if len(items) == 0 {
			return ""
		}
		return "- " + strings.Join(items, "\n- ")
	}
	var limits []string
	if v.ImplementRun != nil {
		rep := implementReportOf(v.ImplementRun)
		section("Что сделано", rep.Summary)
		limits = append(limits, rep.Todo...)
	}
	var reqs []string
	for _, r := range v.Requirements {
		mark := "✓"
		if r.Unverified() {
			mark = "?"
			if wf.SkipTest {
				limits = append(limits, "не подтверждено: "+r.Requirement+" ("+r.Note+")")
			}
		} else if !r.Met() {
			mark = "✕"
		}
		reqs = append(reqs, mark+" "+r.Requirement)
	}
	section("Требования", lines(reqs))
	section("Ваши решения", lines(developerDecisions(v.Decisions)))
	section("Решения агента", lines(standingDecisions(v.Events)))

	var fixed []string
	reviews, tests := 0, 0
	seen := map[string]bool{}
	for i := len(v.Steps) - 1; i >= 0; i-- {
		st := v.Steps[i]
		run, _ := s.DB.GetRun(st.RunID)
		if run == nil || run.Status != db.StatusDone {
			continue
		}
		switch st.Stage {
		case db.StageReview:
			reviews++
			findings, _ := s.DB.ListFindings(run.ID)
			for _, f := range findings {
				if f.Status == "fixed" && !seen[f.File+f.Title] {
					seen[f.File+f.Title] = true
					fixed = append(fixed, fmt.Sprintf("%s (%s, ревью)", f.Title, f.Severity))
				}
			}
		case db.StageTest:
			tests++
			if st.Status == db.StepReturned {
				fixed = append(fixed, JudgeTest(TestReportOf(run)).Why...)
			}
		}
	}
	section("Найдено и исправлено", lines(fixed))
	if v.ReviewRun != nil {
		open := s.openFindings(v.ReviewRun.ID)
		section("Code review", fmt.Sprintf("Проходов: %d, блокирующих замечаний нет, необязательных осталось: %d.", reviews, len(open)))
		for _, f := range open {
			limits = append(limits, fmt.Sprintf("[%s] %s", f.Severity, f.Title))
		}
		for _, f := range v.Findings {
			if rejected(f.Status) {
				limits = append(limits, fmt.Sprintf("[%s] %s — не исправлялось по вашему решению", f.Severity, f.Title))
			}
		}
	}
	if wf.SkipTest {
		section("Стенд", "На стенде не проверялось: этап пропущен.")
		limits = append(limits, "работа решения на стенде не подтверждена")
	} else if v.Test != nil {
		passed := 0
		for _, c := range v.Test.Checks {
			if c.Status == "passed" {
				passed++
			}
		}
		section("Стенд", fmt.Sprintf("Проходов: %d. В последнем выполнено успешно %d из %d проверок.", tests, passed, len(v.Test.Checks)))
		limits = append(limits, v.TestVerdict.Limits...)
		limits = append(limits, v.Test.Todo...)
	}
	section("Ограничения и риски", lines(limits))
	links := []string{"ветка `" + wf.Branch + "`"}
	if wf.MRURL != "" {
		links = append([]string{"draft MR: " + wf.MRURL}, links...)
	}
	for _, c := range s.Worktrees.CommitLog(ctx, s.Worktrees.Path(wf.Branch)) {
		links = append(links, "`"+shortSHA(c.SHA)+"` "+c.Subject)
	}
	mrs, _ := s.DB.IssueLinks(wf.IssueID)
	for _, m := range mrs {
		if m.WebURL == wf.MRURL {
			continue
		}
		links = append(links, fmt.Sprintf("MR [!%d](%s) (%s)", m.IID, m.WebURL, m.State))
	}
	section("Код", lines(links))
	return strings.TrimSpace(b.String())
}
