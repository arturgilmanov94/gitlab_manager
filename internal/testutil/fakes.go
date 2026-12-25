// Package testutil provides fakes for GitLab and runners shared by app and web tests.
package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mr-review/internal/config"
	"mr-review/internal/gitlab"
	"mr-review/internal/runner"
)

// MRPayload builds a GitLab-like MR payload.
func MRPayload(iid int64, sha string) map[string]any {
	return map[string]any{
		"iid": float64(iid), "title": fmt.Sprintf("MR %d", iid),
		"web_url":       fmt.Sprintf("https://gitlab.example.com/group/sub/project/-/merge_requests/%d", iid),
		"author":        map[string]any{"username": "alice"},
		"assignees":     []any{map[string]any{"username": "alice"}},
		"reviewers":     []any{map[string]any{"username": "bob"}},
		"source_branch": "feature", "target_branch": "develop", "state": "opened", "sha": sha,
		"diff_refs":     map[string]any{"head_sha": sha},
		"head_pipeline": map[string]any{"status": "failed", "id": 9001.0, "web_url": "https://gitlab.example.com/group/sub/project/-/pipelines/9001"}, "diverged_commits_count": 3.0, "draft": false, "changes_count": "7",
		"labels":     []any{"High", "backend"},
		"references": map[string]any{"full": fmt.Sprintf("group/sub/project!%d", iid)},
		"updated_at": "2026-09-01T10:00:00+03:00",
	}
}

// IssuePayload builds a GitLab-like issue payload.
func IssuePayload(iid int64) map[string]any {
	return map[string]any{
		"iid": float64(iid), "title": fmt.Sprintf("Task %d", iid), "description": "Do the thing",
		"web_url": fmt.Sprintf("https://gitlab.example.com/group/sub/project/-/issues/%d", iid),
		"author":  map[string]any{"username": "bob"}, "state": "opened", "labels": []any{"backend"},
		"assignees":  []any{map[string]any{"username": "alice"}},
		"references": map[string]any{"full": fmt.Sprintf("group/sub/project#%d", iid)},
		"updated_at": "2026-09-01T10:00:00+03:00",
	}
}

// FakeGitLab is an in-memory gitlab.Client.
type FakeGitLab struct {
	mu         sync.Mutex
	MRs        map[int64]map[string]any
	Issues     map[int64]map[string]any
	Unresolved map[int64]int64
	Threads    map[int64][]gitlab.Discussion // overrides the canned discussions of an MR
	ApprovedBy map[int64][]string            // overrides the approvals of an MR
	Listed     []int64                       // MRs returned by ListOpenMRs; nil = every MR in MRs
	Calls      []string
	CreatedMR  string
	CreatedMRs int // CreateMR calls
	// KeepCreated makes a created MR (!100) readable afterwards; FailCreateMR breaks looking up the MR of a branch.
	KeepCreated, FailCreateMR bool
	// Posted records CreateDiscussion calls ("body" or "body @path:line"; drafts start with "[draft] "); RejectPosition makes diff comments fail.
	Posted         []string
	RejectPosition bool
	// Fail* make the corresponding calls fail (GitLab hiccups); UserCalls counts CurrentUser lookups.
	FailUnresolved bool
	FailWrite      bool     // replies, resolves, approvals and retries are refused
	Replies        []string // ReplyDiscussion calls
	Resolves       []string // ResolveDiscussion calls
	Writes         []string // Approve / Unapprove / RetryPipeline calls
	IssueMRs       map[int64][]gitlab.LinkedMR
	IssueNotes     map[int64][]gitlab.IssueNote
	FailApprovals  bool
	FailUser       bool
	UserCalls      int
}

// NewFakeGitLab seeds one MR (!42, authored by alice = the current user) and one issue (#7).
func NewFakeGitLab() *FakeGitLab {
	return &FakeGitLab{MRs: map[int64]map[string]any{42: MRPayload(42, "sha-1")}, Issues: map[int64]map[string]any{7: IssuePayload(7)}, Unresolved: map[int64]int64{42: 2}, ApprovedBy: map[int64][]string{}}
}

