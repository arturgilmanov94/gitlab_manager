package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"mr-review/internal/db"
	"mr-review/internal/worktree"
)

// The process of a task (docs/WORKFLOW.md): plan → implement → review → stand → summary. The work of a stage is an
// ordinary run; this file decides what runs next. `advance` compares the stored state with the runs and does the next
// step; it is safe to call at any time, any number of times.

const (
	maxReplans        = 2                // returns to the planning asked by the implementation
	maxInterruptions  = 5                // interrupted attempts of a stage in a row before the process stops
	workflowTick      = 15 * time.Second // how often running processes are re-checked without an event
	unreachableDelay  = 5 * time.Minute  // pause before the next attempt when GitLab did not answer
	resumeContextFull = 80               // percent of the context window after which a session is not continued
)

// retryDelays are the pauses before a failed stage is started again; after the last one the process stops. Tests shorten them.
var retryDelays = []time.Duration{time.Minute, 5 * time.Minute}

// approachTitle names the event with the approach a plan chose.
const approachTitle = "Выбран подход"

// Reasons a process is blocked for.
const (
	blockLimit      = "limit"      // too many returns to the implementation
	blockReplan     = "replan"     // too many returns to the planning
	blockError      = "error"      // the stage failed repeatedly or cannot start
	blockNoChanges  = "no_changes" // the implementation changed nothing
	blockMR         = "mr"         // everything passed, but the MR could not be made
	blockUnverified = "unverified" // the stand could not confirm anything
)

// WorkflowOptions are the developer's choices at the start of a process.
type WorkflowOptions struct {
	Agent     string // runner selector ("" = default)
	Notes     string // «Указания агенту»; "" keeps the stored ones
	Branch    string // "" = the task's branch
	SkipTest  bool   // do not check on the stand
	PlanRunID int64  // start from the implementation with the plan of this finished run (0 = plan first)
}

// errWait postpones the start of a stage: something the process does not control has to end first.
type errWait struct{ note string }

func (e errWait) Error() string { return e.note }

// errMove sends the process to another stage instead of starting this one.
type errMove struct{ stage, cause, note string }

func (e errMove) Error() string { return e.note }

// lockWorkflow serialises everything that changes one process.
func (s *Service) lockWorkflow(id int64) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flows == nil {
		s.flows = map[int64]*sync.Mutex{}
	}
	if s.flows[id] == nil {
		s.flows[id] = &sync.Mutex{}
	}
	return s.flows[id]
}

func (s *Service) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

// ---------------------------------------------------------------------------------- start and developer's actions

// StartWorkflow starts the process of a task. One unfinished process per task: a second start is refused.
func (s *Service) StartWorkflow(issueID int64, opts WorkflowOptions) (*db.Workflow, error) {
	if v := s.forIssue(issueID); v != s {
		return v.StartWorkflow(issueID, opts)
	}
	if _, err := s.requireRoot(); err != nil {
		return nil, err
	}
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil {
		return nil, userErr("задача #%d не найдена", issueID)
	}
	if active, _ := s.DB.ActiveRunForIssue(issueID); active != nil {
		return nil, userErr("по задаче сейчас идёт запуск #%d: дождитесь его или остановите", active.ID)
	}
	r, model, err := s.pickRunner(opts.Agent)
	if err != nil {
		return nil, err
	}
	branch := firstOf(strings.TrimSpace(opts.Branch), s.newTaskBranch(issue))
	if err := validBranch(branch); err != nil {
		return nil, err
	}
	if err := s.branchFree(branch); err != nil {
		return nil, err
	}
	if notes := strings.TrimSpace(opts.Notes); notes != "" && notes != issue.AgentNotes {
		if err := s.SetIssueNotes(issueID, notes); err != nil {
			return nil, err
		}
	}
	wf := db.Workflow{IssueID: issueID, Status: db.WorkflowRunning, Stage: db.StagePlan, Cause: "start", Branch: branch, SkipTest: opts.SkipTest,
		Agent: db.Run{Runner: r.Name(), RequestedModel: model}.AgentSelector(), RequirementsHash: requirementsHash(issue)}
	events := []db.WorkflowEvent{{Kind: "control", Actor: "user", Title: "Процесс запущен", Detail: "агент " + wf.Agent + ", ветка " + branch}}
	var plan *db.WorkflowPlan
	if opts.PlanRunID > 0 {
		run, _ := s.DB.GetRun(opts.PlanRunID)
		if run == nil || run.Kind != db.KindPlan || run.Status != db.StatusDone || derefID(run.IssueID) != issueID || !taskPlanOf(run).Usable() {
			return nil, userErr("запуск #%d — не готовый план этой задачи", opts.PlanRunID)
		}
		plan = &db.WorkflowPlan{Body: taskPlanOf(run).body(), Author: "agent", Reason: fmt.Sprintf("план из запуска #%d", run.ID), RunID: &run.ID}
		wf.Stage = db.StageImplement
		events = append(events, db.WorkflowEvent{Kind: "plan", Actor: "user", Stage: db.StagePlan, Title: fmt.Sprintf("Взят готовый план из запуска #%d", run.ID), RunID: &run.ID})
	}
	if !wf.SkipTest && !s.HasStand() {
		wf.SkipTest = true
		events = append(events, db.WorkflowEvent{Kind: "control", Actor: "system", Stage: db.StageTest, Title: "Проверка на стенде пропускается: в проекте нет skill стенда"})
	}
	created, err := s.DB.CreateWorkflow(wf, plan, events...)
	if errors.Is(err, db.ErrWorkflowOpen) {
		return nil, userErr("у задачи уже есть незавершённый процесс: продолжите или отмените его")
	}
	if err != nil {
		return nil, err
	}
	s.advance(created.ID)
	return s.DB.GetWorkflow(created.ID)
}

// HasStand reports whether the project explains how to reach a stand.
func (s *Service) HasStand() bool {
	return s.StandSkill() != nil || s.SkillFor(db.KindStandTest) != nil
}

func validBranch(branch string) error {
	if branch == "" || strings.ContainsAny(branch, " \t~^:?*[\\") || strings.HasPrefix(branch, "-") {
		return userErr("invalid branch name %q", branch)
	}
	return nil
}

var checkbox = regexp.MustCompile(`(?m)^(\s*[-*+]\s+)\[[ xX]\]`)

