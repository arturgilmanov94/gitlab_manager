package prompts

import (
	"encoding/json"
	"fmt"
	"strings"

	"mr-review/internal/skill"
)

// Prompts and schemas of the task process (docs/WORKFLOW.md): the review of a task branch that has no MR yet, and the
// fields the dashboard needs to decide the next stage by itself.

// deliverySchema tells the dashboard what the developer wants at the end of the task.
const deliverySchema = `"delivery": {"type": "object", "properties": {
      "mr": {"type": "string", "enum": ["draft", "none"], "description": "draft = the default: the dashboard opens a draft merge request when everything has passed. none ONLY when the task description, the developer's instructions, answers or later remarks say that no MR is needed (a test, an experiment, research)"},
      "target_branch": {"type": "string", "description": "only when the developer named another target branch, else empty"},
      "title": {"type": "string", "description": "only when the developer asked for a particular MR title, else empty"},
      "note": {"type": "string", "description": "for none: what in the task says so; otherwise empty"}
    }, "required": ["mr", "target_branch", "title", "note"], "additionalProperties": false, "description": "what the developer wants at the end of the task; you never push or open an MR yourself"}`

// implementExtras are the fields of the implementation report the process acts on.
const implementExtras = deliverySchema + `,
    "decisions": {"type": "array", "items": {"type": "string"}, "description": "key technical decisions you made, one line each with the reason; empty if none"},
    "plan_changes": {"type": "array", "items": {"type": "object", "properties": {
      "change": {"type": "string"}, "reason": {"type": "string"}
    }, "required": ["change", "reason"], "additionalProperties": false}, "description": "where you departed from the given plan and why; empty when you followed it or there was none"},
    "replan": {"type": "string", "description": "EMPTY unless the plan's approach cannot work or the requirements mean something essentially different: then stop and say what you found, the task goes back to planning"},
    "results": {"type": "array", "items": {"type": "object", "properties": {
      "finding_id": {"type": "integer"},
      "status": {"type": "string", "enum": ["fixed", "not_confirmed", "skipped"]},
      "note": {"type": "string", "description": "what was changed or why not, with path:line"}
    }, "required": ["finding_id", "status", "note"], "additionalProperties": false}, "description": "one entry per review finding handed to you; empty when none were"}`

// causeSchema separates a defect of the change from everything that only prevented the check.
const causeSchema = `{"type": "string", "enum": ["none", "defect", "environment", "infrastructure", "access", "data", "impossible"], "description": "none = no problem; defect = the change itself is wrong; environment = the stand is misconfigured or runs other code; infrastructure = network, service or host failure; access = no permission; data = no test data; impossible = cannot be checked on a stand"}`

// standChecks are the per-scenario results of a stand run.
const standChecks = deliverySchema + `,
    "version_confirmed": {"type": "boolean", "description": "true only when you compared the files on the stand with this worktree and they match"},
    "version_evidence": {"type": "string", "description": "how the version was compared and the outcome"},
    "checks": {"type": "array", "items": {"type": "object", "properties": {
      "type": {"type": "string", "enum": ["main", "edge", "negative", "integration", "smoke", "regression"]},
      "scenario": {"type": "string"},
      "expected": {"type": "string"},
      "actual": {"type": "string", "description": "what was observed on the stand"},
      "status": {"type": "string", "enum": ["passed", "failed", "blocked", "skipped"], "description": "blocked/skipped = not executed"},
      "cause": ` + causeSchema + `,
      "evidence": {"type": "string", "description": "command, output, log line or path that shows it"}
    }, "required": ["type", "scenario", "expected", "actual", "status", "cause", "evidence"], "additionalProperties": false}, "description": "every scenario, executed or not"}`

const requirementsProperty = deliverySchema + `,
    "requirements": {"type": "array", "items": {"type": "object", "properties": {
      "requirement": {"type": "string"},
      "status": {"type": "string", "enum": ["met", "partial", "missing", "unverified"], "description": "partial/missing = the code has to change; unverified = nothing to change in the code, but it cannot be confirmed here (tests or linters cannot run in this environment, a running system is needed)"},
      "note": {"type": "string", "description": "evidence as path:line, or what is missing"}
    }, "required": ["requirement", "status", "note"], "additionalProperties": false}, "description": "every requirement of the task and every criterion of done, judged by the code"},
    `

// TaskReviewSchema and TaskVerifySchema are the review schemas plus the check of the task's requirements.
var (
	TaskReviewSchema = withRequirements(ReviewSchema)
	TaskVerifySchema = withRequirements(VerifySchema)
)