// Lock and Unlock guard the maps for tests that change them while the service works.
func (f *FakeGitLab) Lock()   { f.mu.Lock() }
func (f *FakeGitLab) Unlock() { f.mu.Unlock() }

// AddProjectSkill writes a project skill (.claude/skills/<name>/SKILL.md) into the fixture project.
func AddProjectSkill(t *testing.T, root, name, description string) {
	t.Helper()
	dir := filepath.Join(root, ".claude", "skills", name)
	_ = os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: "+description+"\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// AddProjectAgent writes a project agent (.claude/agents/<name>.md) into the fixture project.
func AddProjectAgent(t *testing.T, root, name, description string) {
	t.Helper()
	dir := filepath.Join(root, ".claude", "agents")
	_ = os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte("---\nname: "+name+"\ndescription: "+description+"\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *FakeGitLab) Detect() (string, string, bool) { return "/fake/glab", "fake", true }
func (f *FakeGitLab) AuthStatus(host string) (bool, string) {
	return true, "Logged in to gitlab.example.com as me"
}
func (f *FakeGitLab) CurrentUser(host string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.UserCalls++
	if f.FailUser {
		return "", errors.New("connection refused")
	}
	return "alice", nil
}
func (f *FakeGitLab) GetMR(ref gitlab.Ref) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, fmt.Sprintf("mr %s!%d@%s", ref.ProjectPath, ref.IID, ref.Host))
	if mr, ok := f.MRs[ref.IID]; ok {
		return mr, nil
	}
	return nil, errors.New("404 Not Found")
}

// SetThreads replaces the discussions GitLab returns for an MR (nil = none at all).
func (f *FakeGitLab) SetThreads(iid int64, list []gitlab.Discussion) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setThreadsLocked(iid, list)
}

// CallsCopy returns the calls recorded so far.
func (f *FakeGitLab) CallsCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}

// Discussions returns Threads[iid] when set; otherwise Unresolved[iid] canned unresolved threads (the first one is
// bob's «why?» on src/A.php:12 with a reply) followed by one resolved thread and one plain comment.
func (f *FakeGitLab) Discussions(ref gitlab.Ref) ([]gitlab.Discussion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, fmt.Sprintf("discussions %d", ref.IID))
	if f.FailUnresolved {
		return nil, errors.New("glab api discussions failed: 502")
	}
	return f.threadsLocked(ref.IID), nil
}

func (f *FakeGitLab) threadsLocked(iid int64) []gitlab.Discussion {
	if list, ok := f.Threads[iid]; ok {
		return list
	}
	var out []gitlab.Discussion
	for i := int64(0); i < f.Unresolved[iid]; i++ {
		d := gitlab.Discussion{ID: fmt.Sprintf("d%d", i+1), Resolvable: true, File: "src/A.php", Line: 12 + i, HeadSHA: "sha-1",
			Notes: []gitlab.Note{{ID: 100 + i, Author: "bob", AuthorName: "Bob", Body: "why?", CreatedAt: "2026-09-01T10:00:00+03:00"}}}
		if i == 0 {
			d.Notes = append(d.Notes, gitlab.Note{ID: 199, Author: "alice", AuthorName: "Alice", Body: "because", CreatedAt: "2026-09-01T11:00:00+03:00"})
		}
		out = append(out, d)
	}
	out = append(out, gitlab.Discussion{ID: "dr", Resolvable: true, Resolved: true, ResolvedBy: "alice", File: "src/A.php", Line: 3,
		Notes: []gitlab.Note{{ID: 300, Author: "carol", Body: "typo", CreatedAt: "2026-09-01T09:00:00+03:00"}}})
	out = append(out, gitlab.Discussion{ID: "dc", Notes: []gitlab.Note{{ID: 301, Author: "carol", Body: "LGTM overall", CreatedAt: "2026-09-01T09:30:00+03:00"}}})
	return out
}

