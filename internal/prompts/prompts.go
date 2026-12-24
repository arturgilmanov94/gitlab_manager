// Package prompts holds the dashboard-specific prompt additions and JSON schemas.
//
// Project rules (CLAUDE.md, the review agent/skill) stay authoritative: Claude Code loads them
// itself because every run starts with cwd inside the project. The text here only adds what the
// UI needs: concrete MR/issue, mode, read-only or edit constraints and the result shape.
package prompts

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"mr-review/internal/skill"
)

const findingSchema = `{
  "type": "object",
  "properties": {
    "severity": {"type": "string", "enum": ["CRITICAL", "HIGH", "MEDIUM", "LOW", "INFO"]},
    "category": {"type": "string", "description": "short slug: bug, regression, security, error-handling, logic, style, test, other"},
    "file": {"type": "string", "description": "repository-relative path, empty if not file-specific"},
    "line": {"type": ["integer", "null"], "description": "line in the new version of the file, null if unknown"},
    "title": {"type": "string", "description": "one line, the problem itself"},
    "description": {"type": "string", "description": "markdown: short paragraphs and bullets, evidence as path/file.php:line in inline code, why it matters; not one dense paragraph"},
    "suggestion": {"type": "string", "description": "concrete fix proposal as markdown (fenced code block for code); empty if none"},
    "comment": {"type": "string", "description": "the ready GitLab comment the developer will post for this finding on its line: short, written as the developer, per the GITLAB COMMENT STYLE rules; description/suggestion stay detailed, this one does not"}
  },
  "required": ["severity", "category", "file", "line", "title", "description", "suggestion", "comment"],
  "additionalProperties": false
}`

const discussionSchema = `{
  "type": "object",
  "properties": {
    "discussion_id": {"type": "string", "description": "the id in [brackets] of this thread in the prefetched list of discussions; empty string when the thread is not in that list"},
    "author": {"type": "string"},
    "file": {"type": "string"},
    "line": {"type": ["integer", "null"]},
    "body": {"type": "string", "description": "the reviewer's comment, shortened if long"},
    "assessment": {"type": "string", "description": "is it addressed in the current head? what remains?"},
    "addressed": {"type": "boolean"}
  },
  "required": ["discussion_id", "author", "file", "line", "body", "assessment", "addressed"],
  "additionalProperties": false
}`

// ReviewSchema is the structured result of a full review.
var ReviewSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "minLength": 60, "description": "REQUIRED prose, 3-8 sentences: first what the MR changes and why (files, subsystems, scope), then the overall assessment. Never a placeholder or the MR title alone."},
    "verdict": {"type": "string", "enum": ["approve", "approve_with_comments", "request_changes", "blocked"], "description": "must agree with the findings: blocked = CRITICAL present, request_changes = HIGH present, approve_with_comments = only MEDIUM/LOW/INFO, approve = no findings"},
    "reviewed_sha": {"type": "string", "description": "head SHA that was actually reviewed"},
    "findings": {"type": "array", "items": ` + findingSchema + `},
    "unresolved_discussions": {"type": "array", "items": ` + discussionSchema + `}
  },
  "required": ["summary", "verdict", "reviewed_sha", "findings", "unresolved_discussions"],
  "additionalProperties": false
}`)

// VerifySchema is the structured result of a verify run.
var VerifySchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "minLength": 60, "description": "REQUIRED prose, 3-8 sentences: what the MR does, what the new commits changed, and the overall assessment now. Never a placeholder."},
    "verdict": {"type": "string", "enum": ["approve", "approve_with_comments", "request_changes", "blocked"], "description": "must agree with the findings still open after this check"},
    "reviewed_sha": {"type": "string"},
    "verified": {"type": "array", "items": {
      "type": "object",
      "properties": {
        "finding_id": {"type": "integer", "description": "id of the previous finding being verified"},
        "status": {"type": "string", "enum": ["open", "fixed", "obsolete"]},
        "note": {"type": "string", "description": "evidence: what changed (or did not) at the new head"}
      },
      "required": ["finding_id", "status", "note"],
      "additionalProperties": false
    }},
    "new_findings": {"type": "array", "items": ` + findingSchema + `, "description": "only issues introduced by the newer commits"},
    "unresolved_discussions": {"type": "array", "items": ` + discussionSchema + `}
  },
  "required": ["summary", "verdict", "reviewed_sha", "verified", "new_findings", "unresolved_discussions"],
  "additionalProperties": false
}`)

// VerifyFindingSchema is the structured result of re-examining one finding.
var VerifyFindingSchema = []byte(`{
  "type": "object",
  "properties": {
    "status": {"type": "string", "enum": ["confirmed", "false_positive", "obsolete", "unclear"], "description": "confirmed = the problem is real at the current head; false_positive = the finding is wrong; obsolete = the code changed and the concern no longer applies; unclear = cannot decide from the code alone"},
    "evidence": {"type": "string", "minLength": 40, "description": "markdown, 2-6 sentences: what exactly in the code (path:line in inline code) proves the decision; for unclear — what information is missing"},
    "severity": {"type": "string", "enum": ["", "CRITICAL", "HIGH", "MEDIUM", "LOW", "INFO"], "description": "corrected severity if the original one is wrong, else empty"},
    "suggestion": {"type": "string", "description": "markdown: a better or more concrete fix if you have one, else empty"}
  },
  "required": ["status", "evidence", "severity", "suggestion"],
  "additionalProperties": false
}`)

// questionsSchema lets an agent stop and ask the developer instead of guessing (Phase 4 «Нужен ваш ответ»).
const questionsSchema = `"ask": {"type": "array", "items": {
      "type": "object",
      "properties": {
        "question": {"type": "string", "description": "one concrete question the developer must answer before you can continue"},
        "options": {"type": "array", "items": {"type": "string"}, "description": "suggested answers to pick from; empty when free text is needed"},
        "why": {"type": "string", "description": "what depends on the answer; what you would otherwise have to guess"}
      },
      "required": ["question", "options", "why"],
      "additionalProperties": false
    }, "description": "EMPTY unless you are blocked: when a decision is genuinely the developer's (business rule, ambiguous requirement, destructive choice), stop, fill this list and leave the other fields minimal"}`

// questionsRule is appended to prompts of runs that may stop with questions.
const questionsRule = "\nIf you cannot finish without a decision that is the developer's to make (ambiguous requirement, business rule, a choice with " +
	"different results), do NOT guess: stop and return the structured result with `ask` filled (each with `question`, `options`, `why`) and the " +
	"other fields minimal. The developer answers in the dashboard and your session continues with the answers. Otherwise leave `ask` empty. " +
	"(`ask` is for blocking decisions only; informational open questions for the author go into the result's own fields.)\n"

// Answers builds the prompt that continues a session after the developer answered the agent's questions.
func Answers(pairs []QA) string {
	var b strings.Builder
	b.WriteString("The developer answered your questions. Continue the task in this same session to completion and return the full structured result " +
		"in the requested schema (with `ask` empty unless you are blocked again).\n\n--- answers ---\n")
	for i, qa := range pairs {
		fmt.Fprintf(&b, "%d. Q: %s\n   A: %s\n", i+1, strings.TrimSpace(qa.Question), strings.TrimSpace(qa.Answer))
	}
	b.WriteString("--- end answers ---\n")
	return b.String()
}

// QA is a question with the developer's answer.
type QA struct {
	Question string
	Answer   string
}