// requirementsHash identifies the title and description of a task; ticking a checklist item does not change it.
func requirementsHash(issue *db.Issue) string {
	text := checkbox.ReplaceAllString(issue.Description, "$1[]")
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(issue.Title+"\n"+text), " ")))
	return hex.EncodeToString(sum[:8])
}

// change runs a developer's action on the newest process of a task under its lock and then moves the process on.
func (s *Service) change(issueID int64, fn func(s *Service, wf *db.Workflow) error) error {
	v := s.forIssue(issueID)
	wf, err := v.DB.WorkflowOfIssue(issueID)
	if err != nil {
		return err
	}
	if wf == nil {
		return userErr("процесс по задаче ещё не запускался")
	}
	lock := v.lockWorkflow(wf.ID)
	lock.Lock()
	if wf, err = v.DB.GetWorkflow(wf.ID); err == nil && wf == nil {
		err = userErr("процесс удалён")
	}
	if err == nil {
		err = fn(v, wf)
	}
	lock.Unlock()
	if err != nil {
		return err
	}
	v.advance(wf.ID)
	return nil
}

// openStep is the step the process works on now, with its run (both nil when there is none).
func (s *Service) openStep(workflowID int64) (*db.WorkflowStep, *db.Run) {
	steps, _ := s.DB.WorkflowSteps(workflowID)
	if len(steps) == 0 || steps[len(steps)-1].Status != db.StepOpen {
		return nil, nil
	}
	step := &steps[len(steps)-1]
	if step.RunID == 0 {
		return step, nil
	}
	run, _ := s.DB.GetRun(step.RunID)
	return step, run
}

// interrupt applies t, closing the open step (if any) as interrupted, and then stops its run. The order matters: the
// end of the run finds its step closed and changes nothing.
func (s *Service) interrupt(t db.Transition, note string) error {
	step, run := s.openStep(t.WorkflowID)
	if step != nil {
		t.StepID, t.StepStatus, t.StepNote = step.ID, db.StepInterrupted, note
	}
	if err := s.DB.ApplyTransition(t); err != nil {
		return err
	}
	if run != nil && run.Active() {
		s.cancelRun(run.ID)
	}
	return nil
}

// PauseWorkflow stops the process: the working agent is stopped with its session kept. A stage that only waits for
// answers has no agent to stop and keeps waiting.
func (s *Service) PauseWorkflow(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		return s.pause(wf, "Процесс приостановлен")
	})
}

func (s *Service) pause(wf *db.Workflow, title string) error {
	if wf.Status != db.WorkflowRunning {
		return userErr("процесс сейчас не выполняется")
	}
	t := db.Transition{WorkflowID: wf.ID, Set: map[string]any{"status": db.WorkflowPaused, "note": "", "next_at": ""},
		Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: wf.Stage, Title: title}}}
	if _, run := s.openStep(wf.ID); run != nil && s.waitsForAnswers(run) {
		return s.DB.ApplyTransition(t)
	}
	return s.interrupt(t, "остановлено вами")
}

func (s *Service) waitsForAnswers(run *db.Run) bool {
	if run.Status != db.StatusWaiting {
		return false
	}
	pending, _ := s.DB.PendingQuestions(run.ID)
	return len(pending) > 0
}

// freshStart are the columns every developer's action resets: the limits count from the last time they stepped in.
func freshStart(set map[string]any) map[string]any {
	out := map[string]any{"status": db.WorkflowRunning, "rounds": 0, "replans": 0, "failures": 0, "next_at": "", "reason": "", "note": "", "finished_at": ""}
	for k, v := range set {
		out[k] = v
	}
	return out
}

// ResumeWorkflow continues a paused or blocked process. After the limit of returns it looks at the findings again:
// when the developer has dismissed the blocking ones, the review counts as passed.
func (s *Service) ResumeWorkflow(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if wf.Status == db.WorkflowRunning {
			return nil // a second click
		}
		if !wf.Open() {
			return userErr("процесс завершён: отправьте задачу на доработку или запустите этап заново")
		}
		t := db.Transition{WorkflowID: wf.ID, Set: freshStart(nil), Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: wf.Stage, Title: "Процесс продолжен"}}}
		if wf.Stage == db.StageImplement && wf.Cause == db.StageReview {
			if step := s.lastStep(wf.ID, db.StageReview); step != nil && step.Status == db.StepReturned {
				if findings, gaps := s.openReviewItems(step.RunID); len(findings) == 0 && len(gaps) == 0 {
					t.PassStepID = step.ID
					t.Set["stage"], t.Set["cause"], t.Set["cause_note"] = nextStage(wf, db.StageReview), "next", ""
					t.Events = append(t.Events, db.WorkflowEvent{Kind: "decision", Actor: "user", Stage: db.StageReview, Title: "Блокирующие замечания сняты разработчиком, ревью принято"})
				}
			}
		}
		return s.DB.ApplyTransition(t)
	})
}

// CancelWorkflow ends the process without a result. The branch, the workspace and the history stay.
func (s *Service) CancelWorkflow(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if !wf.Open() {
			return userErr("процесс уже завершён")
		}
		return s.interrupt(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"status": db.WorkflowCancelled, "note": "", "reason": "", "next_at": "", "finished_at": db.Now()},
			Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: wf.Stage, Title: "Процесс отменён"}}}, "отменено вами")
	})
}

// redirect sends the process to a stage by the developer's decision: the results of that stage and the later ones go
// out of date, the working agent is stopped. A finished process is reopened; a paused one stays paused when keepPaused.
func (s *Service) redirect(wf *db.Workflow, stage, cause, note string, keepPaused bool, plan *db.WorkflowPlan, events ...db.WorkflowEvent) error {
	set := freshStart(map[string]any{"stage": stage, "cause": cause, "cause_note": note, "summary": ""})
	if keepPaused && wf.Status == db.WorkflowPaused {
		set["status"] = db.WorkflowPaused
	}
	if db.StageIndex(stage) <= db.StageIndex(db.StagePlan) || cause == "restart" {
		if step := s.lastStep(wf.ID, db.StageReview); step != nil {
			set["review_from"] = step.ID // the next review reads everything again
		}
	}
	return s.interrupt(db.Transition{WorkflowID: wf.ID, StaleFrom: stage, Set: set, Plan: plan, Events: events}, "остановлено: "+note)
}