// ReplyDiscussion adds alice's note to the thread (the canned threads become the MR's own list) and records
// "<discussion>: <body>" in Replies. FailWrite makes it fail.
func (f *FakeGitLab) ReplyDiscussion(ref gitlab.Ref, discussionID, body string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite {
		return 0, errors.New("GitLab did not accept the reply: 403 Forbidden")
	}
	list := append([]gitlab.Discussion(nil), f.threadsLocked(ref.IID)...)
	for i := range list {
		if list[i].ID == discussionID {
			id := int64(900 + len(f.Replies))
			list[i].Notes = append(append([]gitlab.Note(nil), list[i].Notes...), gitlab.Note{ID: id, Author: "alice", AuthorName: "Alice", Body: body, CreatedAt: "2026-09-02T10:00:00+03:00"})
			f.setThreadsLocked(ref.IID, list)
			f.Replies = append(f.Replies, discussionID+": "+body)
			return id, nil
		}
	}
	return 0, errors.New("GitLab did not accept the reply: 404 Discussion Not Found")
}

// ResolveDiscussion flips the thread and records "<discussion>=<resolved>" in Resolves.
func (f *FakeGitLab) ResolveDiscussion(ref gitlab.Ref, discussionID string, resolved bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite {
		return errors.New("GitLab did not change the thread: 403 Forbidden")
	}
	list := append([]gitlab.Discussion(nil), f.threadsLocked(ref.IID)...)
	for i := range list {
		if list[i].ID == discussionID {
			list[i].Resolved, list[i].ResolvedBy = resolved, "alice"
			f.setThreadsLocked(ref.IID, list)
			f.Resolves = append(f.Resolves, fmt.Sprintf("%s=%t", discussionID, resolved))
			return nil
		}
	}
	return errors.New("GitLab did not change the thread: 404 Discussion Not Found")
}

// Approve adds alice to the approvers (refused when sha is not the MR's head) and records the call in Writes.
func (f *FakeGitLab) Approve(ref gitlab.Ref, sha string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite {
		return errors.New("GitLab did not accept the approval: 403 Forbidden")
	}
	if head := gitlab.HeadSHA(f.MRs[ref.IID]); sha != "" && sha != head {
		return errors.New("GitLab did not accept the approval: 409 SHA does not match HEAD of source branch")
	}
	by, ok := f.ApprovedBy[ref.IID]
	if !ok && ref.IID == 42 {
		by = []string{"carol"}
	}
	f.ApprovedBy[ref.IID] = append(append([]string(nil), by...), "alice")
	f.Writes = append(f.Writes, fmt.Sprintf("approve %d %s", ref.IID, sha))
	return nil
}

// Unapprove removes alice from the approvers.
func (f *FakeGitLab) Unapprove(ref gitlab.Ref) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite {
		return errors.New("GitLab did not take the approval back: 403 Forbidden")
	}
	var rest []string
	for _, name := range f.ApprovedBy[ref.IID] {
		if name != "alice" {
			rest = append(rest, name)
		}
	}
	f.ApprovedBy[ref.IID] = rest
	f.Writes = append(f.Writes, fmt.Sprintf("unapprove %d", ref.IID))
	return nil
}

// RetryPipeline marks the head pipeline of every MR that has this pipeline as running.
func (f *FakeGitLab) RetryPipeline(ref gitlab.Ref, pipelineID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite {
		return errors.New("GitLab did not restart the pipeline: 403 Forbidden")
	}
	for _, mr := range f.MRs {
		if p, ok := mr["head_pipeline"].(map[string]any); ok && gitlab.Int(p, "id") == pipelineID {
			p["status"] = "running"
		}
	}
	f.Writes = append(f.Writes, fmt.Sprintf("retry %d", pipelineID))
	return nil
}

func (f *FakeGitLab) setThreadsLocked(iid int64, list []gitlab.Discussion) {
	if f.Threads == nil {
		f.Threads = map[int64][]gitlab.Discussion{}
	}
	f.Threads[iid] = list
}

