package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"mr-review/internal/db"
)

// The conditions the process moves on (docs/WORKFLOW.md, «Кто принимает решения»): pure functions of the agents'
// structured reports. An agent's own «готово» is never enough.

// Requirement is one requirement of the task as the review judged it.
type Requirement struct {
	Requirement string `json:"requirement"`
	Status      string `json:"status"` // met | partial | missing | unverified
	Note        string `json:"note"`
}

// Met reports a requirement the change fulfils.
func (r Requirement) Met() bool { return r.Status == "met" }

// Unverified reports a requirement that could not be confirmed where the review ran (tests cannot be started there, a
// running system is needed): there is nothing to fix, it is checked on the stand or stays a limitation.
func (r Requirement) Unverified() bool { return r.Status == "unverified" }

// blockingSeverity: open findings of these severities keep the task in the implementation.
func blockingSeverity(severity string) bool {
	switch strings.ToUpper(severity) {
	case "CRITICAL", "HIGH", "MEDIUM":
		return true
	}
	return false
}

// BlockingFindings are the open findings that must be fixed (or dismissed by the developer) before the task moves on.
func BlockingFindings(findings []db.Finding) []db.Finding {
	var out []db.Finding
	for _, f := range findings {
		if f.Status == "open" && blockingSeverity(f.Severity) {
			out = append(out, f)
		}
	}
	return out
}

func requirementsOf(run *db.Run) []Requirement {
	var res struct {
		Requirements []Requirement `json:"requirements"`
	}
	if run != nil {
		_ = json.Unmarshal([]byte(run.ResultJSON), &res)
	}
	return res.Requirements
}

func unmet(list []Requirement) []Requirement {
	var out []Requirement
	for _, r := range list {
		if !r.Met() && !r.Unverified() {
			out = append(out, r)
		}
	}
	return out
}

func unverified(list []Requirement) []Requirement {
	var out []Requirement
	for _, r := range list {
		if r.Unverified() {
			out = append(out, r)
		}
	}
	return out
}

// TestCheck is one scenario of a stand run.
type TestCheck struct {
	Type     string `json:"type"` // main | edge | negative | integration | smoke | regression
	Scenario string `json:"scenario"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Status   string `json:"status"` // passed | failed | blocked | skipped
	Cause    string `json:"cause"`  // none | defect | environment | infrastructure | access | data | impossible
	Evidence string `json:"evidence"`
}

// Defect reports a failed check that the change itself is to blame for. A failure without a named cause counts as one.
func (c TestCheck) Defect() bool {
	return c.Status == "failed" && (c.Cause == "defect" || c.Cause == "none" || c.Cause == "")
}

// TestProblem is a problem seen on the stand outside of a scenario.
type TestProblem struct {
	Severity    string `json:"severity"`
	Cause       string `json:"cause"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// Defect reports a problem that has to be fixed in the change.
func (p TestProblem) Defect() bool { return p.Cause == "defect" && blockingSeverity(p.Severity) }

// TestReport is the part of a stand run's report the process judges.
type TestReport struct {
	Summary          string        `json:"summary"`
	VersionConfirmed bool          `json:"version_confirmed"`
	VersionEvidence  string        `json:"version_evidence"`
	Checks           []TestCheck   `json:"checks"`
	Problems         []TestProblem `json:"problems"`
	Todo             []string      `json:"todo"`
}

// TestReportOf reads the report of a stand run.
func TestReportOf(run *db.Run) TestReport {
	var rep TestReport
	if run != nil {
		_ = json.Unmarshal([]byte(run.ResultJSON), &rep)
	}
	return rep
}

// Outcomes of a stand run.
const (
	testPassed     = "passed"
	testDefects    = "defects"
	testUnverified = "unverified" // nothing is proven: the stand, access or data prevented the check
)

// TestVerdict is what the dashboard concludes from a stand report.
type TestVerdict struct {
	Outcome string
	Why     []string // defects, or what prevented the check
	Limits  []string // what stayed unchecked although the task passed
}

// causeLabels are the causes that are not a defect of the change.
var causeLabels = map[string]string{"environment": "окружение стенда", "infrastructure": "инфраструктура", "access": "нет доступа",
	"data": "нет тестовых данных", "impossible": "на стенде не проверить", "defect": "дефект"}

// CauseText names why a check was not a success, for people.
func CauseText(cause string) string {
	return firstOf(causeLabels[cause], "причина не указана")
}

// JudgeTest decides the outcome of a stand run. A task counts as tested only when the stand provably ran this version
// and the main scenario was executed and passed.
func JudgeTest(rep TestReport) TestVerdict {
	var v TestVerdict
	if !rep.VersionConfirmed {
		v.Outcome = testUnverified
		v.Why = []string{"не подтверждено, что на стенде проверялась актуальная версия: " + firstOf(rep.VersionEvidence, "сверки в отчёте нет")}
		return v
	}
	var defects, blocked []string
	mainPassed := false
	for _, c := range rep.Checks {
		switch {
		case c.Defect():
			defects = append(defects, fmt.Sprintf("%s: ожидалось «%s», получено «%s»", c.Scenario, c.Expected, c.Actual))
		case c.Status == "passed":
			mainPassed = mainPassed || c.Type == "main"
		default:
			line := fmt.Sprintf("%s — не проверено (%s)", c.Scenario, CauseText(c.Cause))
			if c.Type == "main" {
				blocked = append(blocked, line)
			} else {
				v.Limits = append(v.Limits, line)
			}
		}
	}
	for _, p := range rep.Problems {
		if p.Defect() {
			defects = append(defects, p.Title)
		} else {
			v.Limits = append(v.Limits, fmt.Sprintf("%s (%s, %s)", p.Title, p.Severity, CauseText(p.Cause)))
		}
	}
	switch {
	case len(defects) > 0:
		v.Outcome, v.Why = testDefects, defects
	case len(blocked) > 0:
		v.Outcome, v.Why = testUnverified, blocked
	case !mainPassed:
		v.Outcome, v.Why = testUnverified, []string{"в отчёте нет ни одной выполненной проверки основного сценария"}
	default:
		v.Outcome = testPassed
	}
	return v
}

// implementReport is the part of the implementation report the process acts on.
type implementReport struct {
	Summary       string   `json:"summary"`
	Tests         string   `json:"tests"`
	Todo          []string `json:"todo"`
	CommitMessage string   `json:"commit_message"`
	Commits       []struct {
		Paths []string `json:"paths"`
	} `json:"commits"`
	Changes []struct {
		Path string `json:"path"`
	} `json:"changes"`
	Decisions   []string `json:"decisions"`
	PlanChanges []struct {
		Change string `json:"change"`
		Reason string `json:"reason"`
	} `json:"plan_changes"`
	Replan  string `json:"replan"`
	Results []struct {
		FindingID int64  `json:"finding_id"`
		Status    string `json:"status"`
		Note      string `json:"note"`
	} `json:"results"`
}

// named reports whether the report mentions a file, itself or its directory.
func (r implementReport) named(file string) bool {
	hit := func(p string) bool {
		p = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(p), "/"), "./")
		return p != "" && (p == file || strings.HasPrefix(file, p+"/"))
	}
	for _, c := range r.Changes {
		if hit(c.Path) {
			return true
		}
	}
	for _, c := range r.Commits {
		for _, p := range c.Paths {
			if hit(p) {
				return true
			}
		}
	}
	return false
}