func withRequirements(schema []byte) []byte {
	const props, required = `"properties": {`, `"required": [`
	s := string(schema)
	i := strings.Index(s, props) + len(props)
	s = s[:i] + "\n    " + strings.TrimRight(requirementsProperty, " \n") + s[i:]
	j := strings.LastIndex(s, required) + len(required)
	return []byte(s[:j] + `"delivery", "requirements", ` + s[j:])
}

// TaskBranch is a task branch under review.
type TaskBranch struct {
	Name, Base, HeadSHA string
	Context             *MRContext        // changed files and diff, prepared by the dashboard
	Rejected            []RejectedFinding // findings the developer decided not to fix
}

// taskTarget is what the project's review skill gets instead of an MR link.
func taskTarget(issue Issue, b TaskBranch) string { return firstNonEmpty(issue.WebURL, b.Name) }

func taskReviewBlock(issue Issue, b TaskBranch, s *skill.Skill) string {
	return issueBlock(issue, "") + fmt.Sprintf("\nThe change under review is the local branch `%s` of this task against `origin/%s`. Head SHA to review: %s\n"+
		"There is NO merge request yet: skip every step of the review workflow that reads or writes an MR (metadata, discussions, `glab api .../merge_requests/...`) and return "+
		"`unresolved_discussions` empty. Everything else of that workflow applies in full, no checklist item is dropped. You are in the task's worktree at exactly this head: "+
		"take the change with `git diff origin/%s...HEAD` and read any code around it here.\n", b.Name, b.Base, b.HeadSHA, b.Base) +
		contextBlock(b.Context, b.HeadSHA) + rejectedBlock(b.Rejected) + "\n" + skillLine(s) + "\n\n"
}

const taskRequirementsRule = "Judge the change against the task itself, not only as code: list every requirement of the task and every criterion of done in `requirements` with its status " +
	"and evidence. `partial` and `missing` send the task back to the implementation, so use them only when you can name what to change in the code; what merely could not be run or seen here is `unverified`. The plan is context, not proof: another agent wrote it, and another one the code. Do not take over their conclusions; check what matters in the code yourself.\n"

// TaskReview builds the full review of a task branch.
func TaskReview(issue Issue, b TaskBranch, s *skill.Skill) string {
	return SlashPrefix(s, taskTarget(issue, b)) + "Mode: FULL REVIEW\n\n" + taskReviewBlock(issue, b, s) +
		"Review the change at the head SHA above. Report every real problem as a finding with a severity from CRITICAL/HIGH/MEDIUM/LOW/INFO. " + taskRequirementsRule +
		"Set `reviewed_sha` to the SHA you actually reviewed.\n" + summaryRule + readOnlyRules()
}

// TaskVerify builds the repeated review of a task branch: the earlier findings and what the newer commits brought.
func TaskVerify(issue Issue, b TaskBranch, s *skill.Skill, previousSHA string, previous []PrevFinding) string {
	if previous == nil {
		previous = []PrevFinding{}
	}
	list, _ := json.MarshalIndent(previous, "", "  ")
	return SlashPrefix(s, taskTarget(issue, b)) + "Mode: VERIFY (re-check previous findings on a newer head)\n\n" + taskReviewBlock(issue, b, s) +
		"Previously reviewed SHA: " + previousSHA + "\n\nPrevious open findings (JSON):\n" + string(list) + "\n\n" +
		"For EACH previous finding decide whether at the current head it is `fixed`, still `open`, or `obsolete`, with a short evidence note. " +
		"Then review what changed since the previously reviewed SHA (`git diff " + previousSHA + "..HEAD`) for problems the fixes themselves introduced, including in the callers of the code they touched, " +
		"and report those in `new_findings`; never repeat a finding the developer rejected. " + taskRequirementsRule +
		"Set `reviewed_sha` to the SHA you actually reviewed.\n" + summaryRule + readOnlyRules()
}

// Interrupted prefixes the prompt of a run that goes on after its predecessor was cut short (restart, stop, failure).
func Interrupted() string {
	return "CONTEXT: this is the SAME task you were working on in this session; the run was cut short before you returned the result. " +
		"Check what is already done, continue from there and return the full structured result. The code and the context may have moved on meanwhile: the text below is current.\n\n"
}

// SyncState is what the dashboard did before a sync run: it fetched origin/<base> and merged it into the task branch.
type SyncState struct {
	Base, BaseSHA string
	Outcome       string   // worktree.Merge* outcome
	Commits       int      // commits of the base the branch did not have
	Conflicts     []string // files with conflicts left for the agent
}

