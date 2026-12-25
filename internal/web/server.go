// Package web serves the dashboard: server-rendered pages plus a small JSON API.
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"mr-review/internal/app"
	"mr-review/internal/config"
	"mr-review/internal/db"
	"mr-review/internal/doctor"
	"mr-review/internal/gitlab"
	"mr-review/internal/prompts"
	"mr-review/internal/runner"
	"mr-review/internal/skill"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server holds the parsed templates and the service.
type Server struct {
	svc      *app.Service
	version  string
	runners  []runner.Runner
	pages    map[string]*template.Template
	mux      *http.ServeMux
	started  time.Time
	basePage func() pageBase
	// accessKey is what other devices need to get in ("" = the server listens on this machine only).
	accessKey string
}

type pageBase struct {
	Version     string
	ProjectRoot string
	Skill       *skill.Skill
	Runners     []runner.Info
	Username    string
	Counts      map[string]int64
	Pending     []db.Approval       // open permission prompts across all runs (header badge)
	Labels      []config.LabelStyle // highlighted GitLab labels (filter chips)
	WaitingHref string              // where the first of them is answered
	Waiting     []int64             // runs that need the developer: permission prompts and agent questions (header chip)
	Terminal    bool                // «Открыть в терминале» works on this machine
	TerminalWhy string              // reason when it does not
	Nav         string
	Title       string
	Started     time.Time
	// Live refresh: the page reloads itself (when idle) once /api/version?scope=DataScope differs from DataVersion.
	AutoRefresh bool
	DataScope   string // "" = everything; "mr" = the MR page's own MR and runs (DataScopeID)
	DataScopeID int64
	DataVersion string
	Queue       app.QueueInfo
	AutoSyncSec int
	SyncError   string // last background sync error ("" = fine)
	SyncedAt    string // when the background sync last ran, HH:MM:SS ("" = not yet)
	SyncedOK    string // when it last went through without an error ("" = not since the start)
	Offline     string // why GitLab does not answer ("" = reachable)
	GitOffline  string // why git (fetch) does not answer while the API does ("" = fine)
	// Projects (repositories): the header switcher. Project = the chosen one (0 = all); ProjectNames is set only in
	// «all» mode with several projects, for the project badge on list rows.
	Projects     []db.Project
	Project      int64
	ProjectNames map[int64]string
}

// New builds the HTTP server.
func New(svc *app.Service, version string, runners []runner.Runner) (*Server, error) {
	s := &Server{svc: svc, version: version, runners: runners, pages: map[string]*template.Template{}, mux: http.NewServeMux(), started: time.Now()}
	funcs := template.FuncMap{
		"findingComment": app.FindingComment,
		"openFindings":   app.OpenFindings,
		"unsentFindings": app.UnsentFindings,
		"findingsText":   app.FindingsText,
		"draftNote":      app.IsDraftNote,
		"threadVerdict":  threadVerdict,
		"shortSHA": func(sha string) string {
			if len(sha) > 10 {
				return sha[:10]
			}
			return sha
		},
		"when":      formatWhen,
		"kindLabel": kindLabel,
		"kindTip":   kindTip,
		"verdict":   verdictLabel,
		"seconds": func(ms int64) string {
			if ms <= 0 {
				return "—"
			}
			return fmt.Sprintf("%ds", ms/1000)
		},
		"duration": formatDuration,
		"whenFull": formatWhenFull,
		"money": func(v float64) string {
			if v <= 0 {
				return "—"
			}
			return fmt.Sprintf("$%.2f", v)
		},
		"deref": func(p *int64) string {
			if p == nil {
				return ""
			}
			return strconv.FormatInt(*p, 10)
		},
		"json": func(v any) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"prettyJSON": func(s string) string {
			var v any
			if json.Unmarshal([]byte(s), &v) != nil {
				return s
			}
			// No HTML escaping in the JSON itself (&& stays &&); the template escapes the text for the page.
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
			return strings.TrimRight(buf.String(), "\n")
		},
		"lower":           strings.ToLower,
		"divCents":        func(cents int64) float64 { return float64(cents) / 100 },
		"aiState":         aiState,
		"aiLabel":         aiLabel,
		"aiTone":          aiTone,
		"statusLabel":     statusLabel,
		"modelLabel":      modelLabel,
		"statusTone":      statusTone,
		"glyph":           glyph,
		"findingsSummary": findingsSummary,
		"firstLine": func(s string) string {
			s = strings.TrimSpace(s)
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				return s[:i]
			}
			if len(s) > 160 {
				return s[:160] + "…"
			}
			return s
		},
		"errorTitle": errorTitle,
		"md":         renderMarkdown,
		"gitlab":     renderGitLab,
		"refs":       refsText,
		"stageLabel": db.StageLabel,
		"stageName": func(stage string) string {
			if stage == "" {
				return ""
			}
			return db.WorkflowStageLabel(stage)
		},
		"stageNumber": func(i int) int { return i + 1 },
		"stageNumbers": func(n int) []int {
			out := make([]int, n)
			for i := range out {
				out[i] = i + 1
			}
			return out
		},
		"pred": func(n int) int { return n - 1 },
		"mrShort": func(url string) string {
			if i := strings.LastIndex(url, "/"); i >= 0 && i+1 < len(url) {
				return "!" + url[i+1:]
			}
			return url
		},
		"inline":     inlineText,
		"checkType":  checkType,
		"causeLabel": app.CauseText,
		"roleWords":  func(roles string) string { return strings.ReplaceAll(roles, ",", " ") },
		"hasRole": func(roles, role string) bool {
			for _, r := range strings.Split(roles, ",") {
				if r == role {
					return true
				}
			}
			return false
		},
		"people": func(names []string, me string) template.HTML {
			var parts []string
			for _, n := range names {
				name := "@" + template.HTMLEscapeString(n)
				if me != "" && n == me {
					name = "<b>" + name + " (вы)</b>"
				}
				parts = append(parts, name)
			}
			return template.HTML(strings.Join(parts, ", "))
		},
		"hasPrefix":  strings.HasPrefix,
		"runPath":    runPath,
		"answerPath": answerPath,
		"mrPath":     mrPath,
		"issuePath":  issuePath,
		"dict": func(pairs ...any) map[string]any {
			out := map[string]any{}
			for i := 0; i+1 < len(pairs); i += 2 {
				key, _ := pairs[i].(string)
				out[key] = pairs[i+1]
			}
			return out
		},
		"keyLabels":     func(labels string) []config.LabelStyle { return keyLabels(svc.Settings.HighlightLabels, labels) },
		"otherLabels":   func(labels string) string { return otherLabels(svc.Settings.HighlightLabels, labels) },
		"importance":    func(issue db.Issue) importance { return importanceOf(svc.Settings.HighlightLabels, issue) },
		"mergedMRs":     mergedMRs,
		"labelSlugs":    func(labels string) string { return labelSlugs(svc.Settings.HighlightLabels, labels) },
		"blobBase":      blobBase,
		"fileLink":      fileLink,
		"mrDiffLink":    mrDiffLink,
		"pipelineLabel": pipelineLabel,
		"pipelineTone":  pipelineTone,
		"fstatusLabel":  findingStatusLabel,
		"checkLabel":    checkLabel,
		"termCommand":   func(run *db.Run) string { return svc.TerminalCommand(run) },
		"list":          func(items ...any) []any { return items },
		"tokens":        formatTokens,
		"tokensTip": func(in, out, read, write int64) string {
			return fmt.Sprintf("Токены за запуск, суммарно по всем моделям (агент + субагенты)\nвход: %s · выход: %s · чтение кэша: %s · запись кэша: %s",
				formatTokens(in), formatTokens(out), formatTokens(read), formatTokens(write))
		},
	}
	partials, err := fs.Glob(assets, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	for _, page := range []string{"overview", "index", "history", "issues", "mr", "issue", "run", "runs", "workspaces", "ci", "doctor", "phone", "projects"} {
		files := append([]string{"templates/layout.html", "templates/" + page + ".html"}, partials...)
		t, err := template.New("layout").Funcs(funcs).ParseFS(assets, files...)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", page, err)
		}
		s.pages[page] = t
	}
	key, err := loadAccessKey(svc.Settings)
	if err != nil {
		return nil, err
	}
	s.accessKey = key
	s.routes()
	return s, nil
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler { return s.guard(s.mux) }

