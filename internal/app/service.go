// Package app orchestrates GitLab sync, agent runs (reviews, plans, implementations) and worktrees.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mr-review/internal/config"
	"mr-review/internal/db"
	"mr-review/internal/gitlab"
	"mr-review/internal/notify"
	"mr-review/internal/prompts"
	"mr-review/internal/runner"
	"mr-review/internal/skill"
	"mr-review/internal/terminal"
	"mr-review/internal/usage"
	"mr-review/internal/worktree"
)

// UserError is a message safe to show in the UI (HTTP 400).
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func userErr(format string, args ...any) error { return &UserError{fmt.Sprintf(format, args...)} }

// Service is the application core shared by the web server and the CLI.
type Service struct {
	Settings  *config.Settings
	DB        *db.DB
	GitLab    gitlab.Client
	Runners   map[string]runner.Runner
	Worktrees *worktree.Manager
	Usage     *usage.Poller // subscription usage of the agents for the header; nil = not polled

	envSkillNames map[string]string  // SKILL_* from .env, the base the UI overrides are merged onto
	terminal      *terminal.Emulator // detected once at start; nil = «Открыть в терминале» unavailable
	terminalNote  string             // why no terminal is available

	// ProjectID is the project (repository) this service works for: 0 for the root service, which routes
	// object-bound calls to the service of the object's project (ForProject). Settings, Worktrees and project
	// below are that project's; everything mutable and shared lives in core.
	ProjectID int64
	project   *[2]string // GitLab host and project path (DefaultProject)

	*core
}

// core is the state shared by the root service and its per-project views: locks, queues and caches.
type core struct {
	root      *Service                    // the service New returned (per-project views are made from it)
	views     map[int64]*worktree.Manager // worktree manager per project id
	sem       chan struct{}
	mrSync    sync.Mutex              // one MR sync at a time (button and background sync)
	issueSync sync.Mutex              // one issue sync at a time
	snippets  map[string][]string     // file lines per "ref sha path" (FindingCode)
	versions  map[string]*diffVersion // MR diff version per "ref sha" (FindingCode, PostFinding)
	lastSync  syncStamp               // last background sync (AutoSyncState)
	reach     reachState              // is GitLab reachable (CheckGitLab)
	mu        sync.Mutex
	cancels   map[int64]context.CancelFunc
	changes   map[string]gitlab.Changes       // compare results per "ref from..to" (Changes)
	jobs      map[string][]prompts.FailedJob  // failed jobs with log tails per "ref pipeline" (FailedJobsFor)
	contexts  map[string]*prompts.MRContext   // prefetched files and diff per "ref sha" (reviewContext)
	diffs     map[string][]gitlab.FileDiff    // per-file diffs per "ref from..to" (MRDiff)
	decisions map[int64]chan approvalDecision // pending approval id → channel the run goroutine waits on
	runRules  map[int64]map[string]bool       // «allow such calls until the end of the run»: run id → SimilarKey
	sessions  map[string]int64                // agent session id → the run resuming it now (one --resume at a time)
	telegram  *notify.Telegram                // notifications; disabled without a token
	username  string                          // GitLab username, cached once known (CurrentUser)
	userTried time.Time                       // last lookup attempt
	userMu    sync.Mutex                      // guards username/userTried
	flows     map[int64]*sync.Mutex           // one lock per task process (lockWorkflow)
	standMu   sync.Mutex                      // «is the stand free» and starting a stand run are one step
	stopping  bool                            // Shutdown has begun: nothing new is started
	wg        sync.WaitGroup
}

type approvalDecision struct {
	allow    bool
	remember bool
	note     string
}

// New wires the service. Only detected runners are kept.
func New(settings *config.Settings, database *db.DB, gl gitlab.Client, runners []runner.Runner) *Service {
	em, note := terminal.Detect(settings.TerminalCmd)
	s := &Service{
		Settings: settings,
		DB:       database,
		GitLab:   gl,
		Runners:  map[string]runner.Runner{},
		core: &core{
			sem:       make(chan struct{}, settings.RunConcurrency),
			cancels:   map[int64]context.CancelFunc{},
			decisions: map[int64]chan approvalDecision{},
			views:     map[int64]*worktree.Manager{},
			telegram:  notify.New(settings.TelegramBotToken, settings.TelegramChatID),
		},
	}
	s.root = s
	s.terminal, s.terminalNote = em, note
	if database != nil {
		s.applySkillSettings()
	}
	for _, r := range runners {
		if _, _, ok := r.Detect(); ok {
			s.Runners[r.Name()] = r
		}
	}
	if settings.ReportLanguage != "" {
		prompts.Language = settings.ReportLanguage
	}
	prompts.CommentStyleFile = settings.CommentStyleFile
	if settings.ProjectRoot != "" {
		s.Worktrees = s.watchFetches(&worktree.Manager{Root: settings.ProjectRoot, Dir: settings.WorktreeDir, BaseBranch: settings.BaseBranch})
	}
	s.ensureProjects()
	return s
}

// ---------------------------------------------------------------------------------- environment

// RunnerInfos lists detected runners for the UI (default first).
func (s *Service) RunnerInfos() []runner.Info {
	var out []runner.Info
	order := []string{s.Settings.DefaultRunner, "claude", "codex", "cursor", "opencode"}
	seen := map[string]bool{}
	for _, name := range order {
		r, ok := s.Runners[name]
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		path, version, _ := r.Detect()
		out = append(out, runner.Info{Name: name, Path: path, Version: version, Models: s.ModelsFor(name)})
	}
	return out
}

// DefaultProject returns (host, project path) from the project's origin remote (or GITLAB_HOST).
func (s *Service) DefaultProject() (string, string) {
	if s.project == nil {
		var pair [2]string
		if s.Settings.ProjectRoot != "" {
			if host, path, ok := gitlab.ProjectFromGitRemote(s.Settings.ProjectRoot); ok {
				pair = [2]string{host, path}
			}
		}
		if s.Settings.GitLabHost != "" {
			pair[0] = s.Settings.GitLabHost
		}
		if s.Settings.GitLabProject != "" {
			pair[1] = s.Settings.GitLabProject
		}
		s.project = &pair
	}
	return s.project[0], s.project[1]
}

// userRetry is how long a failed username lookup is not repeated (pages ask for it on every render).
const userRetry = 30 * time.Second

// CurrentUser returns the glab username ("" if unavailable). Only a successful answer is cached for good: a
// dashboard started with the VPN off learns the username once GitLab answers.
func (s *Service) CurrentUser() string {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	if s.username != "" || (!s.userTried.IsZero() && time.Since(s.userTried) < userRetry) {
		return s.username
	}
	s.userTried = time.Now()
	host, _ := s.DefaultProject()
	if name, err := s.GitLab.CurrentUser(host); err == nil {
		s.username = name
	}
	return s.username
}

// Skill resolves the project full-review skill (nil when none). Shown in the UI header.
func (s *Service) Skill() *skill.Skill { return s.SkillFor(skill.ActionReviewFull) }

// SkillFor resolves the project skill that backs a run kind (nil when the project has none: the run then
// follows CLAUDE.md / AGENTS.md plus the dashboard prompt). The lookup is repeated on every run so a
// `git pull` of the project changes behaviour without restarting the dashboard.
func (s *Service) SkillFor(kind string) *skill.Skill {
	if s.Settings.ProjectRoot == "" {
		return nil
	}
	return s.resolver().ForAction(kind).Skill
}

// SkillMap resolves every dashboard action to its project skill (for doctor and the UI).
func (s *Service) SkillMap() []skill.Resolution {
	if s.Settings.ProjectRoot == "" {
		return nil
	}
	return s.resolver().Map()
}

func (s *Service) resolver() *skill.Resolver {
	s.mu.Lock()
	names := make(map[string]string, len(s.Settings.SkillNames))
	for k, v := range s.Settings.SkillNames {
		names[k] = v
	}
	custom := make(map[string]string, len(s.Settings.CustomSkills))
	for k, v := range s.Settings.CustomSkills {
		custom[k] = v
	}
	s.mu.Unlock()
	return skill.NewWithNames(s.Settings.ProjectRoot, names).WithCustom(custom)
}

// SkillSetting is the UI override of one action: another project skill name and/or dashboard-written instructions.
type SkillSetting struct {
	Name   string // project skill name override ("" = .env / default)
	Custom bool   // use the dashboard instructions instead of a project skill
	Text   string // the instructions
}

// SkillSettings returns the UI overrides per action kind (stored in the settings table).
func (s *Service) SkillSettings() map[string]SkillSetting {
	out := map[string]SkillSetting{}
	values, _ := s.DB.SettingsWithPrefix("skill.")
	for _, action := range skill.Actions {
		out[action.Kind] = SkillSetting{
			Name:   values["skill."+action.Kind+".name"],
			Custom: values["skill."+action.Kind+".custom"] == "1",
			Text:   values["skill."+action.Kind+".text"],
		}
	}
	return out
}

// SaveSkillSetting stores the UI override of an action and applies it immediately (no restart).
func (s *Service) SaveSkillSetting(kind, name string, useCustom bool, text string) error {
	if skill.ActionFor(kind) == nil {
		return userErr("unknown action %q", kind)
	}
	name, text = strings.TrimSpace(name), strings.TrimSpace(text)
	if useCustom && text == "" {
		return userErr("custom instructions are empty: write them or switch the checkbox off")
	}
	if strings.ContainsAny(name, " /\\") {
		return userErr("skill name must be a plain agent/command/skill name, not a path")
	}
	custom := ""
	if useCustom {
		custom = "1"
	}
	for key, value := range map[string]string{"skill." + kind + ".name": name, "skill." + kind + ".custom": custom, "skill." + kind + ".text": text} {
		if err := s.DB.SetSetting(key, value); err != nil {
			return err
		}
	}
	s.applySkillSettings()
	return nil
}

// applySkillSettings merges the UI overrides into the settings the resolver and doctor read: .env values stay
// as the base, a UI name replaces the .env name, custom instructions replace the skill.
func (s *Service) applySkillSettings() {
	values, _ := s.DB.SettingsWithPrefix("skill.")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.envSkillNames == nil {
		s.envSkillNames = map[string]string{}
		for k, v := range s.Settings.SkillNames {
			s.envSkillNames[k] = v
		}
	}
	names := map[string]string{}
	for k, v := range s.envSkillNames {
		names[k] = v
	}
	custom := map[string]string{}
	for _, action := range skill.Actions {
		if name := strings.TrimSpace(values["skill."+action.Kind+".name"]); name != "" {
			names[action.Kind] = name
		}
		if values["skill."+action.Kind+".custom"] == "1" && strings.TrimSpace(values["skill."+action.Kind+".text"]) != "" {
			custom[action.Kind] = values["skill."+action.Kind+".text"]
		}
	}
	s.Settings.SkillNames, s.Settings.CustomSkills = names, custom
}

// SkillCandidates lists the agents, commands and skills found in the project (for the UI dropdown).
func (s *Service) SkillCandidates() []skill.Skill {
	if s.Settings.ProjectRoot == "" {
		return nil
	}
	return skill.NewWithNames(s.Settings.ProjectRoot, nil).Candidates()
}

// interruptedPrefix starts the error of a run cut short by a restart of the dashboard.
const interruptedPrefix = "Interrupted"

// Recover marks runs interrupted by a restart as failed and backfills token counters of old runs. Runs that were
// still waiting in the queue never started: they are kept (ResumeQueue launches them again).
func (s *Service) Recover() int64 {
	s.stopLeftAgents()
	n, _ := s.DB.FailStaleRuns(interruptedPrefix + ": the dashboard was restarted while this run was active")
	s.backfillTokens()
	return n
}

// ResumeQueue launches the runs left in the queue by the previous process, oldest first, so a queued run is never
// lost to a restart. It returns how many were re-queued.
func (s *Service) ResumeQueue() int {
	ids, _ := s.DB.QueuedRunIDs()
	for _, id := range ids {
		s.launch(id)
	}
	return len(ids)
}

// QueueInfo describes the run queue for the UI: queued runs, runs holding an agent slot, and the slot count.
type QueueInfo struct {
	Queued, Running int64
	Capacity        int
}

// Queue reports the state of the run queue.
func (s *Service) Queue() QueueInfo {
	q, r := s.DB.QueueCounts()
	return QueueInfo{Queued: q, Running: r, Capacity: cap(s.sem)}
}

