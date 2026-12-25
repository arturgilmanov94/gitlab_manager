package app

import (
	"strconv"
	"strings"
	"time"

	"mr-review/internal/db"
	"mr-review/internal/gitlab"
)

// Task stage and links (T20). The stage is stored on the task so that the list, the page and the inbox agree; it is
// computed from the task's runs and its linked MRs unless the developer set it by hand.

// refreshLocalLinks stores the dashboard's MRs on a local task's branch (a local task has no GitLab links).
func (s *Service) refreshLocalLinks(issue *db.Issue) {
	old, notes := s.DB.IssueLinks(issue.ID)
	_ = s.DB.SetIssueLinks(issue.ID, s.keepBranchMRs(s.branchMRs(issue, nil), old), notes)
}

// keepBranchMRs adds the MRs once found by the task's branch that are gone from the dashboard: a merged MR without
// runs leaves it, the task still has to say that it was merged.
func (s *Service) keepBranchMRs(mrs, old []db.LinkedMR) []db.LinkedMR {
	for _, o := range old {
		known := false
		for _, m := range mrs {
			known = known || (m.ProjectPath == o.ProjectPath && m.IID == o.IID)
		}
		if o.Via != "branch" || known {
			continue
		}
		if mr, _ := s.DB.FindMR(o.Host, o.ProjectPath, o.IID); mr != nil {
			continue // still here, but no longer on the task's branch
		}
		o.MRID = 0
		mrs = append(mrs, o)
	}
	return mrs
}

// issueLinksMaxAge is how long a background sync trusts the linked MRs and comments of a task that did not change in
// GitLab: merging a linked MR does not touch the task. MRs of the dashboard report their state at once (noteLinkedMR).
const issueLinksMaxAge = 5 * time.Minute

// syncIssueLinks is the part of a background sync that keeps the linked MRs and the stage of an open task current.
func (s *Service) syncIssueLinks(issue *db.Issue) {
	if issue.Local() {
		s.refreshLocalLinks(issue)
	} else if at, err := time.Parse(time.RFC3339, issue.LinksSyncedAt); err != nil || time.Since(at) > issueLinksMaxAge {
		s.refreshIssueLinks(issue, gitlab.Ref{Host: issue.GitLabHost, ProjectPath: issue.ProjectPath, IID: issue.IID})
	}
	s.UpdateIssueStage(issue.ID)
}

// noteLinkedMR passes the state of a freshly read MR on to the tasks it is linked to, so «MR влит» does not wait for
// the links to be read again.
func (s *Service) noteLinkedMR(mr *db.MergeRequest) {
	for _, issue := range s.IssuesOfMR(mr) {
		mrs, notes := s.DB.IssueLinks(issue.ID)
		changed := false
		for i := range mrs {
			if mrs[i].ProjectPath == mr.ProjectPath && mrs[i].IID == mr.IID && mrs[i].State != mr.State {
				mrs[i].State, changed = mr.State, true
			}
		}
		if changed {
			_ = s.DB.SetIssueLinks(issue.ID, mrs, notes)
			s.UpdateIssueStage(issue.ID)
		}
	}
}

// branchMRs are the dashboard's MRs opened from the task's branch that are not in seen.
func (s *Service) branchMRs(issue *db.Issue, seen map[string]bool) []db.LinkedMR {
	var out []db.LinkedMR
	branch := s.IssueBranch(issue)
	all, err := s.DB.ListMRs()
	if err != nil {
		return nil
	}
	for _, m := range all {
		if m.SourceBranch != branch || seen[m.ProjectPath+"!"+itoa64(m.IID)] {
			continue
		}
		out = append(out, db.LinkedMR{Host: m.GitLabHost, ProjectPath: m.ProjectPath, IID: m.IID, Title: m.Title, State: m.State, WebURL: m.WebURL, SourceBranch: m.SourceBranch, Via: "branch", MRID: m.ID})
	}
	return out
}