// RestartStage starts a stage again from scratch; everything after it goes out of date.
func (s *Service) RestartStage(issueID int64, stage string) error {
	if stage == db.StageSync {
		return s.Actualize(issueID)
	}
	if i := db.StageIndex(stage); i < 0 || stage == db.StageDone {
		return userErr("неизвестный этап %q", stage)
	}
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if wf.Status == db.WorkflowCancelled {
			return userErr("процесс отменён: запустите новый")
		}
		if db.StageIndex(stage) > db.StageIndex(db.StagePlan) {
			if plans, _ := s.DB.WorkflowPlans(wf.ID); len(plans) == 0 {
				return userErr("плана ещё нет: сначала этап «Планирование»")
			}
		}
		if stage == db.StageTest {
			if !s.HasStand() {
				return userErr("в проекте нет skill стенда: проверять негде")
			}
			if err := s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"skip_test": false}}); err != nil {
				return err
			}
		}
		title := "Этап «" + db.WorkflowStageLabel(stage) + "» запущен заново"
		return s.redirect(wf, stage, "restart", title, false, nil, db.WorkflowEvent{Kind: "control", Actor: "user", Stage: stage, Title: title})
	})
}

// ReworkTask sends the task back to the implementation with the developer's remarks (also after the process is done).
func (s *Service) ReworkTask(issueID int64, note string) error {
	if note = strings.TrimSpace(note); note == "" {
		return userErr("напишите, что доработать")
	}
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if wf.Status == db.WorkflowCancelled {
			return userErr("процесс отменён: запустите новый")
		}
		if plans, _ := s.DB.WorkflowPlans(wf.ID); len(plans) == 0 {
			return userErr("плана ещё нет: добавьте требование, планирование его учтёт")
		}
		return s.redirect(wf, db.StageImplement, "rework", note, false, nil, db.WorkflowEvent{Kind: "context", Actor: "user", Stage: db.StageImplement, Title: "Отправлено на доработку", Detail: note})
	})
}

// AddContext adds information or a requirement of the developer. from is the stage to go back to so that it is taken
// into account ("" = the next agents just get it).
func (s *Service) AddContext(issueID int64, text, from string) error {
	if text = strings.TrimSpace(text); text == "" {
		return userErr("напишите, что учесть")
	}
	if len([]rune(text)) > maxAgentNotesChars {
		return userErr("слишком длинный текст: до %d символов", maxAgentNotesChars)
	}
	if from != "" && from != db.StagePlan && from != db.StageImplement {
		return userErr("вернуться можно к планированию или реализации")
	}
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if wf.Status == db.WorkflowCancelled {
			return userErr("процесс отменён: запустите новый")
		}
		event := db.WorkflowEvent{Kind: "context", Actor: "user", Stage: wf.Stage, Title: "Добавлено требование", Detail: text}
		if from == db.StageImplement {
			if plans, _ := s.DB.WorkflowPlans(wf.ID); len(plans) == 0 {
				from = db.StagePlan
			}
		}
		if from == "" || (from == db.StagePlan && wf.Stage == db.StagePlan && !s.stageStarted(wf.ID)) {
			return s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Events: []db.WorkflowEvent{event}})
		}
		return s.redirect(wf, from, "context", text, true, nil, event)
	})
}

func (s *Service) stageStarted(workflowID int64) bool {
	step, _ := s.openStep(workflowID)
	return step != nil
}

// SavePlan stores the developer's version of the plan; what was implemented by the old one goes out of date.
func (s *Service) SavePlan(issueID int64, body string) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return userErr("план пустой")
	}
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		plans, _ := s.DB.WorkflowPlans(wf.ID)
		if len(plans) == 0 {
			return userErr("плана ещё нет")
		}
		if strings.TrimSpace(plans[0].Body) == body {
			return userErr("план не изменился")
		}
		if wf.Status == db.WorkflowCancelled {
			return userErr("процесс отменён: запустите новый")
		}
		if wf.Stage == db.StagePlan {
			return userErr("план сейчас пересматривает агент: дождитесь его или добавьте требование")
		}
		return s.redirect(wf, db.StageImplement, "plan", "план изменён разработчиком", true, &db.WorkflowPlan{Body: body + "\n", Author: "user", Reason: "правка разработчика"},
			db.WorkflowEvent{Kind: "plan", Actor: "user", Stage: db.StagePlan, Title: "План изменён разработчиком"})
	})
}

// SkipTest accepts the task without the check on the stand; the summary says so.
func (s *Service) SkipTest(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if !wf.Open() {
			return userErr("процесс уже завершён")
		}
		event := db.WorkflowEvent{Kind: "decision", Actor: "user", Stage: db.StageTest, Title: "Проверка на стенде пропущена по решению разработчика"}
		if wf.Stage != db.StageTest {
			return s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"skip_test": true}, Events: []db.WorkflowEvent{event}})
		}
		return s.interrupt(db.Transition{WorkflowID: wf.ID, Set: freshStart(map[string]any{"skip_test": true, "stage": db.StageDone, "cause": "next"}), Events: []db.WorkflowEvent{event}}, "пропущено вами")
	})
}

// workflowRuns refuses manual work on a task while its process is running: two hands in one workspace.
func (s *Service) workflowRuns(issueID int64) error {
	if wf, _ := s.DB.WorkflowOfIssue(issueID); wf != nil && wf.Status == db.WorkflowRunning {
		return userErr("задачу ведёт процесс, сейчас этап «%s»: приостановите его, чтобы работать вручную", db.WorkflowStageLabel(wf.Stage))
	}
	return nil
}

// ---------------------------------------------------------------------------------- moving on