// backfillTokens fills token counters for runs stored before token accounting existed (from raw_result).
func (s *Service) backfillTokens() {
	ids, err := s.DB.RunsWithoutTokens()
	if err != nil {
		return
	}
	for _, id := range ids {
		run, _ := s.DB.GetRun(id)
		if run == nil || run.RawResult == "" {
			continue
		}
		payload, err := runner.ParseClaudeJSON(run.RawResult)
		if err != nil {
			continue
		}
		u := runner.ClaudeUsage(payload)
		if u.Total() == 0 {
			continue
		}
		_ = s.DB.UpdateRun(id, map[string]any{"input_tokens": u.Input, "output_tokens": u.Output, "cache_read_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite})
	}
}

// Shutdown cancels active runs and waits briefly for workers.
func (s *Service) Shutdown() {
	s.mu.Lock()
	s.stopping = true
	for _, cancel := range s.cancels {
		cancel()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

func (s *Service) requireRoot() (string, error) {
	if s.Settings.ProjectRoot == "" {
		return "", &UserError{s.Settings.ProjectRootError}
	}
	return s.Settings.ProjectRoot, nil
}

// pickRunner resolves an agent selector — "claude", "codex:gpt-6-astra", "" for the default runner — into the runner
// and the requested model ("" = the agent's own default). The model must be one the settings offer for that runner.
func (s *Service) pickRunner(selector string) (runner.Runner, string, error) {
	name, model, _ := strings.Cut(strings.TrimSpace(selector), ":")
	if name == "" {
		name = s.Settings.DefaultRunner
	}
	r, ok := s.Runners[name]
	if !ok {
		if len(s.Runners) == 0 {
			return nil, "", userErr("no coding agent found: install Claude Code (claude), Codex (codex), Cursor CLI (cursor-agent) or opencode")
		}
		return nil, "", userErr("runner %q is not available on this machine", name)
	}
	model = strings.TrimSpace(model)
	if runner.IsDefaultModel(model) {
		return r, "", nil
	}
	if offered := s.ModelsFor(name); len(offered) > 0 && !containsStr(offered, model) {
		return nil, "", userErr("model %q is not offered for %s: set %s in .env (now: %s)", model, name, modelsVar(name), strings.Join(offered, ", "))
	}
	return r, model, nil
}

// ModelsFor lists the models the settings offer in the UI for a runner; the first one is preselected.
func (s *Service) ModelsFor(runnerName string) []string {
	switch runnerName {
	case "claude":
		return s.Settings.ClaudeModels
	case "codex":
		return s.Settings.CodexModels
	case "opencode":
		// OPENCODE_MODELS left at its default: offer what opencode itself has configured.
		if list := s.Settings.OpenCodeModels; len(list) != 1 || !runner.IsDefaultModel(list[0]) {
			return list
		}
		out := []string{"default"}
		if lister, ok := s.Runners["opencode"].(interface{ Models() []string }); ok {
			out = append(out, lister.Models()...)
		}
		return out
	}
	return nil
}

func modelsVar(runnerName string) string { return strings.ToUpper(runnerName) + "_MODELS" }

// ---------------------------------------------------------------------------------- merge requests

func (s *Service) mrFromPayload(payload map[string]any, ref gitlab.Ref) db.MergeRequest {
	return db.MergeRequest{
		GitLabHost:      ref.Host,
		ProjectPath:     ref.ProjectPath,
		IID:             gitlab.Int(payload, "iid"),
		WebURL:          firstOf(gitlab.Str(payload, "web_url"), ref.MRURL()),
		Title:           gitlab.Str(payload, "title"),
		Author:          gitlab.Str(gitlab.Nested(payload, "author"), "username"),
		SourceBranch:    gitlab.Str(payload, "source_branch"),
		TargetBranch:    gitlab.Str(payload, "target_branch"),
		State:           gitlab.Str(payload, "state"),
		HeadSHA:         gitlab.HeadSHA(payload),
		GitLabUpdatedAt: gitlab.Str(payload, "updated_at"),
		PipelineStatus:  gitlab.PipelineStatus(payload),
		Diverged:        gitlab.Int(payload, "diverged_commits_count"),
		Draft:           gitlab.Bool(payload, "draft") || gitlab.Bool(payload, "work_in_progress"),
		ChangesCount:    gitlab.Str(payload, "changes_count"),
		Labels:          gitlab.Labels(payload),
		PipelineID:      gitlab.PipelineID(payload),
		PipelineURL:     gitlab.PipelineURL(payload),
		NotesCount:      gitlab.Int(payload, "user_notes_count"),
	}
}

// fetchMR reads an MR from GitLab with its discussions, approvals and my roles, and stores it.
// manual marks MRs added by hand (they stay in the list regardless of roles).
func (s *Service) fetchMR(ref gitlab.Ref, manual bool) (*db.MergeRequest, error) {
	mr, _, err := s.fetchMRPartial(ref, manual, true)
	return mr, err
}

// fetchMRPartial is fetchMR that also reports what could not be refreshed (discussions, approvals, username):
// those values keep what was stored before instead of turning into zeros — a failed call is not "0 threads".
// freshThreads reads the discussions even when nothing says they changed (a refresh by hand, a run about to start);
// a background sync passes false and re-reads them only on a sign of change or once they are old (discussionsStale).
func (s *Service) fetchMRPartial(ref gitlab.Ref, manual, freshThreads bool) (*db.MergeRequest, string, error) {
	payload, err := s.GitLab.GetMR(ref)
	if err != nil {
		return nil, "", &UserError{err.Error()}
	}
	previous, _ := s.DB.FindMR(ref.Host, ref.ProjectPath, ref.IID)
	var problems []string
	row := s.mrFromPayload(payload, ref)
	row.Manual = manual
	var threads []gitlab.Discussion
	haveThreads := false
	if previous != nil {
		row.Unresolved = previous.Unresolved
	}
	if freshThreads || s.discussionsStale(previous, &row) {
		if threads, err = s.GitLab.Discussions(ref); err == nil {
			haveThreads = true
			row.Unresolved = gitlab.Unresolved(threads)
		} else {
			problems = append(problems, "обсуждения: "+err.Error())
		}
	}
	me := s.CurrentUser()
	var approvedBy *[]string
	if approvals, err := s.GitLab.GetApprovals(ref); err == nil {
		approvedBy = &approvals.ApprovedBy
		row.ApprovalsGiven, row.ApprovalsRequired = approvals.Given, approvals.Required
		row.ApprovedByMe = me != "" && contains(approvals.ApprovedBy, me)
	} else {
		problems = append(problems, "одобрения: "+err.Error())
		if previous != nil {
			row.ApprovalsGiven, row.ApprovalsRequired, row.ApprovedByMe = previous.ApprovalsGiven, previous.ApprovalsRequired, previous.ApprovedByMe
		}
	}
	if me == "" && previous != nil {
		// Without the username my roles cannot be told: keep the stored ones (an empty set would drop the MR).
		row.MyRoles, row.ApprovedByMe = previous.MyRoles, previous.ApprovedByMe
	}
	if me != "" {
		var roles []string
		if row.Author == me {
			roles = append(roles, "author")
		}
		if contains(gitlab.Usernames(payload, "assignees"), me) {
			roles = append(roles, "assignee")
		}
		if contains(gitlab.Usernames(payload, "reviewers"), me) {
			roles = append(roles, "reviewer")
		}
		row.MyRoles = strings.Join(roles, ",")
	}
	mr, err := s.DB.UpsertMR(row)
	s.assignMR(mr)
	if err == nil {
		s.noteLinkedMR(mr)
	}
	if err == nil && haveThreads {
		s.storeDiscussions(mr, threads)
	}
	if err == nil && mr.Closed() {
		_, _ = s.DB.ArchiveFindings(mr.ID) // merged or closed: its open findings are history now
	}
	if err == nil {
		details := db.MRDetails{Reviewers: gitlab.Usernames(payload, "reviewers"), Assignees: gitlab.Usernames(payload, "assignees"),
			HasConflicts: gitlab.Bool(payload, "has_conflicts"), MergeStatus: gitlab.Str(payload, "detailed_merge_status")}
		if approvedBy != nil {
			details.ApprovedBy = *approvedBy
		} else {
			details.ApprovedBy = s.DB.MRDetailsOf(mr.ID).ApprovedBy // approvals could not be read: keep the names
		}
		_ = s.DB.SetMRDetails(mr.ID, details)
	}
	return mr, strings.Join(problems, "; "), err
}

// AddMR adds a merge request by URL / short reference (kept in the list until removed by hand).
func (s *Service) AddMR(reference string) (*db.MergeRequest, error) {
	host, project := s.DefaultProject()
	ref, err := gitlab.ParseMRRef(reference, host, project)
	if err != nil {
		return nil, &UserError{err.Error()}
	}
	return s.fetchMR(ref, true)
}

// RefreshMR re-reads a merge request from GitLab.
func (s *Service) RefreshMR(id int64) (*db.MergeRequest, error) {
	if v := s.forMR(id); v != s {
		return v.RefreshMR(id)
	}
	mr, err := s.DB.GetMR(id)
	if err != nil || mr == nil {
		return nil, userErr("merge request #%d is not in the dashboard", id)
	}
	return s.fetchMR(gitlab.Ref{Host: mr.GitLabHost, ProjectPath: mr.ProjectPath, IID: mr.IID}, false)
}

// SyncResult reports a sync.
type SyncResult struct {
	Username string
	Synced   int
	Pruned   int // MRs that no longer concern me and had no runs: removed
	Archived int // MRs that no longer concern me but have runs: kept in the history
	Project  string
	Duration time.Duration
	// Problems lists MRs that could not be refreshed fully (the stored values were kept), for the sync indicator.
	Problems []string
}

// syncConcurrency is how many glab processes a sync runs at once (each MR costs three API calls of ~0.7 s).
const syncConcurrency = 6

// SyncMRs pulls open MRs where the current user has one of the configured roles. Syncs never overlap: a press
// of the button during a background sync waits for it and then syncs again.
func (s *Service) SyncMRs() (SyncResult, error) {
	s.mrSync.Lock()
	defer s.mrSync.Unlock()
	host, project := s.DefaultProject()
	if host == "" {
		return SyncResult{}, userErr("GitLab host is unknown: set GITLAB_HOST or make sure the project has an origin remote")
	}
	username := s.CurrentUser()
	if username == "" {
		return SyncResult{}, userErr("glab is not authenticated for %s (run `glab auth login --hostname %s`)", host, host)
	}
	// GITLAB_SYNC_ONLY_PROJECT: the MRs of every project's GitLab project; otherwise every MR of mine on the host.
	type listing struct{ host, filter string }
	listings := []listing{{host, ""}}
	if s.Settings.GitLabSyncOnlyProject {
		listings = []listing{{host, project}}
		for _, p := range s.Projects() {
			if p.ID == s.root.ProjectID {
				continue
			}
			if h, path := s.ForProject(p.ID).DefaultProject(); h != "" && path != "" {
				listings = append(listings, listing{h, path})
			}
		}
	}
	var items []map[string]any
	var filters []string
	for i, l := range listings {
		list, err := s.GitLab.ListOpenMRs(l.host, username, s.Settings.GitLabSyncRoles, l.filter)
		if err != nil {
			if i == 0 {
				return SyncResult{}, &UserError{err.Error()}
			}
			continue // another project's listing failed: its known MRs are still refreshed one by one below
		}
		items = append(items, list...)
		filters = append(filters, firstOf(l.filter, "*"))
	}
	started := time.Now()
	result := SyncResult{Username: username, Project: strings.Join(filters, ", ")}
	// Every MR GitLab lists for me plus every open MR already in the dashboard is refreshed individually (the
	// list payload lacks pipeline/divergence/approval details), then classified: still mine → main list; no
	// longer mine (approved by me, role removed, merged/closed) → history when it has runs, otherwise removed.
	// Merged/closed MRs already in the history are not refreshed again: they do not change.
	refs := map[string]gitlab.Ref{}
	for _, item := range items {
		itemHost, itemProject, ok := gitlab.ProjectPathOf(item, "!")
		if !ok {
			itemHost, itemProject = host, project
		}
		ref := gitlab.Ref{Host: itemHost, ProjectPath: itemProject, IID: gitlab.Int(item, "iid")}
		refs[fmt.Sprintf("%s|%s|%d", ref.Host, ref.ProjectPath, ref.IID)] = ref
	}
	known, _ := s.DB.ListMRs()
	for _, mr := range known {
		key := fmt.Sprintf("%s|%s|%d", mr.GitLabHost, mr.ProjectPath, mr.IID)
		if _, ok := refs[key]; !ok && !mr.Closed() {
			refs[key] = gitlab.Ref{Host: mr.GitLabHost, ProjectPath: mr.ProjectPath, IID: mr.IID}
		}
	}
	s.CurrentUser() // resolve once before the workers start
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncConcurrency)
	for _, ref := range refs {
		wg.Add(1)
		go func(ref gitlab.Ref) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fresh, partial, err := s.fetchMRPartial(ref, false, false)
			if err != nil || partial != "" {
				mu.Lock()
				result.Problems = append(result.Problems, fmt.Sprintf("!%d: %s", ref.IID, firstOf(partial, errText(err))))
				mu.Unlock()
			}
			if err != nil {
				return
			}
			if !fresh.Relevant() {
				s.dropReviewWorktree(fresh) // merged, closed, approved, hidden or no longer mine: the checkout is not needed
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case fresh.Relevant():
				result.Synced++
			case fresh.Hidden || s.DB.CountRunsForMR(fresh.ID) > 0:
				result.Archived++
			default:
				if active, _ := s.DB.ActiveRunForMR(fresh.ID); active != nil {
					result.Archived++
					return
				}
				if err := s.DB.DeleteMR(fresh.ID); err == nil {
					result.Pruned++
				}
			}
		}(ref)
	}
	wg.Wait()
	result.Duration = time.Since(started)
	return result, nil
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// DeleteMR removes an MR for good, with its runs (cancelling an active run first).
func (s *Service) DeleteMR(id int64) error {
	if active, _ := s.DB.ActiveRunForMR(id); active != nil {
		s.Cancel(active.ID)
	}
	if mr, _ := s.DB.GetMR(id); mr != nil {
		s.dropReviewWorktree(mr)
	}
	return s.DB.DeleteMR(id)
}

// HideMR moves an MR into the history (its runs are kept); an active run is stopped.
func (s *Service) HideMR(id int64) error {
	if v := s.forMR(id); v != s {
		return v.HideMR(id)
	}
	if mr, _ := s.DB.GetMR(id); mr == nil {
		return userErr("merge request #%d is not in the dashboard", id)
	}
	if active, _ := s.DB.ActiveRunForMR(id); active != nil {
		s.Cancel(active.ID)
	}
	if err := s.DB.SetMRHidden(id, true); err != nil {
		return err
	}
	mr, _ := s.DB.GetMR(id)
	s.dropReviewWorktree(mr)
	return nil
}

// UnhideMR brings a hidden MR back to the main list (as long as it still concerns me).
func (s *Service) UnhideMR(id int64) error {
	if mr, _ := s.DB.GetMR(id); mr == nil {
		return userErr("merge request #%d is not in the dashboard", id)
	}
	return s.DB.SetMRHidden(id, false)
}

// SetMRSeen marks an MR as seen (it dims and sinks to the end of the list) or clears the mark. The mark also
// clears itself on the next sync/refresh that brings new commits or discussions.
func (s *Service) SetMRSeen(id int64, seen bool) error {
	if mr, _ := s.DB.GetMR(id); mr == nil {
		return userErr("merge request #%d is not in the dashboard", id)
	}
	return s.DB.SetMRSeen(id, seen)
}

// ---------------------------------------------------------------------------------- issues

func (s *Service) fetchIssue(ref gitlab.Ref) (*db.Issue, error) {
	payload, err := s.GitLab.GetIssue(ref)
	if err != nil {
		return nil, &UserError{err.Error()}
	}
	issue, err := s.DB.UpsertIssue(issueFromPayload(payload, ref))
	s.assignIssue(issue)
	if err == nil {
		s.refreshIssueLinks(issue, ref)
		s.UpdateIssueStage(issue.ID)
		issue, _ = s.DB.GetIssue(issue.ID)
	}
	return issue, err
}

func issueFromPayload(payload map[string]any, ref gitlab.Ref) db.Issue {
	return db.Issue{
		GitLabHost:      ref.Host,
		ProjectPath:     ref.ProjectPath,
		IID:             gitlab.Int(payload, "iid"),
		WebURL:          firstOf(gitlab.Str(payload, "web_url"), ref.IssueURL()),
		Title:           gitlab.Str(payload, "title"),
		Description:     gitlab.Str(payload, "description"),
		Author:          gitlab.Str(gitlab.Nested(payload, "author"), "username"),
		State:           gitlab.Str(payload, "state"),
		Labels:          gitlab.Labels(payload),
		GitLabUpdatedAt: gitlab.Str(payload, "updated_at"),
		Assignees:       strings.Join(gitlab.Usernames(payload, "assignees"), ","),
	}
}

// AddIssue adds an issue by URL / short reference.
func (s *Service) AddIssue(reference string) (*db.Issue, error) {
	host, project := s.DefaultProject()
	ref, err := gitlab.ParseIssueRef(reference, host, project)
	if err != nil {
		return nil, &UserError{err.Error()}
	}
	return s.fetchIssue(ref)
}

// RefreshIssue re-reads an issue.
func (s *Service) RefreshIssue(id int64) (*db.Issue, error) {
	if v := s.forIssue(id); v != s {
		return v.RefreshIssue(id)
	}
	issue, err := s.DB.GetIssue(id)
	if err != nil || issue == nil {
		return nil, userErr("issue #%d is not in the dashboard", id)
	}
	if issue.Local() { // nothing to read from GitLab: only the MRs of its branch
		s.refreshLocalLinks(issue)
		s.UpdateIssueStage(issue.ID)
		return s.DB.GetIssue(id)
	}
	return s.fetchIssue(gitlab.Ref{Host: issue.GitLabHost, ProjectPath: issue.ProjectPath, IID: issue.IID})
}

// SyncIssues pulls open issues assigned to the current user (never two at once, like SyncMRs). Tasks reassigned to
// somebody else are refreshed too and stay (they may have been added by hand): the list hides them behind «Мои».
func (s *Service) SyncIssues() (SyncResult, error) {
	s.issueSync.Lock()
	defer s.issueSync.Unlock()
	host, project := s.DefaultProject()
	if host == "" {
		return SyncResult{}, userErr("GitLab host is unknown: set GITLAB_HOST or make sure the project has an origin remote")
	}
	username := s.CurrentUser()
	if username == "" {
		return SyncResult{}, userErr("glab is not authenticated for %s", host)
	}
	// Tasks live wherever the team tracks them (often not in the code repository): by default every project where
	// I am the assignee; GITLAB_ISSUE_PROJECTS narrows it. A single project goes into the API call, several are
	// filtered client-side.
	wanted := map[string]bool{}
	for _, p := range s.Settings.GitLabIssueProjects {
		wanted[strings.ToLower(strings.Trim(p, "/"))] = true
	}
	// Other projects add their trackers (the default project with no list means «every tracker» already).
	if len(wanted) > 0 {
		for _, p := range s.Projects() {
			if p.ID == s.root.ProjectID {
				continue
			}
			for _, tracker := range append(p.IssueProjectList(), p.ProjectPath) {
				if tracker != "" {
					wanted[strings.ToLower(strings.Trim(tracker, "/"))] = true
				}
			}
		}
	}
	filter := ""
	if len(wanted) == 1 && len(s.Settings.GitLabIssueProjects) == 1 {
		filter = s.Settings.GitLabIssueProjects[0] // as written in .env (wanted holds it lower-cased)
	} else if len(wanted) == 1 {
		for only := range wanted {
			filter = only
		}
	}
	items, err := s.GitLab.ListOpenIssues(host, username, filter)
	if err != nil {
		return SyncResult{}, &UserError{err.Error()}
	}
	result := SyncResult{Username: username, Project: firstOf(filter, "*")}
	started := time.Now()
	listed := map[string]bool{}
	var open []*db.Issue // open tasks, whose linked MRs are brought up to date at the end
	for _, item := range items {
		itemHost, itemProject, ok := gitlab.ProjectPathOf(item, "#")
		if !ok {
			itemHost, itemProject = host, project
		}
		if len(wanted) > 0 && !wanted[strings.ToLower(itemProject)] {
			continue
		}
		ref := gitlab.Ref{Host: itemHost, ProjectPath: itemProject, IID: gitlab.Int(item, "iid")}
		listed[issueKey(ref.Host, ref.ProjectPath, ref.IID)] = true
		if issue, err := s.DB.UpsertIssue(issueFromPayload(item, ref)); err == nil {
			s.assignIssue(issue)
			result.Synced++
			open = append(open, issue)
		}
	}
	// GitLab only lists open issues, so an issue that disappeared from the listing was closed, reassigned or
	// added by hand: each one is refreshed individually, otherwise a task closed after the last sync would sit
	// in the list for ever. A closed issue leaves the list — with runs it stays in the database (its history is
	// worth keeping), without runs it is removed. Issues already known to be closed are not fetched again.
	known, _ := s.DB.ListIssues()
	var stale []db.Issue
	for _, item := range known {
		if item.Local() && !item.Closed() { // nothing to read from GitLab but the MRs of its branch
			open = append(open, &item.Issue)
		}
		if listed[issueKey(item.GitLabHost, item.ProjectPath, item.IID)] || item.Closed() || item.Local() {
			continue
		}
		stale = append(stale, item.Issue)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncConcurrency)
	for _, item := range stale {
		wg.Add(1)
		go func(item db.Issue) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ref := gitlab.Ref{Host: item.GitLabHost, ProjectPath: item.ProjectPath, IID: item.IID}
			payload, err := s.GitLab.GetIssue(ref)
			if err != nil {
				return
			}
			fresh, err := s.DB.UpsertIssue(issueFromPayload(payload, ref))
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !fresh.Closed():
				result.Synced++
				open = append(open, fresh)
			case s.DB.CountRunsForIssue(fresh.ID) > 0:
				result.Archived++
				s.UpdateIssueStage(fresh.ID)
			default:
				if err := s.DB.DeleteIssue(fresh.ID); err == nil {
					result.Pruned++
				}
			}
		}(item)
	}
	wg.Wait()
	for _, issue := range open {
		wg.Add(1)
		go func(issue *db.Issue) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s.syncIssueLinks(issue)
		}(issue)
	}
	wg.Wait()
	result.Duration = time.Since(started)
	return result, nil
}

func issueKey(host, projectPath string, iid int64) string {
	return fmt.Sprintf("%s|%s|%d", host, projectPath, iid)
}

// DeleteIssue removes an issue (cancelling an active run first).
func (s *Service) DeleteIssue(id int64) error {
	if active, _ := s.DB.ActiveRunForIssue(id); active != nil {
		s.Cancel(active.ID)
	}
	return s.DB.DeleteIssue(id)
}

// ---------------------------------------------------------------------------------- starting runs

