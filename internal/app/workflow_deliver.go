package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"mr-review/internal/db"
)

// The end of a process: the branch is pushed and a draft MR is opened (docs/WORKFLOW.md, «Чем заканчивается»). Only
// after the review and the stand passed. The dashboard never takes the draft mark off, assigns, merges or deploys.

const (
	deliverDraft = "draft"
	deliverNone  = "none"
)

// Delivery is what the developer wants at the end, as the last agents read it from the task and the remarks.
type Delivery struct {
	MR           string `json:"mr"`            // draft | none
	TargetBranch string `json:"target_branch"` // "" = the project's base branch
	Title        string `json:"title"`         // "" = built from the task
	Note         string `json:"note"`          // why no MR, or what else was asked for it
}

func deliveryOf(run *db.Run) *Delivery {
	var res struct {
		Delivery *Delivery `json:"delivery"`
	}
	if run == nil || json.Unmarshal([]byte(run.ResultJSON), &res) != nil || res.Delivery == nil || res.Delivery.MR == "" {
		return nil
	}
	return res.Delivery
}

// wantedDelivery decides whether the MR is opened by itself. why explains a «no». In doubt the answer is no: an MR
// that is missing takes one click, one nobody wanted is already seen by colleagues.
func (s *Service) wantedDelivery(wf *db.Workflow) (d *Delivery, why string) {
	if wf.MRMode == deliverNone {
		return nil, "MR не создавался по вашему решению"
	}
	steps, _ := s.DB.WorkflowSteps(wf.ID)
	readAt := ""
	for i := len(steps) - 1; i >= 0 && d == nil; i-- {
		if steps[i].RunID == 0 {
			continue
		}
		if run, _ := s.DB.GetRun(steps[i].RunID); run != nil && run.Status == db.StatusDone {
			d, readAt = deliveryOf(run), run.StartedAt
		}
	}
	switch {
	case d == nil:
		return nil, "агенты не передали, нужен ли MR: создайте его кнопкой"
	case d.MR != deliverDraft:
		return nil, "MR не создавался: " + firstOf(strings.TrimSpace(d.Note), "так указано в задаче")
	case d.TargetBranch != "" && d.TargetBranch != s.Settings.BaseBranch:
		return nil, fmt.Sprintf("MR просили в %s, а ветка сделана от %s: создайте его сами", d.TargetBranch, s.Settings.BaseBranch)
	}
	events, _ := s.DB.WorkflowEvents(wf.ID)
	for _, e := range events {
		if e.Kind == "context" && e.Actor == "user" && e.At > readAt {
			return nil, "после последнего этапа вы добавили уточнение, агенты его не видели: проверьте и создайте MR кнопкой"
		}
	}
	return d, ""
}

// deliver pushes the branch and opens the draft MR, or adds the commits to the one that is already open. Every part can
// be repeated: a push of the same commits changes nothing, and an open MR of the branch is looked up in GitLab first,
// so an answer lost on the way does not make a second one. Errors: errWait, UserError, anything else is worth a retry.
func (s *Service) deliver(ctx context.Context, wf *db.Workflow, d *Delivery) (string, error) {
	if s.CheckGitLab() != "" {
		return "", errWait{"всё пройдено; draft MR будет создан, когда ответит GitLab"}
	}
	issue, _ := s.DB.GetIssue(wf.IssueID)
	run := s.lastImplementation(wf.ID)
	if issue == nil || run == nil {
		return "", userErr("не найдена реализация, из которой делать MR")
	}
	path := s.Worktrees.Path(wf.Branch)
	if _, err := s.Worktrees.Push(ctx, path, wf.Branch); err != nil {
		if strings.Contains(err.Error(), "rejected") {
			return "", userErr("ветка %s на origin разошлась с локальной, push отклонён; force push процесс не делает: %s", wf.Branch, firstLine(err.Error()))
		}
		return "", fmt.Errorf("push не удался: %w", err)
	}
	host, project := s.codeProject(issue)
	url, err := s.GitLab.OpenMROfBranch(host, project, wf.Branch)
	if err != nil {
		return "", fmt.Errorf("не удалось проверить, есть ли MR: %w", err)
	}
	if url == "" {
		title := firstOf(strings.TrimSpace(d.Title), s.mrTitle(issue))
		if !strings.HasPrefix(strings.ToLower(title), "draft:") {
			title = "Draft: " + title
		}
		if url, err = s.GitLab.CreateMR(host, project, wf.Branch, s.Settings.BaseBranch, title, s.workflowMRBody(wf, issue)); err != nil {
			return "", fmt.Errorf("ветка отправлена, но MR не создан: %w", err)
		}
		if url == "" {
			return "", errors.New("GitLab не вернул ссылку на созданный MR")
		}
	}
	_ = s.DB.AddRunEvent(run.ID, "workspace", mrCreatedEvent, url)
	if _, err := s.AddMR(url); err == nil {
		s.refreshQuietly(wf.IssueID) // the task finds its MR
	}
	return url, nil
}