// RunWorkflows re-checks the running processes until ctx is done: it continues them after a restart, starts delayed
// attempts and picks up whatever an event was missed for.
func (s *Service) RunWorkflows(ctx context.Context) {
	ticker := time.NewTicker(workflowTick)
	defer ticker.Stop()
	for {
		s.CheckWorkflows()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CheckWorkflows moves on every running process that is not being worked on right now, each in the background: a slow
// fetch of one must not hold the others.
func (s *Service) CheckWorkflows() {
	list, _ := s.DB.RunningWorkflows()
	for _, wf := range list {
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return
		}
		s.wg.Add(1)
		s.mu.Unlock()
		go func(wf db.Workflow) {
			defer s.wg.Done()
			v := s.forIssue(wf.IssueID)
			if lock := v.lockWorkflow(wf.ID); lock.TryLock() {
				defer lock.Unlock()
				v.advanceLocked(wf.ID)
			}
		}(wf)
	}
}

// workflowAfterRun moves the task's process on when any run of the task stops.
func (s *Service) workflowAfterRun(runID int64) {
	run, _ := s.DB.GetRun(runID)
	if run == nil || run.Active() {
		return
	}
	if run.Kind == db.KindStandTest {
		defer s.CheckWorkflows() // the stand is free: whoever waits for it need not wait for the timer
	}
	if run.IssueID == nil {
		return
	}
	if wf, _ := s.DB.WorkflowOfIssue(*run.IssueID); wf != nil && wf.Status == db.WorkflowRunning {
		s.advance(wf.ID)
	}
}

func (s *Service) advance(id int64) {
	lock := s.lockWorkflow(id)
	lock.Lock()
	defer lock.Unlock()
	s.advanceLocked(id)
}

func (s *Service) advanceLocked(id int64) {
	defer func() {
		if wf, _ := s.DB.GetWorkflow(id); wf != nil {
			s.UpdateIssueStage(wf.IssueID)
		}
	}()
	// A pass makes one change; a chain of changes without an agent in between is short, the bound only guards against a bug.
	for range 10 {
		if s.isStopping() {
			return
		}
		wf, _ := s.DB.GetWorkflow(id)
		if wf == nil || wf.Status != db.WorkflowRunning {
			return
		}
		again, err := s.advanceOnce(wf)
		if err != nil && !errors.Is(err, db.ErrStepClosed) {
			fmt.Printf("%s workflow #%d: %v\n", time.Now().Format("2006-01-02 15:04:05"), id, err)
			return
		}
		if !again {
			return
		}
	}
}

// advanceOnce does at most one change; true = look again.
func (s *Service) advanceOnce(wf *db.Workflow) (bool, error) {
	step, run := s.openStep(wf.ID)
	switch {
	case step != nil && run == nil: // stopped between the step and its run
		return true, s.DB.DropEmptyStep(step.ID)
	case step != nil && run.Active():
		return false, nil
	case step != nil && run.Status == db.StatusDone:
		return true, s.finishStep(wf, step, run)
	case step != nil:
		return true, s.stepFailed(wf, step, run)
	case !wf.Due(time.Now()):
		return false, nil
	case wf.Stage == db.StageDone:
		return s.finishWorkflow(wf)
	}
	return s.startStage(wf)
}

// waitFor notes what a running process waits for (written once, so that open pages do not reload for nothing).
func (s *Service) waitFor(wf *db.Workflow, note string) error {
	if wf.Note == note {
		return nil
	}
	return s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"note": note}})
}

func (s *Service) startStage(wf *db.Workflow) (bool, error) {
	last := s.lastStep(wf.ID, wf.Stage)
	if last != nil && last.Status == db.StepFailed && strings.Contains(last.Note, worktree.ErrUnreachable.Error()) && (s.CheckGitLab() != "" || s.GitOffline() != "") {
		return false, s.waitFor(wf, "жду, когда GitLab станет доступен")
	}
	issue := s.refreshQuietly(wf.IssueID)
	if issue == nil {
		return false, nil
	}
	if hash := requirementsHash(issue); hash != wf.RequirementsHash {
		t := db.Transition{WorkflowID: wf.ID, Set: map[string]any{"requirements_hash": hash},
			Events: []db.WorkflowEvent{{Kind: "context", Actor: "system", Stage: wf.Stage, Title: "Описание задачи изменилось"}}}
		if wf.Stage == db.StageSync { // the sync only reports it: the agent compares, the developer decides
			t.Set["cause_note"] = "описание задачи изменилось после реализации"
		} else if wf.Stage != db.StagePlan {
			s.moveSet(wf, &t, db.StagePlan, "requirements", "описание задачи изменилось после планирования")
		}
		return true, s.DB.ApplyTransition(t)
	}
	if wf.Stage == db.StageTest {
		s.standMu.Lock() // «is the stand free» and taking it are one step
		defer s.standMu.Unlock()
	}
	run, err := s.stageRun(wf, issue)
	var id int64
	if err == nil {
		var step *db.WorkflowStep
		if step, err = s.DB.OpenWorkflowStep(wf.ID, wf.Stage, wf.Cause); err != nil {
			return false, err
		}
		run.WorkflowStepID = &step.ID
		if id, err = s.createRun(run); err != nil {
			_ = s.DB.DropEmptyStep(step.ID)
		}
	}
	var wait errWait
	var move errMove
	var active *db.ActiveRunError
	var user *UserError
	switch {
	case err == nil:
		err = s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"note": "", "next_at": ""},
			Events: []db.WorkflowEvent{{Kind: "transition", Actor: "system", Stage: wf.Stage, Title: "Этап «" + db.WorkflowStageLabel(wf.Stage) + "» запущен", Detail: wf.CauseNote, RunID: &id}}})
		s.launch(id)
		return false, err
	case errors.As(err, &wait):
		return false, s.waitFor(wf, wait.note)
	case errors.As(err, &active):
		return false, s.waitFor(wf, fmt.Sprintf("жду окончания запуска #%d", active.ID))
	case errors.As(err, &move):
		t := db.Transition{WorkflowID: wf.ID}
		s.moveSet(wf, &t, move.stage, move.cause, move.note)
		return true, s.DB.ApplyTransition(t)
	case errors.As(err, &user):
		reason := blockError
		if errors.Is(err, errNoChanges) {
			reason = blockNoChanges
		}
		return false, s.block(wf, db.Transition{}, reason, user.Msg)
	}
	return true, s.retryLater(wf, db.Transition{}, err.Error())
}

// refreshQuietly re-reads the task from GitLab; when GitLab does not answer the stored copy is used.
func (s *Service) refreshQuietly(issueID int64) *db.Issue {
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil || issue.Local() || s.CheckGitLab() != "" {
		return issue
	}
	if fresh, err := s.RefreshIssue(issueID); err == nil && fresh != nil {
		return fresh
	}
	return issue
}