func (s *Server) routes() {
	static, _ := fs.Sub(assets, "static")
	// Embedded files carry no modification time: without no-cache a browser keeps the old CSS/JS after an
	// upgrade. Pages also link them with ?v=<version>.
	files := http.StripPrefix("/static/", http.FileServer(http.FS(static)))
	s.mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}))
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/favicon.svg", http.StatusFound)
	})
	// iOS asks for the home-screen / favourites icon at the root without reading the page.
	for _, p := range []string{"/apple-touch-icon.png", "/apple-touch-icon-precomposed.png"} {
		s.mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/static/apple-touch-icon.png", http.StatusFound)
		})
	}

	s.mux.HandleFunc("GET /{$}", s.overview)
	s.mux.HandleFunc("GET /mrs", s.index)
	s.mux.HandleFunc("GET /history", s.history)
	s.mux.HandleFunc("GET /issues", s.issues)
	s.mux.HandleFunc("GET /runs", s.runs)
	s.mux.HandleFunc("GET /workspaces", s.workspaces)
	s.mux.HandleFunc("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, "projects", map[string]any{"Base": s.base(r, "projects", "Проекты"), "Projects": s.svc.Projects(), "Default": s.svc.DefaultProjectID(),
			"Env": map[string]string{"base": s.svc.Settings.BaseBranch, "stand": s.svc.Settings.StandSkill, "issues": strings.Join(s.svc.Settings.GitLabIssueProjects, ", ")}})
	})
	s.mux.HandleFunc("POST /api/projects", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.svc.AddProject(readBody(r)["repo_root"])
		s.result(w, map[string]any{"project": p}, err)
	})
	s.mux.HandleFunc("POST /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.UpdateProject(pathID(r), readBody(r)))
	})
	s.mux.HandleFunc("DELETE /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.DeleteProject(pathID(r)))
	})
	s.mux.HandleFunc("POST /api/workspaces/cleanup-review", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Path != "" {
			s.result(w, map[string]any{"removed": 1}, s.svc.RemoveReviewWorktree(body.Path))
			return
		}
		removed := s.svc.CleanupReviewWorktrees(r.Context(), true)
		s.result(w, map[string]any{"removed": len(removed)}, nil)
	})
	s.mux.HandleFunc("GET /ci", s.ci)
	s.mux.HandleFunc("GET /phone", s.phonePage)
	s.mux.HandleFunc("GET /doctor", s.doctorPage)
	s.mux.HandleFunc("POST /api/telegram/test", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.TestTelegram())
	})
	// Readable object URLs: /-/mr/1, /-/issue/2, /-/review/3, /-/task-implement/4 (+ /log).
	s.mux.HandleFunc("GET /-/mr/{id}", s.mrPage)
	s.mux.HandleFunc("GET /-/issue/{id}", s.issuePage)
	s.mux.HandleFunc("GET /-/{action}/{id}", s.runPage)
	s.mux.HandleFunc("GET /-/{action}/{id}/log", s.runLog)
	// Old paths keep working and redirect to the readable form.
	s.mux.HandleFunc("GET /mr/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, mrPath(pathID(r)), http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("GET /issue/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, issuePath(pathID(r)), http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("GET /run/{id}", func(w http.ResponseWriter, r *http.Request) {
		run, _ := s.svc.DB.GetRun(pathID(r))
		if run == nil {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, runPath(run.Kind, run.ID)+fragment(r), http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("GET /run/{id}/log", s.runLog)
	s.mux.HandleFunc("GET /gitlab-upload/{secret}/{name}", s.gitlabUpload)

	s.mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "poll_min": s.svc.Settings.UsagePollMin, "agents": s.svc.UsageSnapshots()})
	})
	s.mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.version, "project_root": s.svc.Settings.ProjectRoot})
	})
	s.mux.HandleFunc("GET /api/doctor", func(w http.ResponseWriter, r *http.Request) {
		rep := doctor.Run(s.svc.Settings, s.version, s.svc.GitLab, s.runners)
		writeJSON(w, 200, map[string]any{"ready": rep.Ready(), "checks": rep.Checks})
	})

	s.mux.HandleFunc("POST /api/mrs", s.apiAddMR)
	s.mux.HandleFunc("POST /api/mrs/sync", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.svc.SyncMRs()
		s.result(w, map[string]any{"synced": res.Synced, "archived": res.Archived, "pruned": res.Pruned, "username": res.Username, "project": res.Project, "seconds": int(res.Duration.Seconds())}, err)
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		mr, err := s.svc.RefreshMR(pathID(r))
		s.result(w, map[string]any{"mr": mr}, err)
	})
	// The «Изменения» tab: HTML fragments — the file list of a mode, then each file's diff when it is opened.
	s.mux.HandleFunc("GET /api/mrs/{id}/diff", func(w http.ResponseWriter, r *http.Request) {
		mr, _ := s.svc.DB.GetMR(pathID(r))
		view, err := s.svc.MRDiff(pathID(r), r.URL.Query().Get("mode"))
		if err != nil || mr == nil {
			s.fragmentError(w, err)
			return
		}
		s.fragment(w, "mr", "diff-files", map[string]any{"View": view, "MR": mr})
	})
	s.mux.HandleFunc("GET /api/mrs/{id}/diff/{index}", func(w http.ResponseWriter, r *http.Request) {
		index, _ := strconv.Atoi(r.PathValue("index"))
		body, err := s.svc.MRDiffFile(pathID(r), r.URL.Query().Get("mode"), index)
		if err != nil {
			s.fragmentError(w, err)
			return
		}
		s.fragment(w, "mr", "diff-file", map[string]any{"Body": body})
	})
	// Approve / unapprove and a retry of the failed pipeline: writes to GitLab by the developer's button.
	s.mux.HandleFunc("POST /api/mrs/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		_, err := s.svc.ApproveMR(pathID(r), true, readBody(r)["sha"])
		s.result(w, nil, err)
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/unapprove", func(w http.ResponseWriter, r *http.Request) {
		_, err := s.svc.ApproveMR(pathID(r), false, "")
		s.result(w, nil, err)
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/pipeline/retry", func(w http.ResponseWriter, r *http.Request) {
		_, err := s.svc.RetryPipeline(pathID(r))
		s.result(w, nil, err)
	})
	s.mux.HandleFunc("DELETE /api/mrs/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.DeleteMR(pathID(r)))
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/hide", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.HideMR(pathID(r)))
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/seen", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.SetMRSeen(pathID(r), true))
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/unseen", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.SetMRSeen(pathID(r), false))
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/unhide", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.UnhideMR(pathID(r)))
	})
	s.mux.HandleFunc("POST /api/mrs/{id}/runs", s.apiStartMRRun)
	s.mux.HandleFunc("POST /api/mrs/{id}/focus", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.SetReviewFocus(pathID(r), readBody(r)["focus"]))
	})
	s.mux.HandleFunc("POST /api/issues/{id}/notes", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.SetIssueNotes(pathID(r), readBody(r)["notes"]))
	})
	s.mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		var mrID int64
		if r.URL.Query().Get("scope") == "mr" {
			mrID, _ = strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		}
		at, syncErr := s.svc.AutoSyncState()
		synced := ""
		if !at.IsZero() {
			synced = at.UTC().Format(time.RFC3339)
		}
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.svc.DataVersion(mrID), "synced_at": synced, "sync_error": syncErr, "sync_chip": s.syncChip(), "queue": s.svc.Queue(), "waiting": len(s.waitingRuns())})
	})
	s.mux.HandleFunc("GET /api/findings/{id}/code", func(w http.ResponseWriter, r *http.Request) {
		code, err := s.svc.FindingCode(pathID(r))
		s.result(w, map[string]any{"code": code}, err)
	})
	s.mux.HandleFunc("GET /api/threads/{id}/code", func(w http.ResponseWriter, r *http.Request) {
		code, err := s.svc.ThreadCode(pathID(r))
		s.result(w, map[string]any{"code": code}, err)
	})
	// Opening the «Обсуждения» tab reads the threads from GitLab; "changed" tells the page to reload itself.
	s.mux.HandleFunc("POST /api/mrs/{id}/threads/sync", func(w http.ResponseWriter, r *http.Request) {
		changed, err := s.svc.RefreshThreads(pathID(r))
		s.result(w, map[string]any{"changed": changed}, err)
	})
	// Writes to GitLab, each by the developer's button with the text they saw: a reply to a thread (optionally
	// resolving it) and resolve / reopen.
	s.mux.HandleFunc("POST /api/threads/{id}/reply", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		s.result(w, nil, s.svc.ReplyThread(pathID(r), body["body"], body["resolve"] == "1" || body["resolve"] == "true"))
	})
	s.mux.HandleFunc("POST /api/threads/{id}/resolve", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		s.result(w, nil, s.svc.ResolveThread(pathID(r), body["resolved"] != "0" && body["resolved"] != "false"))
	})
	// Preview of a comment before it is sent: the same markdown rendering the pages use.
	s.mux.HandleFunc("POST /api/markdown", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "html": string(renderMarkdown(readBody(r)["text"], "", ""))})
	})
	s.mux.HandleFunc("POST /api/findings/{id}/gitlab", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		send := s.svc.PostFinding
		if body["only_open"] == "true" { // «Отправить все»
			send = s.svc.PostOpenFinding
		}
		res, err := send(pathID(r), body["body"], body["draft"] == "1" || body["draft"] == "true")
		if err != nil {
			s.result(w, nil, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "url": res.URL, "on_line": res.OnLine, "draft": res.Draft})
	})

	s.mux.HandleFunc("POST /api/issues", s.apiAddIssue)
	// Local tasks (G2): created and edited here, no GitLab issue behind them.
	s.mux.HandleFunc("POST /api/issues/local", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		pid, _ := strconv.ParseInt(body["project"], 10, 64)
		title, description := body["title"], body["description"]
		if title == "" {
			title, description = app.TaskFromText(body["text"])
		}
		issue, err := s.svc.CreateLocalTask(pid, title, description)
		if err != nil {
			s.result(w, nil, err)
			return
		}
		out := map[string]any{"redirect": issuePath(issue.ID)}
		if truthy(body["important"]) {
			if err := s.svc.SetIssueImportant(issue.ID, true); err != nil {
				s.result(w, nil, err)
				return
			}
			out["important"] = true
		}
		if body["start"] == "1" {
			// The task is there either way: a process that cannot start is told about, not lost with the text.
			if _, err := s.svc.StartWorkflow(issue.ID, app.WorkflowOptions{Agent: body["runner"], SkipTest: body["skip_test"] == "1"}); err != nil {
				out["warning"] = "Задача создана, но процесс не запущен: " + err.Error()
			}
		}
		s.result(w, out, nil)
	})
	s.mux.HandleFunc("POST /api/issues/{id}/edit", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		s.result(w, nil, s.svc.EditLocalTask(pathID(r), body["title"], body["description"]))
	})
	s.mux.HandleFunc("POST /api/issues/{id}/important", func(w http.ResponseWriter, r *http.Request) {
		important := truthy(readBody(r)["important"])
		s.result(w, map[string]any{"important": important}, s.svc.SetIssueImportant(pathID(r), important))
	})
	s.mux.HandleFunc("POST /api/issues/sync", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.svc.SyncIssues()
		s.result(w, map[string]any{"synced": res.Synced, "archived": res.Archived, "pruned": res.Pruned,
			"username": res.Username, "project": res.Project, "seconds": int(res.Duration.Seconds())}, err)
	})
	s.mux.HandleFunc("POST /api/issues/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		issue, err := s.svc.RefreshIssue(pathID(r))
		s.result(w, map[string]any{"issue": issue}, err)
	})
	s.mux.HandleFunc("DELETE /api/issues/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.DeleteIssue(pathID(r)))
	})
	s.mux.HandleFunc("POST /api/issues/{id}/runs", s.apiStartIssueRun)
	s.mux.HandleFunc("POST /api/issues/{id}/workflow", s.apiWorkflow)

	s.mux.HandleFunc("GET /api/runs/{id}", s.apiRun)
	s.mux.HandleFunc("POST /api/runs/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		runID, err := s.svc.Retry(pathID(r))
		if err != nil {
			s.result(w, nil, err)
			return
		}
		s.runStarted(w, runID)
	})
	s.mux.HandleFunc("POST /api/skills/{kind}", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		err := s.svc.SaveSkillSetting(r.PathValue("kind"), body["name"], body["custom"] == "1" || body["custom"] == "true", body["text"])
		s.result(w, map[string]any{}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/answers", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		answers := map[int64]string{}
		for key, value := range body {
			if id, err := strconv.ParseInt(strings.TrimPrefix(key, "answer_"), 10, 64); err == nil && strings.HasPrefix(key, "answer_") {
				answers[id] = value
			}
		}
		s.result(w, map[string]any{}, s.svc.Answer(pathID(r), answers))
	})
	s.mux.HandleFunc("POST /api/runs/{id}/terminal", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		command, err := s.svc.OpenTerminal(pathID(r), body["resume"] == "1")
		s.result(w, map[string]any{"command": command}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": s.svc.Cancel(pathID(r))})
	})
	s.mux.HandleFunc("POST /api/runs/{id}/ask", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		id, err := s.svc.Ask(pathID(r), body["question"])
		s.result(w, map[string]any{"run_id": id}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/commit", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.svc.Commit(pathID(r), readBody(r)["message"])
		s.result(w, map[string]any{"output": out}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/push", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.svc.Push(pathID(r))
		s.result(w, map[string]any{"output": out}, err)
	})
	// «Push и draft MR»: push the branch and create a draft MR with the text the developer confirmed (G4).
	s.mux.HandleFunc("POST /api/runs/{id}/ship", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		url, err := s.svc.PushAndDraftMR(pathID(r), body["title"], body["description"])
		s.result(w, map[string]any{"url": url}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/mr", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		url, err := s.svc.CreateMR(pathID(r), body["title"], body["description"])
		s.result(w, map[string]any{"url": url}, err)
	})
	s.mux.HandleFunc("DELETE /api/runs/{id}/worktree", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.RemoveWorktree(pathID(r)))
	})
	// «Обновить»: rebase the task's worktree on a fresh origin/<base> (aborted on conflicts, the branch unchanged).
	s.mux.HandleFunc("POST /api/issues/{id}/stage", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, nil, s.svc.SetIssueStage(pathID(r), readBody(r)["stage"]))
	})
	s.mux.HandleFunc("POST /api/runs/{id}/workspace/update", func(w http.ResponseWriter, r *http.Request) {
		msg, err := s.svc.UpdateWorkspace(pathID(r))
		s.result(w, map[string]any{"message": msg}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		cmd, err := s.svc.ReleaseBranch(pathID(r))
		s.result(w, map[string]any{"checkout": cmd}, err)
	})
	s.mux.HandleFunc("POST /api/runs/{id}/plan-file", func(w http.ResponseWriter, r *http.Request) {
		path, err := s.svc.ExportPlan(pathID(r))
		s.result(w, map[string]any{"path": path}, err)
	})
	s.mux.HandleFunc("POST /api/approvals/{id}", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		s.result(w, map[string]any{}, s.svc.Decide(pathID(r), body["decision"], body["note"]))
	})
	// Bulk triage: one decision for the picked findings of an MR.
	s.mux.HandleFunc("POST /api/mrs/{id}/findings/status", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		ids := idList(body["ids"])
		s.result(w, map[string]any{"changed": len(ids)}, s.svc.ForMR(pathID(r)).SetFindingsStatus(pathID(r), ids, body["status"]))
	})
	s.mux.HandleFunc("POST /api/findings/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		s.result(w, map[string]any{}, s.svc.SetFindingStatus(pathID(r), readBody(r)["status"]))
	})
}