// PlanSchema is the structured result of a read-only task analysis.
var PlanSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 3-10 sentences in short paragraphs: what the task asks for and the proposed approach"},
    "approach": {"type": "string", "description": "markdown: the chosen approach and why; when there were real alternatives, name them and why they lost"},
    "steps": {"type": "array", "items": {"type": "string"}, "description": "ordered implementation steps, each one self-contained (markdown, inline code for identifiers)"},
    "files": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "change": {"type": "string", "description": "what changes there and why"}
    }, "required": ["path", "change"], "additionalProperties": false}},
    "risks": {"type": "array", "items": {"type": "string"}, "description": "risks, dependencies, edge cases and neighbouring functionality the change can affect, each with how to close it"},
    "acceptance": {"type": "array", "items": {"type": "string"}, "description": "checkable criteria of done: every requirement of the task, one per item"},
    "test_scenarios": {"type": "array", "items": {"type": "string"}, "description": "what to exercise on a running system: the main scenario first, then edge and negative cases, then likely regressions; action -> expected result"},
    "assumptions": {"type": "array", "items": {"type": "string"}, "description": "what you decided yourself where the task was silent"},
    "questions": {"type": "array", "items": {"type": "string"}, "description": "open questions for the author/business that do not block the work"},
    "estimate": {"type": "string", "description": "rough size: XS/S/M/L/XL with one sentence"},
    ` + questionsSchema + `
  },
  "required": ["summary", "approach", "steps", "files", "risks", "acceptance", "test_scenarios", "assumptions", "questions", "estimate", "ask"],
  "additionalProperties": false
}`)

// BugSchema is the structured result of a bug analysis (the «Разбор бага» mode of «Исследовать»).
var BugSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 3-8 sentences: what is broken, where the defect lives, how to fix it"},
    "expected": {"type": "string", "description": "expected behaviour, one paragraph"},
    "actual": {"type": "string", "description": "actual behaviour as reported/observed"},
    "reproduction": {"type": "array", "items": {"type": "string"}, "description": "steps or a script to reproduce; empty if it cannot be reproduced from the code alone"},
    "path": {"type": "array", "items": {"type": "string"}, "description": "execution path: entry point → ... → the failing place, as path/file.php:line or Class::method"},
    "root_cause": {"type": "string", "description": "markdown: the defect itself, with the exact place in inline code"},
    "evidence": {"type": "array", "items": {"type": "string"}, "description": "what proves the root cause: code lines, logs, tests"},
    "fix": {"type": "string", "description": "markdown: the proposed change, files and what changes; a fenced code block where it helps"},
    "risks": {"type": "array", "items": {"type": "string"}},
    "questions": {"type": "array", "items": {"type": "string"}, "description": "open questions for the reporter"},
    "estimate": {"type": "string", "description": "rough size of the fix: XS/S/M/L with one sentence"},
    ` + questionsSchema + `
  },
  "required": ["summary", "expected", "actual", "reproduction", "path", "root_cause", "evidence", "fix", "risks", "questions", "estimate", "ask"],
  "additionalProperties": false
}`)

// PlanBug builds the read-only bug analysis prompt («Разобрать баг»).
func PlanBug(issue Issue, notes string, b Branch, s *skill.Skill) string {
	return SlashPrefix(s, issue.WebURL) + "Mode: BUG ANALYSIS (read-only: find the root cause, do not change code)\n\n" + issueBlock(issue, notes) + branchLine(b, true) + skillLine(s) + "\n\n" +
		"Treat the task as a bug report. Establish expected vs actual behaviour, follow the execution path through the code in this worktree, " +
		"find the root cause with evidence (exact files and lines, logs, existing tests), describe how to reproduce it, and propose the fix. " +
		"Do not stop at the first plausible spot: confirm the cause against the code. You may fetch more context with read-only `glab api` calls.\n" + questionsRule + "\n" + readOnlyRules()
}

// ImplementSchema is the structured report after editing in a worktree.
var ImplementSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 3-10 sentences in short paragraphs: what was implemented and how"},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}},
    "tests": {"type": "string", "description": "which tests/checks were run and their result; 'none' if nothing"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "what is left or needs a human decision"},
    "self_review": {"type": "string", "description": "markdown: your own review of the final diff as a strict reviewer — what you checked, what you found and fixed, what remains a concern; never empty"},
    "commit_message": {"type": "string", "description": "suggested commit message following the project convention"},
    "commits": {"type": "array", "description": "your work split into local commits, in order: each a logical step with a message in the project's convention and the paths it contains (relative to the worktree). Every changed file belongs to exactly one commit. The dashboard creates these commits locally after the run; nothing is pushed. Empty only when nothing changed.", "items": {"type": "object", "properties": {
      "message": {"type": "string"}, "paths": {"type": "array", "items": {"type": "string"}}
    }, "required": ["message", "paths"], "additionalProperties": false}},
    ` + implementExtras + `,
    ` + questionsSchema + `
  },
  "required": ["summary", "changes", "tests", "todo", "self_review", "commit_message", "commits", "delivery", "decisions", "plan_changes", "replan", "results", "ask"],
  "additionalProperties": false
}`)

// Language is the language of every human-readable field the agent returns (summary, titles, descriptions,
// assessments, steps, risks, todo). Code, identifiers, file paths and commit messages stay as they are.
// Set from REPORT_LANGUAGE at startup; "ru" by default because the dashboard UI is Russian.
var Language = "ru"

var languageNames = map[string]string{"ru": "Russian", "en": "English", "de": "German", "uk": "Ukrainian", "kk": "Kazakh"}

// languageRule tells the agent which language to write the report in.
func languageRule() string {
	name := languageNames[strings.ToLower(Language)]
	if name == "" {
		name = Language
	}
	return "- LANGUAGE: write every human-readable field of the result (summary, titles, descriptions, suggestions prose, " +
		"assessments, notes, steps, risks, questions, actions, tests, todo) in " + name + ", even though these instructions are in English. " +
		"Keep code, identifiers, file paths, branch names and the commit message as they are.\n"
}

// CommentStyleFile is a markdown file with the developer's own way of writing review comments (examples, habits,
// typical concerns). Read on every prompt, so edits apply to the next run. Set from COMMENT_STYLE_FILE at startup.
var CommentStyleFile string

// commentStyleRule tells the agent how to write texts that go to GitLab as the developer (a finding's `comment`,
// a thread `reply`): short and in the developer's voice, while the report fields stay detailed.
func commentStyleRule() string {
	rule := "- GITLAB COMMENT STYLE (only for texts posted to GitLab as the developer: a finding's `comment`, a thread `reply`; " +
		"title/description/suggestion/summary stay as detailed as before):\n" +
		"  - 1-3 short lines as a colleague writes on the line in the diff, not a report: the point, at most one reason, the fix. " +
		"No headings, no bold, no severity/category labels, no «Проблема:/Решение:», no greetings, thanks or sign-offs, no recap of what the code does.\n" +
		"  - Do not repeat the file and line: the comment sits on that line. Mention another place as `path/File.php:123` only when it matters.\n" +
		"  - When the fix is a small replacement of the commented line(s), give it as a GitLab ```suggestion:-0+0 block (adjust -N+M to the lines replaced) " +
		"with the exact new code, optionally one line of text after it; a larger idea as a short ```php snippet.\n" +
		"  - A doubt is a question («не выстрелит ли тут …?»), an optional nit says so («вкусовщина, можно оставить»).\n"
	if CommentStyleFile == "" {
		return rule
	}
	raw, err := os.ReadFile(CommentStyleFile)
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return rule
	}
	return rule + "  - The developer's own style and the concerns they usually raise (follow the voice, do not copy the examples; " +
		"the concerns also tell what to look for in the review):\n--- developer's comment style ---\n" + strings.TrimSpace(string(raw)) + "\n--- end ---\n"
}