// lastStep is the newest attempt of a stage (nil = none).
func (s *Service) lastStep(workflowID int64, stage string) *db.WorkflowStep {
	steps, _ := s.DB.WorkflowSteps(workflowID)
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Stage == stage {
			return &steps[i]
		}
	}
	return nil
}

// errNoChanges marks a branch without anything to review.
var errNoChanges = &UserError{"в ветке нет изменений относительно базовой: агент ничего не поменял. Уточните задачу и продолжите или отмените процесс"}

// stageRun builds the run of the current stage. Errors: errWait (not yet), errMove (another stage first), UserError
// (the developer has to act), anything else is worth another try.
func (s *Service) stageRun(wf *db.Workflow, issue *db.Issue) (db.Run, error) {
	if err := s.branchFree(wf.Branch); err != nil {
		return db.Run{}, err
	}
	r, model, err := s.pickRunner(wf.Agent)
	if err != nil {
		return db.Run{}, err
	}
	if active, _ := s.DB.ActiveRunForIssue(issue.ID); active != nil {
		return db.Run{}, &db.ActiveRunError{ID: active.ID}
	}
	run := db.Run{IssueID: &issue.ID, Runner: r.Name(), RequestedModel: model, Branch: wf.Branch, WorkDir: s.Worktrees.Path(wf.Branch)}
	switch wf.Stage {
	case db.StagePlan:
		run.Kind = db.KindPlan
	case db.StageSync:
		run.Kind, run.Mode = db.KindImplement, modeSync
	case db.StageImplement:
		run.Kind = db.KindImplement
		if step := s.lastStep(wf.ID, db.StageReview); wf.Cause == db.StageReview && step != nil {
			ids := []int64{}
			for _, f := range s.openFindings(step.RunID) {
				ids = append(ids, f.ID)
			}
			run.Mode, run.SelectionJSON = "fix", selectionJSON(db.Selection{Findings: ids})
		} else if wf.Cause == db.StageTest || wf.Cause == "rework" {
			run.Mode = "fix"
		}
	case db.StageReview, db.StageTest:
		ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
		defer cancel()
		head, err := s.committedHead(ctx, wf, "")
		if err != nil {
			return run, err
		}
		run.HeadSHA = head
		if wf.Stage == db.StageTest {
			if !s.HasStand() {
				return run, userErr("в проекте нет skill стенда: добавьте его или пропустите этап")
			}
			if step := s.lastStep(wf.ID, db.StageReview); step == nil || step.Status != db.StepPassed || step.HeadSHA != head {
				return run, errMove{db.StageReview, "next", "код изменился после ревью"}
			}
			if busy := s.DB.ActiveStandRun(s.ProjectID, issue.ID); busy != 0 {
				return run, errWait{fmt.Sprintf("стенд занят проверкой #%d, жду", busy)}
			}
			run.Kind = db.KindStandTest
			break
		}
		run.Kind = db.KindReviewFull
		steps, _ := s.DB.WorkflowSteps(wf.ID)
		for i := len(steps) - 1; i >= 0; i-- {
			st := steps[i]
			if st.Stage != db.StageReview || st.ID <= wf.ReviewFrom || st.HeadSHA == "" || st.RunID == 0 {
				continue
			}
			if s.Worktrees.IsAncestor(ctx, run.WorkDir, st.HeadSHA) {
				run.Kind, run.BaseRunID = db.KindReviewVerify, &st.RunID
			}
			break
		}
	}
	run.SkillIdentifier = skillID(s.SkillFor(run.Kind))
	if run.Mode == modeSync {
		run.SkillIdentifier = "" // a session of its own, without the implementation skill
		return run, nil
	}
	if prev := s.sessionToContinue(wf, run); prev != nil {
		run.ContinueRunID = &prev.ID
	}
	return run, nil
}

func (s *Service) openFindings(runID int64) []db.Finding {
	all, _ := s.DB.ListFindings(runID)
	var out []db.Finding
	for _, f := range all {
		if f.Status == "open" {
			out = append(out, f)
		}
	}
	return out
}

// openReviewItems are what still blocks after a review: findings and requirements.
func (s *Service) openReviewItems(runID int64) ([]db.Finding, []Requirement) {
	run, _ := s.DB.GetRun(runID)
	return BlockingFindings(s.openFindings(runID)), unmet(requirementsOf(run))
}

// sessionToContinue picks the agent session the stage goes on in: its own attempt that was cut short, or — while the
// session is still cached — the plan being revised and the implementation being fixed. nil = a new session.
func (s *Service) sessionToContinue(wf *db.Workflow, run db.Run) *db.Run {
	step := s.lastStep(wf.ID, wf.Stage)
	if step == nil || step.RunID == 0 || wf.Cause == "restart" && step.Status != db.StepFailed && step.Status != db.StepInterrupted {
		return nil
	}
	prev, _ := s.DB.GetRun(step.RunID)
	if prev == nil || prev.SessionID == "" || prev.AgentSelector() != run.AgentSelector() || prev.Kind != run.Kind || prev.ContextPct() >= resumeContextFull ||
		(prev.WorkDir != "" && prev.WorkDir != run.WorkDir) || s.sessionUser(prev.SessionID) != 0 {
		return nil
	}
	switch step.Status {
	case db.StepFailed, db.StepInterrupted:
		if wf.Cause == "restart" && step.Cause != "restart" || wf.Failures > 1 || prev.Status == db.StatusDone {
			return nil // asked for a clean start, continuing did not help, or the result was there and did not count
		}
		return prev
	}
	if (wf.Stage == db.StagePlan || wf.Stage == db.StageImplement) && s.sessionWarm(prev.SessionID) {
		return prev
	}
	return nil
}

// committedHead makes sure the task's worktree exists and everything in it is committed, and returns its head.
func (s *Service) committedHead(ctx context.Context, wf *db.Workflow, message string) (string, error) {
	path := s.Worktrees.Path(wf.Branch)
	if !s.Worktrees.Exists(path) {
		var err error
		if path, err = s.Worktrees.Prepare(ctx, wf.Branch, func(string) {}); err != nil {
			return "", err
		}
	}
	st := s.Worktrees.State(ctx, path)
	if st.Dirty > 0 {
		if message == "" {
			message = s.commitMessage(wf)
		}
		if _, err := s.Worktrees.Commit(ctx, path, message); err != nil {
			return "", userErr("не удалось закоммитить изменения агента: %v", err)
		}
		st = s.Worktrees.State(ctx, path)
	}
	if st.Ahead == 0 {
		return "", errNoChanges
	}
	return s.Worktrees.Head(ctx, path), nil
}