// ---------------------------------------------------------------------------------- pages

func (s *Server) base(r *http.Request, nav, title string) pageBase {
	projects := s.svc.Projects()
	current := s.currentProject(r)
	var names map[int64]string
	if current == 0 && len(projects) > 1 {
		names = map[int64]string{}
		for _, p := range projects {
			names[p.ID] = p.Name
		}
	}
	pending, _ := s.svc.DB.PendingApprovals()
	waiting := s.waitingRuns()
	termOK, termWhy := s.svc.TerminalAvailable()
	if termOK {
		termWhy = ""
	}
	sync := s.syncBase()
	return pageBase{
		Version:      s.version,
		ProjectRoot:  s.svc.Settings.ProjectRoot,
		Skill:        s.svc.Skill(),
		Runners:      s.svc.RunnerInfos(),
		Username:     s.svc.CurrentUser(),
		Counts:       s.svc.DB.Counts(),
		Pending:      pending,
		Waiting:      waiting,
		WaitingHref:  s.waitingHref(waiting),
		Labels:       s.svc.Settings.HighlightLabels,
		Terminal:     termOK,
		TerminalWhy:  termWhy,
		Nav:          nav,
		Title:        title,
		Started:      s.started,
		AutoRefresh:  autoRefreshNav[nav],
		DataVersion:  s.svc.DataVersion(0),
		Queue:        s.svc.Queue(),
		AutoSyncSec:  sync.AutoSyncSec,
		SyncError:    sync.SyncError,
		SyncedAt:     sync.SyncedAt,
		SyncedOK:     sync.SyncedOK,
		Offline:      sync.Offline,
		GitOffline:   sync.GitOffline,
		Projects:     projects,
		Project:      current,
		ProjectNames: names,
	}
}

// autoRefreshNav lists the sections whose pages refresh themselves when GitLab data or run states change. Run pages
// poll their own run instead.
var autoRefreshNav = map[string]bool{"overview": true, "mrs": true, "issues": true, "history": true, "ci": true}

// syncBase is the part of pageBase the header's sync chip is drawn from.
func (s *Server) syncBase() pageBase {
	clock := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("15:04:05")
	}
	at, syncErr := s.svc.AutoSyncState()
	return pageBase{
		AutoSyncSec: s.svc.Settings.AutoSyncSec,
		SyncError:   syncErr,
		SyncedAt:    clock(at),
		SyncedOK:    clock(s.svc.LastGoodSync()),
		Offline:     s.svc.GitLabOffline(),
		GitOffline:  s.svc.GitOffline(),
	}
}