const readOnlyRulesText = `Dashboard run constraints (orchestration only, project rules stay authoritative):
- This is a READ-ONLY run triggered from a local dashboard. Do NOT modify, create or delete any file in
  the repository. Do NOT checkout, switch, reset, stash, commit, push or otherwise change the working tree
  or branches. Skip any "apply fixes locally" step of the review workflow — put the proposed fixes into
  the JSON ` + "`suggestion`" + ` fields instead.
- Obtain MR/issue metadata, diffs and discussions through ` + "`glab api`" + ` (read-only GET calls). Read-only git
  commands (git log, git diff, git show, git fetch) are allowed for context.
- Do not post comments, approvals or any other write operation to GitLab.
- The final answer must be ONLY the JSON object matching the provided schema, no prose around it.
`

const editRulesText = `Dashboard run constraints (orchestration only, project rules stay authoritative):
- You are working in a dedicated git worktree created for this task; it is safe to edit files here.
- Do NOT commit, push, checkout another branch, reset, stash or touch other worktrees. The developer
  reviews the diff in the dashboard and commits/pushes explicitly.
- Do not post anything to GitLab.
- Follow the project's coding rules, run the relevant tests/style checks if the project defines them.
- The final answer must be ONLY the JSON object matching the provided schema, no prose around it.
`

// MR is the subset of merge request data the prompts need.
type MR struct {
	WebURL, ProjectPath, Host string
	IID                       int64
	Title, SourceBranch       string
	TargetBranch, HeadSHA     string
	Context                   *MRContext        // prefetched by the dashboard (nil = the agent fetches everything itself)
	Focus                     string            // what the developer asked this review to pay special attention to ("" = nothing)
	Rejected                  []RejectedFinding // findings the developer rejected on this MR earlier (reviews only)
	Carried                   []PrevFinding     // open findings of the previous review (a repeated full review only)
	CarriedSHA                string            // the SHA that previous review looked at
}

// carriedBlock hands a repeated full review the findings the previous review left open: a review that starts
// from scratch otherwise drops them silently or concludes the opposite without saying so.
func carriedBlock(list []PrevFinding, sha string) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nFindings the previous review of this MR left OPEN (it looked at %s). They are neither confirmed nor "+
		"dismissed: check each one against the code at the current head. Still valid: report it again as a finding with the "+
		"severity you assess now. Fixed or wrong: name it in the summary with the reason in one line, never drop it silently. "+
		"They do not narrow the review: do the full review as usual.\n", firstNonEmpty(sha, "an unknown SHA"))
	for _, f := range list {
		where := f.File
		if f.Line != nil && *f.Line > 0 {
			where = fmt.Sprintf("%s:%d", f.File, *f.Line)
		}
		fmt.Fprintf(&b, "  - [%s] %s at %s", f.Severity, f.Title, firstNonEmpty(where, "(general)"))
		if d := strings.Join(strings.Fields(f.Description), " "); d != "" {
			if r := []rune(d); len(r) > 400 {
				d = string(r[:400]) + "…"
			}
			b.WriteString(": " + d)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// RejectedFinding is an earlier finding the developer marked as a false positive or chose to ignore.
type RejectedFinding struct {
	Status   string // false_positive | ignored
	Severity string
	File     string
	Line     *int64
	Title    string
}

// rejectedBlock tells a review which findings the developer already rejected, so they are not raised again.
func rejectedBlock(list []RejectedFinding) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nFindings the developer already REJECTED on this MR (do not report them again; report one only if the code it " +
		"refers to changed so that it became valid, and then say so explicitly):\n")
	for _, f := range list {
		where := f.File
		if f.Line != nil && *f.Line > 0 {
			where = fmt.Sprintf("%s:%d", f.File, *f.Line)
		}
		why := "false positive"
		if f.Status == "ignored" {
			why = "ignored by decision"
		}
		fmt.Fprintf(&b, "  - [%s] %s at %s (%s)\n", f.Severity, f.Title, firstNonEmpty(where, "(general)"), why)
	}
	return b.String()
}

// MRContext is what the dashboard prefetched for a review so the agent skips the first round of tool calls.
type MRContext struct {
	Worktree      string       // read-only worktree at exactly HeadSHA ("" = the run works in the project root, code may differ from the MR)
	Files         []FileChange // changed files
	Diff          string       // unified diff of the MR ("" when omitted)
	DiffTruncated bool         // the diff was too large: only the file list is given
	Threads       []ThreadNote // unresolved reviewer discussions
	// Since is set for an incremental review (verify): Files and Diff then hold only what changed in the MR's files
	// between the previously reviewed SHA and the head, not the whole MR.
	Since string
	// Local: the diff is of a local task branch, there is no MR to ask GitLab about.
	Local bool
}

// FileChange is one changed file with its change type.
type FileChange struct {
	Path   string
	Change string // A added | D deleted | R renamed (from old path) | M modified
}

// ThreadNote is an unresolved reviewer discussion for the prompt.
type ThreadNote struct {
	ID      string // GitLab discussion id: the review returns it with its assessment
	Author  string
	File    string
	Line    int64
	Body    string
	Replies []ThreadReply
}

// ThreadReply is a later note of a thread.
type ThreadReply struct {
	Author string
	Body   string
}

// contextBlock renders the prefetched context (Phase «ускорение ревью»: worktree at head + diff + discussions).
func contextBlock(c *MRContext, head string) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	if c.Local {
		b.WriteString("\n--- prepared by the dashboard (the task branch at the head SHA above) ---\n")
	} else {
		b.WriteString("\n--- prefetched by the dashboard (GitLab, at the head SHA above) ---\n")
	}
	if c.Worktree != "" {
		b.WriteString("You are in a READ-ONLY git worktree checked out at exactly the head SHA (" + c.Worktree + "): read the MR's files directly with Read/Grep instead of fetching them from GitLab. Do not change anything here.\n")
	}
	if c.Since != "" {
		fmt.Fprintf(&b, "INCREMENTAL: the MR was reviewed at %s. Below is only what changed in the MR's files since then.\nFiles changed since %s (%d):\n", c.Since, c.Since, len(c.Files))
	} else {
		fmt.Fprintf(&b, "Changed files (%d):\n", len(c.Files))
	}
	for _, f := range c.Files {
		fmt.Fprintf(&b, "  %s %s\n", f.Change, f.Path)
	}
	if len(c.Threads) > 0 {
		fmt.Fprintf(&b, "Unresolved reviewer discussions (%d):\n", len(c.Threads))
		for _, t := range c.Threads {
			where := t.File
			if t.Line > 0 {
				where = fmt.Sprintf("%s:%d", t.File, t.Line)
			}
			fmt.Fprintf(&b, "  - [%s] @%s at %s: %s\n", t.ID, t.Author, firstNonEmpty(where, "(general)"), oneLine(t.Body, 1200))
			for _, r := range t.Replies {
				fmt.Fprintf(&b, "      reply @%s: %s\n", r.Author, oneLine(r.Body, 600))
			}
		}
		b.WriteString("In `unresolved_discussions` return one entry per thread above, with its id from the [brackets] as `discussion_id`.\n")
	} else {
		b.WriteString("Unresolved reviewer discussions: none.\n")
	}
	switch {
	case c.Diff != "" && c.Since != "":
		b.WriteString("Diff " + c.Since + ".." + head + " (files of the MR only):\n```diff\n" + c.Diff + "\n```\n")
	case c.Diff != "":
		b.WriteString("MR diff:\n```diff\n" + c.Diff + "\n```\n")
	case c.DiffTruncated && c.Since != "":
		b.WriteString("The incremental diff is too large to inline; read the listed files and compare with `git diff " + c.Since + " " + head + " -- <file>` where needed.\n")
	case c.DiffTruncated && c.Local:
		b.WriteString("The diff is too large to inline; read it per file with `git diff` as described above.\n")
	case c.DiffTruncated:
		b.WriteString("The diff is too large to inline; fetch it per file with `glab api` only where needed.\n")
	}
	if c.Since != "" {
		b.WriteString("The rest of the MR was reviewed before and did not change: do not review it again and do not fetch the whole MR diff. Look outside the increment only to check a previous finding or the effect of a new change.\n")
	}
	b.WriteString("Use this instead of re-fetching the MR metadata, file list, diff or discussions; fetch more only when something is missing.\n--- end prefetched ---\n")
	return b.String()
}