// refreshIssueLinks stores the MRs GitLab links to the task (closes / related), the dashboard's MRs on the task's
// branch, and the task's comments. A GitLab error keeps what was stored.
func (s *Service) refreshIssueLinks(issue *db.Issue, ref gitlab.Ref) {
	linked, notes, err := s.GitLab.IssueLinks(ref)
	oldMRs, oldNotes := s.DB.IssueLinks(issue.ID)
	if err != nil && linked == nil {
		linked = nil
		for _, m := range oldMRs {
			if m.Via != "branch" {
				linked = append(linked, gitlab.LinkedMR{ProjectPath: m.ProjectPath, IID: m.IID, Title: m.Title, State: m.State, WebURL: m.WebURL, SourceBranch: m.SourceBranch, Closes: m.Via == "closes"})
			}
		}
	}
	var stored []db.IssueNote
	if err != nil && notes == nil {
		stored = oldNotes
	}
	for _, n := range notes {
		stored = append(stored, db.IssueNote{Author: n.Author, Body: n.Body, CreatedAt: n.CreatedAt})
	}
	var mrs []db.LinkedMR
	seen := map[string]bool{}
	for _, m := range linked {
		via := "related"
		if m.Closes {
			via = "closes"
		}
		row := db.LinkedMR{Host: ref.Host, ProjectPath: m.ProjectPath, IID: m.IID, Title: m.Title, State: m.State, WebURL: m.WebURL, SourceBranch: m.SourceBranch, Via: via}
		if known, _ := s.DB.FindMR(ref.Host, m.ProjectPath, m.IID); known != nil {
			row.MRID = known.ID
		}
		seen[m.ProjectPath+"!"+itoa64(m.IID)] = true
		mrs = append(mrs, row)
	}
	// MRs of the dashboard opened from the task's branch, even when nobody linked them in GitLab.
	mrs = s.keepBranchMRs(append(mrs, s.branchMRs(issue, seen)...), oldMRs)
	_ = s.DB.SetIssueLinks(issue.ID, mrs, stored)
	if err == nil {
		_ = s.DB.MarkIssueLinksSynced(issue.ID)
	}
}

// UpdateIssueStage recomputes and stores the stage of a task (a stage set by hand stays).
func (s *Service) UpdateIssueStage(issueID int64) {
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil {
		return
	}
	runs, _ := s.DB.ListRunsForIssue(issueID)
	mrs, _ := s.DB.IssueLinks(issueID)
	stage := ComputeStage(issue, runs, mrs)
	if wf, _ := s.DB.WorkflowOfIssue(issueID); wf != nil {
		stage = workflowIssueStage(wf, stage)
	}
	_ = s.DB.SetIssueStage(issueID, stage)
}

// workflowIssueStage is the stage of a task led by a process; computed is what its runs and MRs say. An unfinished
// process is where the task is; a finished one leaves «готово к MR» unless an MR has already taken over.
func workflowIssueStage(wf *db.Workflow, computed string) string {
	switch {
	case computed == "done" || wf.Status == db.WorkflowCancelled:
		return computed
	case wf.Status == db.WorkflowDone || wf.Stage == db.StageDone || wf.Stage == db.StageSync:
		if computed == "review" || computed == "merged" {
			return computed
		}
		return "implemented"
	}
	return map[string]string{db.StagePlan: "research", db.StageImplement: "implementing", db.StageReview: "reviewing", db.StageTest: "testing"}[wf.Stage]
}