// SyncSchema is the report of «Актуализировать».
var SyncSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 2-6 sentences: what the merge brought, how conflicts were resolved, whether the solution still holds, what changed in the inputs"},
    "conflicts": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "resolution": {"type": "string", "description": "how both sides were combined, one or two lines"}
    }, "required": ["path", "resolution"], "additionalProperties": false}, "description": "every file that had a conflict; empty when there were none"},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}, "description": "files you changed beyond the conflict markers (adaptations to the base branch), with the reason; empty when none"},
    "tests": {"type": "string", "description": "which tests/checks were run after the merge and their result; 'none' if nothing could run"},
    "inputs": {"type": "array", "items": {"type": "object", "properties": {
      "source": {"type": "string", "description": "what was checked: the task description, a comment, a referenced document or plan, the base branch"},
      "change": {"type": "string", "description": "what is different from what the implementation relied on"},
      "impact": {"type": "string", "enum": ["none", "minor", "major"], "description": "none = nothing to do; minor = a small follow-up; major = the solution or a requirement no longer holds"},
      "recommendation": {"type": "string", "description": "what the developer should do; empty for none"}
    }, "required": ["source", "change", "impact", "recommendation"], "additionalProperties": false}, "description": "only the inputs that changed; empty when everything is as the implementation assumed"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "what is left or needs a human decision"},
    "commit_message": {"type": "string", "description": "message for a separate commit of adaptations when no merge is in progress (project convention); empty when nothing changed"},
    ` + questionsSchema + `
  },
  "required": ["summary", "conflicts", "changes", "tests", "inputs", "todo", "commit_message", "ask"],
  "additionalProperties": false
}`)

// Sync builds the prompt of «Актуализировать»: finish the merge of the base branch, keep the solution working and
// glance at whether the inputs of the task changed. No project skill: the dashboard's steps are the whole job.
func Sync(issue Issue, notes string, b Branch, m SyncState) string {
	var st strings.Builder
	short := m.BaseSHA
	if len(short) > 11 {
		short = short[:11]
	}
	switch m.Outcome {
	case "up_to_date":
		fmt.Fprintf(&st, "The branch already contains `origin/%s` (%s): nothing was merged.", m.Base, short)
	case "merged":
		fmt.Fprintf(&st, "The dashboard merged `origin/%s` (%s, %d new commit(s)) into the branch without conflicts and committed the merge.", m.Base, short, m.Commits)
	default:
		fmt.Fprintf(&st, "The dashboard started `git merge origin/%s` (%s, %d new commit(s)); it stopped with conflicts in: %s. The merge is in progress (MERGE_HEAD is set).",
			m.Base, short, m.Commits, "`"+strings.Join(m.Conflicts, "`, `")+"`")
	}
	return "Mode: SYNC (bring the finished task branch up to date with the base branch; edits only in this worktree)\n\n" + issueBlock(issue, notes) +
		fmt.Sprintf("\nYou are in the task's git worktree on branch `%s`; the task was implemented, reviewed and checked before. %s\n\n", b.Name, st.String()) +
		"Steps:\n" +
		"1. CONFLICTS — for every conflicting file understand both sides (`git diff`, `git log --oneline --merge -- <file>`, the base commits that touched it) and combine them so that " +
		"both the task's change and the base branch's change keep working; never take one side wholesale without saying why. Remove every conflict marker and `git add` each resolved file. " +
		"Do NOT run `git commit`, `git merge --abort`, rebase, reset, checkout, stash or push: the dashboard commits the merge. If a conflict cannot be resolved without a decision of the developer, ask.\n" +
		"2. ADAPT — the base branch may have renamed or changed what the solution uses: make the smallest changes that keep the solution compiling and working (list them in `changes`). " +
		"Do not rework or extend the solution, do not touch unrelated code.\n" +
		"3. CHECK — run the project's tests and style checks for the touched and conflicting area, as the project's rules say; report in `tests`.\n" +
		"4. INPUTS, a quick look — compare what the implementation relied on (the description, the developer's remarks and answers, the plan below, the documents, plans and decisions the description refers to) " +
		"with how they are now; also glance at what the merged base commits changed in the same area (`git log --oneline HEAD..MERGE_HEAD` while the merge is in progress, `HEAD^1..HEAD^2` once it is committed; `git diff` of the touched files): " +
		"the same thing done there, a conflicting decision, a removed dependency. Do not dig deep and do not fix anything for a changed input: report each change in `inputs` with its impact and what to do.\n" +
		"5. REPORT.\n" + questionsRule + "\n" + editRules()
}