func implementReportOf(run *db.Run) implementReport {
	var rep implementReport
	if run != nil {
		_ = json.Unmarshal([]byte(run.ResultJSON), &rep)
	}
	return rep
}

// taskPlan is the structured plan.
type taskPlan struct {
	Summary  string   `json:"summary"`
	Approach string   `json:"approach"`
	Steps    []string `json:"steps"`
	Files    []struct {
		Path   string `json:"path"`
		Change string `json:"change"`
	} `json:"files"`
	Risks       []string `json:"risks"`
	Acceptance  []string `json:"acceptance"`
	Scenarios   []string `json:"test_scenarios"`
	Assumptions []string `json:"assumptions"`
	Questions   []string `json:"questions"`
	Estimate    string   `json:"estimate"`
	// Bug analysis («Разбор бага») of a manual run used as the plan.
	RootCause string   `json:"root_cause"`
	Fix       string   `json:"fix"`
	Evidence  []string `json:"evidence"`
}

func taskPlanOf(run *db.Run) taskPlan {
	var p taskPlan
	if run != nil {
		_ = json.Unmarshal([]byte(run.ResultJSON), &p)
	}
	return p
}

// PlanText is the plan of a finished planning run as markdown.
func PlanText(run *db.Run) string { return taskPlanOf(run).body() }

// Usable reports a plan there is something to implement by.
func (p taskPlan) Usable() bool {
	return strings.TrimSpace(p.Summary) != "" && (len(p.Steps) > 0 || strings.TrimSpace(p.Fix) != "")
}

// body renders the plan as markdown sections: the text the developer reads and edits, the next agents work by, and the
// exported plan file holds.
func (p taskPlan) body() string {
	var b strings.Builder
	section := func(title, text string) {
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&b, "## %s\n\n%s\n\n", title, text)
		}
	}
	list := func(items []string, mark func(i int) string) string {
		var l strings.Builder
		for i, item := range items {
			l.WriteString(mark(i) + strings.TrimSpace(item) + "\n")
		}
		return l.String()
	}
	dash := func(int) string { return "- " }
	number := func(i int) string { return fmt.Sprintf("%d. ", i+1) }
	section("Суть", p.Summary)
	section("Подход", p.Approach)
	section("Причина", p.RootCause)
	section("Доказательства", list(p.Evidence, dash))
	section("Исправление", p.Fix)
	section("Шаги", list(p.Steps, number))
	if len(p.Files) > 0 {
		var t strings.Builder
		for _, f := range p.Files {
			fmt.Fprintf(&t, "- `%s`: %s\n", f.Path, strings.Join(strings.Fields(f.Change), " "))
		}
		section("Файлы", t.String())
	}
	section("Критерии готовности", list(p.Acceptance, dash))
	section("Сценарии проверки", list(p.Scenarios, number))
	section("Риски", list(p.Risks, dash))
	section("Допущения", list(p.Assumptions, dash))
	section("Открытые вопросы", list(p.Questions, dash))
	return strings.TrimSpace(b.String()) + "\n"
}