// Issue is the subset of issue data the prompts need.
type Issue struct {
	WebURL, ProjectPath, Host string
	IID                       int64
	Title, Description        string
	Local                     bool           // created in the dashboard: no GitLab issue behind it
	Comments                  []IssueComment // people's comments on the task, oldest first
	MRs                       []string       // MRs linked to the task, one line each
	Brief                     string         // what earlier stages of the task's process left for this one ("" = a run started by hand)
}

// IssueComment is a comment on a task.
type IssueComment struct{ Author, Body, CreatedAt string }

// maxIssueComments caps the comments inlined into a prompt (the newest are kept).
const maxIssueComments = 30

// PrevFinding is a previous finding passed to verify.
type PrevFinding struct {
	ID          int64  `json:"finding_id"`
	Severity    string `json:"severity"`
	File        string `json:"file"`
	Line        *int64 `json:"line"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// skillLine tells the agent which project skill governs this run. The project skill is authoritative;
// without one the run follows CLAUDE.md / AGENTS.md plus the dashboard constraints below.
func skillLine(s *skill.Skill) string {
	switch {
	case s == nil:
		return "No dedicated project skill was detected for this action; follow the rules from the project's CLAUDE.md / AGENTS.md instructions."
	case s.Kind == skill.KindAgent:
		return fmt.Sprintf("You are running as the project's `%s` agent; follow its workflow.", s.Name)
	case s.Kind == skill.KindCustom:
		return "The developer wrote the following instructions for this action in the dashboard. Follow them together with the project's CLAUDE.md / AGENTS.md; " +
			"they never lift the read-only / workspace constraints stated below.\n--- developer instructions ---\n" + strings.TrimSpace(s.Body) + "\n--- end instructions ---"
	default:
		return fmt.Sprintf("Apply the project's `/%s` skill workflow.", s.Name)
	}
}

// SlashPrefix returns the slash-command invocation for non-agent skills (agents are selected with --agent).
func SlashPrefix(s *skill.Skill, url string) string {
	if s == nil || s.Kind == skill.KindAgent || s.Kind == skill.KindCustom {
		return ""
	}
	return "/" + s.Name + " " + url + "\n\n"
}

func mrBlock(mr MR) string {
	head := mr.HeadSHA
	if head == "" {
		head = "(unknown, use current head)"
	}
	return fmt.Sprintf("Merge request: %s\nProject path: %s (GitLab host: %s)\nMR IID: %d\nTitle: %s\nSource branch: %s -> target branch: %s\nHead SHA to review: %s\n",
		mr.WebURL, mr.ProjectPath, mr.Host, mr.IID, mr.Title, mr.SourceBranch, mr.TargetBranch, head) + contextBlock(mr.Context, head) + focusBlock(mr.Focus) +
		rejectedBlock(mr.Rejected)
}

// focusBlock is the developer's note on what this review should look at first. It narrows the attention, it
// does not narrow the review: real problems elsewhere are still reported.
func focusBlock(focus string) string {
	focus = strings.TrimSpace(focus)
	if focus == "" {
		return ""
	}
	return "\nDeveloper's focus for this review (check these points first and say explicitly in the summary what you found " +
		"about each of them; still report every other real problem):\n<<<FOCUS\n" + focus + "\nFOCUS>>>\n"
}

// FullReview builds the full review prompt.
func FullReview(mr MR, s *skill.Skill) string {
	return SlashPrefix(s, mr.WebURL) + "Mode: FULL REVIEW\n\n" + mrBlock(mr) + carriedBlock(mr.Carried, mr.CarriedSHA) + "\n" + skillLine(s) + "\n\n" +
		"Review the MR at the head SHA above. Report every real problem as a finding with a severity from CRITICAL/HIGH/MEDIUM/LOW/INFO. " +
		"Include unresolved reviewer discussions with your assessment of whether the current head addresses them. " +
		"Set `reviewed_sha` to the SHA you actually reviewed.\n" + summaryRule + readOnlyRules()
}

// Verify builds the verify prompt.
func Verify(mr MR, s *skill.Skill, previousSHA string, previous []PrevFinding) string {
	if previousSHA == "" {
		previousSHA = "(unknown)"
	}
	if previous == nil {
		previous = []PrevFinding{}
	}
	list, _ := json.MarshalIndent(previous, "", "  ")
	return SlashPrefix(s, mr.WebURL) + "Mode: VERIFY (re-check previous findings on a newer head)\n\n" + mrBlock(mr) +
		"Previously reviewed SHA: " + previousSHA + "\n\n" + skillLine(s) + "\n\nPrevious open findings (JSON):\n" + string(list) + "\n\n" +
		"For EACH previous finding decide whether at the current head it is `fixed`, still `open`, or `obsolete` (the code no longer exists / the concern no longer applies), with a short evidence note. " +
		"Work from the changes made after the previously reviewed SHA (prefetched above when available, otherwise compare the two SHAs yourself): that increment is the whole scope of this run. " +
		"Report only genuinely new problems introduced by the newer commits in `new_findings`; never repeat a finding the developer rejected. " +
		"Re-assess unresolved reviewer discussions. Set `reviewed_sha` to the SHA you actually reviewed.\n" + summaryRule + readOnlyRules()
}

// summaryRule makes the summary a real description: the dashboard shows it as the headline of the review.
const summaryRule = "The `summary` MUST start with 2-5 sentences describing what the MR changes and why (subsystems, key files, scope), " +
	"then give the overall assessment. The `verdict` MUST agree with the findings (no findings = approve).\n" +
	"FORMAT: `summary`, finding `description` and `suggestion` are markdown rendered in a dashboard. Write them as short " +
	"paragraphs separated by blank lines (what the MR does / key changes as a bullet list / assessment), one idea per " +
	"paragraph, bullets for enumerations, inline code for identifiers and paths, fenced code blocks for code. Never one dense wall of text.\n\n"

func issueBlock(issue Issue, notes string) string {
	var b strings.Builder
	if issue.Local {
		fmt.Fprintf(&b, "Task: a local task #%d of the developer (there is NO GitLab issue: do not look for one)\nTitle: %s\n\n--- task description ---\n%s\n--- end description ---\n",
			issue.IID, issue.Title, firstNonEmpty(strings.TrimSpace(issue.Description), "(no description: the title is all there is)"))
	} else {
		fmt.Fprintf(&b, "Issue: %s\nProject path: %s (GitLab host: %s)\nIssue IID: %d\nTitle: %s\n\n--- issue description ---\n%s\n--- end description ---\n",
			issue.WebURL, issue.ProjectPath, issue.Host, issue.IID, issue.Title, strings.TrimSpace(issue.Description))
	}
	if len(issue.Comments) > 0 {
		comments := issue.Comments
		if len(comments) > maxIssueComments {
			fmt.Fprintf(&b, "\n(%d earlier comments omitted; read them with `glab api` if needed)", len(comments)-maxIssueComments)
			comments = comments[len(comments)-maxIssueComments:]
		}
		b.WriteString("\n--- comments on the issue (oldest first; they may refine or change the description) ---\n")
		for _, c := range comments {
			fmt.Fprintf(&b, "@%s, %s:\n%s\n\n", c.Author, c.CreatedAt, oneLine(c.Body, 2000))
		}
		b.WriteString("--- end comments ---\n")
	}
	if len(issue.MRs) > 0 {
		b.WriteString("\nMerge requests linked to this issue:\n")
		for _, m := range issue.MRs {
			b.WriteString("  - " + m + "\n")
		}
	}
	if strings.TrimSpace(notes) != "" {
		fmt.Fprintf(&b, "\n--- additional instructions from the developer ---\n%s\n--- end instructions ---\n", strings.TrimSpace(notes))
	}
	if issue.Brief != "" {
		fmt.Fprintf(&b, "\n--- context of the task from the dashboard (earlier stages and the developer) ---\n%s\n--- end context ---\n", strings.TrimSpace(issue.Brief))
	}
	return b.String()
}

// Plan builds the read-only task analysis prompt.
func Plan(issue Issue, notes string, b Branch, s *skill.Skill) string {
	return SlashPrefix(s, issue.WebURL) + "Mode: PLAN (read-only analysis of a task)\n\n" + issueBlock(issue, notes) + branchLine(b, true) + skillLine(s) + "\n\n" +
		"Study the task and the relevant code in this worktree. Produce a concrete implementation plan: " +
		"the chosen approach and why, ordered steps, files to change with what changes, risks/regressions to watch, criteria of done, scenarios to test, " +
		"assumptions, open questions, and a rough size estimate. For a defect find the root cause first and put it with the evidence into `approach`. " +
		"You may fetch more context from GitLab with read-only `glab api` calls (linked issues, related MRs).\n" + questionsRule + "\n" + readOnlyRules()
}

// Branch is the real state of the task's worktree at the start of a run: the prompt says what is there instead of
// always claiming a fresh branch.
type Branch struct {
	Name, Base string
	Fresh      bool // created for this run from origin/Base
	Ahead      int  // commits of its own
	Behind     int  // commits origin/Base has gained since
	Dirty      int  // files with uncommitted changes left by earlier runs
}

// branchLine describes the worktree to the agent.
func branchLine(b Branch, readOnly bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "\nYou are in the task's own git worktree on branch `%s`", b.Name)
	switch {
	case b.Fresh:
		fmt.Fprintf(&out, ", created just now from the current `origin/%s`: it holds no work on this task yet.", b.Base)
	case b.Ahead == 0 && b.Dirty == 0:
		fmt.Fprintf(&out, ". The branch exists from an earlier run but has no commits or changes of its own against `origin/%s`.", b.Base)
	default:
		out.WriteString(". The branch already carries work from earlier runs:")
		if b.Ahead > 0 {
			fmt.Fprintf(&out, " %d commit(s) of its own (`git log origin/%s..HEAD`)", b.Ahead, b.Base)
		}
		if b.Dirty > 0 {
			if b.Ahead > 0 {
				out.WriteString(" and")
			}
			fmt.Fprintf(&out, " uncommitted changes in %d file(s) (`git status`, `git diff`)", b.Dirty)
		}
		out.WriteString(". Read that work first and continue from it; do not redo or silently discard it.")
	}
	if b.Behind > 0 {
		fmt.Fprintf(&out, " `origin/%s` has moved %d commit(s) ahead since the branch started; do not rebase or merge yourself.", b.Base, b.Behind)
	}
	if readOnly {
		out.WriteString(" This run is READ-ONLY: study the code here, change nothing.")
	}
	out.WriteString("\n")
	return out.String()
}

// Implement builds the editing prompt for a worktree run.
func Implement(issue Issue, notes string, b Branch, s *skill.Skill) string {
	return SlashPrefix(s, issue.WebURL) + "Mode: IMPLEMENT (edit files in a dedicated worktree)\n\n" + issueBlock(issue, notes) +
		branchLine(b, false) + "Implement the task here.\n" +
		skillLine(s) + "\n\n" +
		"Work in phases, in this order: (1) PLAN — understand the task and the code, decide the change (briefly); (2) IMPLEMENT — follow the project's rules " +
		"and conventions, keep the change focused on the task; (3) TESTS — add or update tests where the project covers the area and run the project's " +
		"style/test checks that apply to the touched files; (4) SELF-REVIEW — read the whole diff as a strict reviewer (regressions, error handling, edge " +
		"cases, naming, leftovers), fix what you find, and describe it in `self_review`; (5) REPORT — what you changed, what you ran, what is left, and in `commits` how the change splits into local commits (logical steps, project's message convention; uncommitted work left from earlier runs belongs in them too). Do not run `git commit` yourself: the dashboard makes exactly these commits; pushing and the MR are the developer's.\n" + questionsRule + "\n" + editRules()
}

// readOnlyRules / editRules are the dashboard constraints plus the report-language rule.
func readOnlyRules() string { return readOnlyRulesText + languageRule() + commentStyleRule() }
func editRules() string     { return editRulesText + languageRule() }

// CheckedFinding is one finding handed to a verify_finding run.
type CheckedFinding struct {
	ID          int64  `json:"finding_id"`
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	File        string `json:"file"`
	Line        *int64 `json:"line"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Suggestion  string `json:"suggestion"`
}