// syncChip is the header's sync chip as HTML: open pages redraw it from /api/version, so an error that is over
// does not stay on a page that had no reason to reload.
func (s *Server) syncChip() string {
	var buf bytes.Buffer
	if err := s.pages["index"].ExecuteTemplate(&buf, "sync-chip", s.syncBase()); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func (s *Server) render(w http.ResponseWriter, page string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

// fragment renders a named template of a page as a piece of HTML (loaded into an open page by its script).
func (s *Server) fragment(w http.ResponseWriter, page, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[page].ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

// fragmentError answers a fragment request with a readable message.
func (s *Server) fragmentError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	status, text := 500, "не удалось загрузить"
	var ue *app.UserError
	if errors.As(err, &ue) {
		status = 400
	}
	if err != nil {
		text = err.Error()
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<p class="muted">` + template.HTMLEscapeString(text) + `</p>`))
}

// index lists the MRs that still concern the developer (open, not approved by me, I have a role or added by hand).
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	mrs, err := s.svc.DB.ListMRs()
	mrs = inProject(mrs, s.currentProject(r), func(m db.MRListItem) int64 { return m.ProjectID })
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	relevant, archived := splitMRs(mrs)
	// Seen MRs sink to the end, keeping the GitLab-activity order within each group.
	sort.SliceStable(relevant, func(i, j int) bool { return !relevant[i].Seen() && relevant[j].Seen() })
	s.render(w, "index", map[string]any{"Base": s.base(r, "mrs", "Merge requests"), "MRs": relevant, "Archived": len(archived)})
}

// history lists MRs that no longer concern the developer (approved, merged, closed, role removed) but were
// worked on: every review action is still available there.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	mrs, err := s.svc.DB.ListMRs()
	mrs = inProject(mrs, s.currentProject(r), func(m db.MRListItem) int64 { return m.ProjectID })
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	_, archived := splitMRs(mrs)
	s.render(w, "history", map[string]any{"Base": s.base(r, "history", "История"), "MRs": archived})
}

func splitMRs(mrs []db.MRListItem) (relevant, archived []db.MRListItem) {
	for _, mr := range mrs {
		if mr.Relevant() {
			relevant = append(relevant, mr)
		} else {
			archived = append(archived, mr)
		}
	}
	return relevant, archived
}

// Readable URLs.
func runSlug(kind string) string {
	switch kind {
	case db.KindReviewFull:
		return "review"
	case db.KindReviewQuick:
		return "quick-review"
	case db.KindReviewVerify:
		return "verify"
	case db.KindFixComments:
		return "fix-comments"
	case db.KindPlan:
		return "task-plan"
	case db.KindImplement:
		return "task-implement"
	case db.KindVerifyFinding:
		return "verify-finding"
	case db.KindThreadCheck:
		return "thread-check"
	case db.KindStandTest:
		return "stand-test"
	case db.KindCIAnalyze:
		return "ci-analyze"
	case db.KindCIFix:
		return "ci-fix"
	case db.KindFixFindings:
		return "fix-findings"
	case db.KindAsk:
		return "ask"
	}
	return "run"
}

var runSlugs = map[string]bool{"review": true, "quick-review": true, "verify": true, "verify-finding": true, "thread-check": true, "stand-test": true, "ci-analyze": true, "ci-fix": true, "fix-findings": true, "fix-comments": true, "ask": true, "task-plan": true, "task-implement": true, "run": true}

func runPath(kind string, id any) string { return fmt.Sprintf("/-/%s/%v", runSlug(kind), id) }
func mrPath(id any) string               { return fmt.Sprintf("/-/mr/%v", id) }
func issuePath(id any) string            { return fmt.Sprintf("/-/issue/%v", id) }

func fragment(r *http.Request) string {
	if r.URL.Fragment != "" {
		return "#" + r.URL.Fragment
	}
	return ""
}

// inboxItem is one line of the overview's "Нужно от меня" block: a state, a text and exactly one action.
type inboxItem struct {
	Tone    string // warning | danger | neutral | info | success
	Glyph   string
	Title   string
	Detail  string
	Href    string // primary action as a link, or
	Action  string // primary action label
	Onclick string // primary action as JS (startRun / post)
}

// overview is the home page: what needs the developer, which agents are working, how my MRs are doing.
func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	mrs, _ := s.svc.DB.ListMRs()
	mrs = inProject(mrs, s.currentProject(r), func(m db.MRListItem) int64 { return m.ProjectID })
	issues, _ := s.svc.DB.ListIssues()
	issues = inProject(issues, s.currentProject(r), func(i db.IssueListItem) int64 { return i.ProjectID })
	issues = openIssues(issues)
	runs, _ := s.svc.DB.ListRuns(300)
	runs = inProject(runs, s.currentProject(r), func(x db.RunListItem) int64 { return x.ProjectID })
	username := s.svc.CurrentUser()
	var inbox []inboxItem
	var active []db.RunListItem
	for _, run := range runs {
		if !run.Active() {
			continue
		}
		active = append(active, run)
		if run.Status == db.StatusWaiting {
			inbox = append(inbox, inboxItem{Tone: "warning", Glyph: "⚠", Title: runObjectLabel(run) + " · агенту нужен ваш ответ",
				Detail: strings.TrimPrefix(run.Progress, "Нужен ваш ответ: "), Href: answerPath(run.Kind, run.ID, run.IssueID), Action: "Ответить"})
		}
	}
	draftOpen := map[string]bool{} // MRs that still wait for the developer to take the draft mark off
	for _, mr := range mrs {
		draftOpen[mr.WebURL] = mr.Draft && !mr.Closed()
	}
	mine := struct{ Total, PipelineFailed, Unresolved, Approved, Stale, NeverReviewed int }{}
	for _, mr := range mrs {
		if !mr.Relevant() {
			continue
		}
		isMine := username != "" && mr.Author == username
		st := aiState(mr)
		if isMine {
			mine.Total++
			if mr.PipelineStatus == "failed" {
				mine.PipelineFailed++
				inbox = append(inbox, inboxItem{Tone: "danger", Glyph: "✕", Title: fmt.Sprintf("!%d · Pipeline failed", mr.IID), Detail: mr.Title,
					Href: "/ci", Action: "Разобрать ошибки"})
			}
			if mr.Unresolved > 0 {
				mine.Unresolved++
			}
			if mr.ApprovalsRequired > 0 && mr.ApprovalsGiven >= mr.ApprovalsRequired {
				mine.Approved++
			}
		}
		switch st {
		case "stale":
			mine.Stale++
			inbox = append(inbox, inboxItem{Tone: "warning", Glyph: "⚠", Title: fmt.Sprintf("!%d · есть новые коммиты после ревью", mr.IID), Detail: mr.Title,
				Action: "Перепроверить только новое", Onclick: fmt.Sprintf("startRun('/api/mrs/%d/runs', 'verify', this)", mr.ID)})
		case "failed":
			inbox = append(inbox, inboxItem{Tone: "danger", Glyph: "✕", Title: fmt.Sprintf("!%d · ревью не удалось", mr.IID), Detail: mr.Title,
				Action: "Повторить", Onclick: fmt.Sprintf("post('/api/runs/%d/retry', {}, this).then(r => r && reload())", mr.Last.ID)})
		case "never":
			if !isMine {
				mine.NeverReviewed++
				inbox = append(inbox, inboxItem{Tone: "neutral", Glyph: "○", Title: fmt.Sprintf("!%d · ещё не проверен", mr.IID), Detail: mr.Title + " · " + mr.Author,
					Action: "Запустить ревью", Onclick: fmt.Sprintf("startRun('/api/mrs/%d/runs', 'full', this)", mr.ID)})
			}
		}
	}
	flows := s.svc.WorkflowBadges()
	for _, issue := range issues {
		if flow, ok := flows[issue.ID]; ok && flow.State != db.WorkflowCancelled {
			switch {
			case flow.State == db.WorkflowBlocked:
				inbox = append(inbox, inboxItem{Tone: "warning", Glyph: "⚠", Title: fmt.Sprintf("#%d · нужно решение · %s", issue.IID, flow.Label), Detail: issue.Title + " · " + flow.Note, Href: issuePath(issue.ID) + "#process", Action: "Решить"})
			case flow.State == db.WorkflowDone && flow.MRURL != "" && draftOpen[flow.MRURL]:
				inbox = append(inbox, inboxItem{Tone: "success", Glyph: "✓", Title: fmt.Sprintf("#%d · draft MR готов", issue.IID), Detail: issue.Title, Href: flow.MRURL, Action: "Открыть MR"})
			case flow.State == db.WorkflowDone && flow.MRURL == "" && issue.Stage == "implemented" && flow.MRNote != "":
				inbox = append(inbox, inboxItem{Tone: "success", Glyph: "✓", Title: fmt.Sprintf("#%d · готово, без MR", issue.IID), Detail: issue.Title + " · " + flow.MRNote, Href: issuePath(issue.ID), Action: "Открыть итог"})
			}
			continue
		}
		if issue.Last != nil && issue.Last.Status == db.StatusDone && issue.Last.Kind == db.KindImplement {
			inbox = append(inbox, inboxItem{Tone: "success", Glyph: "✓", Title: fmt.Sprintf("#%d · готово к MR", issue.IID), Detail: issue.Title,
				Href: runPath(issue.Last.Kind, issue.Last.ID), Action: "Подготовить MR"})
		}
		if issue.Last != nil && issue.Last.Status == db.StatusFailed {
			inbox = append(inbox, inboxItem{Tone: "danger", Glyph: "✕", Title: fmt.Sprintf("#%d · %s не удалось", issue.IID, strings.ToLower(kindLabel(issue.Last.Kind))), Detail: issue.Title,
				Action: "Повторить", Onclick: fmt.Sprintf("post('/api/runs/%d/retry', {}, this).then(r => r && reload())", issue.Last.ID)})
		}
	}
	sort.SliceStable(inbox, func(i, j int) bool { return inboxRank(inbox[i]) < inboxRank(inbox[j]) })
	relevant, _ := splitMRs(mrs)
	s.render(w, "overview", map[string]any{
		"Base": s.base(r, "overview", "Обзор"), "Inbox": inbox, "Active": active, "Mine": mine,
		"MRCount": len(relevant), "IssueCount": len(issues),
	})
}

func inboxRank(item inboxItem) int {
	switch {
	case strings.Contains(item.Title, "нужен ваш ответ"), strings.Contains(item.Title, "нужно решение"):
		return 0
	case strings.Contains(item.Title, "Pipeline failed"):
		return 1
	case strings.Contains(item.Title, "новые коммиты"):
		return 2
	case item.Tone == "danger":
		return 3
	case item.Tone == "success":
		return 4
	}
	return 5
}

// runObjectLabel names the MR or issue a run belongs to.
func runObjectLabel(run db.RunListItem) string {
	switch {
	case run.MRIID != 0:
		return fmt.Sprintf("!%d %s", run.MRIID, run.MRTitle)
	case run.IssueIID != 0:
		return fmt.Sprintf("#%d %s", run.IssueIID, run.IssueTitle)
	}
	return fmt.Sprintf("сессия #%d", run.ID)
}

func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	runs, err := s.svc.DB.ListRuns(300)
	runs = inProject(runs, s.currentProject(r), func(x db.RunListItem) int64 { return x.ProjectID })
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Runs sharing an agent session form one conversation chain (Phase C): shown in the row, oldest first.
	chains := map[string][]db.RunListItem{}
	for _, run := range runs {
		if run.SessionID != "" {
			chains[run.SessionID] = append([]db.RunListItem{run}, chains[run.SessionID]...)
		}
	}
	var active, finished []runRow
	for _, run := range runs {
		row := runRow{RunListItem: run}
		if chain := chains[run.SessionID]; len(chain) > 1 {
			row.Chain = chain
		}
		if run.Active() {
			active = append(active, row)
		} else {
			finished = append(finished, row)
		}
	}
	s.render(w, "runs", map[string]any{"Base": s.base(r, "runs", "Сессии"), "Active": active, "Finished": finished})
}

// idList parses "1,2,3" into ids (blanks and junk ignored).
func idList(csv string) []int64 {
	var out []int64
	for _, part := range strings.Split(csv, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// fixResult is one selected finding with the agent's verdict on it (run page of «Исправить выбранные»).
type fixResult struct {
	Finding *db.Finding
	Status  string
	Note    string
}

// latestCIAnalysis is the newest finished CI analysis of the given head ("" = any head), or nil.
func latestCIAnalysis(runs []db.RunSummary, head string) *db.RunSummary {
	for i := range runs {
		if runs[i].Kind == db.KindCIAnalyze && runs[i].Status == db.StatusDone && (head == "" || runs[i].HeadSHA == head) {
			return &runs[i]
		}
	}
	return nil
}

// ciRow is one MR with a failed head pipeline on the CI screen.
type ciRow struct {
	db.MRListItem
	Jobs      []prompts.FailedJob
	Analysis  *db.RunSummary // latest finished CI analysis of this head pipeline
	IsMine    bool           // I am the author ("мой" badge)
	CanFix    bool           // author or assignee: may let an agent fix the CI in the branch
	JobsKnown bool
}

// ci lists the MRs whose head pipeline failed, with their failed jobs and the latest analysis.
func (s *Server) ci(w http.ResponseWriter, r *http.Request) {
	mrs, err := s.svc.DB.ListMRs()
	mrs = inProject(mrs, s.currentProject(r), func(m db.MRListItem) int64 { return m.ProjectID })
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	username := s.svc.CurrentUser()
	var rows []ciRow
	for _, item := range mrs {
		if !item.Relevant() || item.PipelineStatus != "failed" {
			continue
		}
		mr := item.MergeRequest
		row := ciRow{MRListItem: item, IsMine: username != "" && item.Author == username, CanFix: item.CanFix(username)}
		row.Jobs = s.svc.FailedJobsFor(&mr)
		row.JobsKnown = row.Jobs != nil
		if runs, _ := s.svc.DB.ListRunsForMR(item.ID); len(runs) > 0 {
			for i := range runs {
				if runs[i].Kind == db.KindCIAnalyze && runs[i].Status == db.StatusDone && runs[i].HeadSHA == item.HeadSHA {
					row.Analysis = &runs[i]
					break
				}
			}
		}
		rows = append(rows, row)
	}
	s.render(w, "ci", map[string]any{"Base": s.base(r, "ci", "CI"), "Rows": rows})
}

// changesIf returns what changed since the reviewed SHA when the review is stale (nil otherwise).
func changesIf(stale bool, svc *app.Service, mr *db.MergeRequest, latest *db.Run) *gitlab.Changes {
	if !stale || latest == nil {
		return nil
	}
	return svc.Changes(mr, latest.HeadSHA)
}

// checkLabel is the human label of a finding check outcome.
func checkLabel(status string) string {
	switch status {
	case "confirmed":
		return "подтверждено агентом"
	case "false_positive":
		return "ложное срабатывание"
	case "obsolete":
		return "неактуально"
	case "unclear":
		return "недостаточно данных"
	case "fixed":
		return "исправлено агентом"
	case "not_confirmed":
		return "не подтверждено при исправлении"
	}
	return status
}

// runRow is a run of the sessions list with the other runs of the same agent session.
type runRow struct {
	db.RunListItem
	Chain []db.RunListItem
}

func (s *Server) workspaces(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.Workspaces()
	reviews := 0
	for _, item := range items {
		if item.Review {
			reviews++
		}
	}
	data := map[string]any{"Base": s.base(r, "workspaces", "Workspaces"), "Workspaces": items, "Reviews": reviews, "ReviewTTL": s.svc.Settings.ReviewWorktreeTTLMin}
	if err != nil {
		data["Error"] = err.Error()
	}
	s.render(w, "workspaces", data)
}

func (s *Server) issues(w http.ResponseWriter, r *http.Request) {
	issues, err := s.svc.DB.ListIssues()
	issues = inProject(issues, s.currentProject(r), func(i db.IssueListItem) int64 { return i.ProjectID })
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, "issues", map[string]any{"Base": s.base(r, "issues", "Задачи"), "Issues": openIssues(issues), "Flows": s.svc.WorkflowBadges(), "HasStand": s.svc.HasStand()})
}

// apiWorkflow is every action of the developer on the process of a task.
func (s *Server) apiWorkflow(w http.ResponseWriter, r *http.Request) {
	body, id := readBody(r), pathID(r)
	var err error
	switch body["action"] {
	case "start":
		planID, _ := strconv.ParseInt(body["plan_run"], 10, 64)
		_, err = s.svc.StartWorkflow(id, app.WorkflowOptions{Agent: body["runner"], Notes: body["notes"], Branch: body["branch"], SkipTest: body["skip_test"] == "1", PlanRunID: planID})
	case "pause":
		err = s.svc.PauseWorkflow(id)
	case "resume":
		err = s.svc.ResumeWorkflow(id)
	case "cancel":
		err = s.svc.CancelWorkflow(id)
	case "restart":
		err = s.svc.RestartStage(id, body["stage"])
	case "rework":
		err = s.svc.ReworkTask(id, body["text"])
	case "context":
		err = s.svc.AddContext(id, body["text"], body["from"])
	case "plan":
		err = s.svc.SavePlan(id, body["text"])
	case "skip_test":
		err = s.svc.SkipTest(id)
	case "skip_mr":
		err = s.svc.FinishWithoutMR(id)
	case "sync":
		err = s.svc.Actualize(id)
	case "skip_sync":
		err = s.svc.SkipSync(id)
	default:
		writeJSON(w, 400, map[string]any{"error": "action must be start, pause, resume, cancel, restart, rework, context, plan, skip_test, skip_mr, sync or skip_sync"})
		return
	}
	s.result(w, map[string]any{"redirect": issuePath(id)}, err)
}

func checkType(t string) string {
	switch t {
	case "main":
		return "основной сценарий"
	case "edge":
		return "пограничный случай"
	case "negative":
		return "негативный сценарий"
	case "integration":
		return "интеграция"
	case "smoke":
		return "смежный функционал"
	case "regression":
		return "регрессия"
	}
	return t
}

// openIssues is the task list: an issue closed in GitLab is kept in the database for its run history but is no
// longer work to do, so it leaves the list — unless an agent is still working on it.
func openIssues(issues []db.IssueListItem) []db.IssueListItem {
	out := make([]db.IssueListItem, 0, len(issues))
	for _, issue := range issues {
		if !issue.Closed() || issue.Last.Active() {
			out = append(out, issue)
		}
	}
	return out
}

func (s *Server) mrPage(w http.ResponseWriter, r *http.Request) {
	mr, _ := s.svc.DB.GetMR(pathID(r))
	if mr == nil {
		http.NotFound(w, r)
		return
	}
	svc := s.svc.ForMR(mr.ID) // skills, worktrees and review directories of the object's project
	runs, _ := svc.DB.ListRunsForMR(mr.ID)
	latest, _ := svc.DB.LatestDoneReview(mr.ID)
	var findings []db.Finding
	if latest != nil {
		findings, _ = svc.DB.ListFindings(latest.ID)
	}
	active, _ := svc.DB.ActiveRunForMR(mr.ID)
	username := svc.CurrentUser()
	stale := latest != nil && latest.HeadSHA != "" && latest.HeadSHA != mr.HeadSHA
	var lastRun *db.RunSummary
	if len(runs) > 0 {
		lastRun = &runs[0]
	}
	state := "never"
	switch {
	case active != nil:
		state = active.Status
	case lastRun != nil && lastRun.Status == db.StatusFailed && lastRun.IsReview():
		state = "failed"
	case latest != nil && stale:
		state = "stale"
	case latest != nil:
		state = "current"
	}
	var major, minor, info int64
	for _, f := range findings {
		if f.Status != "open" {
			continue
		}
		switch f.Severity {
		case "CRITICAL", "HIGH":
			major++
		case "MEDIUM":
			minor++
		default:
			info++
		}
	}
	sha := mr.HeadSHA
	if latest != nil && latest.HeadSHA != "" {
		sha = latest.HeadSHA
	}
	base := s.base(r, "mrs", fmt.Sprintf("!%d %s", mr.IID, mr.Title))
	base.DataScope, base.DataScopeID, base.DataVersion = "mr", mr.ID, svc.DataVersion(mr.ID)
	var queuePos int64 = -1
	if active != nil && active.Status == db.StatusQueued {
		queuePos = svc.DB.QueuePosition(active.ID)
	}
	details := svc.DB.MRDetailsOf(mr.ID)
	tasks := svc.IssuesOfMR(mr)
	readiness, readinessTone := app.MergeReadiness(details)
	s.render(w, "mr", map[string]any{
		"Tasks": tasks, "Details": details, "Readiness": readiness, "ReadinessTone": readinessTone, "Me": username,
		"Base": base, "MR": mr, "QueuePos": queuePos, "Runs": runs, "Latest": latest,
		"Sessions":   svc.Resumable(runs, svc.ReviewDirs(mr)...),
		"Changes":    changesIf(stale, s.svc, mr, latest),
		"StandSkill": svc.StandSkill(), "StandTestSkill": svc.SkillFor(db.KindStandTest), "Stand": app.LatestStandFor(runs, mr.SourceBranch),
		"FailedJobs": svc.FailedJobsFor(mr), "CIAnalysis": latestCIAnalysis(runs, mr.HeadSHA),
		"Findings": findings, "Threads": svc.ThreadsOf(mr), "Active": active, "LastRun": lastRun,
		"Stale": stale, "State": state, "OpenMajor": major, "OpenMinor": minor, "OpenInfo": info,
		"IsMine": username != "" && mr.Author == username,
		"CanFix": mr.CanFix(username),
		// Findings can be picked for a bulk decision in any open MR; fixing the picked ones needs the right to
		// change the branch and no run in progress.
		"Pickable":  mr.State != "merged" && mr.State != "closed",
		"CanFixNow": mr.CanFix(username) && active == nil && mr.State != "merged" && mr.State != "closed",
		"Closed":    mr.State == "merged" || mr.State == "closed",
		"Blob":      blobBase(mr.WebURL), "SHA": sha,
	})
}

func (s *Server) issuePage(w http.ResponseWriter, r *http.Request) {
	issue, _ := s.svc.DB.GetIssue(pathID(r))
	if issue == nil {
		http.NotFound(w, r)
		return
	}
	svc := s.svc.ForIssue(issue.ID) // skills, worktrees and review directories of the object's project
	runs, _ := svc.DB.ListRunsForIssue(issue.ID)
	active, _ := svc.DB.ActiveRunForIssue(issue.ID)
	var plan, impl, failed *db.RunSummary
	for i := range runs {
		r := &runs[i]
		switch {
		case r.Status == db.StatusDone && r.Kind == db.KindPlan && plan == nil:
			plan = r
		case r.Status == db.StatusDone && r.IsImplementation() && impl == nil:
			impl = r
		case r.Status == db.StatusFailed && failed == nil && i == 0:
			failed = r
		}
	}
	linkedMRs, comments := svc.DB.IssueLinks(issue.ID)
	var openMR *db.LinkedMR // the MR under review, for «Открыть MR»
	for i := range linkedMRs {
		if linkedMRs[i].State == "opened" && openMR == nil {
			openMR = &linkedMRs[i]
		}
	}
	state := "new"
	switch {
	case active != nil && active.Kind == db.KindPlan:
		state = "researching"
	case active != nil:
		state = "implementing"
	case failed != nil:
		state = "failed"
	case impl != nil:
		state = "ready"
	case plan != nil:
		state = "planned"
	}
	flow := svc.WorkflowView(issue.ID)
	var push *app.PushPreview
	if flow != nil && flow.Status == db.WorkflowDone && flow.ImplementRun != nil {
		if push, _ = svc.PushPreviewFor(flow.ImplementRun.ID); push != nil && !push.Ready && push.HasUpstream {
			push = nil // everything is on origin already
		}
	}
	var waits []attention // every agent of the task that waits is answered here, no need to open its session
	for _, run := range runs {
		if run.Status == db.StatusWaiting {
			waits = append(waits, attentionOf(svc, run.ID)...)
		}
	}
	var timeline any
	if active != nil {
		timeline = svc.DB.TimelineFor(active.ID)
	}
	s.render(w, "issue", map[string]any{
		"Attention": waits, "Timeline": timeline, "SHA": "",
		"Flow": flow, "FlowRuns": flow != nil && flow.Status == db.WorkflowRunning, "Push": push, "Blob": blobBase(projectURL(svc, issue)), "WebURL": projectURL(svc, issue),
		"Base": s.base(r, "issues", fmt.Sprintf("#%d %s", issue.IID, issue.Title)), "Issue": issue, "Runs": runs, "Active": active,
		"Plan": plan, "Impl": impl, "Failed": failed, "State": state, "LooksLikeBug": issue.LooksLikeBug(), "PlanIsBug": plan != nil && plan.Mode == "bug",
		// Every stage works in the task's worktree (T19), so both pickers offer the sessions of that worktree.
		"PlanSessions": svc.Resumable(runs, svc.Worktrees.Path(svc.IssueBranch(issue))), "ImplSessions": svc.Resumable(runs, svc.Worktrees.Path(svc.IssueBranch(issue))),
		"Stages": db.IssueStages, "LinkedMRs": linkedMRs, "Comments": comments, "OpenMR": openMR,
		"DefaultBranch": svc.IssueBranch(issue), "BaseBranch": svc.Settings.BaseBranch, "Workspaces": svc.IssueWorkspaces(runs),
		"StandSkill": svc.StandSkill(), "StandTestSkill": svc.SkillFor(db.KindStandTest), "Stand": standFor(runs, impl),
	})
}

// standFor is the newest stand run on the branch of the implementation run (nil without one).
func standFor(runs []db.RunSummary, impl *db.RunSummary) *db.RunSummary {
	if impl == nil {
		return nil
	}
	return app.LatestStandFor(runs, impl.Branch)
}

type planResult struct {
	Summary   string `json:"summary"`
	Steps     []string
	Files     []struct{ Path, Change string }
	Risks     []string
	Questions []string
	Estimate  string
}

func (s *Server) runPage(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "" && !runSlugs[action] {
		http.NotFound(w, r)
		return
	}
	run, _ := s.svc.DB.GetRun(pathID(r))
	if run == nil {
		http.NotFound(w, r)
		return
	}
	svc := s.svc.ForRun(run.ID) // skills, worktrees and review directories of the object's project
	data := map[string]any{"Base": s.base(r, "runs", fmt.Sprintf("Run #%d", run.ID)), "Run": run, "Blob": "", "WebURL": "", "SHA": run.HeadSHA,
		"MR": (*db.MergeRequest)(nil)} // typed: a review of a task branch has findings and no MR
	if run.MRID != nil {
		mr, _ := svc.DB.GetMR(*run.MRID)
		data["MR"] = mr
		if mr != nil {
			data["Blob"], data["WebURL"] = blobBase(mr.WebURL), mr.WebURL
			data["Tasks"] = taskRefs(svc, svc.IssuesOfMR(mr)...)
		}
	}
	if run.IssueID != nil {
		issue, _ := svc.DB.GetIssue(*run.IssueID)
		data["Issue"] = issue
		if issue != nil {
			data["WebURL"] = projectURL(svc, issue)
			data["Blob"] = blobBase(projectURL(svc, issue))
			data["Tasks"] = taskRefs(svc, *issue)
		}
	}
	if chain, _ := svc.DB.ListRunsBySession(run.SessionID); len(chain) > 1 {
		data["Chain"] = chain
		if chain[0].ID != run.ID {
			data["ContinuedFrom"] = chain[0]
		}
	}
	if run.ContinueRunID != nil {
		if prev, _ := svc.DB.GetRun(*run.ContinueRunID); prev != nil {
			data["ContinueFrom"] = prev
		}
	}
	if run.IsReview() {
		data["Findings"], _ = svc.DB.ListFindings(run.ID)
		data["Discussions"], _ = svc.DB.ListDiscussions(run.ID)
	}
	if run.Kind == db.KindFixFindings && run.ResultJSON != "" {
		var report struct {
			Results []struct {
				FindingID int64  `json:"finding_id"`
				Status    string `json:"status"`
				Note      string `json:"note"`
			} `json:"results"`
		}
		_ = json.Unmarshal([]byte(run.ResultJSON), &report)
		var results []fixResult
		for _, r := range report.Results {
			f, _ := svc.DB.GetFinding(r.FindingID)
			results = append(results, fixResult{Finding: f, Status: r.Status, Note: r.Note})
		}
		data["FixResults"] = results
	}
	if run.Kind == db.KindThreadCheck {
		if threads := run.SelectionOf().Threads; len(threads) > 0 {
			if thread, _ := svc.DB.GetMRDiscussion(threads[0]); thread != nil {
				data["Thread"] = thread
			}
		}
		if run.ResultJSON != "" {
			var check map[string]any
			_ = json.Unmarshal([]byte(run.ResultJSON), &check)
			data["ThreadCheck"] = check
		}
	}
	if run.Kind == db.KindCIAnalyze && run.ResultJSON != "" {
		var analysis map[string]any
		_ = json.Unmarshal([]byte(run.ResultJSON), &analysis)
		data["CIAnalysis"] = analysis
	}
	if run.Kind == db.KindVerifyFinding && run.FindingID != nil {
		if finding, _ := svc.DB.GetFinding(*run.FindingID); finding != nil {
			data["Finding"] = finding
			if origin, _ := svc.DB.GetRun(finding.RunID); origin != nil {
				data["FindingRun"] = origin
			}
		}
		if run.ResultJSON != "" {
			var check map[string]any
			_ = json.Unmarshal([]byte(run.ResultJSON), &check)
			data["Check"] = check
		}
	}
	if run.Kind == db.KindPlan && run.ResultJSON != "" {
		var plan map[string]any
		_ = json.Unmarshal([]byte(run.ResultJSON), &plan)
		if run.Mode == "bug" {
			data["Bug"] = plan
		} else {
			data["Plan"] = plan
		}
	}
	if run.IsEdit() {
		if run.ResultJSON != "" {
			var report map[string]any
			_ = json.Unmarshal([]byte(run.ResultJSON), &report)
			data["Report"] = report
			if run.Kind == db.KindStandTest {
				rep := app.TestReportOf(run)
				data["TestReport"] = &rep
			}
		}
		if !run.Active() {
			data["Worktree"] = svc.Worktree(run)
			if run.Kind == db.KindImplement && run.IssueID != nil {
				issue, _ := svc.DB.GetIssue(*run.IssueID)
				data["MRDraft"] = svc.MRDraftFor(run, issue)
				if run.Kind == db.KindImplement {
					data["Push"], _ = svc.PushPreviewFor(run.ID)
				}
				runs, _ := svc.DB.ListRunsForIssue(*run.IssueID)
				data["StandSkill"], data["StandTestSkill"] = svc.StandSkill(), svc.SkillFor(db.KindStandTest)
				data["Stand"] = app.LatestStandFor(runs, run.Branch)
			}
		}
	}
	timeline := svc.DB.TimelineFor(run.ID)
	if !run.Active() {
		// A finished run has no "current" step: its last tool call (often the raw result JSON) is not news.
		for i := range timeline {
			timeline[i].Current = false
		}
	}
	data["Timeline"] = timeline
	data["Warnings"] = svc.DB.RunWarnings(run.ID)
	data["Messages"], _ = svc.DB.ListMessages(run.ID)
	data["AskActive"], _ = svc.DB.ActiveAsk(run.ID)
	data["LogTail"] = tail(run.LogPath, 12000)
	data["Approvals"], _ = svc.DB.ListApprovals(run.ID)
	if run.Status == db.StatusWaiting {
		data["Attention"] = attentionOf(svc, run.ID)
	}
	if all, _ := svc.DB.ListQuestions(run.ID); len(all) > 0 {
		var answered []db.Question
		for _, q := range all {
			if q.Answered() {
				answered = append(answered, q)
			}
		}
		data["AnsweredQuestions"] = answered
	}
	if run.DenialsJSON != "" {
		var denials []map[string]any
		_ = json.Unmarshal([]byte(run.DenialsJSON), &denials)
		data["Denials"] = denials
	}
	data["PlansDir"] = svc.PlansDir()
	s.render(w, "run", data)
}

func (s *Server) runLog(w http.ResponseWriter, r *http.Request) {
	run, _ := s.svc.DB.GetRun(pathID(r))
	if run == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if run.LogPath == "" {
		fmt.Fprint(w, "(no log yet)")
		return
	}
	data, err := os.ReadFile(run.LogPath)
	if err != nil {
		fmt.Fprint(w, "(no log yet)")
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) doctorPage(w http.ResponseWriter, r *http.Request) {
	rep := doctor.Run(s.svc.Settings, s.version, s.svc.GitLab, s.runners)
	s.render(w, "doctor", map[string]any{"Base": s.base(r, "doctor", "Doctor"), "Report": rep, "Skills": s.svc.SkillMap(),
		"SkillSettings": s.svc.SkillSettings(), "Candidates": s.svc.SkillCandidates(),
		"Telegram": s.svc.TelegramEnabled(), "NoTitles": s.svc.Settings.TelegramNoTitles, "DashboardURL": s.svc.DashboardURL()})
}

// ---------------------------------------------------------------------------------- api

func (s *Server) apiAddMR(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	mr, err := s.svc.AddMR(firstNonEmpty(body["url"], body["reference"]))
	if err != nil {
		s.result(w, nil, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "mr": mr, "redirect": mrPath(mr.ID)})
}

func (s *Server) apiAddIssue(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	issue, err := s.svc.AddIssue(firstNonEmpty(body["url"], body["reference"]))
	if err != nil {
		s.result(w, nil, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "issue": issue, "redirect": issuePath(issue.ID)})
}

// runStarted is the JSON answer for a newly started run.
func (s *Server) runStarted(w http.ResponseWriter, runID int64) {
	kind := ""
	if run, _ := s.svc.DB.GetRun(runID); run != nil {
		kind = run.Kind
	}
	writeJSON(w, 200, map[string]any{"ok": true, "run_id": runID, "redirect": runPath(kind, runID)})
}

func (s *Server) apiStartMRRun(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	id := pathID(r)
	var runID int64
	var err error
	cont, _ := strconv.ParseInt(body["continue_run"], 10, 64) // agent session to continue; 0 = new chat
	// The MR page sends its «на что обратить внимание» with every review start: it is stored on the MR first,
	// so this run and the following ones (also started from the list) take it.
	if focus, ok := body["focus"]; ok && (body["kind"] == "quick" || body["kind"] == "full" || body["kind"] == "verify" || body["kind"] == "") {
		if err := s.svc.SetReviewFocus(id, focus); err != nil {
			s.result(w, nil, err)
			return
		}
	}
	switch body["kind"] {
	case "quick":
		runID, err = s.svc.StartReview(id, db.KindReviewQuick, body["runner"], cont)
	case "full", "":
		runID, err = s.svc.StartReview(id, db.KindReviewFull, body["runner"], cont)
	case "verify":
		runID, err = s.svc.StartReview(id, db.KindReviewVerify, body["runner"], cont)
	case "fix":
		runID, err = s.svc.StartFixComments(id, body["runner"], body["notes"], cont)
	case "verify_finding":
		findingID, _ := strconv.ParseInt(body["finding"], 10, 64)
		runID, err = s.svc.StartVerifyFinding(id, findingID, body["runner"], cont)
	case "thread_check":
		threadID, _ := strconv.ParseInt(body["thread"], 10, 64)
		runID, err = s.svc.StartThreadCheck(id, threadID, body["runner"], body["notes"], cont)
	case "stand":
		runID, err = s.svc.StartStandTest(id, body["runner"], body["notes"], cont)
	case "ci_analyze":
		runID, err = s.svc.StartCIAnalyze(id, body["runner"], cont)
	case "ci_fix":
		analysisID, _ := strconv.ParseInt(body["analysis_run"], 10, 64)
		runID, err = s.svc.StartCIFix(id, body["runner"], analysisID, cont)
	case "fix_findings":
		runID, err = s.svc.StartFixFindings(id, body["runner"], body["notes"], db.Selection{Findings: idList(body["findings"]), Discussions: idList(body["discussions"]), Threads: idList(body["threads"])}, cont)
	default:
		writeJSON(w, 400, map[string]any{"error": "kind must be quick, full, verify, verify_finding, thread_check, fix_findings, stand, ci_analyze, ci_fix or fix"})
		return
	}
	if err != nil {
		s.result(w, nil, err)
		return
	}
	s.runStarted(w, runID)
}

func (s *Server) apiStartIssueRun(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	id := pathID(r)
	var runID int64
	var err error
	cont, _ := strconv.ParseInt(body["continue_run"], 10, 64) // agent session to continue; 0 = new chat
	switch body["kind"] {
	case "plan", "":
		runID, err = s.svc.StartPlan(id, body["runner"], body["notes"], cont, body["mode"])
	case "implement":
		notes := body["notes"]
		if planID, perr := strconv.ParseInt(body["plan_run"], 10, 64); perr == nil && planID > 0 {
			if plan, _ := s.svc.DB.GetRun(planID); plan != nil && plan.ResultJSON != "" {
				notes = strings.TrimSpace(notes + "\n\nPlan from the investigation run (follow it unless it contradicts the code you find):\n" + planAsText(plan))
			}
		}
		runID, err = s.svc.StartImplement(id, body["runner"], notes, body["branch"], cont)
	case "stand":
		runID, err = s.svc.StartStandTestIssue(id, body["runner"], body["notes"], body["branch"], cont)
	default:
		writeJSON(w, 400, map[string]any{"error": "kind must be plan, implement or stand"})
		return
	}
	if err != nil {
		s.result(w, nil, err)
		return
	}
	s.runStarted(w, runID)
}

func (s *Server) apiRun(w http.ResponseWriter, r *http.Request) {
	run, _ := s.svc.DB.GetRun(pathID(r))
	if run == nil {
		writeJSON(w, 404, map[string]any{"error": "run not found"})
		return
	}
	findings, _ := s.svc.DB.ListFindings(run.ID)
	payload := map[string]any{
		"id": run.ID, "kind": run.Kind, "status": run.Status, "verdict": run.Verdict, "summary": run.Summary,
		"error": run.Error, "runner": run.Runner, "cost_usd": run.CostUSD, "tokens": run.TotalTokens(), "duration_ms": run.DurationMs,
		"started_at": run.StartedAt, "finished_at": run.FinishedAt, "findings": len(findings), "session_id": run.SessionID,
		"progress": run.Progress, "phase": s.svc.DB.CurrentPhase(run.ID), "timeline": s.svc.DB.TimelineFor(run.ID),
		"context_tokens": run.ContextTokens, "context_window": run.ContextWindow, "context_pct": run.ContextPct(),
	}
	if pending, _ := s.svc.DB.PendingApproval(run.ID); pending != nil {
		payload["pending_approval"] = map[string]any{"id": pending.ID, "tool": pending.ToolName, "description": pending.Description}
	}
	writeJSON(w, 200, payload)
}

// ---------------------------------------------------------------------------------- helpers

func (s *Server) result(w http.ResponseWriter, payload map[string]any, err error) {
	if err != nil {
		var ue *app.UserError
		status := 500
		if errors.As(err, &ue) {
			status = 400
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payload["ok"] = true
	writeJSON(w, 200, payload)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readBody(r *http.Request) map[string]string {
	out := map[string]string{}
	var raw map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(&raw); err != nil {
		return out
	}
	for k, v := range raw {
		switch t := v.(type) {
		case string:
			out[k] = t
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		case bool:
			out[k] = strconv.FormatBool(t)
		}
	}
	return out
}

// truthy reads a yes/no field of a request body: 1 / "1" / true.
func truthy(value string) bool { return value == "1" || value == "true" }

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func tail(path string, limit int) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > limit {
		return string(data[len(data)-limit:])
	}
	return string(data)
}

// formatTokens renders 1234 -> "1.2k", 6_400_000 -> "6.4M", 0 -> "—".
func formatTokens(n int64) string {
	switch {
	case n <= 0:
		return "—"
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1000), ".0") + "k"
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1_000_000), ".0") + "M"
	}
}

func formatWhen(value string) string {
	if value == "" {
		return "—"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.Local().Format("02.01 15:04")
		}
	}
	return value
}

// formatDuration renders a duration in ms as "48 с", "6 мин 40 с" or "1 ч 12 мин".
func formatDuration(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	sec := ms / 1000
	switch {
	case sec < 60:
		return fmt.Sprintf("%d с", sec)
	case sec < 3600:
		return fmt.Sprintf("%d мин %02d с", sec/60, sec%60)
	default:
		return fmt.Sprintf("%d ч %02d мин", sec/3600, (sec%3600)/60)
	}
}

// formatWhenFull is the timestamp with the year and seconds (tooltips).
func formatWhenFull(value string) string {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.Local().Format("02.01.2006 15:04:05")
		}
	}
	return value
}

func kindLabel(kind string) string {
	switch kind {
	case db.KindAsk:
		return "Вопрос агенту"
	case db.KindReviewQuick:
		return "Быстрое ревью"
	case db.KindReviewFull:
		return "Полное ревью"
	case db.KindReviewVerify:
		return "Проверка изменений"
	case db.KindVerifyFinding:
		return "Проверка замечания"
	case db.KindThreadCheck:
		return "Исследование треда"
	case db.KindStandTest:
		return "Проверка на стенде"
	case db.KindCIAnalyze:
		return "Разбор CI"
	case db.KindCIFix:
		return "Исправление CI"
	case db.KindFixFindings:
		return "Исправление выбранных замечаний"
	case db.KindFixComments:
		return "Исправление замечаний"
	case db.KindPlan:
		return "Исследование"
	case db.KindImplement:
		return "Решение задачи"
	}
	return kind
}

func kindTip(kind string) string {
	switch kind {
	case "quick":
		return "AI пройдёт только по diff MR и обсуждениям, без обхода кодовой базы. Быстрее и дешевле по токенам; в отчёт попадают CRITICAL/HIGH/MEDIUM."
	case "full":
		return "AI заново проверит весь MR на текущем HEAD по правилам проекта: контекст кода, регрессии, безопасность, все уровни замечаний."
	case "verify":
		return "Инкрементальное ревью: агент получает только diff с последнего ревью и прежние замечания (открытые и отклонённые вами), а не весь MR заново. Обновит статусы замечаний: исправлено / открыто / неактуально — и добавит новые, если их внесли свежие коммиты."
	case "verify_finding":
		return "AI перепроверит только это замечание, не считая его верным априори: подтверждено / ложное срабатывание / неактуально / недостаточно данных, с доказательством из кода. Только чтение, остальной MR не трогается."
	case "thread_check":
		return "AI разберётся в этом треде по коду MR, не считая правым ни ревьюера, ни автора: прав ли ревьюер, что поменять и что ответить — с готовым текстом ответа. Можно добавить комментарий: что выяснить или учесть. Только чтение, в GitLab ничего не пишет."
	case "fix_findings":
		return "Агент в отдельном workspace ветки MR перепроверит каждое выбранное замечание, исправит подтверждённые и учтёт выбранные обсуждения ревьюеров; по каждому отчитается: исправлено / не подтверждено / пропущено. Commit и push — по вашим кнопкам, потом «Проверить изменения»."
	case "ci_analyze":
		return "AI прочитает логи упавших jobs, сопоставит с diff MR и кодом и объяснит причину каждого падения: код MR, тест, флак или окружение CI. Только чтение."
	case "ci_fix":
		return "Агент в отдельном workspace ветки MR исправит причину падения pipeline и прогонит относящиеся тесты. Что исправить нельзя (флаки, инфраструктура) — объяснит. Commit и push — по вашим кнопкам."
	case "stand":
		return "Агент в отдельном workspace ветки MR через skill доступа к стенду заливает изменённые файлы MR на стенд, прогоняет там тесты по затронутому коду, пишет скрипт-эмуляцию функциональности MR с моками внешних систем, запускает его на стенде и отчитывается. Код MR не меняет; git и БД на стенде не трогает."
	case "stand-issue":
		return "Агент в workspace ветки решения через skill доступа к стенду заливает изменённые файлы на стенд (включая незакоммиченные), прогоняет там тесты по затронутому коду, пишет скрипт-эмуляцию функциональности задачи с моками внешних систем, запускает его на стенде и выносит вердикт: работает ли решение. Код решения не меняет; git и БД на стенде не трогает."
	case "fix":
		return "Агент создаст отдельный workspace на ветке MR и исправит код по нерешённым обсуждениям ревьюеров. Commit и push — только по вашей кнопке."
	case "plan":
		return "Агент изучит задачу и код без изменений: план, затронутые файлы, риски, открытые вопросы, оценка."
	case "process":
		return "Задача пройдёт этапы сама: план, реализация, code review и проверка на стенде, каждый — отдельным агентом. Замечания и дефекты возвращают её на реализацию. Если агенту нужно ваше решение, вопрос появится в карточке. В конце откроется draft MR; если он не нужен, напишите об этом в описании."
	case "implement":
		return "Агент создаст отдельный workspace на новой ветке и реализует задачу; ваша рабочая копия не меняется. Commit, push и MR — по вашим кнопкам."
	case "implement_plan":
		return "Агент реализует план из исследования в отдельном workspace на новой ветке."
	case "retry":
		return "Запустить то же самое ещё раз с теми же параметрами."
	case "allow":
		return "Разрешить только этот вызов. Агент продолжит работу; следующий такой же вызов снова спросит."
	case "allow_always":
		return "Разрешить и применить правила, которые предложил агент, до конца этой сессии: похожие вызовы больше не спросят."
	case "deny":
		return "Отклонить вызов. Агент получит ваш комментарий и продолжит без этого действия."
	case "plan-file":
		return "Сохранить план как markdown-файл в каталог планов проекта (.claude/plans), чтобы работать с ним из терминала или IDE."
	case "stop":
		return "Остановить агента. Сессия агента и потраченные токены сохраняются: работу можно продолжить в новом запуске или запустить заново."
	case "remove":
		return "Убрать MR из основного списка в «Историю» с пометкой «скрыт вами». Запуски сохраняются, вернуть можно оттуда. В GitLab ничего не меняется."
	case "restore":
		return "Вернуть MR в основной список, если он всё ещё вас касается (открыт, вы автор, assignee или reviewer, вы его не одобряли)."
	case "seen":
		return "Отметить как просмотренный: MR затемнится и уйдёт в конец списка. Отметка снимется сама, когда синхронизация принесёт новые коммиты, комментарии или изменения в обсуждениях. В GitLab ничего не меняется."
	case "unseen":
		return "Снять отметку «просмотрено»: MR вернётся на своё место в списке."
	case "delete":
		return "Удалить MR из dashboard окончательно вместе с историей запусков. В GitLab ничего не меняется."
	case "refresh":
		return "Перечитать данные из GitLab. Ничего не запускается."
	case "sync-mrs":
		return "Подтянуть открытые MR, где вы reviewer, assignee или автор, из текущего проекта. Ничего не запускается."
	case "sync-issues":
		return "Подтянуть открытые задачи, где вы assignee, и состояние остальных: на ком они сейчас, влиты ли их MR. Ничего не запускается."
	case "add":
		return "Загрузить из GitLab по ссылке и добавить в dashboard. Ничего не запускается."
	case "bug":
		return "Режим разбора бага: ожидаемое и фактическое поведение, путь выполнения, воспроизведение, root cause с доказательствами и предложение исправления. Без изменений кода."
	case "create-mr":
		return "Создать MR из ветки workspace в базовую через GitLab с этим заголовком и описанием. Нужен Push; чек-лист выше подсказывает, что ещё стоит сделать."
	case "answer":
		return "Ответы уйдут в ту же сессию агента, и он продолжит задачу с учётом ваших решений. Каждый вопрос нужно закрыть: вариантом или своим текстом."
	case "terminal":
		return "Откроет окно терминала на этой машине в каталоге сессии и продолжит её интерактивно (resume той же сессии агента). В терминале действуют ваши обычные права агента, а не ограничения dashboard."
	case "terminal-dir":
		return "Откроет окно терминала на этой машине в каталоге сессии (workspace или корень проекта) без запуска агента."
	case "terminal-copy":
		return "Скопировать команду: перейти в каталог сессии и продолжить её. Для случая, когда dashboard открыт с другой машины."
	}
	return ""
}

// splitLabels turns the stored "a, b, c" label list into trimmed names.
func splitLabels(labels string) []string {
	var out []string
	for _, item := range strings.Split(labels, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// keyLabels returns the highlighted labels present on an object, in the configured order and with their colours.
func keyLabels(styles []config.LabelStyle, labels string) []config.LabelStyle {
	present := map[string]bool{}
	for _, name := range splitLabels(labels) {
		present[strings.ToLower(name)] = true
	}
	var out []config.LabelStyle
	for _, style := range styles {
		if present[strings.ToLower(style.Name)] {
			out = append(out, style)
		}
	}
	return out
}

// otherLabels returns the labels that are not highlighted, comma separated (shown as plain muted text).
func otherLabels(styles []config.LabelStyle, labels string) string {
	key := map[string]bool{}
	for _, style := range styles {
		key[strings.ToLower(style.Name)] = true
	}
	var out []string
	for _, name := range splitLabels(labels) {
		if !key[strings.ToLower(name)] {
			out = append(out, name)
		}
	}
	return strings.Join(out, ", ")
}

// importance is why a task stands out in red: the developer's own mark, or a GitLab label highlighted in red
// (HIGHLIGHT_LABELS, «high» by default), which already has its badge.
type importance struct {
	Marked bool
	Label  string
}

// Any reports an important task, whatever made it one.
func (i importance) Any() bool { return i.Marked || i.Label != "" }

func importanceOf(styles []config.LabelStyle, issue db.Issue) importance {
	out := importance{Marked: issue.Important}
	for _, style := range keyLabels(styles, issue.Labels) {
		if style.Color == "red" {
			out.Label = style.Name
			break
		}
	}
	return out
}

// mergedBadge is the «MR влит» mark of a task in the list.
type mergedBadge struct{ Text, Tip, URL string }

// mergedMRs marks a task with merged MRs: which one, or how many of its MRs (closed ones do not count). nil = none.
func mergedMRs(mrs []db.LinkedMR) *mergedBadge {
	var merged []db.LinkedMR
	total := 0
	for _, m := range mrs {
		if m.State == "merged" {
			merged = append(merged, m)
		}
		if m.State != "closed" {
			total++
		}
	}
	if len(merged) == 0 {
		return nil
	}
	if total == 1 {
		return &mergedBadge{Text: fmt.Sprintf("MR !%d влит", merged[0].IID), Tip: merged[0].Title, URL: merged[0].WebURL}
	}
	var names []string
	for _, m := range merged {
		names = append(names, fmt.Sprintf("!%d %s", m.IID, m.Title))
	}
	out := &mergedBadge{Text: fmt.Sprintf("влито MR: %d из %d", len(merged), total), Tip: "Влиты: " + strings.Join(names, " · ")}
	if len(merged) == 1 {
		out.URL = merged[0].WebURL
	}
	return out
}

// labelSlugs is the space separated lower-case list of highlighted labels on an object (row filter attribute).
func labelSlugs(styles []config.LabelStyle, labels string) string {
	var out []string
	for _, style := range keyLabels(styles, labels) {
		out = append(out, strings.ToLower(style.Name))
	}
	return strings.Join(out, " ")
}

// pipelineLabel / pipelineTone render the GitLab head pipeline status.
func pipelineLabel(status string) string {
	switch status {
	case "success":
		return "Pipeline passed"
	case "failed":
		return "Pipeline failed"
	case "running", "pending", "created", "preparing", "waiting_for_resource":
		return "Pipeline идёт"
	case "canceled", "skipped":
		return "Pipeline " + status
	case "":
		return "Pipeline нет"
	}
	return "Pipeline " + status
}

func pipelineTone(status string) string {
	switch status {
	case "success":
		return "success"
	case "failed":
		return "danger"
	case "running", "pending", "created", "preparing", "waiting_for_resource":
		return "info"
	}
	return "neutral"
}

// findingStatusLabel is the human label of a finding status.
func findingStatusLabel(status string) string {
	switch status {
	case "open":
		return "открыто"
	case "fixed":
		return "исправлено"
	case "obsolete":
		return "неактуально"
	case "false_positive":
		return "ложное срабатывание"
	case "ignored":
		return "игнорируется"
	case "resolved":
		return "решено вручную"
	case "archived":
		return "в архиве · MR закрыт"
	}
	return status
}

func verdictLabel(v string) string {
	switch v {
	case "approve":
		return "Можно мерджить"
	case "approve_with_comments":
		return "Ок с замечаниями"
	case "request_changes":
		return "Нужны правки"
	case "blocked":
		return "Блокер"
	}
	return v
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// aiState derives the AI-review state of a list item: never | queued | running | waiting | current | stale | failed.
func aiState(item db.MRListItem) string {
	if item.Last != nil && (item.Last.Status == db.StatusQueued || item.Last.Status == db.StatusRunning || item.Last.Status == db.StatusWaiting) {
		return item.Last.Status
	}
	if item.Last != nil && item.Last.Status == db.StatusFailed && (item.Done == nil || item.Last.ID > item.Done.ID) {
		return "failed"
	}
	if item.Done == nil {
		return "never"
	}
	if item.Stale {
		return "stale"
	}
	return "current"
}

func aiLabel(state string) string {
	switch state {
	case "never":
		return "Ещё не проверен"
	case "queued":
		return "В очереди"
	case "running":
		return "Проверяется"
	case "waiting":
		return "Нужен ваш ответ"
	case "current":
		return "Проверен"
	case "stale":
		return "Есть новые изменения"
	case "failed":
		return "Ошибка ревью"
	}
	return state
}

func aiTone(state string) string {
	switch state {
	case "current":
		return "success"
	case "stale", "waiting":
		return "warning"
	case "failed":
		return "danger"
	case "queued", "running":
		return "info"
	}
	return "neutral"
}

// statusLabel is the human status of a run.
func statusLabel(status string) string {
	switch status {
	case db.StatusQueued:
		return "В очереди"
	case db.StatusRunning:
		return "Выполняется"
	case db.StatusWaiting:
		return "Нужен ваш ответ"
	case db.StatusDone:
		return "Завершён"
	case db.StatusFailed:
		return "Ошибка"
	case db.StatusCancelled:
		return "Остановлен"
	}
	return status
}

func statusTone(status string) string {
	switch status {
	case db.StatusDone:
		return "success"
	case db.StatusFailed:
		return "danger"
	case db.StatusWaiting:
		return "warning"
	case db.StatusQueued, db.StatusRunning:
		return "info"
	}
	return "neutral"
}

// glyph is the text glyph of a tone (never the only carrier of meaning).
func glyph(tone string) string {
	switch tone {
	case "success":
		return "✓"
	case "warning":
		return "⚠"
	case "danger":
		return "✕"
	case "info":
		return "●"
	}
	return "○"
}

func findingsSummary(major, minor, info int64) string {
	var parts []string
	if major > 0 {
		parts = append(parts, fmt.Sprintf("%d major", major))
	}
	if minor > 0 {
		parts = append(parts, fmt.Sprintf("%d minor", minor))
	}
	if info > 0 {
		parts = append(parts, fmt.Sprintf("%d info", info))
	}
	if len(parts) == 0 {
		return "0 открытых замечаний"
	}
	return strings.Join(parts, " · ")
}

// modelLabel is the picker caption for a model selector from CLAUDE_MODELS / CODEX_MODELS.
func modelLabel(model string) string {
	switch model {
	case "", "default":
		return "авто"
	case "fable":
		return "Fable"
	case "opus":
		return "Opus"
	case "sonnet":
		return "Sonnet"
	case "haiku":
		return "Haiku"
	}
	return model
}

// errorTitle turns a run kind into a human failure headline.
func errorTitle(kind string) string {
	switch kind {
	case db.KindReviewQuick, db.KindReviewFull, db.KindReviewVerify:
		return "Не удалось выполнить ревью"
	case db.KindVerifyFinding:
		return "Не удалось проверить замечание"
	case db.KindThreadCheck:
		return "Не удалось исследовать тред"
	case db.KindStandTest:
		return "Не удалось проверить на стенде"
	case db.KindCIAnalyze:
		return "Не удалось разобрать падение pipeline"
	case db.KindCIFix:
		return "Не удалось исправить CI"
	case db.KindFixFindings:
		return "Не удалось исправить выбранные замечания"
	case db.KindPlan:
		return "Не удалось исследовать задачу"
	case db.KindImplement:
		return "Не удалось решить задачу"
	case db.KindFixComments:
		return "Не удалось исправить замечания"
	}
	return "Запуск завершился с ошибкой"
}

// planAsText renders a plan result JSON as readable text for the implementation notes.
func planAsText(run *db.Run) string { return app.PlanText(run) }

// projectCookie remembers the project chosen in the header switcher ("" or "0" = all projects).
const projectCookie = "project"

// currentProject is the project chosen in the header (0 = all, also for an id that no longer exists).
func (s *Server) currentProject(r *http.Request) int64 {
	if r == nil {
		return 0
	}
	c, err := r.Cookie(projectCookie)
	if err != nil {
		return 0
	}
	id, _ := strconv.ParseInt(c.Value, 10, 64)
	if id <= 0 {
		return 0
	}
	if p, _ := s.svc.DB.GetProject(id); p == nil {
		return 0
	}
	return id
}

// inProject keeps the items of the chosen project (all of them when no project is chosen).
func inProject[T any](items []T, project int64, of func(T) int64) []T {
	if project == 0 {
		return items
	}
	var out []T
	for _, item := range items {
		if of(item) == project {
			out = append(out, item)
		}
	}
	return out
}

// waitingRuns are the runs waiting for the developer: a permission prompt or questions, each run once.
// answerPath is where a waiting run is answered: the task card when the run belongs to a task, else the session.
func answerPath(kind string, id int64, issueID *int64) string {
	if issueID != nil {
		return issuePath(*issueID) + "#approval"
	}
	return runPath(kind, id) + "#approval"
}

func (s *Server) waitingHref(waiting []int64) string {
	if len(waiting) == 0 {
		return ""
	}
	run, _ := s.svc.DB.GetRun(waiting[0])
	if run == nil {
		return "/runs"
	}
	return answerPath(run.Kind, run.ID, run.IssueID)
}

// attention is one waiting run with what it waits for: a permission or answers to its questions.
type attention struct {
	RunID          int64
	Pending        *db.Approval
	PendingCommand string
	PendingRule    string
	Questions      []db.Question
}

// projectURL is a GitLab address to resolve what the texts of a task mention: its own, for a task made in the dashboard
// any address in the project its code lives in.
func projectURL(svc *app.Service, issue *db.Issue) string {
	if !issue.Local() {
		return issue.WebURL
	}
	host, project := svc.DefaultProject()
	if host == "" || project == "" {
		return ""
	}
	return "https://" + host + "/" + project + "/-/issues"
}

// attentionOf returns nil when the run has nothing to answer.
func attentionOf(svc *app.Service, runID int64) []attention {
	a := attention{RunID: runID}
	if a.Pending, _ = svc.DB.PendingApproval(runID); a.Pending != nil {
		a.PendingCommand, a.PendingRule = app.BashCommand(*a.Pending), app.SimilarRule(*a.Pending)
	}
	a.Questions, _ = svc.DB.PendingQuestions(runID)
	if a.Pending == nil && len(a.Questions) == 0 {
		return nil
	}
	return []attention{a}
}

// taskRef is a task shown on the page of a session, with the state of its process (nil = none).
type taskRef struct {
	Issue db.Issue
	Flow  *app.WorkflowBadge
}

func taskRefs(svc *app.Service, issues ...db.Issue) []taskRef {
	var out []taskRef
	badges := svc.WorkflowBadges()
	for _, issue := range issues {
		ref := taskRef{Issue: issue}
		if b, ok := badges[issue.ID]; ok {
			ref.Flow = &b
		}
		out = append(out, ref)
	}
	return out
}

func (s *Server) waitingRuns() []int64 {
	var waiting []int64
	seen := map[int64]bool{}
	pending, _ := s.svc.DB.PendingApprovals()
	for _, a := range pending {
		if !seen[a.RunID] {
			seen[a.RunID] = true
			waiting = append(waiting, a.RunID)
		}
	}
	ids, _ := s.svc.DB.RunsWaitingForAnswers()
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			waiting = append(waiting, id)
		}
	}
	return waiting
}

// threadVerdict is the human label and badge class of a «Исследовать тред» verdict.
func threadVerdict(v string) map[string]string {
	switch v {
	case "valid":
		return map[string]string{"label": "ревьюер прав", "class": "badge-danger"}
	case "partly":
		return map[string]string{"label": "прав частично", "class": "badge-warning"}
	case "invalid":
		return map[string]string{"label": "замечание не подтвердилось", "class": "badge-success"}
	case "addressed":
		return map[string]string{"label": "уже исправлено", "class": "badge-success"}
	case "question":
		return map[string]string{"label": "вопрос, а не правка", "class": "badge-info"}
	}
	return map[string]string{"label": "недостаточно данных", "class": ""}
}