// StartReview queues a quick/full/verify review of an MR.
// StartReview queues a review run. continueRunID > 0 starts it inside the agent session of that earlier run
// of the same MR (the developer's choice of context); 0 = new chat.
func (s *Service) StartReview(mrID int64, kind, runnerName string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartReview(mrID, kind, runnerName, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	switch kind {
	case db.KindReviewQuick, db.KindReviewFull, db.KindReviewVerify:
	default:
		return 0, userErr("unknown review kind %q", kind)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	prev, err := s.continuation(continueRunID, &mrID, nil, s.reviewDirs(mr)...)
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	run := db.Run{Kind: kind, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, SkillIdentifier: skillID(s.SkillFor(kind)), ContinueRunID: runIDPtr(prev),
		Notes: mr.ReviewFocus} // the MR's «на что обратить внимание», as it was when the review started
	if kind == db.KindReviewVerify {
		base, _ := s.DB.LatestDoneReview(mrID)
		if base == nil {
			return 0, userErr("nothing to verify yet: run a quick or full review first")
		}
		run.BaseRunID = &base.ID
	}
	return s.enqueue(run)
}

// StartVerifyFinding queues a read-only mini run that re-examines one finding of the MR's review («Проверить
// замечание»). Several finding checks may run in parallel; a review of the same MR must not be active.
func (s *Service) StartVerifyFinding(mrID, findingID int64, runnerName string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartVerifyFinding(mrID, findingID, runnerName, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	finding, _ := s.DB.GetFinding(findingID)
	if finding == nil {
		return 0, userErr("finding #%d not found", findingID)
	}
	origin, _ := s.DB.GetRun(finding.RunID)
	if origin == nil || origin.MRID == nil || *origin.MRID != mrID {
		return 0, userErr("finding #%d does not belong to this merge request", findingID)
	}
	if finding.Status != "open" {
		return 0, userErr("finding #%d is not open (%s); reopen it first", findingID, finding.Status)
	}
	current, _ := s.DB.GetMR(mrID)
	prev, err := s.continuation(continueRunID, &mrID, nil, s.reviewDirs(current)...)
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil && !active.IsSideCheck() {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	if active, _ := s.DB.ActiveFindingCheck(findingID); active != nil {
		return 0, userErr("this finding is already being checked (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	fid := finding.ID
	return s.enqueue(db.Run{Kind: db.KindVerifyFinding, MRID: &mr.ID, FindingID: &fid, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model,
		SkillIdentifier: skillID(s.SkillFor(db.KindVerifyFinding)), ContinueRunID: runIDPtr(prev)})
}

// StartThreadCheck queues a read-only mini run that looks into one GitLab thread of the MR («Исследовать тред»), with
// the developer's note on what to find out. Like finding checks, several may run together, but not next to a review.
func (s *Service) StartThreadCheck(mrID, threadID int64, runnerName, note string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartThreadCheck(mrID, threadID, runnerName, note, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	thread, _ := s.DB.GetMRDiscussion(threadID)
	if thread == nil || thread.MRID != mrID {
		return 0, userErr("тред #%d не найден в этом MR", threadID)
	}
	current, _ := s.DB.GetMR(mrID)
	prev, err := s.continuation(continueRunID, &mrID, nil, s.reviewDirs(current)...)
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil && !active.IsSideCheck() {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	if checks, _ := s.DB.ThreadChecks(mrID); checks[threadID] != nil && checks[threadID].Active() {
		return 0, userErr("этот тред уже исследуется (#%d)", checks[threadID].ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	sel, _ := json.Marshal(db.Selection{Threads: []int64{threadID}})
	return s.enqueue(db.Run{Kind: db.KindThreadCheck, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, Notes: strings.TrimSpace(note),
		SelectionJSON: string(sel), SkillIdentifier: skillID(s.SkillFor(db.KindThreadCheck)), ContinueRunID: runIDPtr(prev)})
}

// TerminalAvailable reports whether «Открыть в терминале» can work here, with the reason when it cannot.
func (s *Service) TerminalAvailable() (bool, string) {
	if s.terminal == nil {
		return false, s.terminalNote
	}
	if !terminal.GraphicalSession() {
		return false, "the dashboard runs without a graphical session (DISPLAY / WAYLAND_DISPLAY unset), so it cannot open windows"
	}
	return true, s.terminal.Name
}

// TerminalDir is the directory a run's terminal opens in: its workspace when it still exists, else the project root.
func (s *Service) TerminalDir(run *db.Run) string {
	if run.WorkDir != "" && dirExists(run.WorkDir) {
		return run.WorkDir
	}
	return s.Settings.ProjectRoot
}

// ResumeCommand is the interactive command that continues the run's agent session ("" when there is none).
func (s *Service) ResumeCommand(run *db.Run) string {
	if run == nil || run.SessionID == "" {
		return ""
	}
	bin := run.Runner
	switch run.Runner {
	case "claude":
		bin = s.Settings.ClaudeBin
	case "codex":
		bin = s.Settings.CodexBin
	case "cursor":
		bin = "cursor-agent"
	case "opencode":
		bin = s.Settings.OpenCodeBin
	}
	return terminal.ResumeCommand(run.Runner, bin, run.SessionID, sessionModel(run))
}

// sessionModel is the model the run's session was executed on, for continuing it on the same one: the model the
// agent reported that matches the developer's pick (the exact id rather than an alias), else the pick itself,
// else — for a run on the agent's default — the model that did most of the work. "" when nothing is known.
func sessionModel(run *db.Run) string {
	var used []string
	for _, m := range strings.Split(run.Model, ",") {
		if m = strings.TrimSpace(m); m != "" {
			used = append(used, m)
		}
	}
	if !runner.IsDefaultModel(run.RequestedModel) {
		for _, m := range used {
			if strings.Contains(strings.ToLower(m), strings.ToLower(run.RequestedModel)) {
				return m
			}
		}
		return run.RequestedModel
	}
	if len(used) > 0 {
		return used[0]
	}
	return ""
}

// TerminalCommand is the full shell line a developer can paste: cd into the run's directory and resume the session.
func (s *Service) TerminalCommand(run *db.Run) string {
	dir := s.TerminalDir(run)
	if resume := s.ResumeCommand(run); resume != "" {
		return "cd " + terminal.Quote(dir) + " && " + resume
	}
	return "cd " + terminal.Quote(dir)
}

// OpenTerminal opens a terminal window for a run: in its directory, continuing the agent session when resume is
// set and the run has finished with a session id. Returns the command that was started inside the terminal.
func (s *Service) OpenTerminal(runID int64, resume bool) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.OpenTerminal(runID, resume)
	}
	run, _ := s.DB.GetRun(runID)
	if run == nil {
		return "", userErr("run #%d not found", runID)
	}
	if ok, why := s.TerminalAvailable(); !ok {
		return "", userErr("cannot open a terminal: %s", why)
	}
	command := ""
	if resume {
		if run.Active() {
			return "", userErr("the session is still running; wait for it to finish, then continue it in the terminal")
		}
		command = s.ResumeCommand(run)
		if command == "" {
			return "", userErr("this run has no resumable session (the %s agent did not report one)", run.Runner)
		}
	}
	dir := s.TerminalDir(run)
	if dir == "" {
		return "", userErr("project root is unknown")
	}
	if err := s.terminal.Open(dir, terminal.ShellCommand(command)); err != nil {
		return "", &UserError{err.Error()}
	}
	if command == "" {
		return "cd " + terminal.Quote(dir), nil
	}
	return "cd " + terminal.Quote(dir) + " && " + command, nil
}

// Changes summarises what happened on the MR since a reviewed SHA (compare API), cached per SHA pair.
func (s *Service) Changes(mr *db.MergeRequest, fromSHA string) *gitlab.Changes {
	if mr == nil || fromSHA == "" || mr.HeadSHA == "" || fromSHA == mr.HeadSHA {
		return nil
	}
	key := fmt.Sprintf("%s/%s!%d %s..%s", mr.GitLabHost, mr.ProjectPath, mr.IID, fromSHA, mr.HeadSHA)
	s.mu.Lock()
	cached, ok := s.changes[key]
	s.mu.Unlock()
	if ok {
		return &cached
	}
	changes, err := s.GitLab.Compare(gitlab.Ref{Host: mr.GitLabHost, ProjectPath: mr.ProjectPath, IID: mr.IID}, fromSHA, mr.HeadSHA)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	if s.changes == nil {
		s.changes = map[string]gitlab.Changes{}
	}
	s.changes[key] = changes
	s.mu.Unlock()
	return &changes
}

// ReviewDir is the directory review-like runs of an MR work in: the read-only worktree at the head SHA when
// REVIEW_WORKTREE is on, else the project root. It does not create anything (see prepareReviewDir).
func (s *Service) ReviewDir(mr *db.MergeRequest) string {
	if mr == nil || !s.Settings.ReviewWorktree || s.Worktrees == nil || mr.HeadSHA == "" {
		return s.Settings.ProjectRoot
	}
	return s.Worktrees.ReviewPath(mr.Ref())
}

// prepareReviewDir materialises the review worktree at the MR head. A failure fails the run: the project root
// holds other code than the MR head, and a review of the wrong code is worse than none.
func (s *Service) prepareReviewDir(ctx context.Context, runID int64, mr *db.MergeRequest, logln func(string)) (string, error) {
	dir := s.ReviewDir(mr)
	if dir == s.Settings.ProjectRoot {
		return dir, nil
	}
	// Claim the directory first: the janitor keeps a review worktree that an active run has claimed.
	_ = s.DB.UpdateRun(runID, map[string]any{"work_dir": dir})
	_ = s.DB.AddRunEvent(runID, "workspace", "worktree", "review "+shortSHA(mr.HeadSHA))
	path, err := s.Worktrees.PrepareDetached(ctx, mr.Ref(), mr.SourceBranch, mr.HeadSHA, logln)
	if err != nil {
		return "", fmt.Errorf("не удалось подготовить код MR на %s: %w", shortSHA(mr.HeadSHA), err)
	}
	return path, nil
}

// rejectedFor lists the findings the developer rejected on an MR for the review prompts.
func (s *Service) rejectedFor(mrID int64) []prompts.RejectedFinding {
	list, _ := s.DB.RejectedFindings(mrID)
	var out []prompts.RejectedFinding
	for _, f := range list {
		out = append(out, prompts.RejectedFinding{Status: f.Status, Severity: f.Severity, File: f.File, Line: f.Line, Title: f.Title})
	}
	return out
}

// shortSHA is the 10-character prefix of a commit id.
func shortSHA(sha string) string { return sha[:min(10, len(sha))] }

// prepareFailed ends a run whose code could not be prepared: cancelled when the developer stopped it meanwhile.
func (s *Service) prepareFailed(ctx context.Context, runID int64, err error) {
	if ctx.Err() != nil {
		s.cancelled(runID, "Cancelled while preparing the code")
		return
	}
	s.fail(runID, err.Error())
}

// Progress notes of a run before the agent reports its own.
const (
	progressPreparing = "готовлю код"
	progressStarting  = "запускаю агента"
)

func (s *Service) cancelled(runID int64, message string) {
	_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusCancelled, "error": message, "finished_at": db.Now(), "progress": ""})
}

// reviewContext prefetches what a review needs from GitLab: changed files and the diff, cached per head SHA, and
// the unresolved discussions as they are right now. worktree names the read-only checkout the run uses ("" when the project root).
func (s *Service) reviewContext(mr *db.MergeRequest, worktree string) *prompts.MRContext {
	key := fmt.Sprintf("%s/%s!%d %s", mr.GitLabHost, mr.ProjectPath, mr.IID, mr.HeadSHA)
	s.mu.Lock()
	cached, ok := s.contexts[key]
	s.mu.Unlock()
	if !ok {
		ref := gitlab.Ref{Host: mr.GitLabHost, ProjectPath: mr.ProjectPath, IID: mr.IID}
		ctx := &prompts.MRContext{}
		diffs, err := s.GitLab.MRDiffs(ref)
		if err != nil {
			return &prompts.MRContext{Worktree: worktreeOrEmpty(worktree, s.Settings.ProjectRoot)}
		}
		var full strings.Builder
		for _, d := range diffs {
			change := "M"
			switch {
			case d.New:
				change = "A"
			case d.Deleted:
				change = "D"
			case d.Renamed:
				change = "R " + d.OldPath + " ->"
			}
			ctx.Files = append(ctx.Files, prompts.FileChange{Path: d.NewPath, Change: change})
			fmt.Fprintf(&full, "--- a/%s\n+++ b/%s\n%s\n", d.OldPath, d.NewPath, strings.TrimRight(d.Diff, "\n"))
		}
		if max := s.Settings.PrefetchMaxDiffChars; max > 0 && full.Len() <= max {
			ctx.Diff = strings.TrimSpace(full.String())
		} else {
			ctx.DiffTruncated = true
		}
		s.mu.Lock()
		if s.contexts == nil {
			s.contexts = map[string]*prompts.MRContext{}
		}
		s.contexts[key] = ctx
		s.mu.Unlock()
		cached = ctx
	}
	copy := *cached
	copy.Worktree = worktreeOrEmpty(worktree, s.Settings.ProjectRoot)
	// The threads are not part of the cache: people answer and resolve them while the head stays the same.
	copy.Threads = s.promptThreads(mr)
	return &copy
}

// protectDirs lists the directories a read-only run must not write to (project root and the review worktree).
func protectDirs(root, dir string) []string {
	if dir == "" || dir == root {
		return []string{root}
	}
	return []string{root, dir}
}

func worktreeOrEmpty(dir, root string) string {
	if dir == "" || dir == root {
		return ""
	}
	return dir
}

// FailedJobsFor returns the failed jobs of the MR's head pipeline with the tail of each log (cached per pipeline).
// nil when the pipeline is not failed or unknown.
func (s *Service) FailedJobsFor(mr *db.MergeRequest) []prompts.FailedJob {
	if mr == nil || mr.PipelineStatus != "failed" || mr.PipelineID == 0 {
		return nil
	}
	key := fmt.Sprintf("%s/%s!%d pipeline %d", mr.GitLabHost, mr.ProjectPath, mr.IID, mr.PipelineID)
	s.mu.Lock()
	cached, ok := s.jobs[key]
	s.mu.Unlock()
	if ok {
		return cached
	}
	ref := gitlab.Ref{Host: mr.GitLabHost, ProjectPath: mr.ProjectPath, IID: mr.IID}
	list, err := s.GitLab.FailedJobs(ref, mr.PipelineID)
	if err != nil {
		return nil
	}
	var out []prompts.FailedJob
	for _, j := range list {
		trace, _ := s.GitLab.JobTrace(ref, j.ID, 200)
		out = append(out, prompts.FailedJob{Name: j.Name, Stage: j.Stage, FailureReason: j.FailureReason, AllowFailure: j.AllowFailure, WebURL: j.WebURL, Trace: trace})
	}
	s.mu.Lock()
	if s.jobs == nil {
		s.jobs = map[string][]prompts.FailedJob{}
	}
	s.jobs[key] = out
	s.mu.Unlock()
	return out
}

// StartCIAnalyze queues a read-only run that explains why the MR's head pipeline failed («Разобрать ошибки CI»).
func (s *Service) StartCIAnalyze(mrID int64, runnerName string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartCIAnalyze(mrID, runnerName, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	current, _ := s.DB.GetMR(mrID)
	prev, err := s.continuation(continueRunID, &mrID, nil, s.reviewDirs(current)...)
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	if mr.PipelineStatus != "failed" || mr.PipelineID == 0 {
		return 0, userErr("the head pipeline of !%d is not failed (%s)", mr.IID, firstOf(mr.PipelineStatus, "unknown"))
	}
	return s.enqueue(db.Run{Kind: db.KindCIAnalyze, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, SkillIdentifier: skillID(s.SkillFor(db.KindCIAnalyze)), ContinueRunID: runIDPtr(prev)})
}

// StartCIFix queues an edit run in the MR worktree that fixes what makes the head pipeline fail («Исправить CI»).
// analysisRunID (0 = none) hands the summary of an earlier CI analysis to the agent.
func (s *Service) StartCIFix(mrID int64, runnerName string, analysisRunID, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartCIFix(mrID, runnerName, analysisRunID, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	if err := s.requireFixRights(mr); err != nil {
		return 0, err
	}
	if mr.SourceBranch == "" {
		return 0, userErr("the merge request has no source branch")
	}
	if mr.PipelineStatus != "failed" || mr.PipelineID == 0 {
		return 0, userErr("the head pipeline of !%d is not failed (%s)", mr.IID, firstOf(mr.PipelineStatus, "unknown"))
	}
	prev, err := s.continuation(continueRunID, &mrID, nil, s.Worktrees.Path(mr.SourceBranch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	var base *int64
	if analysisRunID > 0 {
		if analysis, _ := s.DB.GetRun(analysisRunID); analysis != nil && analysis.Kind == db.KindCIAnalyze && analysis.MRID != nil && *analysis.MRID == mrID {
			base = &analysis.ID
		}
	}
	run := db.Run{Kind: db.KindCIFix, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, BaseRunID: base, ContinueRunID: runIDPtr(prev),
		Branch: mr.SourceBranch, WorkDir: s.Worktrees.Path(mr.SourceBranch), SkillIdentifier: skillID(s.SkillFor(db.KindCIFix))}
	return s.enqueue(run)
}

// StartFixFindings queues an edit run in the MR worktree that addresses the findings and reviewer discussions the
// developer selected («Исправить выбранные»). Own MRs only: the branch will be pushed to the MR.
func (s *Service) StartFixFindings(mrID int64, runnerName, notes string, sel db.Selection, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartFixFindings(mrID, runnerName, notes, sel, continueRunID)
	}
	findingIDs, discussionIDs := sel.Findings, sel.Discussions
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if len(findingIDs)+len(discussionIDs)+len(sel.Threads) == 0 {
		return 0, userErr("select at least one finding or discussion")
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	if err := s.requireFixRights(mr); err != nil {
		return 0, err
	}
	if mr.SourceBranch == "" {
		return 0, userErr("the merge request has no source branch")
	}
	for _, id := range findingIDs {
		f, _ := s.DB.GetFinding(id)
		if f == nil {
			return 0, userErr("finding #%d not found", id)
		}
		if origin, _ := s.DB.GetRun(f.RunID); origin == nil || origin.MRID == nil || *origin.MRID != mrID {
			return 0, userErr("finding #%d does not belong to this merge request", id)
		}
		if f.Status != "open" {
			return 0, userErr("finding #%d is not open (%s)", id, f.Status)
		}
		if f.CheckStatus == "fixed" {
			return 0, userErr("finding #%d is not open for fixing: the agent already fixed it, a verify of the MR confirms the fix", id)
		}
	}
	for _, id := range discussionIDs {
		d, _ := s.DB.GetDiscussion(id)
		if d == nil {
			return 0, userErr("discussion #%d not found", id)
		}
		if origin, _ := s.DB.GetRun(d.RunID); origin == nil || origin.MRID == nil || *origin.MRID != mrID {
			return 0, userErr("discussion #%d does not belong to this merge request", id)
		}
	}
	for _, id := range sel.Threads {
		d, _ := s.DB.GetMRDiscussion(id)
		if d == nil {
			return 0, userErr("thread #%d not found: the discussions were refreshed, reload the page", id)
		}
		if d.MRID != mrID {
			return 0, userErr("thread #%d does not belong to this merge request", id)
		}
		if !d.Open() {
			return 0, userErr("the thread of @%s is already resolved", d.Author)
		}
	}
	prev, err := s.continuation(continueRunID, &mrID, nil, s.Worktrees.Path(mr.SourceBranch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	selection, _ := json.Marshal(sel)
	run := db.Run{Kind: db.KindFixFindings, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, Notes: notes, SelectionJSON: string(selection), ContinueRunID: runIDPtr(prev),
		Branch: mr.SourceBranch, WorkDir: s.Worktrees.Path(mr.SourceBranch), SkillIdentifier: skillID(s.SkillFor(db.KindFixFindings))}
	return s.enqueue(run)
}

// StandSkill is the project skill that explains how to reach the developer's stand (nil when the project has none).
func (s *Service) StandSkill() *skill.Skill {
	if s.Settings.ProjectRoot == "" {
		return nil
	}
	return skill.NewWithNames(s.Settings.ProjectRoot, nil).StandSkill(s.Settings.StandSkill)
}

// StartStandTest queues an edit run in a worktree of the MR branch that deploys the MR to the developer's stand,
// runs tests there and writes/runs an emulation script («Проверить на стенде»). Needs a stand-access skill in the
// project (STAND_SKILL or detected) or a dedicated stand_test skill.
func (s *Service) StartStandTest(mrID int64, runnerName, notes string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartStandTest(mrID, runnerName, notes, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if s.StandSkill() == nil && s.SkillFor(db.KindStandTest) == nil {
		return 0, userErr("the project has no stand skill: add .claude/skills/<name>/SKILL.md describing how to reach the stand (or set STAND_SKILL / SKILL_STAND_TEST)")
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	if mr.SourceBranch == "" {
		return 0, userErr("the merge request has no source branch")
	}
	prev, err := s.continuation(continueRunID, &mrID, nil, s.Worktrees.Path(mr.SourceBranch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	run := db.Run{Kind: db.KindStandTest, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, Notes: notes, ContinueRunID: runIDPtr(prev),
		Branch: mr.SourceBranch, WorkDir: s.Worktrees.Path(mr.SourceBranch), SkillIdentifier: skillID(s.SkillFor(db.KindStandTest))}
	return s.enqueue(run)
}

// StartStandTestIssue queues «Проверить на стенде» for a task's implementation branch: the agent deploys the branch to
// the developer's stand, runs the tests and an emulation script with mocked external systems there, and reports
// whether the solution works. branch defaults to the newest finished implementation of the issue.
func (s *Service) StartStandTestIssue(issueID int64, runnerName, notes, branch string, continueRunID int64) (int64, error) {
	if v := s.forIssue(issueID); v != s {
		return v.StartStandTestIssue(issueID, runnerName, notes, branch, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if s.StandSkill() == nil && s.SkillFor(db.KindStandTest) == nil {
		return 0, userErr("the project has no stand skill: add .claude/skills/<name>/SKILL.md describing how to reach the stand (or set STAND_SKILL / SKILL_STAND_TEST)")
	}
	if err := s.workflowRuns(issueID); err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForIssue(issueID); active != nil {
		return 0, userErr("a run for this issue is already queued or running (#%d)", active.ID)
	}
	issue, _ := s.DB.GetIssue(issueID)
	if issue == nil {
		return 0, userErr("issue not found")
	}
	runs, _ := s.DB.ListRunsForIssue(issueID)
	branch = strings.TrimSpace(branch)
	if branch == "" {
		if impl := LatestImplementation(runs); impl != nil {
			branch = impl.Branch
		}
	}
	if branch == "" {
		return 0, userErr("the task has no implementation branch yet: solve the task first")
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	if !s.Worktrees.Exists(s.Worktrees.Path(branch)) && !s.Worktrees.HasBranch(ctx, branch) {
		return 0, userErr("branch %q exists neither as a workspace nor in the repository: nothing to check on the stand", branch)
	}
	prev, err := s.continuation(continueRunID, nil, &issueID, s.Worktrees.Path(branch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	return s.enqueue(db.Run{Kind: db.KindStandTest, IssueID: &issue.ID, Runner: r.Name(), RequestedModel: model, Notes: notes, ContinueRunID: runIDPtr(prev),
		Branch: branch, WorkDir: s.Worktrees.Path(branch), SkillIdentifier: skillID(s.SkillFor(db.KindStandTest))})
}

// LatestImplementation is the newest finished implementation run among runs (newest first), nil when none.
func LatestImplementation(runs []db.RunSummary) *db.RunSummary {
	for i := range runs {
		if runs[i].IsImplementation() && runs[i].Status == db.StatusDone {
			return &runs[i]
		}
	}
	return nil
}

// LatestStandFor is the newest stand run on branch among runs (newest first), any status; nil when none.
func LatestStandFor(runs []db.RunSummary, branch string) *db.RunSummary {
	for i := range runs {
		if runs[i].Kind == db.KindStandTest && runs[i].Branch == branch {
			return &runs[i]
		}
	}
	return nil
}

// StartFixComments queues an edit run that addresses unresolved reviewer discussions in a worktree of the MR branch.
// continueRunID > 0 continues the agent session of an earlier run in the same worktree (0 = new chat).
func (s *Service) StartFixComments(mrID int64, runnerName, notes string, continueRunID int64) (int64, error) {
	if v := s.forMR(mrID); v != s {
		return v.StartFixComments(mrID, runnerName, notes, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForMR(mrID); active != nil {
		return 0, userErr("a run for this merge request is already queued or running (#%d)", active.ID)
	}
	mr, err := s.RefreshMR(mrID)
	if err != nil {
		return 0, err
	}
	if err := s.requireFixRights(mr); err != nil {
		return 0, err
	}
	if mr.SourceBranch == "" {
		return 0, userErr("the merge request has no source branch")
	}
	prev, err := s.continuation(continueRunID, &mrID, nil, s.Worktrees.Path(mr.SourceBranch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	run := db.Run{Kind: db.KindFixComments, MRID: &mr.ID, HeadSHA: mr.HeadSHA, Runner: r.Name(), RequestedModel: model, Notes: notes, ContinueRunID: runIDPtr(prev),
		Branch: mr.SourceBranch, WorkDir: s.Worktrees.Path(mr.SourceBranch), SkillIdentifier: skillID(s.SkillFor(db.KindFixComments))}
	return s.enqueue(run)
}

// continuation resolves the developer's choice to start a run inside an earlier agent session. The earlier run must
// belong to the same MR/issue, be finished, have reported a session id and have worked in the same directory:
// Claude Code keeps sessions per working directory, so a review session (project root) cannot continue in a worktree.
// The new run inherits the runner of that session. continueRunID <= 0 means "new chat" and returns nil.
func (s *Service) continuation(continueRunID int64, mrID, issueID *int64, dirs ...string) (*db.Run, error) {
	if continueRunID <= 0 {
		return nil, nil
	}
	prev, _ := s.DB.GetRun(continueRunID)
	if prev == nil {
		return nil, userErr("session #%d not found", continueRunID)
	}
	if (mrID != nil && (prev.MRID == nil || *prev.MRID != *mrID)) || (issueID != nil && (prev.IssueID == nil || *prev.IssueID != *issueID)) {
		return nil, userErr("session #%d belongs to another merge request or task", continueRunID)
	}
	if prev.Active() {
		return nil, userErr("session #%d is still active: wait for it to finish or start a new chat", continueRunID)
	}
	if prev.SessionID == "" {
		return nil, userErr("session #%d cannot be continued: the %s agent did not report a session id", continueRunID, prev.Runner)
	}
	if busy := s.sessionUser(prev.SessionID); busy != 0 {
		return nil, userErr("the agent session of #%d is being continued by run #%d right now: wait for it to finish", continueRunID, busy)
	}
	if prev.WorkDir != "" && !containsStr(dirs, prev.WorkDir) {
		return nil, userErr("session #%d worked in another directory (%s); an agent session can only be continued from the same workspace", continueRunID, prev.WorkDir)
	}
	return prev, nil
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// ReviewDirs is the exported form of reviewDirs (for the UI's context picker).
func (s *Service) ReviewDirs(mr *db.MergeRequest) []string { return s.reviewDirs(mr) }

// reviewDirs are the directories a review-like session of an MR may live in: the review worktree and the
// project root (older sessions, or the fallback when the head could not be checked out).
func (s *Service) reviewDirs(mr *db.MergeRequest) []string {
	dir := s.ReviewDir(mr)
	if dir == s.Settings.ProjectRoot {
		return []string{s.Settings.ProjectRoot}
	}
	return []string{dir, s.Settings.ProjectRoot}
}

// derefID is the value of a nullable run id (0 when nil).
func derefID(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// runIDPtr is the id of a run as a nullable reference.
func runIDPtr(run *db.Run) *int64 {
	if run == nil {
		return nil
	}
	id := run.ID
	return &id
}

// Resumable filters the runs of an object down to those whose agent session can be continued from dir: finished,
// with a session id, same working directory (runs older than work_dir tracking count as project-root runs).
func (s *Service) Resumable(runs []db.RunSummary, dirs ...string) []db.RunSummary {
	var out []db.RunSummary
	for _, run := range runs {
		workDir := run.WorkDir
		if workDir == "" {
			workDir = s.Settings.ProjectRoot
		}
		if run.Kind == db.KindAsk {
			continue // a follow-up question lives in the asked run's session: continue that one
		}
		if !run.Active() && run.SessionID != "" && containsStr(dirs, workDir) {
			out = append(out, run)
		}
	}
	return out
}

// StartPlan queues a read-only task analysis. continueRunID > 0 continues the agent session of an earlier
// project-root run of the same issue (0 = new chat).
func (s *Service) StartPlan(issueID int64, runnerName, notes string, continueRunID int64, mode string) (int64, error) {
	if v := s.forIssue(issueID); v != s {
		return v.StartPlan(issueID, runnerName, notes, continueRunID, mode)
	}
	if mode != "" && mode != "bug" {
		return 0, userErr("unknown plan mode %q (task or bug)", mode)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if err := s.workflowRuns(issueID); err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForIssue(issueID); active != nil {
		return 0, userErr("a run for this issue is already queued or running (#%d)", active.ID)
	}
	issue, err := s.RefreshIssue(issueID)
	if err != nil {
		return 0, err
	}
	// One worktree per task for every stage (G1): the analysis reads the code there, not in the developer's copy.
	branch := s.IssueBranch(issue)
	if err := s.branchFree(branch); err != nil {
		return 0, err
	}
	prev, err := s.continuation(continueRunID, nil, &issueID, s.Worktrees.Path(branch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	return s.enqueue(db.Run{Kind: db.KindPlan, IssueID: &issue.ID, Runner: r.Name(), RequestedModel: model, Notes: notes, Mode: mode, SkillIdentifier: skillID(s.SkillFor(db.KindPlan)), ContinueRunID: runIDPtr(prev),
		Branch: branch, WorkDir: s.Worktrees.Path(branch)})
}

// StartImplement queues an edit run in a worktree on `branch` (default: the issue reference). continueRunID > 0
// continues the agent session of an earlier run in that same worktree (0 = new chat).
func (s *Service) StartImplement(issueID int64, runnerName, notes, branch string, continueRunID int64) (int64, error) {
	if v := s.forIssue(issueID); v != s {
		return v.StartImplement(issueID, runnerName, notes, branch, continueRunID)
	}
	if _, err := s.requireRoot(); err != nil {
		return 0, err
	}
	if err := s.workflowRuns(issueID); err != nil {
		return 0, err
	}
	if active, _ := s.DB.ActiveRunForIssue(issueID); active != nil {
		return 0, userErr("a run for this issue is already queued or running (#%d)", active.ID)
	}
	issue, err := s.RefreshIssue(issueID)
	if err != nil {
		return 0, err
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = s.IssueBranch(issue)
	}
	if err := validBranch(branch); err != nil {
		return 0, err
	}
	if err := s.branchFree(branch); err != nil {
		return 0, err
	}
	prev, err := s.continuation(continueRunID, nil, &issueID, s.Worktrees.Path(branch))
	if err != nil {
		return 0, err
	}
	if prev != nil {
		runnerName = prev.AgentSelector()
	}
	r, model, err := s.pickRunner(runnerName)
	if err != nil {
		return 0, err
	}
	return s.enqueue(db.Run{Kind: db.KindImplement, IssueID: &issue.ID, Runner: r.Name(), RequestedModel: model, Notes: notes, ContinueRunID: runIDPtr(prev),
		Branch: branch, WorkDir: s.Worktrees.Path(branch), SkillIdentifier: skillID(s.SkillFor(db.KindImplement))})
}

func (s *Service) enqueue(run db.Run) (int64, error) {
	id, err := s.createRun(run)
	if err != nil {
		var active *db.ActiveRunError
		if errors.As(err, &active) {
			return 0, userErr("a run for this %s is already queued or running (#%d)", objectWord(run), active.ID)
		}
		return 0, err
	}
	s.launch(id)
	return id, nil
}

// createRun stores a queued run of the service's project; launch starts it.
func (s *Service) createRun(run db.Run) (int64, error) {
	id, err := s.DB.CreateRun(run)
	if err == nil && s.ProjectID != 0 {
		_ = s.DB.SetRunProject(id, &s.ProjectID)
	}
	return id, err
}

// launch runs a queued run in the background, respecting RUN_CONCURRENCY.
func (s *Service) launch(id int64) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.stopping { // stays in the queue, the next start launches it (ResumeQueue)
		s.mu.Unlock()
		cancel()
		return
	}
	s.cancels[id] = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.cancels, id)
			s.mu.Unlock()
			cancel()
		}()
		s.sem <- struct{}{}
		defer func() { <-s.sem }()
		s.forRun(id).execute(ctx, id) // in the service of the run's project: its checkout and worktrees
	}()
}

// asksQuestions reports whether a run kind may stop with questions for the developer.
func asksQuestions(kind string) bool {
	return kind == db.KindPlan || kind == db.KindImplement || kind == db.KindFixComments || kind == db.KindStandTest || kind == db.KindCIFix || kind == db.KindFixFindings
}

// Answer stores the developer's answers to the agent's pending questions and continues the run in the same
// agent session. answers maps question id → answer text; every pending question needs one.
func (s *Service) Answer(runID int64, answers map[int64]string) error {
	run, _ := s.DB.GetRun(runID)
	if run == nil {
		return userErr("run #%d not found", runID)
	}
	pending, _ := s.DB.PendingQuestions(runID)
	if run.Status != db.StatusWaiting || len(pending) == 0 {
		return userErr("run #%d is not waiting for answers", runID)
	}
	for _, q := range pending {
		if strings.TrimSpace(answers[q.ID]) == "" {
			return userErr("question %d has no answer: «%s»", q.Ordinal, q.Question)
		}
	}
	for _, q := range pending {
		if err := s.DB.AnswerQuestion(q.ID, strings.TrimSpace(answers[q.ID])); err != nil {
			return err
		}
	}
	if err := s.DB.UpdateRun(runID, map[string]any{"status": db.StatusQueued, "progress": "", "error": ""}); err != nil {
		return err
	}
	s.noteAnswers(run, pending, answers)
	s.launch(runID)
	return nil
}

// Retry starts a new run with the same parameters as a finished/failed one.
func (s *Service) Retry(runID int64) (int64, error) {
	if v := s.forRun(runID); v != s {
		return v.Retry(runID)
	}
	run, _ := s.DB.GetRun(runID)
	if run == nil {
		return 0, userErr("run #%d not found", runID)
	}
	if run.Active() {
		return 0, userErr("the run is still active")
	}
	if run.WorkflowStepID != nil && run.IssueID != nil {
		return s.retryStage(run)
	}
	switch run.Kind {
	case db.KindReviewQuick, db.KindReviewFull, db.KindReviewVerify:
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		return s.StartReview(*run.MRID, run.Kind, run.AgentSelector(), derefID(run.ContinueRunID))
	case db.KindFixComments:
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		return s.StartFixComments(*run.MRID, run.AgentSelector(), run.Notes, derefID(run.ContinueRunID))
	case db.KindVerifyFinding:
		if run.MRID == nil || run.FindingID == nil {
			return 0, userErr("run has no finding")
		}
		return s.StartVerifyFinding(*run.MRID, *run.FindingID, run.AgentSelector(), derefID(run.ContinueRunID))
	case db.KindThreadCheck:
		threads := run.SelectionOf().Threads
		if run.MRID == nil || len(threads) == 0 {
			return 0, userErr("run has no thread")
		}
		return s.StartThreadCheck(*run.MRID, threads[0], run.AgentSelector(), run.Notes, derefID(run.ContinueRunID))
	case db.KindStandTest:
		if run.IssueID != nil {
			return s.StartStandTestIssue(*run.IssueID, run.AgentSelector(), run.Notes, run.Branch, derefID(run.ContinueRunID))
		}
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		return s.StartStandTest(*run.MRID, run.AgentSelector(), run.Notes, derefID(run.ContinueRunID))
	case db.KindCIAnalyze:
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		return s.StartCIAnalyze(*run.MRID, run.AgentSelector(), derefID(run.ContinueRunID))
	case db.KindCIFix:
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		return s.StartCIFix(*run.MRID, run.AgentSelector(), derefID(run.BaseRunID), derefID(run.ContinueRunID))
	case db.KindFixFindings:
		if run.MRID == nil {
			return 0, userErr("run has no merge request")
		}
		sel := run.SelectionOf()
		return s.StartFixFindings(*run.MRID, run.AgentSelector(), run.Notes, sel, derefID(run.ContinueRunID))
	case db.KindPlan:
		if run.IssueID == nil {
			return 0, userErr("run has no issue")
		}
		return s.StartPlan(*run.IssueID, run.AgentSelector(), run.Notes, derefID(run.ContinueRunID), run.Mode)
	case db.KindImplement:
		if run.IssueID == nil {
			return 0, userErr("run has no issue")
		}
		return s.StartImplement(*run.IssueID, run.AgentSelector(), run.Notes, run.Branch, derefID(run.ContinueRunID))
	}
	return 0, userErr("cannot retry a %s run", run.Kind)
}

// Cancel stops a queued/running run. Stopping the current stage of a task's process pauses the process: otherwise it
// would start the stage again.
func (s *Service) Cancel(runID int64) bool {
	if run, _ := s.DB.GetRun(runID); run != nil && run.Active() && run.WorkflowStepID != nil && run.IssueID != nil {
		if s.stopStage(*run.IssueID, runID) == nil {
			return true
		}
	}
	return s.cancelRun(runID)
}

// cancelRun stops one run and nothing else.
func (s *Service) cancelRun(runID int64) bool {
	run, _ := s.DB.GetRun(runID)
	if run == nil || !run.Active() {
		return false
	}
	s.mu.Lock()
	cancel := s.cancels[runID]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// A run waiting for answers to its questions has no agent process any more (the session is continued with the
	// answers), even when its goroutine is still finishing — so it is cancelled here, not by the goroutine.
	pending, _ := s.DB.PendingQuestions(runID)
	if run.Status == db.StatusQueued {
		_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusCancelled, "error": "Cancelled before start", "finished_at": db.Now()})
	} else if run.Status == db.StatusWaiting && (cancel == nil || len(pending) > 0) {
		_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusCancelled, "error": "Cancelled while waiting for your answers", "finished_at": db.Now(), "progress": ""})
	}
	return true
}

// ---------------------------------------------------------------------------------- execution

func (s *Service) logFile(runID int64) (*os.File, string) {
	dir := s.Settings.RunLogDir()
	_ = os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, fmt.Sprintf("run-%d.log", runID))
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, path
	}
	return file, path
}

func (s *Service) fail(runID int64, message string) {
	_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusFailed, "error": message, "finished_at": db.Now()})
}

func (s *Service) execute(ctx context.Context, runID int64) {
	defer func() {
		if r := recover(); r != nil {
			s.fail(runID, fmt.Sprintf("internal error: %v", r))
		}
	}()
	run, _ := s.DB.GetRun(runID)
	if run == nil || run.Status != db.StatusQueued {
		return
	}
	if ctx.Err() != nil {
		_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusCancelled, "error": "Cancelled before start", "finished_at": db.Now()})
		return
	}
	defer s.notifyFinished(runID)   // Telegram: done, failed, or stopped with questions
	defer s.workflowAfterRun(runID) // the task's process goes on to its next stage
	defer s.stageAfterRun(runID)    // a task's stored stage follows its runs
	r, _, err := s.pickRunner(run.Runner)
	if err != nil {
		s.fail(runID, err.Error())
		return
	}
	log, logPath := s.logFile(runID)
	if log != nil {
		defer log.Close()
	}
	logln := func(msg string) {
		if log != nil {
			fmt.Fprintf(log, "[%s] %s\n", time.Now().UTC().Format(time.RFC3339), msg)
		}
		// Warnings of the code preparation (stale base after a failed fetch) reach the timeline of the run.
		if text, ok := strings.CutPrefix(msg, worktree.WarnPrefix); ok {
			_ = s.DB.AddRunEvent(runID, "workspace", "warning", text)
		}
	}
	logln(fmt.Sprintf("run #%d kind=%s runner=%s model=%s", runID, run.Kind, run.Runner, firstOf(run.RequestedModel, "default")))
	// The run is under way from here: preparing the code (fetch, worktree) may take a while and is part of it.
	_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusRunning, "started_at": db.Now(), "progress": progressPreparing, "log_path": logPath})

	// Build the prompt and decide where to run. The project skill for this action is authoritative:
	// an agent is selected with --agent, a command/skill is invoked as a slash command inside the prompt.
	sk := s.SkillFor(run.Kind)
	if run.Mode == modeSync {
		sk = nil // the dashboard's own steps: the implementation skill would start the task over
	}
	if sk != nil {
		logln("project skill: " + sk.Identifier() + " (" + sk.RelPath + ")")
	} else {
		logln("project skill: none for " + run.Kind + "; using CLAUDE.md / AGENTS.md and the dashboard prompt")
	}
	req := runner.Request{
		Dir:          s.Settings.ProjectRoot,
		Model:        run.RequestedModel,
		Mode:         runner.ModeReadOnly,
		Policy:       s.policy(),
		ProtectDirs:  []string{s.Settings.ProjectRoot},
		ExtraTools:   s.Settings.ClaudeExtraTools,
		MaxBudgetUSD: s.Settings.ClaudeMaxBudgetUSD,
		Timeout:      time.Duration(s.Settings.RunTimeoutSec) * time.Second,
		Log:          log,
		Context: func(c runner.ContextUsage) {
			fields := map[string]any{"context_tokens": c.Tokens}
			if w := firstPositive(c.Window, s.DB.KnownContextWindow(c.Model)); w > 0 {
				fields["context_window"] = w
			}
			_ = s.DB.UpdateRun(runID, fields)
		},
		// The session id is stored as soon as the agent has one: a run stopped halfway can still be continued.
		Session: func(id string) {
			_ = s.DB.UpdateRun(runID, map[string]any{"session_id": id})
		},
		Started: func(pid int) {
			_ = s.DB.UpdateRun(runID, map[string]any{"agent_pid": pid})
		},
		// Tokens grow on the run page while the agent works; counters of earlier stages of the run are kept.
		Usage: func(u runner.Usage) {
			_ = s.DB.UpdateRun(runID, map[string]any{"input_tokens": run.InputTokens + u.Input, "output_tokens": run.OutputTokens + u.Output,
				"cache_read_tokens": run.CacheReadTokens + u.CacheRead, "cache_write_tokens": run.CacheWriteTokens + u.CacheWrite})
		},
	}
	req.ProjectRoot = s.Settings.ProjectRoot
	// The mode is decided below per run kind; the permission callback reads it when the agent asks.
	req.Permission = s.permissionFunc(runID, logln, func() runner.Mode { return req.Mode })
	// Paths are shown relative to the directory the agent works in (a worktree path is long and the same everywhere).
	req.Progress = func(note string) {
		_ = s.DB.UpdateRun(runID, map[string]any{"progress": relativePaths(note, req.Dir)})
	}
	req.Event = func(ev runner.ToolEvent) {
		detail := relativePaths(ev.Detail, req.Dir)
		_ = s.DB.AddRunEvent(runID, db.PhaseFor(ev.Tool, firstOf(ev.Command, ev.Detail)), ev.Tool, detail)
	}
	defer s.forgetRunRules(runID)
	if sk != nil && sk.Kind == skill.KindAgent {
		req.Agent = sk.Name
	}
	var previous []db.Finding

	switch run.Kind {
	case db.KindReviewQuick, db.KindReviewFull, db.KindReviewVerify:
		if run.MRID == nil { // a stage of a task's process: the branch is reviewed, there is no MR yet
			var err error
			if previous, err = s.prepareTaskReview(ctx, run, &req, sk, logln); err != nil {
				s.prepareFailed(ctx, runID, err)
				return
			}
			break
		}
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		dir, err := s.prepareReviewDir(ctx, runID, mr, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, err)
			return
		}
		req.Dir = dir
		req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
		pm := promptMR(mr)
		pm.Context = s.reviewContext(mr, req.Dir)
		pm.Focus = run.Notes
		pm.Rejected = s.rejectedFor(mr.ID)
		req.SessionName = fmt.Sprintf("mr-review !%d #%d", mr.IID, runID)
		switch run.Kind {
		case db.KindReviewQuick:
			req.Prompt, req.Schema = prompts.QuickReview(pm, sk), prompts.ReviewSchema
		case db.KindReviewFull:
			// A repeated full review starts from scratch: hand it what the previous review left open.
			if sha, open, _ := s.DB.LastReviewOpenFindings(mr.ID, runID); len(open) > 0 {
				pm.Carried, pm.CarriedSHA = toPrev(open), shortID(sha)
				logln(fmt.Sprintf("carrying %d open finding(s) of the previous review into the prompt", len(open)))
			}
			req.Prompt, req.Schema = prompts.FullReview(pm, sk), prompts.ReviewSchema
		default:
			var base *db.Run
			if run.BaseRunID != nil {
				base, _ = s.DB.GetRun(*run.BaseRunID)
			}
			baseSHA := ""
			if base != nil {
				baseSHA = base.HeadSHA
				all, _ := s.DB.ListFindings(base.ID)
				for _, f := range all {
					// Open findings are re-checked; rejected ones are carried over unchanged (see store).
					if f.Status == "open" || rejected(f.Status) {
						previous = append(previous, f)
					}
				}
				// Continue the review's own agent session: it already holds the MR context (Phase C). Only while its
				// prompt cache is warm: resuming a cold session rewrites the whole context to the cache, which costs
				// more than a fresh verify built from the previous SHA and findings in the prompt.
				if base.SessionID != "" && base.Runner == run.Runner && !s.sessionWarm(base.SessionID) {
					logln(fmt.Sprintf("agent session of run #%d has been idle for over %s: verifying in a fresh session", base.ID, resumeWarmWindow))
				} else if base.SessionID != "" && base.Runner == run.Runner {
					req.ResumeSessionID = base.SessionID
					req.Agent = ""
					if base.WorkDir != "" && base.WorkDir != req.Dir && dirExists(base.WorkDir) {
						req.Dir = base.WorkDir
						req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
					}
					logln(fmt.Sprintf("continuing agent session of run #%d in %s", base.ID, req.Dir))
				}
			}
			// Incremental review: the agent gets what changed since the reviewed SHA instead of the whole MR diff.
			if inc := s.incrementalContext(mr, baseSHA, pm.Context); inc != nil {
				pm.Context = inc
				logln(fmt.Sprintf("incremental review: %d file(s) changed since %s", len(inc.Files), shortID(baseSHA)))
			}
			req.Prompt, req.Schema = prompts.Verify(pm, sk, baseSHA, toPrev(previous)), prompts.VerifySchema
		}
	case db.KindVerifyFinding:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		finding, _ := s.DB.GetFinding(derefID(run.FindingID))
		if finding == nil {
			s.fail(runID, "finding disappeared")
			return
		}
		dir, err := s.prepareReviewDir(ctx, runID, mr, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, err)
			return
		}
		req.Dir = dir
		req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
		pm := promptMR(mr)
		pm.Context = s.reviewContext(mr, req.Dir)
		req.Prompt, req.Schema = prompts.VerifyFinding(pm, sk, prompts.CheckedFinding{ID: finding.ID, Severity: finding.Severity, Category: finding.Category,
			File: finding.File, Line: finding.Line, Title: finding.Title, Description: finding.Description, Suggestion: finding.Suggestion}), prompts.VerifyFindingSchema
		req.SessionName = fmt.Sprintf("verify-finding !%d #%d", mr.IID, runID)
	case db.KindThreadCheck:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		threads := run.SelectionOf().Threads
		var thread *db.MRDiscussion
		if len(threads) > 0 {
			thread, _ = s.DB.GetMRDiscussion(threads[0])
		}
		if thread == nil {
			s.fail(runID, "thread disappeared")
			return
		}
		dir, err := s.prepareReviewDir(ctx, runID, mr, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, err)
			return
		}
		req.Dir = dir
		req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
		pm := promptMR(mr)
		pm.Context = s.reviewContext(mr, req.Dir)
		req.Prompt, req.Schema = prompts.ThreadCheck(pm, sk, threadNote(*thread), run.Notes), prompts.ThreadCheckSchema
		req.SessionName = fmt.Sprintf("thread-check !%d #%d", mr.IID, runID)
	case db.KindCIAnalyze:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		jobs := s.FailedJobsFor(mr)
		if len(jobs) == 0 {
			s.fail(runID, "no failed jobs found for the head pipeline (GitLab API unavailable or the pipeline is no longer failed)")
			return
		}
		dir, err := s.prepareReviewDir(ctx, runID, mr, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, err)
			return
		}
		req.Dir = dir
		req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
		pm := promptMR(mr)
		pm.Context = s.reviewContext(mr, req.Dir)
		req.Prompt, req.Schema = prompts.CIAnalyze(pm, jobs, sk), prompts.CIAnalyzeSchema
		req.SessionName = fmt.Sprintf("ci-analyze !%d #%d", mr.IID, runID)
	case db.KindFixFindings:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		sel := run.SelectionOf()
		var picked []prompts.CheckedFinding
		for _, id := range sel.Findings {
			if f, _ := s.DB.GetFinding(id); f != nil {
				picked = append(picked, prompts.CheckedFinding{ID: f.ID, Severity: f.Severity, Category: f.Category, File: f.File, Line: f.Line, Title: f.Title, Description: f.Description, Suggestion: f.Suggestion})
			}
		}
		var threads []prompts.SelectedDiscussion
		for _, id := range sel.Discussions {
			if d, _ := s.DB.GetDiscussion(id); d != nil {
				threads = append(threads, prompts.SelectedDiscussion{ID: d.ID, Author: d.Author, File: d.File, Line: d.Line, Body: d.Body})
			}
		}
		for _, id := range sel.Threads {
			if d, _ := s.DB.GetMRDiscussion(id); d != nil {
				body := d.First().Body
				for _, r := range d.Replies() {
					body += "\n\nreply @" + r.Author + ": " + r.Body
				}
				item := prompts.SelectedDiscussion{ID: d.ID, Author: d.Author, File: d.File, Body: body}
				if n := firstPositive(d.Line, d.OldLine); n > 0 {
					item.Line = &n
				}
				threads = append(threads, item)
			}
		}
		_ = s.DB.AddRunEvent(runID, "workspace", "worktree", run.Branch)
		path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, fmt.Errorf("worktree: %w", err))
			return
		}
		req.Dir, req.Mode, req.ProtectDirs = path, runner.ModeEdit, nil
		req.Prompt, req.Schema = prompts.FixFindings(promptMR(mr), run.Notes, picked, threads, sk), prompts.FixFindingsSchema
		req.SessionName = fmt.Sprintf("fix-findings !%d #%d", mr.IID, runID)
	case db.KindCIFix:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		jobs := s.FailedJobsFor(mr)
		if len(jobs) == 0 {
			s.fail(runID, "no failed jobs found for the head pipeline (GitLab API unavailable or the pipeline is no longer failed)")
			return
		}
		analysis := ""
		if run.BaseRunID != nil {
			if base, _ := s.DB.GetRun(*run.BaseRunID); base != nil {
				analysis = base.Summary
			}
		}
		_ = s.DB.AddRunEvent(runID, "workspace", "worktree", run.Branch)
		path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, fmt.Errorf("worktree: %w", err))
			return
		}
		req.Dir, req.Mode, req.ProtectDirs = path, runner.ModeEdit, nil
		req.Prompt, req.Schema = prompts.CIFix(promptMR(mr), jobs, analysis, sk), prompts.CIFixSchema
		req.SessionName = fmt.Sprintf("ci-fix !%d #%d", mr.IID, runID)
	case db.KindStandTest:
		var mr *db.MergeRequest
		var issue *db.Issue
		if run.IssueID != nil {
			if issue, _ = s.DB.GetIssue(*run.IssueID); issue == nil {
				s.fail(runID, "issue disappeared")
				return
			}
		} else if mr, _ = s.DB.GetMR(*run.MRID); mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		_ = s.DB.AddRunEvent(runID, "workspace", "worktree", run.Branch)
		path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, fmt.Errorf("worktree: %w", err))
			return
		}
		stand := s.StandSkill()
		if stand != nil {
			logln("stand access skill: " + stand.Identifier() + " (" + stand.RelPath + ")")
		}
		req.Dir, req.Mode, req.ProtectDirs = path, runner.ModeEdit, nil
		if issue != nil {
			pi := s.promptIssue(issue)
			pi.Brief = s.workflowBrief(run)
			req.Prompt, req.Schema = prompts.StandTestIssue(pi, run.Notes, run.Branch, s.Settings.BaseBranch, stand, sk), prompts.StandSchema
			req.SessionName = fmt.Sprintf("stand-test #%d run %d", issue.IID, runID)
		} else {
			req.Prompt, req.Schema = prompts.StandTest(promptMR(mr), run.Notes, firstOf(mr.TargetBranch, s.Settings.BaseBranch), stand, sk), prompts.StandSchema
			req.SessionName = fmt.Sprintf("stand-test !%d #%d", mr.IID, runID)
		}
	case db.KindFixComments:
		mr, _ := s.DB.GetMR(*run.MRID)
		if mr == nil {
			s.fail(runID, "merge request disappeared")
			return
		}
		_ = s.DB.AddRunEvent(runID, "workspace", "worktree", run.Branch)
		path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, fmt.Errorf("worktree: %w", err))
			return
		}
		req.Dir, req.Mode, req.ProtectDirs = path, runner.ModeEdit, nil
		req.Prompt, req.Schema = prompts.FixComments(promptMR(mr), run.Notes, sk), prompts.FixSchema
		req.SessionName = fmt.Sprintf("fix-comments !%d #%d", mr.IID, runID)
	case db.KindPlan, db.KindImplement:
		issue, _ := s.DB.GetIssue(*run.IssueID)
		if issue == nil {
			s.fail(runID, "issue disappeared")
			return
		}
		pi := s.promptIssue(issue)
		pi.Brief = s.workflowBrief(run)
		// Every stage of a task works in the task's worktree (G1): created from a fresh origin/<base> by the first
		// run of any kind, reused by the next ones. Runs from before 0.32 without a branch get the task's branch.
		if run.Branch == "" {
			run.Branch = s.IssueBranch(issue)
			_ = s.DB.UpdateRun(runID, map[string]any{"branch": run.Branch, "work_dir": s.Worktrees.Path(run.Branch)})
		}
		fresh := !s.Worktrees.Exists(s.Worktrees.Path(run.Branch))
		_ = s.DB.AddRunEvent(runID, "workspace", "worktree", run.Branch)
		path, err := s.Worktrees.Prepare(ctx, run.Branch, logln)
		if err != nil {
			s.prepareFailed(ctx, runID, fmt.Errorf("worktree: %w", err))
			return
		}
		st := s.Worktrees.State(ctx, path)
		branch := prompts.Branch{Name: run.Branch, Base: s.Settings.BaseBranch, Fresh: fresh && st.Ahead == 0 && st.Dirty == 0, Ahead: st.Ahead, Behind: st.Behind, Dirty: st.Dirty}
		req.Dir = path
		if run.Kind == db.KindPlan {
			// Read-only in the worktree: neither it nor the developer's checkout may be written to.
			req.Mode, req.ProtectDirs = runner.ModeReadOnly, protectDirs(s.Settings.ProjectRoot, path)
			if run.Mode == "bug" {
				req.Prompt, req.Schema = prompts.PlanBug(pi, run.Notes, branch, sk), prompts.BugSchema
			} else {
				req.Prompt, req.Schema = prompts.Plan(pi, run.Notes, branch, sk), prompts.PlanSchema
			}
			req.SessionName = fmt.Sprintf("plan #%d run %d", issue.IID, runID)
		} else if run.Mode == modeSync {
			state, err := s.startSync(ctx, runID, path, logln)
			if err != nil {
				s.prepareFailed(ctx, runID, err)
				return
			}
			req.Mode, req.ProtectDirs = runner.ModeEdit, nil
			req.Prompt, req.Schema = prompts.Sync(pi, run.Notes, branch, state), prompts.SyncSchema
			req.SessionName = fmt.Sprintf("sync #%d run %d", issue.IID, runID)
		} else {
			req.Mode, req.ProtectDirs = runner.ModeEdit, nil
			req.Prompt, req.Schema = prompts.Implement(pi, run.Notes, branch, sk), prompts.ImplementSchema
			req.SessionName = fmt.Sprintf("implement #%d run %d", issue.IID, runID)
		}
	case db.KindAsk:
		if err := s.prepareAsk(ctx, run, &req, logln); err != nil {
			s.fail(runID, err.Error())
			return
		}
	default:
		s.fail(runID, "unknown run kind "+run.Kind)
		return
	}

	// Continuation after the developer answered the agent's questions: the same session goes on with the answers.
	questions, _ := s.DB.ListQuestions(runID)
	if len(questions) > 0 && run.SessionID != "" && questions[len(questions)-1].Answered() {
		round := questions[len(questions)-1].Round
		var pairs []prompts.QA
		for _, q := range questions {
			if q.Round == round {
				pairs = append(pairs, prompts.QA{Question: q.Question, Answer: q.Answer})
			}
		}
		req.ResumeSessionID, req.Agent = run.SessionID, ""
		req.Prompt = prompts.Answers(pairs)
		logln(fmt.Sprintf("continuing after %d answer(s) of the developer (round %d)", len(pairs), round))
	} else if run.ContinueRunID != nil {
		if prev, _ := s.DB.GetRun(*run.ContinueRunID); prev != nil && prev.SessionID != "" {
			req.ResumeSessionID, req.Agent = prev.SessionID, ""
			if prev.WorkflowStepID != nil && prev.Kind == run.Kind && prev.Status != db.StatusDone {
				req.Prompt = prompts.Interrupted() + req.Prompt
			} else {
				req.Prompt = prompts.Continued(prev.Kind) + req.Prompt
			}
			// Claude Code keeps sessions per working directory: continue where the session was started.
			if prev.WorkDir != "" && prev.WorkDir != req.Dir && dirExists(prev.WorkDir) {
				req.Dir = prev.WorkDir
				req.ProtectDirs = protectDirs(s.Settings.ProjectRoot, req.Dir)
				logln("running in " + prev.WorkDir + " where session #" + fmt.Sprint(prev.ID) + " lives")
			}
			logln(fmt.Sprintf("continuing agent session of run #%d", prev.ID))
		}
	}

	if ctx.Err() != nil {
		s.cancelled(runID, "Cancelled while preparing the code")
		return
	}
	if req.ResumeSessionID != "" {
		if holder := s.claimSession(req.ResumeSessionID, runID); holder != 0 {
			s.fail(runID, fmt.Sprintf("the agent session is being continued by run #%d right now: wait for it to finish and retry", holder))
			return
		}
		defer s.releaseSession(req.ResumeSessionID, runID)
	}
	_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusRunning, "progress": progressStarting, "prompt": req.Prompt, "work_dir": req.Dir})
	result, runErr := r.Run(ctx, req)

	// Counters accumulate over the stages of one run (a run that stopped with questions and continued).
	fields := map[string]any{"finished_at": db.Now(), "progress": ""}
	if result != nil {
		fields["cost_usd"] = run.CostUSD + result.CostUSD
		fields["duration_ms"] = run.DurationMs + result.DurationMs
		fields["input_tokens"] = run.InputTokens + result.Usage.Input
		fields["output_tokens"] = run.OutputTokens + result.Usage.Output
		fields["cache_read_tokens"] = run.CacheReadTokens + result.Usage.CacheRead
		fields["cache_write_tokens"] = run.CacheWriteTokens + result.Usage.CacheWrite
		fields["session_id"] = firstOf(result.SessionID, run.SessionID)
		if len(result.Models) > 0 {
			fields["model"] = strings.Join(result.Models, ", ")
		}
		if result.Context.Tokens > 0 {
			fields["context_tokens"] = result.Context.Tokens
			if result.Context.Window > 0 {
				fields["context_window"] = result.Context.Window
			}
		}
		fields["denials_json"] = string(result.Denials)
		if len(result.Raw) > 0 && len(result.Raw) < 2_000_000 {
			fields["raw_result"] = string(result.Raw)
		}
	}
	if run.Kind == db.KindAsk {
		if ctx.Err() == context.Canceled {
			runErr = runner.ErrCancelled
		}
		s.finishAsk(run, result, runErr, fields)
		return
	}
	if errors.Is(runErr, runner.ErrCancelled) || ctx.Err() == context.Canceled {
		fields["status"], fields["error"] = db.StatusCancelled, "Cancelled"
		_ = s.DB.UpdateRun(runID, fields)
		return
	}
	if runErr != nil {
		fields["status"], fields["error"] = db.StatusFailed, runErr.Error()
		_ = s.DB.UpdateRun(runID, fields)
		return
	}
	// The agent stopped to ask the developer: keep the run waiting with its session; the answers continue it.
	if asksQuestions(run.Kind) {
		var asked struct {
			Ask []struct {
				Question string   `json:"question"`
				Options  []string `json:"options"`
				Why      string   `json:"why"`
			} `json:"ask"`
		}
		_ = json.Unmarshal(result.Structured, &asked)
		if len(asked.Ask) > 0 {
			if fields["session_id"] == "" {
				fields["status"], fields["error"] = db.StatusFailed, fmt.Sprintf("the agent asked %d question(s) but the %s runner reported no session id, so the run cannot be continued", len(asked.Ask), run.Runner)
				_ = s.DB.UpdateRun(runID, fields)
				return
			}
			var qs []db.Question
			for _, q := range asked.Ask {
				qs = append(qs, db.Question{Question: q.Question, Options: q.Options, Why: q.Why})
			}
			if _, err := s.DB.AddQuestions(runID, qs); err != nil {
				fields["status"], fields["error"] = db.StatusFailed, "cannot store questions: "+err.Error()
				_ = s.DB.UpdateRun(runID, fields)
				return
			}
			fields["status"], fields["finished_at"] = db.StatusWaiting, ""
			fields["progress"] = fmt.Sprintf("Нужен ваш ответ: %d вопрос(ов) агента", len(asked.Ask))
			fields["result_json"] = string(result.Structured)
			logln(fmt.Sprintf("agent asked %d question(s); waiting for the developer", len(asked.Ask)))
			_ = s.DB.UpdateRun(runID, fields)
			return
		}
	}
	if err := s.store(run, result.Structured, previous, fields); err != nil {
		fields["status"], fields["error"] = db.StatusFailed, "cannot store result: "+err.Error()
		_ = s.DB.UpdateRun(runID, fields)
		return
	}
	if run.Kind == db.KindImplement {
		s.applyAgentCommits(ctx, run, result.Structured, logln) // the agent's steps become local commits (G4)
	}
	fields["status"] = db.StatusDone
	_ = s.DB.UpdateRun(runID, fields)
}