func (s *Service) commitMessage(wf *db.Workflow) string {
	if step := s.lastStep(wf.ID, db.StageImplement); step != nil && step.RunID != 0 {
		run, _ := s.DB.GetRun(step.RunID)
		if m := strings.TrimSpace(implementReportOf(run).CommitMessage); m != "" {
			return m
		}
	}
	if issue, _ := s.DB.GetIssue(wf.IssueID); issue != nil {
		return issue.Ref() + " " + issue.Title
	}
	return wf.Branch
}

// ---------------------------------------------------------------------------------- the end of a stage

// nextStage is the stage after a passed one.
func nextStage(wf *db.Workflow, stage string) string {
	switch stage {
	case db.StagePlan:
		return db.StageImplement
	case db.StageImplement:
		return db.StageReview
	case db.StageReview:
		if !wf.SkipTest {
			return db.StageTest
		}
	}
	return db.StageDone
}

// moveSet adds the change of stage to t; going back puts the results from that stage on out of date.
func (s *Service) moveSet(wf *db.Workflow, t *db.Transition, stage, cause, note string) {
	if t.Set == nil {
		t.Set = map[string]any{}
	}
	t.WorkflowID = wf.ID
	t.Set["stage"], t.Set["cause"], t.Set["cause_note"], t.Set["failures"], t.Set["next_at"], t.Set["note"] = stage, cause, note, 0, "", ""
	if db.StageIndex(stage) <= db.StageIndex(wf.Stage) {
		t.StaleFrom = stage
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "transition", Actor: "system", Stage: stage, Title: "Возврат на этап «" + db.WorkflowStageLabel(stage) + "»", Detail: note})
	}
	if stage == db.StagePlan {
		if step := s.lastStep(wf.ID, db.StageReview); step != nil {
			t.Set["review_from"] = step.ID
		}
	}
}

// block stops the process until the developer decides; t may already close the step.
func (s *Service) block(wf *db.Workflow, t db.Transition, reason, note string) error {
	t.WorkflowID = wf.ID
	if t.Set == nil {
		t.Set = map[string]any{}
	}
	t.Set["status"], t.Set["reason"], t.Set["note"], t.Set["next_at"] = db.WorkflowBlocked, reason, note, ""
	t.Events = append(t.Events, db.WorkflowEvent{Kind: "error", Actor: "system", Stage: wf.Stage, Title: "Процесс остановлен: нужно ваше решение", Detail: note})
	if err := s.DB.ApplyTransition(t); err != nil {
		return err
	}
	s.notifyWorkflow(wf.IssueID, "blocked", note)
	return nil
}

// retryLater plans another attempt of the stage, or blocks after the last one.
func (s *Service) retryLater(wf *db.Workflow, t db.Transition, message string) error {
	failures := wf.Failures + 1
	if t.Set == nil {
		t.Set = map[string]any{}
	}
	t.WorkflowID, t.Set["failures"] = wf.ID, failures
	message = firstLine(message)
	if failures > len(retryDelays) {
		return s.block(wf, t, blockError, "этап не удался "+fmt.Sprint(failures)+" раз подряд: "+message)
	}
	delay := retryDelays[failures-1]
	t.Set["next_at"] = time.Now().UTC().Add(delay).Format(time.RFC3339)
	t.Set["note"] = "попытка не удалась, следующая через " + delay.String()
	t.Events = append(t.Events, db.WorkflowEvent{Kind: "error", Actor: "system", Stage: wf.Stage, Title: "Попытка не удалась, будет ещё одна", Detail: message})
	return s.DB.ApplyTransition(t)
}

// stepFailed handles a run that ended without a result. An interruption (restart, stop of the dashboard) starts the
// stage again at once and costs no attempt; an unreachable GitLab is waited for.
func (s *Service) stepFailed(wf *db.Workflow, step *db.WorkflowStep, run *db.Run) error {
	t := db.Transition{WorkflowID: wf.ID, StepID: step.ID, StepStatus: db.StepFailed, StepNote: firstOf(run.Error, run.Status)}
	if run.Status == db.StatusCancelled || strings.HasPrefix(run.Error, interruptedPrefix) {
		t.StepStatus = db.StepInterrupted
		steps, _ := s.DB.WorkflowSteps(wf.ID)
		n := 1
		for i := len(steps) - 2; i >= 0 && steps[i].Stage == step.Stage && steps[i].Status == db.StepInterrupted; i-- {
			n++
		}
		if n >= maxInterruptions {
			return s.block(wf, t, blockError, fmt.Sprintf("этап прерван %d раз подряд", n))
		}
		t.Events = []db.WorkflowEvent{{Kind: "error", Actor: "system", Stage: step.Stage, Title: "Этап прерван, запускается снова", Detail: firstLine(run.Error), RunID: &run.ID}}
		return s.DB.ApplyTransition(t)
	}
	if strings.Contains(run.Error, worktree.ErrUnreachable.Error()) {
		t.Set = map[string]any{"next_at": time.Now().UTC().Add(unreachableDelay).Format(time.RFC3339), "note": "GitLab недоступен, этап начнётся, когда он ответит"}
		t.Events = []db.WorkflowEvent{{Kind: "error", Actor: "system", Stage: step.Stage, Title: "GitLab недоступен, этап отложен", Detail: firstLine(run.Error), RunID: &run.ID}}
		return s.DB.ApplyTransition(t)
	}
	return s.retryLater(wf, t, run.Error)
}

// finishStep judges the result of a finished run and moves the process.
func (s *Service) finishStep(wf *db.Workflow, step *db.WorkflowStep, run *db.Run) error {
	t := db.Transition{WorkflowID: wf.ID, StepID: step.ID, StepStatus: db.StepPassed, StepHead: run.HeadSHA}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	switch step.Stage {
	case db.StagePlan:
		return s.finishPlan(wf, t, run)
	case db.StageImplement:
		return s.finishImplement(ctx, wf, t, run)
	case db.StageReview:
		return s.finishReview(ctx, wf, t, run)
	case db.StageTest:
		return s.finishTest(ctx, wf, t, run)
	case db.StageSync:
		return s.finishSync(ctx, wf, t, run)
	}
	return fmt.Errorf("unknown stage %q", step.Stage)
}