// VerifyFinding builds the prompt that re-examines a single finding without trusting it.
func VerifyFinding(mr MR, s *skill.Skill, f CheckedFinding) string {
	body, _ := json.MarshalIndent(f, "", "  ")
	return SlashPrefix(s, mr.WebURL) + "Mode: VERIFY ONE FINDING (second opinion on a single review finding)\n\n" + mrBlock(mr) + "\n" + skillLine(s) + "\n\n" +
		"An earlier review reported the finding below. Do NOT assume it is correct. Read the code at the head SHA above (and the MR diff " +
		"where helpful) and decide: `confirmed` (the problem is real), `false_positive` (the finding is wrong), `obsolete` (the code changed, " +
		"the concern no longer applies) or `unclear` (cannot be decided from the code alone). Give concrete evidence with file paths and lines. " +
		"Stay focused on this one finding: do not review the rest of the MR.\n\nFinding (JSON):\n" + string(body) + "\n\n" + readOnlyRules()
}

// ThreadCheckSchema is the structured result of looking into one GitLab thread («Исследовать тред»).
var ThreadCheckSchema = []byte(`{
  "type": "object",
  "properties": {
    "verdict": {"type": "string", "enum": ["valid", "partly", "invalid", "addressed", "question", "unclear"], "description": "valid = the reviewer is right and the code should change; partly = right in part; invalid = the concern does not hold for this code; addressed = already fixed at the current head; question = the thread asks a question rather than requesting a change; unclear = cannot decide from the code alone"},
    "summary": {"type": "string", "minLength": 40, "description": "markdown, 3-8 sentences: what the thread is about and your conclusion, answering the developer's note when there is one"},
    "evidence": {"type": "string", "description": "markdown: what exactly in the code (path:line in inline code) supports the conclusion; empty when nothing to cite"},
    "fix": {"type": "string", "description": "markdown: what to change in the MR and where, with a code snippet when short; empty when nothing should change"},
    "reply": {"type": "string", "description": "a ready reply to post in the thread on the developer's behalf, per the GITLAB COMMENT STYLE rules, in the language of the thread; empty when no reply makes sense"}
  },
  "required": ["verdict", "summary", "evidence", "fix", "reply"],
  "additionalProperties": false
}`)