// policy is the permission policy for Claude runs from the settings.
func (s *Service) policy() runner.Policy {
	switch s.Settings.ClaudePermissions {
	case "strict":
		return runner.PolicyStrict
	case "manual":
		return runner.PolicyManual
	}
	return runner.PolicyAuto
}

// ---------------------------------------------------------------------------------- permission prompts

// permissionFunc records the agent's permission prompt, switches the run to "waiting" and blocks until the
// developer answers in the dashboard, the run is cancelled or the approval timeout passes (then: denied).
func (s *Service) permissionFunc(runID int64, logln func(string), mode func() runner.Mode) runner.PermissionFunc {
	return func(ctx context.Context, req runner.PermissionRequest) runner.PermissionDecision {
		if why := s.autoAllow(runID, mode(), req); why != "" {
			logln(fmt.Sprintf("allowed without asking (%s): %s %s", why, req.ToolName, req.Description))
			return runner.PermissionDecision{Allow: true}
		}
		approvalID, err := s.DB.CreateApproval(db.Approval{RunID: runID, ToolName: req.ToolName, Description: req.Description,
			InputJSON: string(req.Input), SuggestionsJSON: string(req.Suggestions), Reason: req.Reason})
		if err != nil {
			return runner.PermissionDecision{Message: "mr-review: cannot record the permission prompt: " + err.Error()}
		}
		ch := make(chan approvalDecision, 1)
		s.mu.Lock()
		s.decisions[approvalID] = ch
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.decisions, approvalID)
			s.mu.Unlock()
		}()
		_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusWaiting, "progress": "Нужен ваш ответ: " + req.ToolName + " " + req.Description})
		s.notifyRun(runID, "permission", strings.TrimSpace(req.ToolName+" "+firstOf(bashCommand(req.Input), req.Description)))
		logln(fmt.Sprintf("waiting for the developer: approval #%d (%s %s)", approvalID, req.ToolName, req.Description))
		timeout := time.Duration(s.Settings.ApprovalTimeoutSec) * time.Second
		var decision runner.PermissionDecision
		select {
		case d := <-ch:
			decision = runner.PermissionDecision{Allow: d.allow, ApplySuggestions: d.remember, Message: d.note}
		case <-ctx.Done():
			_ = s.DB.DecideApproval(approvalID, db.ApprovalExpired, false, "run cancelled")
			return runner.PermissionDecision{Message: "run cancelled by the developer"}
		case <-time.After(timeout):
			_ = s.DB.DecideApproval(approvalID, db.ApprovalExpired, false, "no answer within "+timeout.String())
			decision = runner.PermissionDecision{Message: "mr-review: the developer did not answer within " + timeout.String() + "; treat this call as denied"}
			logln(fmt.Sprintf("approval #%d expired after %s", approvalID, timeout))
		}
		if ctx.Err() == nil {
			_ = s.DB.UpdateRun(runID, map[string]any{"status": db.StatusRunning, "progress": ""})
		}
		return decision
	}
}

