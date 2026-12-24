package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Stages of a task's process, in order.
const (
	StagePlan      = "plan"
	StageImplement = "implement"
	StageReview    = "review"
	StageTest      = "test"
	StageDone      = "done"
	// StageSync brings a finished task up to date with the base branch: only by the developer's button, after the end.
	StageSync = "sync"
)

// WorkflowStages are the stages an agent works on, in order, with their labels.
var WorkflowStages = []struct{ Key, Label string }{
	{StagePlan, "Планирование"},
	{StageImplement, "Реализация"},
	{StageReview, "Code review"},
	{StageTest, "Стенд"},
}

// StageIndex is the position of a stage (StageDone is after all of them, StageSync after the end, -1 = unknown).
func StageIndex(stage string) int {
	for i, s := range WorkflowStages {
		if s.Key == stage {
			return i
		}
	}
	switch stage {
	case StageDone:
		return len(WorkflowStages)
	case StageSync:
		return len(WorkflowStages) + 1
	}
	return -1
}

// WorkflowStageLabel is the human name of a stage.
func WorkflowStageLabel(stage string) string {
	if i := StageIndex(stage); i >= 0 && i < len(WorkflowStages) {
		return WorkflowStages[i].Label
	}
	if stage == StageSync {
		return "Актуализация"
	}
	return "Итог"
}

// Workflow and step statuses.
const (
	WorkflowRunning   = "running"
	WorkflowPaused    = "paused"
	WorkflowBlocked   = "blocked"
	WorkflowDone      = "done"
	WorkflowCancelled = "cancelled"

	StepOpen        = "open"
	StepPassed      = "passed"
	StepReturned    = "returned"
	StepFailed      = "failed"
	StepInterrupted = "interrupted"
	StepStale       = "stale"
	StepSkipped     = "skipped"
)

// Workflow is the process of a task.
type Workflow struct {
	ID, IssueID      int64
	Status, Stage    string
	Cause, CauseNote string
	Agent, Branch    string
	SkipTest         bool
	Rounds           int
	Replans          int
	Failures         int
	NextAt           string
	Reason, Note     string
	ReviewFrom       int64
	RequirementsHash string
	Summary          string
	MRURL            string // the MR the process ended with
	MRMode           string // "none" = the developer finished without an MR
	MRNote           string // why there is no MR
	CreatedAt        string
	UpdatedAt        string
	FinishedAt       string
}

// Open reports a process that is not over: running, paused or blocked.
func (w Workflow) Open() bool {
	return w.Status == WorkflowRunning || w.Status == WorkflowPaused || w.Status == WorkflowBlocked
}

const workflowColumns = "id, issue_id, status, stage, cause, cause_note, agent, branch, skip_test, rounds, replans, failures, next_at, reason, note, review_from, requirements_hash, summary, mr_url, mr_mode, mr_note, created_at, updated_at, finished_at"