func (f *FakeGitLab) GetApprovals(ref gitlab.Ref) (gitlab.Approvals, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailApprovals {
		return gitlab.Approvals{}, errors.New("glab api approvals failed: 502")
	}
	if by, ok := f.ApprovedBy[ref.IID]; ok {
		return gitlab.Approvals{Given: int64(len(by)), Required: 2, ApprovedBy: by}, nil
	}
	if ref.IID == 42 {
		return gitlab.Approvals{Given: 1, Required: 2, ApprovedBy: []string{"carol"}}, nil
	}
	return gitlab.Approvals{}, nil
}
func (f *FakeGitLab) ListOpenMRs(host, username string, roles []string, projectPath string) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, fmt.Sprintf("list-mrs %s %v", projectPath, roles))
	var out []map[string]any
	for iid, mr := range f.MRs {
		if f.Listed != nil && !containsInt(f.Listed, iid) {
			continue
		}
		out = append(out, mr)
	}
	return out, nil
}
func (f *FakeGitLab) GetIssue(ref gitlab.Ref) (map[string]any, error) {
	if issue, ok := f.Issues[ref.IID]; ok {
		return issue, nil
	}
	return nil, errors.New("404 Not Found")
}

// IssueLinks returns IssueMRs[iid] and IssueNotes[iid].
func (f *FakeGitLab) IssueLinks(ref gitlab.Ref) ([]gitlab.LinkedMR, []gitlab.IssueNote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.IssueMRs[ref.IID], f.IssueNotes[ref.IID], nil
}

func (f *FakeGitLab) ListOpenIssues(host, username, projectPath string) ([]map[string]any, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, "issues project="+projectPath)
	f.mu.Unlock()
	var out []map[string]any
	for _, issue := range f.Issues {
		if issue["state"] == "opened" { // GitLab lists open issues only
			out = append(out, issue)
		}
	}
	return out, nil
}

// MRDiffs returns a canned one-file diff.
func (f *FakeGitLab) MRDiffs(ref gitlab.Ref) ([]gitlab.FileDiff, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, fmt.Sprintf("diffs %d", ref.IID))
	return []gitlab.FileDiff{{OldPath: "src/A.php", NewPath: "src/A.php", Diff: "@@ -1,3 +1,4 @@\n-old\n+new line\n+another\n context\n"}}, nil
}

// FailedJobs returns the canned failed jobs of any pipeline (two jobs, one allowed to fail).
func (f *FakeGitLab) FailedJobs(ref gitlab.Ref, pipelineID int64) ([]gitlab.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, fmt.Sprintf("jobs %d", pipelineID))
	return []gitlab.Job{
		{ID: 501, Name: "phpunit", Stage: "test", Status: "failed", WebURL: "https://gitlab.example.com/group/sub/project/-/jobs/501", FailureReason: "script_failure"},
		{ID: 502, Name: "lint", Stage: "test", Status: "failed", WebURL: "https://gitlab.example.com/group/sub/project/-/jobs/502", FailureReason: "script_failure", AllowFailure: true},
	}, nil
}

// JobTrace returns a canned log tail.
func (f *FakeGitLab) JobTrace(ref gitlab.Ref, jobID int64, tailLines int) (string, error) {
	return fmt.Sprintf("$ vendor/bin/phpunit\n1) Tests\\AccountTest::testSave\nFailed asserting that null is identical to 42.\nFAILURES! (job %d)", jobID), nil
}

// Compare returns a fixed summary of "what changed" between two SHAs.
func (f *FakeGitLab) Compare(ref gitlab.Ref, from, to string) (gitlab.Changes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "compare "+from+".."+to)
	return gitlab.Changes{Commits: 2, Files: 1, Additions: 10, Deletions: 3}, nil
}