// autoAllow decides a permission prompt without the developer: a read-only run may run read-only shell commands
// (runner.ReadOnlyCommand), and any run may repeat calls of a kind the developer allowed until the end of the
// run. It returns why the call is allowed, "" = ask the developer.
func (s *Service) autoAllow(runID int64, mode runner.Mode, req runner.PermissionRequest) string {
	if req.ToolName == "Bash" && mode == runner.ModeReadOnly {
		if runner.ReadOnlyCommand(bashCommand(req.Input)) {
			return "read-only command"
		}
		// The shell of a read-only run is sandboxed with the project and the worktree not writable; inspecting git
		// and text tools pass whatever their shell syntax, as long as the agent does not ask to leave the sandbox.
		if s.policy() != runner.PolicyStrict && !bashUnsandboxed(req.Input) && runner.ReviewShellCommand(bashCommand(req.Input)) {
			return "inspecting command in the sandbox"
		}
	}
	rule := runner.SimilarKey(req.ToolName, req.Input)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rule != "" && s.runRules[runID][rule] {
		return "rule «" + rule + "» for this run"
	}
	return ""
}

// forgetRunRules drops the «until the end of the run» rules when the run's stage ends.
func (s *Service) forgetRunRules(runID int64) {
	s.mu.Lock()
	delete(s.runRules, runID)
	s.mu.Unlock()
}