func scanWorkflow(s scanner) (*Workflow, error) {
	var w Workflow
	err := s.Scan(&w.ID, &w.IssueID, &w.Status, &w.Stage, &w.Cause, &w.CauseNote, &w.Agent, &w.Branch, &w.SkipTest, &w.Rounds, &w.Replans, &w.Failures,
		&w.NextAt, &w.Reason, &w.Note, &w.ReviewFrom, &w.RequirementsHash, &w.Summary, &w.MRURL, &w.MRMode, &w.MRNote, &w.CreatedAt, &w.UpdatedAt, &w.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// WorkflowStep is one attempt of a stage; its work is the run with this workflow_step_id.
type WorkflowStep struct {
	ID, WorkflowID        int64
	Stage, Cause          string
	Status, Note, HeadSHA string
	CreatedAt, FinishedAt string
	RunID                 int64 // 0 = the run is not created yet
}

const stepColumns = "s.id, s.workflow_id, s.stage, s.cause, s.status, s.note, s.head_sha, s.created_at, s.finished_at, COALESCE((SELECT r.id FROM runs r WHERE r.workflow_step_id = s.id), 0)"

func scanStep(s scanner) (*WorkflowStep, error) {
	var st WorkflowStep
	err := s.Scan(&st.ID, &st.WorkflowID, &st.Stage, &st.Cause, &st.Status, &st.Note, &st.HeadSHA, &st.CreatedAt, &st.FinishedAt, &st.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// WorkflowPlan is one version of the plan.
type WorkflowPlan struct {
	ID, WorkflowID       int64
	Version              int
	Body, Author, Reason string
	RunID                *int64
	CreatedAt            string
}

// WorkflowEvent is one line of the process history.
type WorkflowEvent struct {
	ID, WorkflowID int64
	At             string
	Kind           string // transition | decision | answer | context | plan | error | control | aside | inputs
	Actor          string // system | agent | user
	Stage          string
	Title, Detail  string
	RunID          *int64
}

// ErrWorkflowOpen refuses a second unfinished process of one task.
var ErrWorkflowOpen = errors.New("the task already has an unfinished process")

// ErrStepClosed means the step was already closed by someone else: the caller's view is out of date.
var ErrStepClosed = errors.New("the step is already closed")

// CreateWorkflow stores a new process of a task together with its first events and plan.
func (d *DB) CreateWorkflow(w Workflow, plan *WorkflowPlan, events ...WorkflowEvent) (*Workflow, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := Now()
	res, err := tx.Exec(`INSERT INTO workflows (issue_id, status, stage, cause, cause_note, agent, branch, skip_test, requirements_hash, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.IssueID, w.Status, w.Stage, w.Cause, w.CauseNote, w.Agent, w.Branch, w.SkipTest, w.RequirementsHash, now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrWorkflowOpen
		}
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := addPlanAndEvents(tx, id, plan, events); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d.GetWorkflow(id)
}

func addPlanAndEvents(tx *sql.Tx, workflowID int64, plan *WorkflowPlan, events []WorkflowEvent) error {
	if plan != nil {
		if _, err := tx.Exec(`INSERT INTO workflow_plans (workflow_id, version, body, author, reason, run_id, created_at)
			VALUES (?, (SELECT COALESCE(MAX(version), 0) + 1 FROM workflow_plans WHERE workflow_id = ?), ?, ?, ?, ?, ?)`,
			workflowID, workflowID, plan.Body, plan.Author, plan.Reason, nullInt(plan.RunID), Now()); err != nil {
			return err
		}
	}
	for _, e := range events {
		if _, err := tx.Exec("INSERT INTO workflow_events (workflow_id, at, kind, actor, stage, title, detail, run_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			workflowID, Now(), e.Kind, e.Actor, e.Stage, e.Title, e.Detail, nullInt(e.RunID)); err != nil {
			return err
		}
	}
	return nil
}

// Transition is one change of a process, applied in one transaction.
type Transition struct {
	WorkflowID int64
	// StepID closes that open step with StepStatus (0 = no step is closed). ErrStepClosed when it is not open any more.
	StepID     int64
	StepStatus string
	StepNote   string
	StepHead   string
	PassStepID int64 // a returned step the developer accepts as passed (0 = none)
	// StaleFrom marks the passed and skipped results of this stage and the later ones out of date ("" = none).
	StaleFrom string
	Set       map[string]any // workflow columns
	Plan      *WorkflowPlan
	Events    []WorkflowEvent
}

// ApplyTransition applies t atomically.
func (d *DB) ApplyTransition(t Transition) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if t.StepID != 0 {
		res, err := tx.Exec("UPDATE workflow_steps SET status = ?, note = ?, head_sha = CASE WHEN ? = '' THEN head_sha ELSE ? END, finished_at = ? WHERE id = ? AND workflow_id = ? AND status = 'open'",
			t.StepStatus, t.StepNote, t.StepHead, t.StepHead, Now(), t.StepID, t.WorkflowID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrStepClosed
		}
	}
	if t.PassStepID != 0 {
		if _, err := tx.Exec("UPDATE workflow_steps SET status = 'passed' WHERE id = ? AND workflow_id = ? AND status = 'returned'", t.PassStepID, t.WorkflowID); err != nil {
			return err
		}
	}
	if from := StageIndex(t.StaleFrom); t.StaleFrom != "" && from >= 0 {
		for _, s := range WorkflowStages[min(from, len(WorkflowStages)):] {
			if _, err := tx.Exec("UPDATE workflow_steps SET status = 'stale' WHERE workflow_id = ? AND stage = ? AND status IN ('passed', 'skipped')", t.WorkflowID, s.Key); err != nil {
				return err
			}
		}
	}
	sets, args := []string{"updated_at = ?"}, []any{Now()}
	for key, value := range t.Set {
		sets, args = append(sets, key+" = ?"), append(args, value)
	}
	if _, err := tx.Exec("UPDATE workflows SET "+strings.Join(sets, ", ")+" WHERE id = ?", append(args, t.WorkflowID)...); err != nil {
		return err
	}
	if err := addPlanAndEvents(tx, t.WorkflowID, t.Plan, t.Events); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenWorkflowStep creates the next attempt of a stage; the unique index allows one open step per process.
func (d *DB) OpenWorkflowStep(workflowID int64, stage, cause string) (*WorkflowStep, error) {
	res, err := d.sql.Exec("INSERT INTO workflow_steps (workflow_id, stage, cause, status, created_at) VALUES (?, ?, ?, 'open', ?)", workflowID, stage, cause, Now())
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return scanStep(d.sql.QueryRow("SELECT "+stepColumns+" FROM workflow_steps s WHERE s.id = ?", id))
}

// DropEmptyStep removes an open step that never got a run (the stage could not start yet).
func (d *DB) DropEmptyStep(id int64) error {
	_, err := d.sql.Exec("DELETE FROM workflow_steps WHERE id = ? AND status = 'open' AND NOT EXISTS (SELECT 1 FROM runs WHERE workflow_step_id = workflow_steps.id)", id)
	return err
}

// GetWorkflow returns a process or nil.
func (d *DB) GetWorkflow(id int64) (*Workflow, error) {
	return scanWorkflow(d.sql.QueryRow("SELECT "+workflowColumns+" FROM workflows WHERE id = ?", id))
}

// WorkflowOfIssue returns the newest process of a task or nil.
func (d *DB) WorkflowOfIssue(issueID int64) (*Workflow, error) {
	return scanWorkflow(d.sql.QueryRow("SELECT "+workflowColumns+" FROM workflows WHERE issue_id = ? ORDER BY id DESC LIMIT 1", issueID))
}

// WorkflowOfRun returns the process a run is a stage of, or nil.
func (d *DB) WorkflowOfRun(runID int64) (*Workflow, error) {
	return scanWorkflow(d.sql.QueryRow("SELECT "+prefixed(workflowColumns, "w.")+" FROM workflows w JOIN workflow_steps s ON s.workflow_id = w.id JOIN runs r ON r.workflow_step_id = s.id WHERE r.id = ?", runID))
}

func (d *DB) listWorkflows(query string, args ...any) ([]Workflow, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workflow
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

// RunningWorkflows lists the processes the dashboard has to move on, oldest first.
func (d *DB) RunningWorkflows() ([]Workflow, error) {
	return d.listWorkflows("SELECT " + workflowColumns + " FROM workflows WHERE status = 'running' ORDER BY id")
}

// LatestWorkflows returns the newest process of every task that has one, by task id.
func (d *DB) LatestWorkflows() (map[int64]Workflow, error) {
	list, err := d.listWorkflows("SELECT " + workflowColumns + " FROM workflows WHERE id IN (SELECT MAX(id) FROM workflows GROUP BY issue_id)")
	out := map[int64]Workflow{}
	for _, w := range list {
		out[w.IssueID] = w
	}
	return out, err
}

// WorkflowSteps lists the attempts of a process, oldest first.
func (d *DB) WorkflowSteps(workflowID int64) ([]WorkflowStep, error) {
	rows, err := d.sql.Query("SELECT "+stepColumns+" FROM workflow_steps s WHERE s.workflow_id = ? ORDER BY s.id", workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowStep
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// WorkflowPlans lists the plan versions of a process, newest first.
func (d *DB) WorkflowPlans(workflowID int64) ([]WorkflowPlan, error) {
	rows, err := d.sql.Query("SELECT id, workflow_id, version, body, author, reason, run_id, created_at FROM workflow_plans WHERE workflow_id = ? ORDER BY version DESC", workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowPlan
	for rows.Next() {
		var p WorkflowPlan
		var run sql.NullInt64
		if err := rows.Scan(&p.ID, &p.WorkflowID, &p.Version, &p.Body, &p.Author, &p.Reason, &run, &p.CreatedAt); err != nil {
			return nil, err
		}
		if run.Valid {
			p.RunID = &run.Int64
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// WorkflowEvents lists the history of a process, oldest first.
func (d *DB) WorkflowEvents(workflowID int64) ([]WorkflowEvent, error) {
	rows, err := d.sql.Query("SELECT id, workflow_id, at, kind, actor, stage, title, detail, run_id FROM workflow_events WHERE workflow_id = ? ORDER BY id", workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowEvent
	for rows.Next() {
		var e WorkflowEvent
		var run sql.NullInt64
		if err := rows.Scan(&e.ID, &e.WorkflowID, &e.At, &e.Kind, &e.Actor, &e.Stage, &e.Title, &e.Detail, &run); err != nil {
			return nil, err
		}
		if run.Valid {
			e.RunID = &run.Int64
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ActiveStandRun is an active stand run of a project other than of this task (0 = the stand is free): the stand is shared, two
// checks at once would overwrite each other's files.
func (d *DB) ActiveStandRun(projectID, issueID int64) int64 {
	var id int64
	_ = d.sql.QueryRow("SELECT id FROM runs WHERE kind = 'stand_test' AND status IN "+activeStatuses+" AND COALESCE(project_id, 0) = ? AND COALESCE(issue_id, 0) != ? ORDER BY id LIMIT 1", projectID, issueID).Scan(&id)
	return id
}

// Due reports whether the retry delay of a process is over.
func (w Workflow) Due(now time.Time) bool {
	if w.NextAt == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339, w.NextAt)
	return err != nil || !now.Before(at)
}

// LeftAgent is the agent process of a run that was active when the previous dashboard process ended.
type LeftAgent struct {
	RunID   int64
	PID     int
	WorkDir string
}

// LeftAgents lists the agent processes recorded for runs that are still marked as working.
func (d *DB) LeftAgents() ([]LeftAgent, error) {
	rows, err := d.sql.Query("SELECT id, agent_pid, work_dir FROM runs WHERE agent_pid > 0 AND status IN ('running', 'waiting')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeftAgent
	for rows.Next() {
		var a LeftAgent
		if err := rows.Scan(&a.RunID, &a.PID, &a.WorkDir); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
