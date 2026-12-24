package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"mr-review/internal/db"
	"mr-review/internal/prompts"
	"mr-review/internal/worktree"
)

// «Актуализировать» (docs/WORKFLOW.md, «Актуализация»): an optional last stage, only by the developer's button, after
// the process is done. The dashboard merges the fresh origin/<base> into the task branch — a merge, not a rebase, so
// the pushed branch and its MR take it with an ordinary push; the agent resolves the conflicts, keeps the solution
// working and takes a quick look at whether the inputs of the task changed; the dashboard commits, checks and pushes.
// The review and the stand are not repeated: what the merge did is in the report, the developer decides.

// modeSync marks the implementation run of the sync stage.
const modeSync = db.ModeSync

// syncBaseEvent is the run event with the base commit a sync run merges.
const syncBaseEvent = "sync-base"

// blockSync stops a sync that could not finish the merge: the branch is left as it was before it.
const blockSync = "sync"

// Actualize starts the sync stage of a finished process, or repeats one that stopped.
func (s *Service) Actualize(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		switch {
		case wf.Status == db.WorkflowCancelled:
			return userErr("процесс отменён: запустите новый")
		case wf.Status == db.WorkflowRunning && wf.Stage == db.StageSync:
			return nil // a second click
		case wf.Status != db.WorkflowDone && wf.Stage != db.StageSync:
			return userErr("актуализировать можно законченную задачу, сейчас этап «%s»", db.WorkflowStageLabel(wf.Stage))
		}
		if active, _ := s.DB.ActiveRunForIssue(wf.IssueID); active != nil {
			return userErr("по задаче сейчас идёт запуск #%d: дождитесь его или остановите", active.ID)
		}
		ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
		defer cancel()
		if path := s.Worktrees.Path(wf.Branch); s.Worktrees.Exists(path) {
			if inProgress, _ := s.Worktrees.MergeState(ctx, path); !inProgress {
				if st := s.Worktrees.State(ctx, path); st.Dirty > 0 {
					return userErr("в workspace незакоммиченные изменения (%d файлов): закоммитьте или уберите их, потом актуализируйте", st.Dirty)
				}
			}
		} else if !s.Worktrees.HasBranch(ctx, wf.Branch) {
			return userErr("ветки %s нет ни в workspace, ни локально", wf.Branch)
		}
		set := freshStart(map[string]any{"stage": db.StageSync, "cause": "sync", "cause_note": ""})
		return s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: set,
			Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: db.StageSync, Title: "Актуализация запущена", Detail: "влить свежий origin/" + s.Settings.BaseBranch + " и проверить вводные"}}})
	})
}

// SkipSync ends a sync that stopped or was paused without its result: a merge in progress is aborted, the branch is
// as before and the process is done again.
func (s *Service) SkipSync(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if wf.Stage != db.StageSync || !wf.Open() {
			return userErr("актуализация сейчас не идёт")
		}
		ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
		defer cancel()
		t := db.Transition{WorkflowID: wf.ID, Set: map[string]any{"status": db.WorkflowDone, "stage": db.StageDone, "cause": "sync", "cause_note": "", "note": "", "reason": "", "failures": 0, "next_at": "", "finished_at": db.Now()},
			Events: []db.WorkflowEvent{{Kind: "control", Actor: "user", Stage: db.StageSync, Title: "Актуализация отменена, ветка как была"}}}
		if err := s.interrupt(t, "отменено вами"); err != nil {
			return err
		}
		if path := s.Worktrees.Path(wf.Branch); s.Worktrees.Exists(path) {
			if inProgress, _ := s.Worktrees.MergeState(ctx, path); inProgress {
				return s.Worktrees.AbortMerge(ctx, path)
			}
		}
		return nil
	})
}