// failStep treats a formally finished run as a failed attempt.
func (s *Service) failStep(wf *db.Workflow, t db.Transition, why string) error {
	t.StepStatus, t.StepNote = db.StepFailed, why
	return s.retryLater(wf, t, why)
}

func (s *Service) pass(wf *db.Workflow, t db.Transition, note string) error {
	stage := wf.Stage
	t.StepNote = note
	s.moveSet(wf, &t, nextStage(wf, stage), "next", "")
	t.Events = append([]db.WorkflowEvent{{Kind: "transition", Actor: "system", Stage: stage, Title: "Этап «" + db.WorkflowStageLabel(stage) + "» пройден", Detail: note}}, t.Events...)
	return s.DB.ApplyTransition(t)
}

func (s *Service) finishPlan(wf *db.Workflow, t db.Transition, run *db.Run) error {
	plan := taskPlanOf(run)
	if !plan.Usable() {
		return s.failStep(wf, t, "агент вернул план без сути или шагов")
	}
	reason := "первый план"
	if plans, _ := s.DB.WorkflowPlans(wf.ID); len(plans) > 0 {
		reason = firstOf(wf.CauseNote, "перепланирование")
	}
	t.Plan = &db.WorkflowPlan{Body: plan.body(), Author: "agent", Reason: reason, RunID: &run.ID}
	if plan.Approach != "" {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "decision", Actor: "agent", Stage: db.StagePlan, Title: approachTitle, Detail: plan.Approach, RunID: &run.ID})
	}
	for _, a := range plan.Assumptions {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "decision", Actor: "agent", Stage: db.StagePlan, Title: "Допущение", Detail: a, RunID: &run.ID})
	}
	return s.pass(wf, t, fmt.Sprintf("шагов: %d, критериев готовности: %d", len(plan.Steps), len(plan.Acceptance)))
}

func (s *Service) finishImplement(ctx context.Context, wf *db.Workflow, t db.Transition, run *db.Run) error {
	rep := implementReportOf(run)
	for _, d := range rep.Decisions {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "decision", Actor: "agent", Stage: db.StageImplement, Title: "Решение при реализации", Detail: d, RunID: &run.ID})
	}
	if why := strings.TrimSpace(rep.Replan); why != "" {
		t.StepStatus, t.StepNote = db.StepReturned, why
		if wf.Replans >= maxReplans {
			return s.block(wf, t, blockReplan, "реализация снова упёрлась в план: "+firstLine(why))
		}
		s.moveSet(wf, &t, db.StagePlan, "replan", why)
		t.Set["replans"] = wf.Replans + 1
		return s.DB.ApplyTransition(t)
	}
	// New files the report does not mention are by-products (caches, dumps): they are set aside, not committed. A report
	// without any file says nothing about them, then everything is committed as before.
	path := s.Worktrees.Path(wf.Branch)
	if (len(rep.Commits) > 0 || len(rep.Changes) > 0) && s.Worktrees.Exists(path) && s.Worktrees.State(ctx, path).Dirty > 0 {
		if err := s.Worktrees.CommitTracked(ctx, path, firstOf(strings.TrimSpace(rep.CommitMessage), s.commitMessage(wf)), rep.named); err != nil {
			return s.failStep(wf, t, "не удалось закоммитить изменения агента: "+err.Error())
		}
		dest := s.artifactsDir(wf.ID, run.ID)
		aside, _, err := s.Worktrees.MoveOutChanges(ctx, path, dest)
		if err != nil {
			return s.failStep(wf, t, "не удалось отложить лишние файлы: "+err.Error())
		}
		if len(aside) > 0 {
			t.Events = append(t.Events, db.WorkflowEvent{Kind: "aside", Actor: "system", Stage: db.StageImplement, Title: "Файлы вне отчёта агента отложены, в ветку не вошли",
				Detail: strings.Join(aside, ", ") + "\nсохранены в " + filepath.Join(dest, "files"), RunID: &run.ID})
		}
	}
	head, err := s.committedHead(ctx, wf, rep.CommitMessage)
	var user *UserError
	switch {
	case errors.Is(err, errNoChanges):
		t.StepStatus, t.StepNote = db.StepFailed, errNoChanges.Msg
		return s.block(wf, t, blockNoChanges, errNoChanges.Msg)
	case errors.As(err, &user):
		t.StepStatus, t.StepNote = db.StepFailed, user.Msg
		return s.block(wf, t, blockError, user.Msg)
	case err != nil:
		return s.failStep(wf, t, err.Error())
	}
	t.StepHead = head
	if len(rep.PlanChanges) > 0 {
		if plans, _ := s.DB.WorkflowPlans(wf.ID); len(plans) > 0 {
			var b strings.Builder
			b.WriteString(strings.TrimSpace(plans[0].Body) + "\n\n## Отступления от плана при реализации\n\n")
			for _, c := range rep.PlanChanges {
				fmt.Fprintf(&b, "- %s. Причина: %s\n", strings.TrimRight(strings.TrimSpace(c.Change), "."), strings.TrimSpace(c.Reason))
			}
			t.Plan = &db.WorkflowPlan{Body: b.String(), Author: "agent", Reason: "уточнён при реализации", RunID: &run.ID}
			t.Events = append(t.Events, db.WorkflowEvent{Kind: "plan", Actor: "agent", Stage: db.StageImplement, Title: "План уточнён при реализации", RunID: &run.ID})
		}
	}
	return s.pass(wf, t, "ветка на "+shortSHA(head))
}

// sameTree reports whether the branch still is what the run looked at.
func (s *Service) sameTree(ctx context.Context, wf *db.Workflow, head string) bool {
	path := s.Worktrees.Path(wf.Branch)
	return s.Worktrees.Exists(path) && s.Worktrees.Head(ctx, path) == head && s.Worktrees.State(ctx, path).Dirty == 0
}