// ThreadCheck builds the prompt that looks into one review thread of an MR, with the developer's note on what to find out.
func ThreadCheck(mr MR, s *skill.Skill, t ThreadNote, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Thread %s by @%s", t.ID, t.Author)
	if t.File != "" {
		fmt.Fprintf(&b, " on `%s", t.File)
		if t.Line > 0 {
			fmt.Fprintf(&b, ":%d", t.Line)
		}
		b.WriteString("`")
	} else {
		b.WriteString(" on the MR as a whole")
	}
	b.WriteString(":\n\n" + strings.TrimSpace(t.Body) + "\n")
	for _, r := range t.Replies {
		fmt.Fprintf(&b, "\nReply by @%s:\n%s\n", r.Author, strings.TrimSpace(r.Body))
	}
	out := SlashPrefix(s, mr.WebURL) + "Mode: LOOK INTO ONE REVIEW THREAD (the developer asks for your analysis of a GitLab discussion)\n\n" + mrBlock(mr) + "\n" + skillLine(s) + "\n\n" +
		"A reviewer discussion of this MR is quoted below. Do NOT assume the reviewer (or the MR author) is right. Read the code at the head SHA above, " +
		"the MR diff and whatever else the question needs, then decide whether the concern holds, what (if anything) should change and how to answer. " +
		"Give concrete evidence with file paths and lines. Stay focused on this thread: do not review the rest of the MR.\n\n" + b.String()
	if note = strings.TrimSpace(note); note != "" {
		out += "\nThe developer's note — what to find out or take into account (it has priority over the generic task above):\n" + note + "\n"
	}
	return out + "\n" + readOnlyRules()
}

// Continued prefixes the prompt of a run that the developer chose to start inside an earlier agent session
// (Phase C: "Продолжить сессию #N" instead of a new chat).
func Continued(previousKind string) string {
	return "CONTEXT: you are continuing your own earlier session on this object (your previous task there: " + previousKind + "). " +
		"Reuse what you already learned; re-read only what may have changed since then. The task below is a NEW task in that same conversation — " +
		"answer it in full with the requested structured result.\n\n"
}

// FollowUp wraps a developer question for a resumed session.
func FollowUp(question string) string {
	name := languageNames[strings.ToLower(Language)]
	if name == "" {
		name = Language
	}
	return "Follow-up question from the developer about your previous result (answer in plain text, concise, reference files/lines where useful; " +
		"this is still a READ-ONLY conversation — do not modify files). Answer in the same language as the question, " +
		"defaulting to " + name + ".\n\n" + strings.TrimSpace(question)
}

// QuickReview builds a lighter, diff-focused review prompt.
func QuickReview(mr MR, s *skill.Skill) string {
	return SlashPrefix(s, mr.WebURL) + "Mode: QUICK REVIEW (light pass)\n\n" + mrBlock(mr) + "\n" + skillLine(s) + "\n\n" +
		"Do a fast first-pass review: read the MR diff and the unresolved discussions, look only at the files the MR touches " +
		"(open surrounding code only when a change cannot be judged without it), and report CRITICAL/HIGH/MEDIUM problems only. " +
		"Skip style nits unless they violate an explicit project rule. Keep the summary to 3-5 sentences. " +
		"Set `reviewed_sha` to the SHA you actually reviewed.\n" + summaryRule + readOnlyRules()
}

// FixSchema is the structured report after addressing reviewer comments in a worktree.
var FixSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "what was changed to address the reviewers, 3-8 sentences"},
    "addressed": {"type": "array", "items": {"type": "object", "properties": {
      "author": {"type": "string"},
      "file": {"type": "string"},
      "line": {"type": ["integer", "null"]},
      "comment": {"type": "string", "description": "the reviewer's request, shortened"},
      "action": {"type": "string", "description": "what was done, or why it was intentionally not done"},
      "done": {"type": "boolean"}
    }, "required": ["author", "file", "line", "comment", "action", "done"], "additionalProperties": false}},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}},
    "tests": {"type": "string", "description": "which tests/checks were run and their result; 'none' if nothing"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "comments that need a human decision"},
    "commit_message": {"type": "string", "description": "suggested commit message following the project convention"},
    ` + questionsSchema + `
  },
  "required": ["summary", "addressed", "changes", "tests", "todo", "commit_message", "ask"],
  "additionalProperties": false
}`)

// FailedJob is a CI job handed to the CI prompts.
type FailedJob struct {
	Name          string
	Stage         string
	FailureReason string
	AllowFailure  bool
	WebURL        string
	Trace         string // tail of the log
}

func jobsBlock(jobs []FailedJob) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Failed jobs of the head pipeline (%d):\n", len(jobs))
	for _, j := range jobs {
		allow := ""
		if j.AllowFailure {
			allow = ", allowed to fail"
		}
		reason := j.FailureReason
		if reason == "" {
			reason = "unknown"
		}
		fmt.Fprintf(&b, "\n=== job %q (stage %s, reason %s%s) %s ===\n%s\n=== end of log tail ===\n", j.Name, j.Stage, reason, allow, j.WebURL, strings.TrimSpace(j.Trace))
	}
	return b.String()
}

// CIAnalyzeSchema is the structured result of «Разобрать ошибки CI».
var CIAnalyzeSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "minLength": 40, "description": "markdown, 3-6 sentences: why the pipeline failed and what to do"},
    "jobs": {"type": "array", "items": {"type": "object", "properties": {
      "name": {"type": "string"},
      "kind": {"type": "string", "enum": ["code", "test", "flaky", "infrastructure", "config", "unknown"], "description": "code = the MR's change is wrong; test = a test needs updating; flaky = unrelated/intermittent; infrastructure/config = CI environment"},
      "cause": {"type": "string", "description": "markdown: the concrete cause with evidence from the log and the code (path:line)"},
      "fix": {"type": "string", "description": "markdown: what to change to make the job pass; empty if nothing in the MR can fix it"},
      "fixable_in_mr": {"type": "boolean"}
    }, "required": ["name", "kind", "cause", "fix", "fixable_in_mr"], "additionalProperties": false}},
    "fixable_in_mr": {"type": "boolean", "description": "true when at least one failure can be fixed by changing the MR branch"}
  },
  "required": ["summary", "jobs", "fixable_in_mr"],
  "additionalProperties": false
}`)

// CIAnalyze builds the read-only prompt that explains a failed pipeline.
func CIAnalyze(mr MR, jobs []FailedJob, s *skill.Skill) string {
	return SlashPrefix(s, mr.WebURL) + "Mode: CI ANALYSIS (read-only: explain why the head pipeline failed)\n\n" + mrBlock(mr) + "\n" + skillLine(s) + "\n\n" + jobsBlock(jobs) + "\n" +
		"For every failed job find the concrete cause: relate the log to the MR diff (`glab api` for the diff, read the code in this repository at the head SHA). " +
		"Classify it (code / test / flaky / infrastructure / config), give evidence, and say whether a change in the MR branch would fix it and what that change is. " +
		"Do not guess when the log is inconclusive: say so.\n" + summaryRuleShort + readOnlyRules()
}