// startSync fetches origin/<base> and merges it into the task branch before the agent starts; conflicts stay for it.
func (s *Service) startSync(ctx context.Context, runID int64, path string, logln func(string)) (prompts.SyncState, error) {
	state := prompts.SyncState{Base: s.Settings.BaseBranch}
	logln("git fetch origin " + s.Settings.BaseBranch)
	sha, err := s.Worktrees.FetchBase(ctx)
	if err != nil {
		return state, err
	}
	res, err := s.Worktrees.MergeBase(ctx, path, sha)
	if err != nil {
		return state, err
	}
	state.BaseSHA, state.Outcome, state.Commits, state.Conflicts = res.BaseSHA, res.Outcome, res.Commits, res.Conflicts
	_ = s.DB.AddRunEvent(runID, "workspace", syncBaseEvent, res.BaseSHA)
	logln(fmt.Sprintf("merge origin/%s %s: %s, new commits %d, conflicts %v", s.Settings.BaseBranch, shortSHA(res.BaseSHA), res.Outcome, res.Commits, res.Conflicts))
	return state, nil
}

// syncBaseOf is the base commit a sync run merged ("" = unknown).
func (s *Service) syncBaseOf(runID int64) string {
	events, _ := s.DB.ListRunEvents(runID)
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Tool == syncBaseEvent {
			return events[i].Detail
		}
	}
	return ""
}

// syncReport is the part of the sync report the process acts on.
type syncReport struct {
	Summary   string `json:"summary"`
	Conflicts []struct {
		Path       string `json:"path"`
		Resolution string `json:"resolution"`
	} `json:"conflicts"`
	Changes []struct {
		Path        string `json:"path"`
		Description string `json:"description"`
	} `json:"changes"`
	Tests  string `json:"tests"`
	Inputs []struct {
		Source         string `json:"source"`
		Change         string `json:"change"`
		Impact         string `json:"impact"`
		Recommendation string `json:"recommendation"`
	} `json:"inputs"`
	Todo          []string `json:"todo"`
	CommitMessage string   `json:"commit_message"`
}

func syncReportOf(run *db.Run) syncReport {
	var rep syncReport
	if run != nil {
		_ = json.Unmarshal([]byte(run.ResultJSON), &rep)
	}
	return rep
}

// named reports whether the report mentions a file as changed or resolved, itself or its directory.
func (r syncReport) named(file string) bool {
	hit := func(p string) bool {
		p = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(p), "/"), "./")
		return p != "" && (p == file || strings.HasPrefix(file, p+"/"))
	}
	for _, c := range r.Changes {
		if hit(c.Path) {
			return true
		}
	}
	for _, c := range r.Conflicts {
		if hit(c.Path) {
			return true
		}
	}
	return false
}