// bashUnsandboxed reports whether a Bash call asks to run outside the sandbox.
func bashUnsandboxed(input []byte) bool {
	var in struct {
		Unsandboxed bool `json:"dangerouslyDisableSandbox"`
	}
	_ = json.Unmarshal(input, &in)
	return in.Unsandboxed
}

// bashCommand is the command of a Bash tool input ("" for other inputs).
func bashCommand(input []byte) string {
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(input, &in)
	return in.Command
}

// SimilarRule names the group of calls «allow such until the end of the run» would cover ("" = not offered).
func SimilarRule(a db.Approval) string { return runner.SimilarKey(a.ToolName, []byte(a.InputJSON)) }

// Decide answers a pending permission prompt: decision is allow | allow_always (allow and apply the agent's
// suggested rules for the rest of the run) | allow_run (allow this and calls of the same kind until the run ends)
// | deny (note is passed to the agent).
func (s *Service) Decide(approvalID int64, decision, note string) error {
	approval, _ := s.DB.GetApproval(approvalID)
	if approval == nil {
		return userErr("approval #%d not found", approvalID)
	}
	if !approval.Pending() {
		return userErr("this prompt was already answered (%s)", approval.Status)
	}
	var d approvalDecision
	status := db.ApprovalDenied
	rule := ""
	switch decision {
	case "allow":
		d.allow, status = true, db.ApprovalAllowed
	case "allow_always":
		d.allow, d.remember, status = true, approval.SuggestionsJSON != "", db.ApprovalAllowed
	case "allow_run":
		if rule = SimilarRule(*approval); rule == "" {
			return userErr("such calls cannot be allowed as a group: answer this one")
		}
		d.allow, status, d.note = true, db.ApprovalAllowed, "и такие («"+rule+"») до конца запуска"
	case "deny":
		d.note = strings.TrimSpace(note)
	default:
		return userErr("decision must be allow, allow_always, allow_run or deny")
	}
	s.mu.Lock()
	ch := s.decisions[approvalID]
	if ch != nil && rule != "" {
		if s.runRules == nil {
			s.runRules = map[int64]map[string]bool{}
		}
		if s.runRules[approval.RunID] == nil {
			s.runRules[approval.RunID] = map[string]bool{}
		}
		s.runRules[approval.RunID][rule] = true
	}
	s.mu.Unlock()
	if ch == nil {
		_ = s.DB.DecideApproval(approvalID, db.ApprovalExpired, false, "the run is no longer waiting")
		return userErr("the run is no longer waiting for this answer (dashboard restarted or run stopped)")
	}
	// The note of an allowed prompt only shows in the approvals table: the runner passes messages on denials only.
	if err := s.DB.DecideApproval(approvalID, status, d.remember, d.note); err != nil {
		return err
	}
	select {
	case ch <- d:
	default:
	}
	return nil
}

// ---------------------------------------------------------------------------------- plan export

// PlansDir is where exported plans are written: PLANS_DIR or <project>/.claude/plans.
func (s *Service) PlansDir() string {
	if s.Settings.PlansDir != "" {
		return s.Settings.PlansDir
	}
	return filepath.Join(s.Settings.ProjectRoot, ".claude", "plans")
}

// ExportPlan writes a finished plan run as a markdown file into PlansDir and remembers the path.
func (s *Service) ExportPlan(runID int64) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.ExportPlan(runID)
	}
	run, _ := s.DB.GetRun(runID)
	if run == nil || run.Kind != db.KindPlan {
		return "", userErr("run #%d is not a plan", runID)
	}
	if run.Status != db.StatusDone || run.ResultJSON == "" {
		return "", userErr("the plan is not finished yet")
	}
	if _, err := s.requireRoot(); err != nil {
		return "", err
	}
	var issue *db.Issue
	if run.IssueID != nil {
		issue, _ = s.DB.GetIssue(*run.IssueID)
	}
	if issue == nil {
		return "", userErr("the issue of this plan is gone")
	}
	dir := s.PlansDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", &UserError{"cannot create " + dir + ": " + err.Error()}
	}
	name := fmt.Sprintf("%s-%s-run%d.md", time.Now().Format("2006-01-02"), worktree.Slug(issue.Ref()), run.ID)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(planMarkdown(run, issue)), 0o644); err != nil {
		return "", &UserError{"cannot write " + path + ": " + err.Error()}
	}
	_ = s.DB.UpdateRun(runID, map[string]any{"plan_path": path})
	return path, nil
}