const summaryRuleShort = "FORMAT: markdown fields are rendered in a dashboard; short paragraphs, bullets, inline code for identifiers and paths.\n\n"

// CIFixSchema is the report of «Исправить CI» (an edit run).
var CIFixSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 3-8 sentences: what made the pipeline fail and what was changed"},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}},
    "tests": {"type": "string", "description": "which tests/checks were run locally and their result; 'none' with the reason if nothing"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "what is left or needs a human decision"},
    "self_review": {"type": "string", "description": "markdown: review of the final diff as a strict reviewer"},
    "unfixable": {"type": "array", "items": {"type": "object", "properties": {
      "job": {"type": "string"}, "reason": {"type": "string", "description": "why this failure cannot be fixed in the MR (flaky, infrastructure, needs another team)"}
    }, "required": ["job", "reason"], "additionalProperties": false}},
    "commit_message": {"type": "string", "description": "suggested commit message following the project convention; empty when nothing changed"},
    ` + questionsSchema + `
  },
  "required": ["summary", "changes", "tests", "todo", "self_review", "unfixable", "commit_message", "ask"],
  "additionalProperties": false
}`)

// CIFix builds the editing prompt that fixes a failed pipeline in the MR worktree. analysis is the summary of an
// earlier CI analysis run ("" when none).
func CIFix(mr MR, jobs []FailedJob, analysis string, s *skill.Skill) string {
	prior := ""
	if strings.TrimSpace(analysis) != "" {
		prior = "\n--- earlier analysis (verify it against the code before acting on it) ---\n" + strings.TrimSpace(analysis) + "\n--- end analysis ---\n"
	}
	return SlashPrefix(s, mr.WebURL) + "Mode: CI FIX (edit files in a dedicated worktree of the MR branch)\n\n" + mrBlock(mr) + prior + "\n" + skillLine(s) + "\n\n" + jobsBlock(jobs) + "\n" +
		fmt.Sprintf("You are in a git worktree checked out on the MR source branch `%s`. ", mr.SourceBranch) +
		"For each failed job: find the cause in the code (relate the log to the diff), fix it following the project's rules, and run the tests/checks that the job runs " +
		"as far as they can run locally. Fix only what the failures require: no unrelated refactoring. If a failure cannot be fixed in this MR (flaky test, " +
		"infrastructure, another team's code), change nothing for it and explain why in `unfixable`. Finish with a strict self-review of the diff.\n" + questionsRule + "\n" + editRules()
}

// StandSchema is the structured report after deploying and exercising the MR on the developer's stand.
var StandSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "minLength": 60, "description": "markdown, 3-8 sentences: what was deployed, what was run on the stand, overall outcome"},
    "deployed": {"type": "array", "items": {"type": "string"}, "description": "repository-relative paths synced to the stand"},
    "tests": {"type": "string", "description": "markdown: which tests/checks ran on the stand and their result; 'none' with the reason if nothing could run"},
    ` + standChecks + `,
    "script_path": {"type": "string", "description": "repository-relative path of the emulation script written in the worktree; empty if none"},
    "script_output": {"type": "string", "description": "trimmed output of the emulation script on the stand (last ~60 lines); empty if not run"},
    "problems": {"type": "array", "items": {"type": "object", "properties": {
      "severity": {"type": "string", "enum": ["CRITICAL", "HIGH", "MEDIUM", "LOW", "INFO"]},
      "cause": ` + causeSchema + `,
      "title": {"type": "string"},
      "description": {"type": "string", "description": "markdown with evidence from the stand (output, log lines, file:line)"}
    }, "required": ["severity", "cause", "title", "description"], "additionalProperties": false}, "description": "problems observed while running the MR on the stand"},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}, "description": "files created or changed in the worktree (the script, fixtures)"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "what needs a human: stand access problems, migrations not run, data that had to be faked"},
    "commit_message": {"type": "string", "description": "suggested commit message if the script is worth keeping; empty otherwise"},
    ` + questionsSchema + `
  },
  "required": ["summary", "deployed", "delivery", "version_confirmed", "version_evidence", "checks", "tests", "script_path", "script_output", "problems", "changes", "todo", "commit_message", "ask"],
  "additionalProperties": false
}`)

// standAccess tells the agent how the stand may be reached.
func standAccess(standSkill *skill.Skill) string {
	if standSkill == nil {
		return "The project has no dedicated stand-access skill: use the stand access described in CLAUDE.md / AGENTS.md; if there is none, stop and report it in `todo`."
	}
	return fmt.Sprintf("Stand access: the project skill `%s` (%s) describes the stand and the only allowed way to talk to it (wrapper script, hosts, paths). "+
		"Read it first and use exactly its commands for every push / run / pull on the stand.", standSkill.Name, standSkill.RelPath)
}

// standSteps is the shared procedure of a stand run: sync the changed files, run the tests there, write and run an
// emulation script with mocked external systems, report. diffCmd lists the changed files; subject names what is checked.
func standSteps(diffCmd, subject string) string {
	return "1. List the files " + subject + " changes: " + diffCmd + ".\n" +
		"2. Sync exactly those files to the stand with the stand skill's push mechanism (paths are identical on the stand). Never run `git push`, `git pull`, checkout or reset on the stand; never run DB migrations or touch Redis/DB data unless the developer's instructions explicitly ask — list what was skipped in `todo`. After the push compare the checksums of these files here and on the stand: `version_confirmed` is true only when they all match, the comparison goes to `version_evidence`.\n" +
		"3. On the stand, run the project's tests/checks that cover the touched code (unit tests of the touched classes, linters the project uses). Record the outcome in `tests`.\n" +
		"4. Write an emulation script in this worktree, in the place the project uses for one-off scripts (look at the existing conventions), named after " + subject + ". It must exercise the functionality " + subject + " adds or changes end-to-end while mocking or stubbing external systems (HTTP APIs, queues, mail, payment providers) so it runs on the stand without side effects. Push it to the stand, run it there, capture the output in `script_output` and the path in `script_path`.\n" +
		"5. Fill `checks`: one entry per scenario you exercised or could not exercise — the main scenario, edge and negative cases, the integrations it touches, a smoke check of the neighbouring functionality, the likely regressions; as many as the size and risk of the change deserve. `actual` is what you saw on the stand, never what the code promises: a scenario you did not run is `blocked` or `skipped`, not `passed`.\n" +
		"6. Report problems you observed (errors, wrong behaviour, missing config) in `problems` with evidence and the honest `cause` (`defect` only when the change itself is wrong), and everything that needs a human in `todo`.\n"
}

// StandTest builds the prompt that deploys the MR to the developer's stand and exercises it there. standSkill is the
// project skill that explains how to reach the stand; s is the optional project skill for the whole scenario.
func StandTest(mr MR, notes, targetBranch string, standSkill *skill.Skill, s *skill.Skill) string {
	var extra string
	if strings.TrimSpace(notes) != "" {
		extra = "\n--- additional instructions from the developer ---\n" + strings.TrimSpace(notes) + "\n--- end instructions ---\n"
	}
	return SlashPrefix(s, mr.WebURL) + "Mode: STAND TEST (deploy the MR to the developer's stand and exercise it there; edits only in this worktree)\n\n" + mrBlock(mr) + extra +
		"\n" + skillLine(s) + "\n" + standAccess(standSkill) + "\n\n" +
		fmt.Sprintf("You are in a git worktree checked out on the MR source branch `%s` (target `%s`). Steps:\n", mr.SourceBranch, targetBranch) +
		standSteps(fmt.Sprintf("`git diff --name-status origin/%s...HEAD`", targetBranch), "the MR") +
		"Do not modify the project code itself in this run — only add the script and its fixtures. Leave the stand consistent: if you had to change stand-only config, revert it.\n" + questionsRule + "\n" + editRules()
}