// CompareDiffs returns what arrived between two commits: a change in src/B.php (not a file of the MR — the target
// branch moved) and one in src/A.php (the MR's own file).
func (f *FakeGitLab) CompareDiffs(ref gitlab.Ref, from, to string) ([]gitlab.FileDiff, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "compare-diffs "+from+".."+to)
	return []gitlab.FileDiff{{OldPath: "src/B.php", NewPath: "src/B.php", Diff: "@@ -10,2 +10,3 @@ class B\n ctx\n+since " + from + "\n ctx2\n"},
		{OldPath: "src/A.php", NewPath: "src/A.php", Diff: "@@ -20,2 +20,3 @@ class A\n keep\n+fixed after " + from + "\n keep2\n"}}, nil
}

// OpenMROfBranch finds the MR CreateMR made, or an open one in MRs.
func (f *FakeGitLab) OpenMROfBranch(host, projectPath, sourceBranch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailCreateMR {
		return "", errors.New("502 Bad Gateway")
	}
	for _, mr := range f.MRs {
		if mr["source_branch"] == sourceBranch && mr["state"] == "opened" {
			return mr["web_url"].(string), nil
		}
	}
	return "", nil
}

func (f *FakeGitLab) CreateMR(host, projectPath, sourceBranch, targetBranch, title, description string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreatedMRs++
	if f.KeepCreated { // like GitLab: the MR is there from now on
		payload := MRPayload(100, "sha-100")
		payload["source_branch"], payload["title"], payload["web_url"] = sourceBranch, title, "https://gitlab.example.com/group/sub/project/-/merge_requests/100"
		f.MRs[100] = payload
	}
	f.CreatedMR = fmt.Sprintf("%s|%s|%s|%s|%s", projectPath, sourceBranch, targetBranch, title, description)
	return "https://gitlab.example.com/group/sub/project/-/merge_requests/100", nil
}

// MRVersions returns one version per MR, at the MR's current head.
func (f *FakeGitLab) MRVersions(ref gitlab.Ref) ([]gitlab.Version, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	head := ""
	if mr, ok := f.MRs[ref.IID]; ok {
		head = gitlab.HeadSHA(mr)
	}
	return []gitlab.Version{{ID: 9, HeadSHA: head, BaseSHA: "base-sha", StartSHA: "start-sha", State: "collected"}}, nil
}

// MRVersionDiffs returns a canned diff of src/A.php: lines 9-10 added, 8 and 11 unchanged context.
func (f *FakeGitLab) MRVersionDiffs(ref gitlab.Ref, versionID int64) ([]gitlab.FileDiff, error) {
	return []gitlab.FileDiff{{OldPath: "src/A.php", NewPath: "src/A.php", Diff: "@@ -8,2 +8,4 @@\n ctx\n+added\n+added too\n ctx\n"}}, nil
}

// Upload returns a PNG header, or HTML for a name that ends with .html.png.
func (f *FakeGitLab) Upload(host, projectPath, secret, name string) ([]byte, error) {
	if strings.HasSuffix(name, ".html.png") {
		return []byte("<html><script>x</script>"), nil
	}
	return []byte("\x89PNG\r\n\x1a\n" + host + " " + projectPath + " " + secret + " " + name), nil
}

// RawFile returns a numbered canned file.
func (f *FakeGitLab) RawFile(ref gitlab.Ref, path, sha string) (string, error) {
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "line %d of %s\n", i, path)
	}
	return b.String(), nil
}

// CreateDiscussion records the comment.
func (f *FakeGitLab) CreateDiscussion(ref gitlab.Ref, body string, pos *gitlab.Position) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pos != nil && f.RejectPosition {
		return 0, fmt.Errorf("GitLab did not accept the comment: 400 line_code can't be blank")
	}
	entry := body
	if pos != nil {
		entry = fmt.Sprintf("%s @%s:%d", body, pos.NewPath, pos.NewLine)
	}
	f.Posted = append(f.Posted, entry)
	return int64(1000 + len(f.Posted)), nil
}