// planMarkdown renders a plan result as a markdown document in the project's plan-file style.
func planMarkdown(run *db.Run, issue *db.Issue) string {
	plan := taskPlanOf(run)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — %s\n\n", issue.Ref(), issue.Title)
	fmt.Fprintf(&b, "- Задача: %s\n- Исследование: mr-review, сессия #%d, агент %s", firstOf(issue.WebURL, issue.Ref()), run.ID, run.Runner)
	if run.SkillIdentifier != "" {
		fmt.Fprintf(&b, ", skill %s", run.SkillIdentifier)
	}
	fmt.Fprintf(&b, "\n- Дата: %s\n", time.Now().Format("2006-01-02"))
	if plan.Estimate != "" {
		fmt.Fprintf(&b, "- Оценка: %s\n", plan.Estimate)
	}
	if strings.TrimSpace(run.Notes) != "" {
		fmt.Fprintf(&b, "\n## Указания разработчика\n\n%s\n", strings.TrimSpace(run.Notes))
	}
	return b.String() + "\n" + plan.body()
}

// reviewResult mirrors prompts.ReviewSchema / VerifySchema.
type reviewResult struct {
	Summary     string `json:"summary"`
	Verdict     string `json:"verdict"`
	ReviewedSHA string `json:"reviewed_sha"`
	Findings    []struct {
		Severity    string `json:"severity"`
		Category    string `json:"category"`
		File        string `json:"file"`
		Line        *int64 `json:"line"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Suggestion  string `json:"suggestion"`
		Comment     string `json:"comment"`
	} `json:"findings"`
	NewFindings []struct {
		Severity    string `json:"severity"`
		Category    string `json:"category"`
		File        string `json:"file"`
		Line        *int64 `json:"line"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Suggestion  string `json:"suggestion"`
		Comment     string `json:"comment"`
	} `json:"new_findings"`
	Verified []struct {
		FindingID int64  `json:"finding_id"`
		Status    string `json:"status"`
		Note      string `json:"note"`
	} `json:"verified"`
	Discussions []struct {
		Author     string `json:"author"`
		File       string `json:"file"`
		Line       *int64 `json:"line"`
		Body       string `json:"body"`
		Assessment string `json:"assessment"`
		Addressed  bool   `json:"addressed"`
		// DiscussionID is the GitLab id from the prefetched list ("" when the agent found the thread itself).
		DiscussionID string `json:"discussion_id"`
	} `json:"unresolved_discussions"`
}

func (s *Service) store(run *db.Run, structured json.RawMessage, previous []db.Finding, fields map[string]any) error {
	fields["result_json"] = string(structured)
	if run.Kind == db.KindVerifyFinding {
		var check struct {
			Status   string `json:"status"`
			Evidence string `json:"evidence"`
		}
		if err := json.Unmarshal(structured, &check); err != nil {
			return err
		}
		fields["summary"], fields["verdict"] = check.Evidence, check.Status
		if run.FindingID == nil {
			return errors.New("run has no finding")
		}
		return s.DB.SetFindingCheck(*run.FindingID, check.Status, check.Evidence, run.ID)
	}
	if run.Kind == db.KindFixFindings {
		var report struct {
			Summary string `json:"summary"`
			Results []struct {
				FindingID int64  `json:"finding_id"`
				Status    string `json:"status"`
				Note      string `json:"note"`
			} `json:"results"`
		}
		_ = json.Unmarshal(structured, &report)
		fields["summary"] = report.Summary
		allowed := map[int64]bool{}
		for _, id := range run.SelectionOf().Findings {
			allowed[id] = true
		}
		for _, r := range report.Results {
			if !allowed[r.FindingID] {
				continue
			}
			switch r.Status {
			case "fixed":
				_ = s.DB.SetFindingCheck(r.FindingID, "fixed", r.Note, run.ID)
			case "not_confirmed":
				_ = s.DB.SetFindingCheck(r.FindingID, "not_confirmed", r.Note, run.ID)
			}
		}
		return nil
	}
	if !run.IsReview() {
		var generic struct {
			Summary string `json:"summary"`
			Verdict string `json:"verdict"`
		}
		_ = json.Unmarshal(structured, &generic)
		fields["summary"] = generic.Summary
		if run.Kind == db.KindImplement {
			s.storeFixResults(run, implementReportOf(&db.Run{ResultJSON: string(structured)}))
		}
		if run.Kind == db.KindThreadCheck {
			fields["verdict"] = generic.Verdict
		}
		return nil
	}
	var res reviewResult
	if err := json.Unmarshal(structured, &res); err != nil {
		return err
	}
	fields["summary"], fields["verdict"] = res.Summary, res.Verdict
	if res.ReviewedSHA != "" && run.MRID != nil { // the head of a task branch is known, the agent's word is not needed
		fields["head_sha"] = res.ReviewedSHA
	}
	var findings []db.Finding
	if run.Kind == db.KindReviewVerify {
		verified := map[int64]struct{ Status, Note string }{}
		for _, v := range res.Verified {
			verified[v.FindingID] = struct{ Status, Note string }{v.Status, v.Note}
		}
		// The carried findings were written against the base run's head; their lines are moved to the head
		// this run read, so that «file:line» means the same thing as the MR's current diff in GitLab.
		baseSHA := ""
		if run.BaseRunID != nil {
			if base, _ := s.DB.GetRun(*run.BaseRunID); base != nil {
				baseSHA = base.HeadSHA
			}
		}
		shift := s.lineShift(baseSHA, run.HeadSHA)
		for _, prev := range previous {
			status, note := "open", "Not addressed by the verify run"
			if rejected(prev.Status) {
				status, note = prev.Status, prev.VerifyNote // the developer's decision stands; the agent did not re-check it
			} else if v, ok := verified[prev.ID]; ok {
				status, note = firstOf(v.Status, "open"), v.Note
			}
			origin := prev.ID
			findings = append(findings, db.Finding{OriginFindingID: &origin, Status: status, Severity: prev.Severity, Category: prev.Category, File: prev.File,
				Line: shift(prev.File, prev.Line), Title: prev.Title, Description: prev.Description, Suggestion: prev.Suggestion, Comment: prev.Comment, VerifyNote: note,
				CheckStatus: prev.CheckStatus, CheckRunID: prev.CheckRunID, GitLabNoteURL: prev.GitLabNoteURL})
		}
		for _, f := range res.NewFindings {
			findings = append(findings, db.Finding{Status: "open", Severity: f.Severity, Category: f.Category, File: f.File, Line: f.Line, Title: f.Title, Description: f.Description, Suggestion: f.Suggestion, Comment: f.Comment, VerifyNote: "New in this head"})
		}
	} else {
		for _, f := range res.Findings {
			findings = append(findings, db.Finding{Status: "open", Severity: f.Severity, Category: f.Category, File: f.File, Line: f.Line, Title: f.Title, Description: f.Description, Suggestion: f.Suggestion, Comment: f.Comment})
		}
	}
	// The verdict shown in the UI always agrees with the findings: an "approve with comments" without a single
	// open finding (or an "approve" next to a HIGH) confuses more than it informs.
	fields["verdict"] = DeriveVerdict(res.Verdict, findings)
	if err := s.DB.ReplaceFindings(run.ID, findings); err != nil {
		return err
	}
	var live []db.MRDiscussion
	if run.MRID != nil {
		live, _ = s.DB.ListMRDiscussions(*run.MRID)
	}
	var discussions []db.Discussion
	for _, d := range res.Discussions {
		discussions = append(discussions, db.Discussion{Author: d.Author, File: d.File, Line: d.Line, Body: d.Body, Assessment: d.Assessment, Addressed: d.Addressed,
			GitLabID: matchThread(live, d.DiscussionID, d.Author, d.File, d.Line)})
	}
	return s.DB.ReplaceDiscussions(run.ID, discussions)
}

// DeriveVerdict returns the verdict that matches the open findings: blocked for CRITICAL, request_changes for
// HIGH, approve_with_comments for anything else open, approve when nothing is open. The agent's own verdict is
// kept only when it says the same.
func DeriveVerdict(agentVerdict string, findings []db.Finding) string {
	derived := "approve"
	for _, f := range findings {
		if f.Status != "open" && f.Status != "" {
			continue
		}
		switch strings.ToUpper(f.Severity) {
		case "CRITICAL":
			return "blocked"
		case "HIGH":
			derived = "request_changes"
		default:
			if derived == "approve" {
				derived = "approve_with_comments"
			}
		}
	}
	return derived
}

// ---------------------------------------------------------------------------------- follow-up chat

// Ask queues a follow-up question in the run's agent session (a run of kind ask); the question and the answer are
// stored in the run's dialog. It returns the id of the ask run.
func (s *Service) Ask(runID int64, question string) (int64, error) {
	if v := s.forRun(runID); v != s {
		return v.Ask(runID, question)
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return 0, userErr("question is empty")
	}
	run, _ := s.DB.GetRun(runID)
	if run == nil {
		return 0, userErr("run #%d not found", runID)
	}
	if run.Status != db.StatusDone && run.Status != db.StatusFailed && run.Status != db.StatusCancelled {
		return 0, userErr("wait until the run has finished")
	}
	if run.SessionID == "" {
		return 0, userErr("this run has no resumable session (the %s runner did not report one)", run.Runner)
	}
	if busy := s.sessionUser(run.SessionID); busy != 0 {
		return 0, userErr("the agent session is being continued by run #%d right now: wait for it to finish", busy)
	}
	if active, _ := s.DB.ActiveAsk(runID); active != nil {
		return 0, userErr("the agent is still answering the previous question (#%d)", active.ID)
	}
	r, _, err := s.pickRunner(run.Runner)
	if err != nil {
		return 0, err
	}
	// The question is a run of its own: queued like any other, stoppable, with permission prompts; the answer
	// lands in the asked run's dialog.
	id, err := s.enqueue(db.Run{Kind: db.KindAsk, MRID: run.MRID, IssueID: run.IssueID, BaseRunID: &run.ID, HeadSHA: run.HeadSHA,
		Runner: r.Name(), Notes: question, WorkDir: run.WorkDir, Branch: run.Branch})
	if err != nil {
		return 0, err
	}
	_, _ = s.DB.AddMessage(runID, "user", question, 0, 0)
	return id, nil
}

// prepareAsk sets up a follow-up question: the asked run's session, in the directory that session lives in
// (a removed review worktree is restored at the reviewed head), read-only.
func (s *Service) prepareAsk(ctx context.Context, run *db.Run, req *runner.Request, logln func(string)) error {
	base, _ := s.DB.GetRun(derefID(run.BaseRunID))
	if base == nil || base.SessionID == "" {
		return errors.New("the asked run or its agent session is gone")
	}
	dir := base.WorkDir
	if dir != "" && !dirExists(dir) {
		dir = s.restoreReviewDir(ctx, base, nil)
	}
	if dir == "" {
		dir = s.Settings.ProjectRoot
	}
	logln(fmt.Sprintf("follow-up question in the session of run #%d (%s)", base.ID, dir))
	req.Dir, req.ProtectDirs = dir, protectDirs(s.Settings.ProjectRoot, dir)
	req.Mode, req.Agent, req.Schema = runner.ModeReadOnly, "", nil
	req.ResumeSessionID = base.SessionID
	req.Prompt = prompts.FollowUp(run.Notes)
	req.SessionName = ""
	if req.Timeout <= 0 || req.Timeout > askTimeout {
		req.Timeout = askTimeout
	}
	return nil
}

// resumeWarmWindow is how long after its last run an agent session is still worth resuming automatically: a bit
// under the one-hour prompt cache lifetime. A variable so that tests can shorten it.
var resumeWarmWindow = 50 * time.Minute

// sessionWarm reports whether the last run of the agent session ended within resumeWarmWindow.
func (s *Service) sessionWarm(sessionID string) bool {
	runs, _ := s.DB.ListRunsBySession(sessionID)
	for _, r := range runs {
		at := r.FinishedAt
		if at == "" {
			at = r.StartedAt
		}
		if t, err := time.Parse(time.RFC3339, at); err == nil && time.Since(t) < resumeWarmWindow {
			return true
		}
	}
	return false
}

// askTimeout bounds a follow-up question (the agent answers from what it already knows).
const askTimeout = 15 * time.Minute

// finishAsk puts the outcome of a follow-up question into the asked run's dialog and ends the ask run.
func (s *Service) finishAsk(run *db.Run, result *runner.Result, runErr error, fields map[string]any) {
	baseID := derefID(run.BaseRunID)
	switch {
	case errors.Is(runErr, runner.ErrCancelled):
		fields["status"], fields["error"] = db.StatusCancelled, "Cancelled"
		_, _ = s.DB.AddMessage(baseID, "error", "вопрос остановлен", 0, 0)
	case runErr != nil:
		fields["status"], fields["error"] = db.StatusFailed, runErr.Error()
		_, _ = s.DB.AddMessage(baseID, "error", runErr.Error(), 0, 0)
	default:
		answer := strings.TrimSpace(result.Text)
		fields["status"], fields["summary"] = db.StatusDone, answer
		_, _ = s.DB.AddMessage(baseID, "assistant", answer, result.CostUSD, result.Usage.Total())
		// The follow-up grew the same session: the asked run's context fill and session id follow it.
		base := map[string]any{}
		if result.Context.Tokens > 0 {
			base["context_tokens"] = result.Context.Tokens
			if result.Context.Window > 0 {
				base["context_window"] = result.Context.Window
			}
		}
		if result.SessionID != "" {
			base["session_id"] = result.SessionID
		}
		_ = s.DB.UpdateRun(baseID, base)
	}
	_ = s.DB.UpdateRun(run.ID, fields)
}

// maxFocusChars caps the review focus note: it is a short hint, not a second prompt.
const maxFocusChars = 4000

// SetReviewFocus stores what the next reviews of an MR should pay attention to ("" clears it).
func (s *Service) SetReviewFocus(mrID int64, focus string) error {
	if mr, _ := s.DB.GetMR(mrID); mr == nil {
		return userErr("merge request #%d not found", mrID)
	}
	focus = strings.TrimSpace(focus)
	if len([]rune(focus)) > maxFocusChars {
		return userErr("слишком длинный текст: до %d символов", maxFocusChars)
	}
	return s.DB.SetMRReviewFocus(mrID, focus)
}

// SetFindingStatus records the developer's decision about a finding (open / false_positive / ignored / resolved).
func (s *Service) SetFindingStatus(findingID int64, status string) error {
	if f, _ := s.DB.GetFinding(findingID); f == nil {
		return userErr("finding #%d not found", findingID)
	}
	if err := s.DB.SetFindingStatus(findingID, status); err != nil {
		return &UserError{err.Error()}
	}
	s.noteFindingStatus(findingID, status)
	return nil
}

// SetFindingsStatus records one decision for several findings of one MR at once (bulk triage).
func (s *Service) SetFindingsStatus(mrID int64, ids []int64, status string) error {
	if len(ids) == 0 {
		return userErr("не выбрано ни одного замечания")
	}
	for _, id := range ids {
		f, _ := s.DB.GetFinding(id)
		if f == nil {
			return userErr("finding #%d not found", id)
		}
		if run, _ := s.DB.GetRun(f.RunID); run == nil || run.MRID == nil || *run.MRID != mrID {
			return userErr("finding #%d does not belong to this merge request", id)
		}
	}
	if err := s.DB.SetFindingsStatus(ids, status); err != nil {
		return &UserError{err.Error()}
	}
	return nil
}

// UsageSnapshots returns the last known subscription usage per runner (empty when polling is off).
func (s *Service) UsageSnapshots() map[string]usage.Snapshot {
	if s.Usage == nil {
		return map[string]usage.Snapshot{}
	}
	return s.Usage.Snapshots()
}

// ---------------------------------------------------------------------------------- review worktree janitor

// janitorInterval is how often idle review worktrees are checked.
const janitorInterval = 10 * time.Minute