// finishSync commits what the agent resolved, makes sure the base commit is in the branch and pushes a branch that is
// on origin already. A merge it cannot finish is aborted: the branch stays as it was and the process stops.
func (s *Service) finishSync(ctx context.Context, wf *db.Workflow, t db.Transition, run *db.Run) error {
	path := s.Worktrees.Path(wf.Branch)
	rep := syncReportOf(run)
	if !s.Worktrees.Exists(path) {
		return s.failStep(wf, t, "workspace задачи пропал во время актуализации")
	}
	abort := func(why string) error {
		_ = s.Worktrees.AbortMerge(ctx, path)
		t.StepStatus, t.StepNote = db.StepFailed, why
		return s.block(wf, t, blockSync, why+". Слияние отменено, ветка как была: разрешите конфликты сами или актуализируйте ещё раз")
	}
	if inProgress, conflicts := s.Worktrees.MergeState(ctx, path); inProgress {
		if len(conflicts) > 0 {
			return abort("конфликты не разрешены: " + strings.Join(conflicts, ", "))
		}
		if err := s.Worktrees.CommitMerge(ctx, path, rep.named); err != nil {
			return abort("слияние не закоммичено: " + firstLine(err.Error()))
		}
	} else if s.Worktrees.State(ctx, path).Dirty > 0 {
		message := firstOf(strings.TrimSpace(rep.CommitMessage), s.commitMessage(wf)+": актуализация с "+s.Settings.BaseBranch)
		if err := s.Worktrees.CommitTracked(ctx, path, message, rep.named); err != nil {
			return s.failStep(wf, t, "не удалось закоммитить правки после слияния: "+err.Error())
		}
	}
	dest := s.artifactsDir(wf.ID, run.ID)
	if aside, _, err := s.Worktrees.MoveOutChanges(ctx, path, dest); err != nil {
		return s.failStep(wf, t, "не удалось отложить лишние файлы: "+err.Error())
	} else if len(aside) > 0 {
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "aside", Actor: "system", Stage: db.StageSync, Title: "Файлы вне отчёта агента отложены, в ветку не вошли",
			Detail: strings.Join(aside, ", ") + "\nсохранены в " + filepath.Join(dest, "files"), RunID: &run.ID})
	}
	base := s.syncBaseOf(run.ID)
	if base == "" || !s.Worktrees.IsAncestor(ctx, path, base) {
		t.StepStatus, t.StepNote = db.StepFailed, "origin/"+s.Settings.BaseBranch+" не влит в ветку"
		return s.block(wf, t, blockSync, fmt.Sprintf("после актуализации в ветке нет коммита %s из origin/%s: посмотрите workspace и актуализируйте ещё раз", shortSHA(base), s.Settings.BaseBranch))
	}
	head := s.Worktrees.Head(ctx, path)
	t.StepHead = head
	pushed := "ветки нет в origin: отправьте её кнопкой"
	if count, onOrigin := s.Worktrees.Unpushed(ctx, path); onOrigin && count == 0 {
		pushed = "в origin уже то же самое"
	} else if onOrigin {
		if _, err := s.Worktrees.Push(ctx, path, wf.Branch); err != nil {
			if strings.Contains(err.Error(), "rejected") {
				t.StepStatus, t.StepNote = db.StepFailed, "push отклонён"
				return s.block(wf, t, blockSync, fmt.Sprintf("ветка %s на origin разошлась с локальной, push отклонён; force push процесс не делает: %s", wf.Branch, firstLine(err.Error())))
			}
			return s.failStep(wf, t, "push не удался: "+firstLine(err.Error()))
		}
		pushed = fmt.Sprintf("отправлено в origin (%d коммит(ов))", count)
		if wf.MRURL != "" {
			pushed += ", MR " + wf.MRURL + " обновлён"
		}
	}
	major := 0
	for _, in := range rep.Inputs {
		if in.Impact == "none" {
			continue
		}
		if in.Impact == "major" {
			major++
		}
		detail := strings.TrimSpace(in.Change)
		if r := strings.TrimSpace(in.Recommendation); r != "" {
			detail += "\nЧто делать: " + r
		}
		t.Events = append(t.Events, db.WorkflowEvent{Kind: "inputs", Actor: "agent", Stage: db.StageSync, Title: inputTitle(in.Impact) + ": " + strings.TrimSpace(in.Source), Detail: detail, RunID: &run.ID})
	}
	note := fmt.Sprintf("влит origin/%s %s, ветка на %s; конфликтов: %d; %s", s.Settings.BaseBranch, shortSHA(base), shortSHA(head), len(rep.Conflicts), pushed)
	if len(rep.Inputs) > 0 {
		note += fmt.Sprintf("; вводные изменились: %d, существенно: %d", len(rep.Inputs), major)
	}
	t.StepNote = note
	if t.Set == nil {
		t.Set = map[string]any{}
	}
	for k, v := range map[string]any{"status": db.WorkflowDone, "stage": db.StageDone, "cause": "sync", "cause_note": "", "note": "", "failures": 0, "next_at": "", "finished_at": db.Now()} {
		t.Set[k] = v
	}
	t.Events = append(t.Events, db.WorkflowEvent{Kind: "transition", Actor: "system", Stage: db.StageSync, Title: "Задача актуализирована", Detail: note, RunID: &run.ID})
	if err := s.DB.ApplyTransition(t); err != nil {
		return err
	}
	detail := note
	if major > 0 {
		detail = fmt.Sprintf("вводные изменились существенно (%d): посмотрите карточку", major)
	}
	s.notifyWorkflow(wf.IssueID, "synced", detail)
	return nil
}

func inputTitle(impact string) string {
	if impact == "major" {
		return "Вводные изменились существенно"
	}
	return "Вводные изменились"
}