// CreateDraftNote records the draft comment as "[draft] " + what CreateDiscussion would record.
func (f *FakeGitLab) CreateDraftNote(ref gitlab.Ref, body string, pos *gitlab.Position) (int64, error) {
	id, err := f.CreateDiscussion(ref, body, pos)
	if err == nil {
		f.mu.Lock()
		f.Posted[len(f.Posted)-1] = "[draft] " + f.Posted[len(f.Posted)-1]
		f.mu.Unlock()
	}
	return id, err
}

func containsInt(list []int64, v int64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// sessions numbers the agent sessions of fakes with a Reply.
var sessions atomic.Int64

// FakeRunner returns canned structured outputs in order and records requests.
type FakeRunner struct {
	mu        sync.Mutex
	Outputs   []map[string]any
	Requests  []runner.Request
	Block     chan struct{} // when non-nil, Run waits for it (or cancellation)
	FailWith  string
	Texts     []string // plain-text answers for follow-ups
	Session   string
	Ask       []runner.PermissionRequest // permission prompts the fake agent raises before answering
	Decisions []runner.PermissionDecision
	// Reply, when set, answers instead of Outputs and does the agent's file changes itself.
	Reply func(ctx context.Context, req runner.Request) (map[string]any, error)
}

// AskWrite makes the next run ask for a permission to write a file (like Claude Code outside the working dir).
func (f *FakeRunner) AskWrite(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Ask = append(f.Ask, runner.PermissionRequest{ToolName: "Write", Description: path, Input: json.RawMessage(`{"file_path":"` + path + `"}`),
		Reason: "Path is outside allowed working directories", Suggestions: json.RawMessage(`[{"type":"setMode","mode":"acceptEdits","destination":"session"}]`)})
}

// Lock/Unlock guard Requests for tests that inspect them while runs are in flight.
func (f *FakeRunner) Lock()   { f.mu.Lock() }
func (f *FakeRunner) Unlock() { f.mu.Unlock() }

func (f *FakeRunner) Name() string                   { return "claude" }
func (f *FakeRunner) Detect() (string, string, bool) { return "/fake/claude", "fake", true }
func (f *FakeRunner) Run(ctx context.Context, req runner.Request) (*runner.Result, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	block := f.Block
	f.mu.Unlock()
	if req.Log != nil {
		fmt.Fprintln(req.Log, "fake run")
	}
	if req.Progress != nil {
		req.Progress("Bash: fake command")
	}
	if req.Context != nil {
		req.Context(runner.ContextUsage{Tokens: 15000, Model: "claude-opus-4-1"})
	}
	// Like Claude Code: the session id arrives with the init event, tokens with every turn.
	session := f.Session
	if f.Reply != nil { // like a real agent: a session of its own unless one is continued
		if session = req.ResumeSessionID; session == "" {
			session = fmt.Sprintf("sess-%d", sessions.Add(1))
		}
	} else if session == "" {
		session = "sess-1"
	} else if session == "-" { // "-" = the agent reports no session id (Codex/Cursor may not)
		session = ""
	}
	if req.Session != nil && session != "" {
		req.Session(session)
	}
	streamed := runner.Usage{Input: 100, Output: 20}
	if req.Usage != nil {
		req.Usage(streamed)
	}
	partial := &runner.Result{SessionID: session, Usage: streamed}
	if req.Event != nil {
		req.Event(runner.ToolEvent{Tool: "Read", Detail: "src/A.php"})
		req.Event(runner.ToolEvent{Tool: "Bash", Detail: "fake command"})
		if req.Mode == runner.ModeEdit {
			req.Event(runner.ToolEvent{Tool: "Edit", Detail: "CHANGED.txt"})
			req.Event(runner.ToolEvent{Tool: "Bash", Detail: "vendor/bin/phpunit tests/Unit"})
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return partial, runner.ErrCancelled
		}
	}
	f.mu.Lock()
	ask := f.Ask
	f.Ask = nil
	f.mu.Unlock()
	var denials []map[string]any
	for _, prompt := range ask {
		decision := runner.PermissionDecision{Message: "no permission callback"}
		if req.Permission != nil {
			decision = req.Permission(ctx, prompt)
		}
		if ctx.Err() != nil {
			return nil, runner.ErrCancelled
		}
		f.mu.Lock()
		f.Decisions = append(f.Decisions, decision)
		f.mu.Unlock()
		if !decision.Allow {
			denials = append(denials, map[string]any{"tool_name": prompt.ToolName, "tool_input": map[string]any{"file_path": prompt.Description}})
		}
	}
	if f.FailWith != "" {
		return nil, errors.New(f.FailWith)
	}
	if f.Reply != nil && len(req.Schema) > 0 {
		out, err := f.Reply(ctx, req)
		if err != nil {
			return partial, err
		}
		raw, _ := json.Marshal(out)
		return &runner.Result{Structured: raw, SessionID: session, Models: []string{"claude-opus-4-1"}, Usage: runner.Usage{Input: 1000, Output: 200}, DurationMs: 5, Raw: []byte(`{"ok":1}`)}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(req.Schema) == 0 {
		text := "answer"
		if len(f.Texts) > 0 {
			text, f.Texts = f.Texts[0], f.Texts[1:]
		}
		return &runner.Result{Text: text, SessionID: session, CostUSD: 0.01, Usage: runner.Usage{Input: 100, Output: 50}, DurationMs: 3}, nil
	}
	if len(f.Outputs) == 0 {
		return nil, errors.New("fake runner: no canned output left")
	}
	out := f.Outputs[0]
	f.Outputs = f.Outputs[1:]
	raw, _ := json.Marshal(out)
	if req.Mode == runner.ModeEdit {
		_ = os.WriteFile(filepath.Join(req.Dir, "CHANGED.txt"), []byte("changed by fake agent\n"), 0o644)
	}
	res := &runner.Result{Structured: raw, SessionID: session, Models: []string{"claude-opus-4-1", "claude-haiku-4-5"}, CostUSD: 0.1, Usage: runner.Usage{Input: 1000, Output: 200, CacheRead: 50000, CacheWrite: 3000}, DurationMs: 5, Raw: []byte(`{"ok":1}`),
		Context: runner.ContextUsage{Tokens: 20000, Window: 200000, Model: "claude-opus-4-1"}}
	if len(denials) > 0 {
		res.Denials, _ = json.Marshal(denials)
	}
	return res, nil
}

// FullReviewOutput is a canned full review.
func FullReviewOutput(sha string) map[string]any {
	return map[string]any{
		"summary": "Looks mostly fine.", "verdict": "request_changes", "reviewed_sha": sha,
		"findings": []any{
			map[string]any{"severity": "HIGH", "category": "bug", "file": "src/A.php", "line": 10.0, "title": "Null deref", "description": "d", "suggestion": "s"},
			map[string]any{"severity": "LOW", "category": "style", "file": "src/B.php", "line": nil, "title": "Naming", "description": "d2", "suggestion": "", "comment": "нейминг бы поправить"},
		},
		"unresolved_discussions": []any{
			map[string]any{"author": "bob", "file": "src/A.php", "line": 12.0, "body": "why?", "assessment": "not addressed", "addressed": false},
		},
	}
}

// VerifyOutput is a canned verify result for two previous findings.
func VerifyOutput(first, second int64, sha string) map[string]any {
	return map[string]any{
		"summary": "One fixed.", "verdict": "approve_with_comments", "reviewed_sha": sha,
		"verified": []any{
			map[string]any{"finding_id": float64(first), "status": "fixed", "note": "guard added"},
			map[string]any{"finding_id": float64(second), "status": "open", "note": "unchanged"},
		},
		"new_findings": []any{
			map[string]any{"severity": "MEDIUM", "category": "logic", "file": "src/C.php", "line": 1.0, "title": "New", "description": "n", "suggestion": ""},
		},
		"unresolved_discussions": []any{},
	}
}

// PlanOutput is a canned plan.
func PlanOutput() map[string]any {
	return map[string]any{"summary": "Plan summary", "steps": []any{"one", "two"}, "files": []any{map[string]any{"path": "a.php", "change": "x"}}, "risks": []any{}, "questions": []any{}, "estimate": "S"}
}

// ImplementOutput is a canned implementation report.
func ImplementOutput() map[string]any {
	return map[string]any{"summary": "Implemented", "changes": []any{map[string]any{"path": "CHANGED.txt", "description": "added"}}, "tests": "none", "todo": []any{}, "commit_message": "group/sub/project#7 do the thing"}
}

// GitRepo creates a git repo with an initial commit on `develop` and an `origin` remote pointing at a bare clone.
func GitRepo(t *testing.T, dir string) string {
	t.Helper()
	// Commits made by the code under test (worktree.Commit) need an identity; CI runners have none configured.
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	_ = os.MkdirAll(dir, 0o755)
	run("init", "-q")
	run("symbolic-ref", "HEAD", "refs/heads/develop") // `git init -b` needs git 2.28+

	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("# rules\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".claude", "agents"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".claude", "agents", "mr-review.md"), []byte("---\nname: mr-review\ndescription: Review merge requests\n---\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".claude/\n"), 0o644)
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	bare := dir + ".git-remote"
	if out, err := exec.Command("git", "clone", "-q", "--bare", dir, bare).CombinedOutput(); err != nil {
		t.Fatalf("bare clone: %v %s", err, out)
	}
	run("remote", "add", "origin", "ssh://git@gitlab.example.com:22122/group/sub/project.git")
	run("remote", "set-url", "origin", bare)
	return dir
}

// gitIn runs git in dir and fails the test on error.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// DeadRemote fetches origin/develop into the GitRepo checkout once, then points origin at a path that does not
// exist: every later fetch fails at once, like GitLab with the VPN off and a refused connection.
func DeadRemote(t *testing.T, root string) {
	t.Helper()
	gitIn(t, root, "fetch", "-q", "origin", "develop")
	gitIn(t, root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
}

// HangingRemote fetches origin/develop once, then points origin at an ssh URL whose "ssh" never answers: every
// later fetch hangs until it is killed, like GitLab behind a VPN that silently drops packets.
func HangingRemote(t *testing.T, root string) {
	t.Helper()
	gitIn(t, root, "fetch", "-q", "origin", "develop")
	script := filepath.Join(t.TempDir(), "fake-ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", script)
	gitIn(t, root, "remote", "set-url", "origin", "ssh://git@gitlab.invalid/group/sub/project.git")
}

// Settings builds settings for a dashboard directory next to a project.
func Settings(t *testing.T) (*config.Settings, string) {
	t.Helper()
	// Review runs work in the project root unless a test turns REVIEW_WORKTREE on: fixture MRs carry fake head SHAs,
	// and a review never runs on code other than the MR head.
	// CI runners have no git identity; the worktree commit step needs one.
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "mr-review test"}, {"GIT_AUTHOR_EMAIL", "test@example.com"}, {"GIT_COMMITTER_NAME", "mr-review test"}, {"GIT_COMMITTER_EMAIL", "test@example.com"}} {
		t.Setenv(kv[0], kv[1])
	}
	tmp := t.TempDir()
	project := GitRepo(t, filepath.Join(tmp, "project"))
	dash := filepath.Join(tmp, "dash")
	_ = os.MkdirAll(dash, 0o755)
	s := config.Load(dash, map[string]string{"PROJECT_ROOT": project, "RUN_TIMEOUT_SEC": "30", "REVIEW_WORKTREE": "0", "GITLAB_REACH_CHECK": "0", "DISCUSSIONS_MAX_AGE_SEC": "0", "GITLAB_HOST": "gitlab.example.com", "GITLAB_PROJECT": "group/sub/project"}, false)
	if s.ProjectRoot == "" {
		t.Fatalf("project root not resolved: %s", s.ProjectRootError)
	}
	return s, project
}

// WaitFor polls until fn returns true.
func WaitFor(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