// StandTestIssue builds the stand prompt for a task's implementation branch: deploy the branch, run the tests and an
// emulation script with mocked external systems there, and say whether the solution works. The worktree may still
// hold uncommitted changes of the implementation, so the file list includes the working tree.
func StandTestIssue(issue Issue, notes, branch, baseBranch string, standSkill *skill.Skill, s *skill.Skill) string {
	return SlashPrefix(s, issue.WebURL) + "Mode: STAND TEST (deploy the task's implementation branch to the developer's stand and prove the solution works there; edits only in this worktree)\n\n" + issueBlock(issue, notes) +
		"\n" + skillLine(s) + "\n" + standAccess(standSkill) + "\n\n" +
		fmt.Sprintf("You are in a git worktree on branch `%s` (based on `origin/%s`), which holds the implementation of the task above — possibly with uncommitted changes. "+
			"Your job is to confirm that the implementation actually works by running it, not by reading the code alone. Steps:\n", branch, baseBranch) +
		standSteps(fmt.Sprintf("`git diff --name-status origin/%s` plus untracked files from `git status --short`", baseBranch), "the implementation") +
		"7. Verdict: state clearly in `summary` whether the solution satisfies the task (what was exercised, what passed, what did not); what could not be verified on the stand goes to `todo`.\n" +
		"Do not modify the implementation itself in this run — only add the script and its fixtures; a bug you find is a `problems` entry, not a fix. Leave the stand consistent: if you had to change stand-only config, revert it.\n" + questionsRule + "\n" + editRules()
}

// SelectedDiscussion is a reviewer discussion chosen for fixing.
type SelectedDiscussion struct {
	ID     int64  `json:"discussion_id"`
	Author string `json:"author"`
	File   string `json:"file"`
	Line   *int64 `json:"line"`
	Body   string `json:"body"`
}

// FixFindingsSchema is the report of «Исправить выбранные».
var FixFindingsSchema = []byte(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "markdown, 3-8 sentences: what was confirmed and fixed, what was not"},
    "results": {"type": "array", "items": {"type": "object", "properties": {
      "finding_id": {"type": "integer"},
      "status": {"type": "string", "enum": ["fixed", "not_confirmed", "skipped"], "description": "fixed = confirmed and changed; not_confirmed = the finding is wrong or already handled, nothing changed; skipped = needs a human decision"},
      "note": {"type": "string", "description": "markdown: what was changed or why not, with path:line"}
    }, "required": ["finding_id", "status", "note"], "additionalProperties": false}},
    "addressed": {"type": "array", "items": {"type": "object", "properties": {
      "author": {"type": "string"},
      "file": {"type": "string"},
      "line": {"type": ["integer", "null"]},
      "comment": {"type": "string", "description": "the reviewer's request, shortened"},
      "action": {"type": "string", "description": "what was done, or why it was intentionally not done"},
      "done": {"type": "boolean"}
    }, "required": ["author", "file", "line", "comment", "action", "done"], "additionalProperties": false}, "description": "one entry per selected reviewer discussion"},
    "changes": {"type": "array", "items": {"type": "object", "properties": {
      "path": {"type": "string"}, "description": {"type": "string"}
    }, "required": ["path", "description"], "additionalProperties": false}},
    "tests": {"type": "string", "description": "which tests/checks were run and their result; 'none' with the reason if nothing"},
    "todo": {"type": "array", "items": {"type": "string"}, "description": "what needs a human decision"},
    "self_review": {"type": "string", "description": "markdown: review of the final diff as a strict reviewer"},
    "commit_message": {"type": "string", "description": "suggested commit message following the project convention; empty when nothing changed"},
    ` + questionsSchema + `
  },
  "required": ["summary", "results", "addressed", "changes", "tests", "todo", "self_review", "commit_message", "ask"],
  "additionalProperties": false
}`)

// FixFindings builds the editing prompt that addresses the selected findings and discussions in the MR worktree.
func FixFindings(mr MR, notes string, findings []CheckedFinding, discussions []SelectedDiscussion, s *skill.Skill) string {
	var extra string
	if strings.TrimSpace(notes) != "" {
		extra = "\n--- additional instructions from the developer ---\n" + strings.TrimSpace(notes) + "\n--- end instructions ---\n"
	}
	fj, _ := json.MarshalIndent(findings, "", "  ")
	dj, _ := json.MarshalIndent(discussions, "", "  ")
	if findings == nil {
		fj = []byte("[]")
	}
	if discussions == nil {
		dj = []byte("[]")
	}
	return SlashPrefix(s, mr.WebURL) + "Mode: FIX SELECTED FINDINGS (edit files in a dedicated worktree of the MR branch)\n\n" + mrBlock(mr) + extra + "\n" + skillLine(s) + "\n" +
		fmt.Sprintf("\nYou are in a git worktree checked out on the MR source branch `%s`. The developer selected what to address.\n\n", mr.SourceBranch) +
		"Selected AI-review findings (JSON):\n" + string(fj) + "\n\nSelected unresolved reviewer discussions (JSON):\n" + string(dj) + "\n\n" +
		"For EACH selected finding: first verify it against the current code — do not assume the review was right. Fix only the confirmed ones following the project's rules; " +
		"report `not_confirmed` (with why) when the finding is wrong or already handled, `skipped` when it needs a human decision. Address each selected reviewer discussion the same way " +
		"(one `addressed` entry per discussion). Do not touch anything that was not selected. Run the project's style/test checks for the touched files, then review the whole diff " +
		"as a strict reviewer. Do NOT reply to or resolve discussions in GitLab.\n" + questionsRule + "\n" + editRules()
}

// FixComments builds the prompt for addressing unresolved reviewer discussions in a worktree of the MR branch.
func FixComments(mr MR, notes string, s *skill.Skill) string {
	var extra string
	if strings.TrimSpace(notes) != "" {
		extra = "\n--- additional instructions from the developer ---\n" + strings.TrimSpace(notes) + "\n--- end instructions ---\n"
	}
	return SlashPrefix(s, mr.WebURL) + "Mode: FIX REVIEW COMMENTS (edit files in a dedicated worktree of the MR branch)\n\n" + mrBlock(mr) + extra +
		"\n" + skillLine(s) + "\n" +
		fmt.Sprintf("\nYou are in a git worktree checked out on the MR source branch `%s`. ", mr.SourceBranch) +
		"Fetch the unresolved discussions of this MR with `glab api` (discussions where notes[0].resolvable == true and resolved == false), " +
		"read each reviewer's request in the context of the current code, and change the code to address it, following the project's rules. " +
		"If a comment is a question or needs a business decision, do not guess: leave it in `todo` with your recommendation. " +
		"Run the project's style/test checks that apply to the touched files. Do NOT reply to or resolve the discussions in GitLab — the developer does that after reviewing the diff.\n" + questionsRule + "\n" + editRules()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// oneLine flattens a comment for a list in the prompt and cuts it at max runes.
func oneLine(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > max {
		return string(r[:max]) + "…"
	}
	return text
}