// ComputeStage derives the stage of a task: the task closed → done; a linked MR merged → merged, open → review;
// otherwise from its runs: one working → research / implementing; a finished implementation → implemented;
// a finished plan → planned; else new.
func ComputeStage(issue *db.Issue, runs []db.RunSummary, mrs []db.LinkedMR) string {
	if !issue.Local() && issue.Closed() {
		return "done"
	}
	merged, open := false, false
	for _, m := range mrs {
		switch m.State {
		case "merged":
			merged = true
		case "opened":
			open = true
		}
	}
	if open {
		return "review"
	}
	if merged {
		return "merged"
	}
	var plan, impl bool
	for _, r := range runs {
		if r.Active() {
			if r.Kind == db.KindPlan {
				return "research"
			}
			if r.Kind == db.KindImplement {
				return "implementing"
			}
		}
		if r.Status == db.StatusDone {
			plan = plan || r.Kind == db.KindPlan
			impl = impl || r.Kind == db.KindImplement
		}
	}
	switch {
	case impl:
		return "implemented"
	case plan:
		return "planned"
	}
	return "new"
}

// SetIssueStage sets the stage of a task by hand; "auto" gives it back to the computation.
func (s *Service) SetIssueStage(issueID int64, stage string) error {
	if issue, _ := s.DB.GetIssue(issueID); issue == nil {
		return userErr("задача #%d не найдена", issueID)
	}
	if stage == "auto" {
		if err := s.DB.SetIssueStageManual(issueID, "", false); err != nil {
			return err
		}
		s.UpdateIssueStage(issueID)
		return nil
	}
	if !db.ValidStage(stage) {
		return userErr("неизвестная стадия %q", stage)
	}
	return s.DB.SetIssueStageManual(issueID, stage, true)
}

// SetIssueImportant marks a task as important (it stands out in the list) or clears the mark.
func (s *Service) SetIssueImportant(issueID int64, important bool) error {
	if issue, _ := s.DB.GetIssue(issueID); issue == nil {
		return userErr("задача #%d не найдена", issueID)
	}
	return s.DB.SetIssueImportant(issueID, important)
}

// stageAfterRun refreshes the stage of the run's task when a run stops.
func (s *Service) stageAfterRun(runID int64) {
	if run, _ := s.DB.GetRun(runID); run != nil && run.IssueID != nil {
		s.UpdateIssueStage(*run.IssueID)
	}
}

// IssuesOfMR returns the tasks an MR belongs to (linked in GitLab or opened from the task's branch).
func (s *Service) IssuesOfMR(mr *db.MergeRequest) []db.Issue {
	list, _ := s.DB.IssuesOfMR(mr.GitLabHost, mr.ProjectPath, mr.IID)
	return list
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// TaskFromText splits a request typed in one field into a title (the first line) and a description (the rest; the whole
// text when the first line is too long for a title).
func TaskFromText(text string) (title, description string) {
	text = strings.TrimSpace(text)
	first, rest, _ := strings.Cut(text, "\n")
	title = strings.TrimSpace(strings.TrimLeft(first, "#-* "))
	if r := []rune(title); len(r) > 120 {
		return strings.TrimSpace(string(r[:117])) + "…", text
	}
	return title, strings.TrimSpace(rest)
}

// CreateLocalTask creates a task without a GitLab issue in a project (0 = the default one).
func (s *Service) CreateLocalTask(projectID int64, title, description string) (*db.Issue, error) {
	title, description = strings.TrimSpace(title), strings.TrimSpace(description)
	if title == "" {
		return nil, userErr("у задачи должно быть название")
	}
	if len([]rune(title)) > 300 {
		return nil, userErr("название длиннее 300 символов")
	}
	var pid *int64
	if projectID > 0 {
		if s.ForProject(projectID) == s.root && projectID != s.root.ProjectID {
			return nil, userErr("проект #%d не найден", projectID)
		}
		pid = &projectID
	} else if s.root.ProjectID > 0 {
		id := s.root.ProjectID
		pid = &id
	}
	return s.DB.CreateLocalIssue(title, description, pid)
}

// EditLocalTask changes the title and description of a local task.
func (s *Service) EditLocalTask(issueID int64, title, description string) error {
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil || !issue.Local() {
		return userErr("редактировать можно только локальную задачу")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return userErr("у задачи должно быть название")
	}
	return s.DB.UpdateLocalIssue(issueID, title, strings.TrimSpace(description))
}