func (s *Service) finishReview(ctx context.Context, wf *db.Workflow, t db.Transition, run *db.Run) error {
	if !s.sameTree(ctx, wf, run.HeadSHA) {
		return s.failStep(wf, t, "код изменился во время ревью")
	}
	blocking, gaps := s.openReviewItems(run.ID)
	if len(blocking) == 0 && len(gaps) == 0 {
		return s.pass(wf, t, fmt.Sprintf("блокирующих замечаний нет, необязательных: %d", len(s.openFindings(run.ID))))
	}
	note := fmt.Sprintf("блокирующих замечаний: %d, невыполненных требований: %d", len(blocking), len(gaps))
	// The implementation changed nothing after the previous review and this one disagrees again: more rounds will not
	// settle it, the developer does.
	if prev := s.previousReview(wf, t.StepID); prev != nil && prev.Status == db.StepReturned && prev.HeadSHA == run.HeadSHA {
		t.StepStatus, t.StepNote = db.StepReturned, note
		s.moveSet(wf, &t, db.StageImplement, db.StageReview, note)
		return s.block(wf, t, blockLimit, "агент реализации не стал ничего менять, а ревью стоит на своём: "+note+". Снимите замечания или уточните требования и продолжите")
	}
	return s.returnToImplement(wf, t, db.StageReview, note)
}

// previousReview is the finished review before a step (nil = none since the review last started over).
func (s *Service) previousReview(wf *db.Workflow, stepID int64) *db.WorkflowStep {
	steps, _ := s.DB.WorkflowSteps(wf.ID)
	for i := len(steps) - 1; i >= 0; i-- {
		if st := steps[i]; st.Stage == db.StageReview && st.ID < stepID && st.ID > wf.ReviewFrom && st.HeadSHA != "" {
			return &steps[i]
		}
	}
	return nil
}

// returnToImplement sends the task back with the problems a review or a stand run found, within the limit of rounds.
func (s *Service) returnToImplement(wf *db.Workflow, t db.Transition, cause, note string) error {
	t.StepStatus, t.StepNote = db.StepReturned, note
	s.moveSet(wf, &t, db.StageImplement, cause, note)
	limit := max(1, s.Settings.WorkflowMaxRounds)
	if wf.Rounds >= limit {
		return s.block(wf, t, blockLimit, fmt.Sprintf("после %d доработок подряд остаётся: %s. Посмотрите результаты: лишнее снимите, при необходимости уточните требования и продолжите", limit, note))
	}
	t.Set["rounds"] = wf.Rounds + 1
	return s.DB.ApplyTransition(t)
}

func (s *Service) finishTest(ctx context.Context, wf *db.Workflow, t db.Transition, run *db.Run) error {
	path := s.Worktrees.Path(wf.Branch)
	dest := s.artifactsDir(wf.ID, run.ID)
	added, codeChanged, err := s.Worktrees.MoveOutChanges(ctx, path, dest)
	if err != nil {
		return s.failStep(wf, t, "не удалось сохранить материалы проверки: "+err.Error())
	}
	if len(added) > 0 {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "transition", Actor: "system", Stage: db.StageTest, Title: "Материалы проверки сохранены", Detail: filepath.Join(dest, "files") + ": " + strings.Join(added, ", "), RunID: &run.ID})
	}
	if codeChanged {
		return s.failStep(wf, t, "агент менял код решения во время проверки: результат не засчитан, правки сохранены в "+filepath.Join(dest, "changes.patch"))
	}
	if !s.sameTree(ctx, wf, run.HeadSHA) {
		return s.failStep(wf, t, "ветка изменилась во время проверки на стенде")
	}
	verdict := JudgeTest(TestReportOf(run))
	switch verdict.Outcome {
	case testPassed:
		return s.pass(wf, t, fmt.Sprintf("проверок: %d, не проверено: %d", len(TestReportOf(run).Checks), len(verdict.Limits)))
	case testDefects:
		return s.returnToImplement(wf, t, db.StageTest, "дефекты на стенде: "+strings.Join(verdict.Why, "; "))
	}
	note := "проверка на стенде ничего не подтвердила: " + strings.Join(verdict.Why, "; ")
	t.StepStatus, t.StepNote = db.StepFailed, note
	return s.block(wf, t, blockUnverified, note)
}

// artifactsDir is where the files a stand run created are kept.
func (s *Service) artifactsDir(workflowID, runID int64) string {
	return filepath.Join(filepath.Dir(s.Settings.DatabasePath), "workflows", fmt.Sprint(workflowID), fmt.Sprintf("run-%d", runID))
}

// finishWorkflow ends the process — only when the review and the stand passed on exactly the current code.
func (s *Service) finishWorkflow(wf *db.Workflow) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	head, err := s.committedHead(ctx, wf, "")
	if err != nil {
		var user *UserError
		if errors.As(err, &user) {
			return false, s.block(wf, db.Transition{}, blockError, user.Msg)
		}
		return true, s.retryLater(wf, db.Transition{}, err.Error())
	}
	passedAt := func(stage string) bool {
		step := s.lastStep(wf.ID, stage)
		return step != nil && step.Status == db.StepPassed && step.HeadSHA == head
	}
	for _, stage := range []string{db.StageReview, db.StageTest} {
		if !passedAt(stage) && !(stage == db.StageTest && wf.SkipTest) {
			t := db.Transition{WorkflowID: wf.ID}
			s.moveSet(wf, &t, stage, "next", "итог не подведён: этап не пройден на текущем коде")
			return true, s.DB.ApplyTransition(t)
		}
	}
	wf.MRURL = ""
	d, why := s.wantedDelivery(wf)
	if d != nil {
		url, err := s.deliver(ctx, wf, d)
		var wait errWait
		var user *UserError
		switch {
		case errors.As(err, &wait):
			return false, s.waitFor(wf, wait.note)
		case errors.As(err, &user):
			return false, s.block(wf, db.Transition{}, blockMR, user.Msg)
		case err != nil:
			return true, s.retryLater(wf, db.Transition{}, err.Error())
		}
		wf.MRURL = url
	}
	detail := firstOf(wf.MRURL, "ветка "+wf.Branch+" на "+shortSHA(head)+". "+why)
	err = s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: map[string]any{"status": db.WorkflowDone, "note": "", "failures": 0, "finished_at": db.Now(), "mr_url": wf.MRURL, "mr_note": why, "summary": s.workflowSummary(ctx, wf)},
		Events: []db.WorkflowEvent{{Kind: "transition", Actor: "system", Stage: db.StageDone, Title: "Задача готова", Detail: detail}}})
	if err == nil {
		s.notifyWorkflow(wf.IssueID, "done", firstOf(wf.MRURL, why))
	}
	return false, err
}
