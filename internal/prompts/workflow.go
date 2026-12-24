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