// RunJanitor sweeps idle review worktrees right away and then every janitorInterval until ctx is done.
func (s *Service) RunJanitor(ctx context.Context) {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	for {
		s.CleanupReviewWorktrees(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CleanupReviewWorktrees removes review worktrees nobody uses: every idle one with force, otherwise those idle for
// longer than REVIEW_WORKTREE_TTL_MIN (0 = never by age). A worktree claimed by an active run is always kept.
// Review worktrees are disposable: the next review recreates them at the MR head, and a follow-up question restores
// the one its session lived in.
func (s *Service) CleanupReviewWorktrees(ctx context.Context, force bool) []string {
	if s == s.root {
		var removed []string
		for _, v := range s.otherViews() {
			removed = append(removed, v.CleanupReviewWorktrees(ctx, force)...)
		}
		return append(s.cleanupReviewWorktrees(ctx, force), removed...)
	}
	return s.cleanupReviewWorktrees(ctx, force)
}

func (s *Service) cleanupReviewWorktrees(ctx context.Context, force bool) []string {
	if s.Worktrees == nil || (!force && s.Settings.ReviewWorktreeTTLMin <= 0) {
		return nil
	}
	entries, err := s.Worktrees.ListReview(ctx)
	if err != nil {
		return nil
	}
	ttl := time.Duration(s.Settings.ReviewWorktreeTTLMin) * time.Minute
	var removed []string
	for _, e := range entries {
		if !force {
			idle, ok := s.idleFor(e.Path)
			if !ok || idle < ttl {
				continue
			}
		}
		if s.removeReviewWorktree(ctx, e.Path) {
			removed = append(removed, e.Path)
		}
	}
	return removed
}

// RemoveReviewWorktree removes one review worktree by hand (Workspaces page) unless a run is active in it.
func (s *Service) RemoveReviewWorktree(path string) error {
	for _, v := range s.otherViews() {
		if v.Worktrees != nil && v.Worktrees.IsReview(path) {
			return v.RemoveReviewWorktree(path)
		}
	}
	if s.Worktrees == nil || !s.Worktrees.IsReview(path) {
		return userErr("%s is not a review worktree", path)
	}
	if active, _ := s.DB.ActiveRunForWorkDir(path); active != nil {
		return userErr("session #%d is still working in this worktree", active.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	if !s.removeReviewWorktree(ctx, path) {
		return userErr("could not remove %s (see the server log)", path)
	}
	return nil
}

// removeReviewWorktree removes a review worktree unless an active run claimed it; reports success.
func (s *Service) removeReviewWorktree(ctx context.Context, path string) bool {
	ok, err := s.Worktrees.RemoveIf(ctx, path, func() bool {
		active, _ := s.DB.ActiveRunForWorkDir(path)
		return active != nil
	})
	if err != nil {
		fmt.Printf("review worktree %s: %v\n", path, err)
		return false
	}
	if ok {
		fmt.Printf("removed review worktree %s\n", path)
	}
	return ok
}

// idleFor is how long a review worktree has been unused: since the last run or follow-up in it, else since the
// directory changed last (created before run tracking or by hand).
func (s *Service) idleFor(path string) (time.Duration, bool) {
	if at := s.DB.LastActivityForWorkDir(path); at != "" {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			return time.Since(t), true
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return time.Since(info.ModTime()), true
}

// dropReviewWorktree removes the review worktree of an MR that left the main list (merged, closed, approved,
// hidden, deleted): nothing will review it again, so the checkout only takes disk space.
func (s *Service) dropReviewWorktree(mr *db.MergeRequest) {
	if mr == nil {
		return
	}
	if v := s.forMR(mr.ID); v != s {
		v.dropReviewWorktree(mr)
		return
	}
	if s.Worktrees == nil {
		return
	}
	path := s.Worktrees.ReviewPath(mr.Ref())
	if !s.Worktrees.Exists(path) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	s.removeReviewWorktree(ctx, path)
}

// restoreReviewDir recreates the review worktree a finished session lived in (removed as idle) at the reviewed head,
// so the agent session resumes from the same path. Falls back to the project root.
func (s *Service) restoreReviewDir(ctx context.Context, run *db.Run, log *os.File) string {
	root := s.Settings.ProjectRoot
	logln := func(line string) {
		if log != nil {
			fmt.Fprintln(log, line)
		}
	}
	if run.MRID == nil || s.Worktrees == nil || !s.Worktrees.IsReview(run.WorkDir) {
		logln("session directory " + run.WorkDir + " is gone; continuing from the project root")
		return root
	}
	mr, _ := s.DB.GetMR(*run.MRID)
	if mr == nil {
		return root
	}
	path, err := s.Worktrees.PrepareDetached(ctx, mr.Ref(), mr.SourceBranch, firstOf(run.HeadSHA, mr.HeadSHA), logln)
	if err != nil {
		logln("review worktree could not be restored (" + err.Error() + "); continuing from the project root")
		return root
	}
	logln("review worktree restored for the follow-up: " + path)
	return path
}

// Workspace summarises one worktree for the workspaces page.
type Workspace struct {
	Path        string
	Name        string // directory name (review worktrees have no branch)
	Review      bool   // read-only review worktree: disposable, removed when idle
	Branch      string
	Head        string
	Run         *db.Run // newest run that used it (nil when unknown)
	Active      bool
	Dirty       bool
	HasUpstream bool
	Unpushed    int
	State       string // active | dirty | clean | pushed
}

// Workspaces lists the dashboard's worktrees with their git state and the run that created them.
func (s *Service) Workspaces() ([]Workspace, error) {
	if s == s.root {
		out, err := s.workspaces()
		for _, v := range s.otherViews() {
			more, _ := v.workspaces()
			out = append(out, more...)
		}
		return out, err
	}
	return s.workspaces()
}

func (s *Service) workspaces() ([]Workspace, error) {
	if s.Worktrees == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	entries, err := s.Worktrees.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Workspace
	for _, e := range entries {
		w := Workspace{Path: e.Path, Name: filepath.Base(e.Path), Review: s.Worktrees.IsReview(e.Path), Branch: e.Branch, Head: e.Head}
		w.Run, _ = s.DB.LatestRunForWorkDir(e.Path)
		if w.Run != nil && w.Run.Active() {
			w.Active = true
		}
		status, _ := s.Worktrees.Status(ctx, e.Path)
		w.Dirty = strings.TrimSpace(status) != ""
		w.Unpushed, w.HasUpstream = s.Worktrees.Unpushed(ctx, e.Path)
		switch {
		case w.Active:
			w.State = "active"
		case w.Dirty:
			w.State = "dirty"
		case w.HasUpstream && w.Unpushed == 0:
			w.State = "pushed"
		default:
			w.State = "clean"
		}
		out = append(out, w)
	}
	return out, nil
}

// ---------------------------------------------------------------------------------- worktree actions

// WorktreeState summarises a worktree for the run page.
type WorktreeState struct {
	Exists      bool
	Path        string
	Branch      string
	Root        string // the main checkout the worktree shares .git (and so the branch) with
	InRepo      bool   // the branch exists in the main checkout's refs
	Status      string
	Diff        string
	Log         string
	Unpushed    int  // commits not yet on origin
	HasUpstream bool // the branch exists on origin
	Base        string
	Behind      int // commits origin/<Base> has that the branch does not (as of the last fetch)
}

// Checkout is the command that switches the main checkout to the branch; possible once the worktree is gone,
// because git lets a branch be checked out in one worktree at a time.
func (w WorktreeState) Checkout() string { return "git checkout " + w.Branch }

// IssueWorkspace is a worktree an edit run of an issue worked in, with its git state: one per directory (branch).
type IssueWorkspace struct {
	WorktreeState
	Run    *db.RunSummary // newest run that worked in it
	Active bool           // that run is still editing
}

// IssueWorkspaces lists the worktrees of the issue's edit runs (runs newest first), one per directory, including
// those already removed while their branch still exists in the main checkout — the branch is what the developer wants.
func (s *Service) IssueWorkspaces(runs []db.RunSummary) []IssueWorkspace {
	if s.Worktrees == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []IssueWorkspace
	for i := range runs {
		r := &runs[i]
		if !r.IsEdit() || r.WorkDir == "" || seen[r.WorkDir] {
			continue
		}
		seen[r.WorkDir] = true
		w := IssueWorkspace{Run: r, Active: r.Active()}
		if w.Active {
			w.WorktreeState = WorktreeState{Path: r.WorkDir, Branch: r.Branch, Root: s.Settings.ProjectRoot, Exists: s.Worktrees.Exists(r.WorkDir), InRepo: true}
		} else {
			w.WorktreeState = s.Worktree(&r.Run)
		}
		if !w.Exists && !w.InRepo {
			continue // nothing left of it
		}
		out = append(out, w)
	}
	return out
}

// Clean reports whether everything in the worktree is committed.
func (w WorktreeState) Clean() bool { return w.Exists && strings.TrimSpace(w.Status) == "" }

// Pushed reports whether the branch is on origin with no local commits ahead.
func (w WorktreeState) Pushed() bool { return w.Exists && w.HasUpstream && w.Unpushed == 0 }

// MRDraft is the prefilled «Довести до MR» form: title and a description built from the agent's report.
type MRDraft struct {
	Title       string
	Description string
}

// MRDraftFor builds the MR title and description of an implementation run from the issue and the agent's report.
func (s *Service) MRDraftFor(run *db.Run, issue *db.Issue) MRDraft {
	draft := MRDraft{}
	if issue != nil {
		draft.Title = s.mrTitle(issue)
	}
	var report struct {
		Summary    string   `json:"summary"`
		Tests      string   `json:"tests"`
		Todo       []string `json:"todo"`
		SelfReview string   `json:"self_review"`
	}
	_ = json.Unmarshal([]byte(run.ResultJSON), &report)
	var b strings.Builder
	if issue != nil && !issue.Local() {
		fmt.Fprintf(&b, "Closes %s\n\n", issue.WebURL)
	}
	if report.Summary != "" {
		b.WriteString("## Что сделано\n\n" + strings.TrimSpace(report.Summary) + "\n\n")
	}
	if report.Tests != "" {
		b.WriteString("## Проверки\n\n" + strings.TrimSpace(report.Tests) + "\n\n")
	}
	if len(report.Todo) > 0 {
		b.WriteString("## Известные ограничения\n\n")
		for _, t := range report.Todo {
			b.WriteString("- " + strings.TrimSpace(t) + "\n")
		}
		b.WriteString("\n")
	}
	if report.SelfReview != "" {
		b.WriteString("## Self-review\n\n" + strings.TrimSpace(report.SelfReview) + "\n")
	}
	draft.Description = strings.TrimSpace(b.String())
	return draft
}

// Worktree returns the current state of a run's worktree.
func (s *Service) Worktree(run *db.Run) WorktreeState {
	state := WorktreeState{Path: run.WorkDir, Branch: run.Branch, Root: s.Settings.ProjectRoot}
	if s.Worktrees == nil || run.WorkDir == "" {
		return state
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	state.InRepo = run.Branch != "" && s.Worktrees.HasBranch(ctx, run.Branch)
	if !s.Worktrees.Exists(run.WorkDir) {
		return state
	}
	state.Exists = true
	state.Status, _ = s.Worktrees.Status(ctx, run.WorkDir)
	state.Diff, _ = s.Worktrees.Diff(ctx, run.WorkDir)
	state.Log, _ = s.Worktrees.Log(ctx, run.WorkDir)
	state.Unpushed, state.HasUpstream = s.Worktrees.Unpushed(ctx, run.WorkDir)
	state.Base, state.Behind = s.Settings.BaseBranch, s.Worktrees.State(ctx, run.WorkDir).Behind
	return state
}

func (s *Service) editRun(runID int64) (*db.Run, error) {
	run, _ := s.DB.GetRun(runID)
	if run == nil || !run.IsEdit() {
		return nil, userErr("run #%d is not a worktree run", runID)
	}
	if run.Active() {
		return nil, userErr("the run is still active")
	}
	if run.IssueID != nil {
		if err := s.workflowRuns(*run.IssueID); err != nil {
			return nil, err
		}
	}
	if s.Worktrees == nil || !s.Worktrees.Exists(run.WorkDir) {
		return nil, userErr("the worktree no longer exists")
	}
	return run, nil
}

// Commit commits everything in the run's worktree.
func (s *Service) Commit(runID int64, message string) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.Commit(runID, message)
	}
	run, err := s.editRun(runID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	out, err := s.Worktrees.Commit(ctx, run.WorkDir, message)
	if err != nil {
		return "", &UserError{err.Error()}
	}
	return out, nil
}

// Push pushes the run's branch to origin.
func (s *Service) Push(runID int64) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.Push(runID)
	}
	run, err := s.editRun(runID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	out, err := s.Worktrees.Push(ctx, run.WorkDir, run.Branch)
	if err != nil {
		return "", &UserError{err.Error()}
	}
	return out, nil
}

// CreateMR opens a merge request for an implement run's branch.
func (s *Service) CreateMR(runID int64, title, description string) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.CreateMR(runID, title, description)
	}
	run, err := s.editRun(runID)
	if err != nil {
		return "", err
	}
	if run.IssueID == nil {
		return "", userErr("only implementation runs create merge requests; comment fixes update the existing MR")
	}
	issue, _ := s.DB.GetIssue(*run.IssueID)
	if issue == nil {
		return "", userErr("issue not found")
	}
	host, project := s.codeProject(issue)
	if strings.TrimSpace(title) == "" {
		title = s.mrTitle(issue)
	}
	if strings.TrimSpace(description) == "" && !issue.Local() {
		description = "Closes " + issue.WebURL
	}
	url, err := s.GitLab.CreateMR(host, project, run.Branch, s.Settings.BaseBranch, title, description)
	if err != nil {
		return "", &UserError{err.Error()}
	}
	return url, nil
}

// ReleaseBranch removes the run's worktree so the branch can be checked out in the main checkout (git allows a
// branch in one worktree at a time). Refuses while there are uncommitted changes: nothing may be lost silently.
// Returns the command to run in the main checkout; the developer's checkout itself is never switched by the dashboard.
func (s *Service) ReleaseBranch(runID int64) (string, error) {
	if v := s.forRun(runID); v != s {
		return v.ReleaseBranch(runID)
	}
	run, err := s.editRun(runID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	status, err := s.Worktrees.Status(ctx, run.WorkDir)
	if err != nil {
		return "", &UserError{err.Error()}
	}
	if strings.TrimSpace(status) != "" {
		return "", userErr("в workspace есть незакоммиченные изменения — сначала нажмите Commit (или удалите workspace, если они не нужны)")
	}
	if err := s.Worktrees.Remove(ctx, run.WorkDir); err != nil {
		return "", &UserError{err.Error()}
	}
	return WorktreeState{Branch: run.Branch}.Checkout(), nil
}

// RemoveWorktree deletes the worktree directory of a run (branch is kept).
func (s *Service) RemoveWorktree(runID int64) error {
	if v := s.forRun(runID); v != s {
		return v.RemoveWorktree(runID)
	}
	run, err := s.editRun(runID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktree.Timeout)
	defer cancel()
	if err := s.Worktrees.Remove(ctx, run.WorkDir); err != nil {
		return &UserError{err.Error()}
	}
	return nil
}

// ---------------------------------------------------------------------------------- helpers

func (s *Service) promptIssue(issue *db.Issue) prompts.Issue {
	out := prompts.Issue{WebURL: issue.WebURL, ProjectPath: issue.ProjectPath, Host: issue.GitLabHost, IID: issue.IID, Title: issue.Title, Description: issue.Description, Local: issue.Local()}
	mrs, notes := s.DB.IssueLinks(issue.ID)
	for _, n := range notes {
		out.Comments = append(out.Comments, prompts.IssueComment{Author: n.Author, Body: n.Body, CreatedAt: n.CreatedAt})
	}
	for _, m := range mrs {
		out.MRs = append(out.MRs, fmt.Sprintf("%s!%d (%s, branch %s) %s", m.ProjectPath, m.IID, m.State, firstOf(m.SourceBranch, "?"), m.Title))
	}
	return out
}

func promptMR(mr *db.MergeRequest) prompts.MR {
	return prompts.MR{WebURL: mr.WebURL, ProjectPath: mr.ProjectPath, Host: mr.GitLabHost, IID: mr.IID, Title: mr.Title, SourceBranch: mr.SourceBranch, TargetBranch: mr.TargetBranch, HeadSHA: mr.HeadSHA}
}

func toPrev(findings []db.Finding) []prompts.PrevFinding {
	out := make([]prompts.PrevFinding, 0, len(findings))
	for _, f := range findings {
		if f.Status != "open" {
			continue // only open findings are re-checked by the agent
		}
		out = append(out, prompts.PrevFinding{ID: f.ID, Severity: f.Severity, File: f.File, Line: f.Line, Title: f.Title, Description: f.Description})
	}
	return out
}

func skillID(s *skill.Skill) string {
	if s == nil {
		return ""
	}
	return s.Identifier()
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// BashCommand is the shell command of a Bash permission prompt ("" for other tools), for showing it as text.
func BashCommand(a db.Approval) string {
	if a.ToolName != "Bash" {
		return ""
	}
	return bashCommand([]byte(a.InputJSON))
}

// errText is the message of err ("" for nil).
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// rejected reports whether a finding status is the developer's rejection (kept out of re-checks and new reviews).
func rejected(status string) bool { return status == "false_positive" || status == "ignored" }

// maxAgentNotesChars caps the «Указания агенту» of a task.
const maxAgentNotesChars = 8000

// SetIssueNotes stores the «Указания агенту» of a task ("" clears them). Runs started from the task page send
// the same text as their notes.
func (s *Service) SetIssueNotes(issueID int64, notes string) error {
	if issue, _ := s.DB.GetIssue(issueID); issue == nil {
		return userErr("issue #%d not found", issueID)
	}
	notes = strings.TrimSpace(notes)
	if len([]rune(notes)) > maxAgentNotesChars {
		return userErr("слишком длинный текст: до %d символов", maxAgentNotesChars)
	}
	return s.DB.SetIssueAgentNotes(issueID, notes)
}

// relativePaths shortens absolute paths under dir to paths relative to it ("/…/worktrees/x/src/A.php" → "src/A.php").
func relativePaths(text, dir string) string {
	if dir == "" {
		return text
	}
	return strings.ReplaceAll(text, strings.TrimSuffix(dir, "/")+"/", "")
}

// requireFixRights refuses runs that change an MR branch for anyone but its author or an assignee.
func (s *Service) requireFixRights(mr *db.MergeRequest) error {
	if mr.CanFix(s.CurrentUser()) {
		return nil
	}
	return userErr("only the author or an assignee lets an agent change the MR branch (!%d is by %s); for others' MRs use the review results", mr.IID, mr.Author)
}

// objectWord names what a run is about, for messages.
func objectWord(run db.Run) string {
	switch {
	case run.MRID != nil:
		return "merge request"
	case run.IssueID != nil:
		return "issue"
	}
	return "workspace"
}

// claimSession marks an agent session as being resumed by runID; it returns the run that already holds it (0 =
// claimed). Two `--resume` of one session at once would interleave two conversations in one history.
func (s *Service) claimSession(sessionID string, runID int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if holder := s.sessions[sessionID]; holder != 0 && holder != runID {
		return holder
	}
	if s.sessions == nil {
		s.sessions = map[string]int64{}
	}
	s.sessions[sessionID] = runID
	return 0
}

func (s *Service) releaseSession(sessionID string, runID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[sessionID] == runID {
		delete(s.sessions, sessionID)
	}
}

// sessionUser is the run resuming an agent session right now (0 = none).
func (s *Service) sessionUser(sessionID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessionID]
}