// codeProject is where the task's branch lives: the code repository, not necessarily the project of the issue.
func (s *Service) codeProject(issue *db.Issue) (host, project string) {
	host, project = issue.GitLabHost, issue.ProjectPath
	if defHost, defProject := s.DefaultProject(); defProject != "" {
		project = defProject
		if issue.Local() {
			host = defHost
		}
	}
	return host, project
}

// mrTitle is the MR title of a task. The number of a local task means nothing outside of this dashboard.
func (s *Service) mrTitle(issue *db.Issue) string {
	if issue.Local() {
		return issue.Title
	}
	return issue.Ref() + " " + issue.Title
}

func (s *Service) lastImplementation(workflowID int64) *db.Run {
	steps, _ := s.DB.WorkflowSteps(workflowID)
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Stage == db.StageImplement && steps[i].RunID != 0 {
			if run, _ := s.DB.GetRun(steps[i].RunID); run != nil && run.Status == db.StatusDone {
				return run
			}
		}
	}
	return nil
}

// workflowMRBody is the MR description: what was done, how it was checked and what was not.
func (s *Service) workflowMRBody(wf *db.Workflow, issue *db.Issue) string {
	v := s.WorkflowView(wf.IssueID)
	if v == nil {
		return ""
	}
	var b strings.Builder
	if !issue.Local() {
		fmt.Fprintf(&b, "Closes %s\n\n", closesRef(issue, s))
	}
	if v.ImplementRun != nil {
		b.WriteString(strings.TrimSpace(implementReportOf(v.ImplementRun).Summary) + "\n\n")
	}
	var checks []string
	switch {
	case wf.SkipTest:
		checks = append(checks, "на стенде не проверялось")
	case v.Test != nil:
		passed := 0
		for _, c := range v.Test.Checks {
			if c.Status == "passed" {
				passed++
				if c.Type == "main" {
					checks = append(checks, "стенд: "+c.Scenario)
				}
			}
		}
		checks = append(checks, fmt.Sprintf("стенд: всего прошло проверок %d из %d", passed, len(v.Test.Checks)))
		checks = append(checks, v.TestVerdict.Limits...)
	}
	for _, r := range unverified(v.Requirements) {
		if wf.SkipTest {
			checks = append(checks, "не подтверждено: "+r.Requirement)
		}
	}
	if len(checks) > 0 {
		b.WriteString("Проверка:\n- " + strings.Join(checks, "\n- ") + "\n")
	}
	return strings.TrimSpace(b.String())
}

// FinishWithoutMR ends a process that could not make its MR.
func (s *Service) FinishWithoutMR(issueID int64) error {
	return s.change(issueID, func(s *Service, wf *db.Workflow) error {
		if !wf.Open() || wf.Stage != db.StageDone {
			return userErr("процесс не ждёт создания MR")
		}
		return s.DB.ApplyTransition(db.Transition{WorkflowID: wf.ID, Set: freshStart(map[string]any{"mr_mode": deliverNone}),
			Events: []db.WorkflowEvent{{Kind: "decision", Actor: "user", Stage: db.StageDone, Title: "Завершить без MR"}}})
	})
}

var userName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// newTaskBranch is the default branch of a task's process. A local task is numbered on this machine only: its branch
// goes to the shared origin, so it carries the developer's name — «task-1» of a colleague is another task.
func (s *Service) newTaskBranch(issue *db.Issue) string {
	branch := s.IssueBranch(issue)
	if user := s.CurrentUser(); issue.Local() && branch == issue.Ref() && userName.MatchString(user) && !strings.HasSuffix(user, ".") && !strings.HasSuffix(user, ".lock") {
		if runs, _ := s.DB.ListRunsForIssue(issue.ID); len(runs) == 0 {
			return user + "/" + branch
		}
	}
	return branch
}
