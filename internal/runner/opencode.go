package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// OpenCode runs the opencode CLI (`opencode run --format json`) with whatever providers and models the developer
// configured for it (~/.config/opencode/opencode.json — a custom OpenAI-compatible endpoint, for instance). It is
// offered only when the binary is found. Models are given as provider/model; "default" uses opencode's own.
//
// Both opencode 1.x and 2.x are supported; what differs is read from `opencode run --help` (see openCodeCaps).
//
// Every run is fenced through OPENCODE_CONFIG_CONTENT (see OpenCodeConfig): the file tools may not leave the
// directories of the run, the shell may not name anything else under the home directory, and the skills of Claude
// Code are not loaded from ~/.claude — only the project's own (.claude/skills of the run's directory).
// Read-only runs use opencode's built-in `plan` agent and additionally deny edits and restrict the shell to the
// read-only commands: anything else asks, and a headless run rejects every ask, so the agent gets "permission
// rejected" instead of changing the tree. Edit runs use `build`.
type OpenCode struct {
	Bin string

	mu        sync.Mutex
	caps      map[string]openCodeCaps // by resolved binary path + mtime
	models    []string
	modelsAt  time.Time
	modelsBin string
	modelsRun bool // a background refresh is in flight
}

// openCodeCaps is what the installed opencode understands, read from `opencode run --help`.
type openCodeCaps struct {
	// Dir: `run --dir <path>` exists (1.x). 2.x dropped it: the run works in the process's directory.
	Dir bool
	// Standalone: `--standalone` exists (2.x). Without it 2.x hands the run to its background service, which has
	// the environment it was started with — neither OPENCODE_CONFIG_CONTENT (the fence) nor the keys from the
	// dashboard's .env would reach the run.
	Standalone bool
}

func (o *OpenCode) capsFor(bin string) openCodeCaps {
	key := bin
	if info, err := os.Stat(bin); err == nil {
		key += "@" + info.ModTime().String()
	}
	o.mu.Lock()
	caps, ok := o.caps[key]
	o.mu.Unlock()
	if ok {
		return caps
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run", "--help")
	cmd.Env = agentEnv(os.Environ(), bin)
	cmd.WaitDelay = time.Second
	out, _ := cmd.CombinedOutput()
	caps = parseOpenCodeCaps(string(out))
	o.mu.Lock()
	if o.caps == nil {
		o.caps = map[string]openCodeCaps{}
	}
	o.caps[key] = caps
	o.mu.Unlock()
	return caps
}

func parseOpenCodeCaps(help string) openCodeCaps {
	return openCodeCaps{Dir: strings.Contains(help, "--dir"), Standalone: strings.Contains(help, "--standalone")}
}

// OpenCodeExtraEnv supplies variables the dashboard's own environment lacks — the dashboard's .env, read at every
// run. opencode.json usually refers to the provider key as {env:NAME}, exported in ~/.bashrc; a dashboard started
// from the dock or the application menu never reads ~/.bashrc, so the key has to come from .env. Set by main.
var OpenCodeExtraEnv func() map[string]string

// withExtraEnv adds the extra variables that env does not set already (the process environment wins).
func withExtraEnv(env []string, extra map[string]string) []string {
	have := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		have[k] = true
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if k != "" && !have[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+extra[k])
	}
	return env
}

// Name is "opencode".
func (o *OpenCode) Name() string { return "opencode" }

// Detect reports the executable and version.
func (o *OpenCode) Detect() (string, string, bool) {
	path, ok := LookAgent(o.Bin)
	if !ok {
		return "", "", false
	}
	cmd := exec.Command(path, "--version")
	cmd.Env = agentEnv(os.Environ(), path)
	out, _ := cmd.CombinedOutput()
	return path, strings.TrimSpace(strings.Split(string(out), "\n")[0]), true
}

// BuildArgs assembles the `opencode run` command line; the prompt goes to stdin.
func (o *OpenCode) BuildArgs(req Request, caps openCodeCaps) []string {
	args := []string{"run", "--format", "json"}
	if caps.Standalone {
		args = append(args, "--standalone")
	}
	if caps.Dir {
		args = append(args, "--dir", req.Dir)
	}
	if req.Mode == ModeEdit {
		args = append(args, "--agent", "build")
	} else {
		args = append(args, "--agent", "plan")
	}
	if !IsDefaultModel(req.Model) {
		args = append(args, "--model", req.Model)
	}
	if req.ResumeSessionID != "" {
		args = append(args, "--session", req.ResumeSessionID)
	} else if req.SessionName != "" {
		args = append(args, "--title", req.SessionName)
	}
	return args
}

type openCodeRule struct{ pattern, action string }

// openCodeRules renders permission rules as a JSON object. In opencode the last matching rule wins, so the order
// of the keys matters (and is kept by building the JSON by hand).
func openCodeRules(rules []openCodeRule) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, r := range rules {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(MarshalPlain(r.pattern))
		b.WriteString(`:"` + r.action + `"`)
	}
	b.WriteByte('}')
	return b.String()
}

// openCodeRoots lists the directories a run may work with: its directory, the project and what the dashboard
// protects for it (the project root and the review worktree) — plus opencode's own data directory, where it
// saves long tool outputs for the agent to read back.
func openCodeRoots(req Request) []string {
	var roots []string
	add := func(dir string) {
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		for _, have := range roots {
			if have == dir {
				return
			}
		}
		roots = append(roots, dir)
	}
	add(req.Dir)
	add(req.ProjectRoot)
	for _, dir := range req.ProtectDirs {
		add(dir)
	}
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		add(filepath.Join(data, "opencode"))
	} else if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".local", "share", "opencode"))
	}
	return roots
}

// OpenCodeConfig is the inline opencode config of a run — the fence around it:
//
//   - external_directory: the file tools (read, edit, grep, glob, …) are denied outside the run's directories
//     (and the temporary directory);
//   - shell: a command that names a path under the home directory is denied unless it names one of the run's
//     directories. This is a pattern over the command text, not a sandbox — it stops the agent from wandering into
//     ~/.claude, other checkouts and dotfiles, not a command that hides the path;
//   - skills: together with OPENCODE_DISABLE_CLAUDE_CODE_SKILLS (set by Run) only the project's own Claude skills
//     are offered, not the developer's personal ones from ~/.claude/skills;
//   - read-only runs: edits are denied for every agent (subagents included) and the shell may run only read-only
//     programs; output redirections and the write options of find/sed/git are denied.
func OpenCodeConfig(req Request) string {
	roots := openCodeRoots(req)
	home, _ := os.UserHomeDir()
	home = filepath.Clean(home)
	var homeDeny []openCodeRule
	if home != "" && home != "/" && home != "." {
		homeDeny = []openCodeRule{{"*" + home + "/*", "deny"}, {"*~/*", "deny"}, {"*$HOME*", "deny"}, {"*${HOME}*", "deny"}}
	}

	external := []openCodeRule{{"*", "deny"}}
	for _, root := range append(append([]string{}, roots...), filepath.Clean(os.TempDir())) {
		external = append(external, openCodeRule{root, "allow"}, openCodeRule{root + "/*", "allow"})
	}

	var shell []openCodeRule
	if req.Mode == ModeEdit {
		shell = append(shell, homeDeny...)
		for _, root := range roots {
			shell = append(shell, openCodeRule{"*" + root + "*", "allow"})
		}
	} else {
		var git, tools []string
		for sub := range readOnlyGit {
			git = append(git, sub)
		}
		for name := range readOnlyTools {
			tools = append(tools, name)
		}
		sort.Strings(git)
		sort.Strings(tools)
		// The read-only commands, optionally only when the command names the directory (" *<root>*").
		allows := func(root string) []openCodeRule {
			var out []openCodeRule
			tail := []string{"", " *"}
			if root != "" {
				tail = []string{" *" + root + "*"}
			}
			for _, sub := range git {
				for _, t := range tail {
					out = append(out, openCodeRule{"git " + sub + t, "allow"}, openCodeRule{"git --no-pager " + sub + t, "allow"})
				}
			}
			for _, name := range tools {
				for _, t := range tail {
					out = append(out, openCodeRule{name + t, "allow"})
				}
			}
			return out
		}
		shell = append(shell, openCodeRule{"*", "ask"})
		shell = append(shell, allows("")...)
		for _, sub := range []string{"mr view", "mr diff", "mr list", "api"} {
			shell = append(shell, openCodeRule{"glab " + sub + " *", "allow"})
		}
		if len(homeDeny) > 0 {
			shell = append(shell, homeDeny...)
			for _, root := range roots {
				shell = append(shell, allows(root)...)
			}
		}
		// No rule may follow these: a later allow would let a write through (a `* 2>&1` allow once did).
		for _, p := range []string{"glab api *-X*", "glab api *--method*"} {
			shell = append(shell, openCodeRule{p, "ask"})
		}
		for _, p := range []string{"* > *", "*>>*", "* >*", "*-delete*", "*-exec*", "*-fprint*", "sed -i*", "sed * -i*", "*--in-place*", "*--output*"} {
			shell = append(shell, openCodeRule{p, "deny"})
		}
	}

	perm := `"external_directory":` + openCodeRules(external)
	if len(shell) > 0 {
		perm += `,"bash":` + openCodeRules(shell)
	}
	var b strings.Builder
	b.WriteByte('{')
	if req.Mode != ModeEdit {
		perm = `"edit":"deny",` + perm
		// 1.x: the plan agent's own rules are merged over the global ones, so it gets the same set.
		b.WriteString(`"agent":{"plan":{"permission":{` + perm + `}}},`)
	}
	b.WriteString(`"permission":{` + perm + `}`)
	if skills := filepath.Join(req.Dir, ".claude", "skills"); req.Dir != "" && isDir(skills) {
		b.WriteString(`,"skills":{"paths":[` + string(MarshalPlain(skills)) + `]}`)
	}
	b.WriteByte('}')
	return b.String()
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Models lists the provider/model ids of the providers the developer configured (`opencode models`), without
// opencode's built-in catalogue of free models — unless that is all there is. The list is cached: a stale one is
// returned at once and refreshed in the background. nil when opencode is missing or the listing fails.
func (o *OpenCode) Models() []string {
	bin, ok := LookAgent(o.Bin)
	if !ok {
		return nil
	}
	o.mu.Lock()
	fresh := o.modelsBin == bin && time.Since(o.modelsAt) < 10*time.Minute
	known := o.modelsBin == bin && !o.modelsAt.IsZero()
	cached := o.models
	if !fresh && known && !o.modelsRun {
		o.modelsRun = true
		go func() {
			list := o.listModels(bin)
			o.mu.Lock()
			o.models, o.modelsAt, o.modelsBin, o.modelsRun = list, time.Now(), bin, false
			o.mu.Unlock()
		}()
	}
	o.mu.Unlock()
	if known {
		return cached
	}
	list := o.listModels(bin)
	o.mu.Lock()
	o.models, o.modelsAt, o.modelsBin = list, time.Now(), bin
	o.mu.Unlock()
	return list
}

func (o *OpenCode) listModels(bin string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args := []string{"models"}
	if o.capsFor(bin).Standalone {
		args = append(args, "--standalone")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	env := agentEnv(os.Environ(), bin)
	if OpenCodeExtraEnv != nil {
		env = withExtraEnv(env, OpenCodeExtraEnv())
	}
	cmd.Env = env
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseOpenCodeModels(string(out))
}

var openCodeModelRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._:/-]+$`)

func parseOpenCodeModels(out string) []string {
	var own, builtin []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !openCodeModelRe.MatchString(line) || len(line) > 128 {
			continue
		}
		if strings.HasPrefix(line, "opencode/") {
			builtin = append(builtin, line)
		} else {
			own = append(own, line)
		}
	}
	if len(own) > 0 {
		return own
	}
	return builtin
}

// Run executes opencode and streams its JSON events into the request callbacks.
func (o *OpenCode) Run(ctx context.Context, req Request) (*Result, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	prompt := req.Prompt
	if len(req.Schema) > 0 {
		prompt += "\n\nWhen you are done, your final message must be ONLY a JSON object (no prose, no code fence) that validates against this JSON schema:\n" + compactJSON(req.Schema) + "\n"
	}
	bin := agentBin(o.Bin)
	args := o.BuildArgs(req, o.capsFor(bin))
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = req.Dir
	env := agentEnv(os.Environ(), bin)
	if OpenCodeExtraEnv != nil {
		env = withExtraEnv(env, OpenCodeExtraEnv())
	}
	env = withoutEnv(withoutEnv(env, "OPENCODE_CONFIG_CONTENT"), "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS")
	env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeConfig(req), "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(prompt)
	cmd.WaitDelay = 3 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	logf(req.Log, "$ cwd=%s\n$ %s %s\n--- prompt ---\n%s\n--- end prompt ---\n", req.Dir, o.Bin, quoteArgs(args), prompt)
	started := time.Now()
	if err := startAgent(cmd, req); err != nil {
		return nil, fmt.Errorf("opencode failed to start: %w", err)
	}
	st := &openCodeStream{req: req}
	raw := st.consume(stdout)
	runErr := cmd.Wait()
	elapsed := time.Since(started).Milliseconds()
	logf(req.Log, "--- stderr ---\n%s\n--- exit in %d ms ---\n", stderr.String(), elapsed)

	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("opencode timed out after %s", timeout)
	}
	if ctx.Err() == context.Canceled {
		return nil, ErrCancelled
	}
	if st.errMsg != "" {
		if strings.Contains(strings.ToLower(st.errMsg), "api key") {
			return nil, fmt.Errorf("opencode failed: %s (the dashboard does not read ~/.bashrc: put the key opencode.json refers to as {env:NAME} into the dashboard's .env)", st.errMsg)
		}
		return nil, fmt.Errorf("opencode failed: %s", st.errMsg)
	}
	if runErr != nil {
		return nil, fmt.Errorf("opencode failed: %s", firstNonEmptyStr(lastNonEmpty(stderr.String()), runErr.Error()))
	}
	res := &Result{
		Text: strings.TrimSpace(st.finalText()), SessionID: st.session, DurationMs: elapsed, NumTurns: st.steps,
		Usage: st.usage, CostUSD: st.cost, Raw: raw,
		Context: ContextUsage{Tokens: st.lastContext, Model: req.Model},
	}
	if !IsDefaultModel(req.Model) {
		res.Models = []string{req.Model}
	}
	if len(req.Schema) > 0 {
		obj, ok := lastJSONObject(res.Text)
		if !ok {
			return res, errors.New("opencode did not return the structured JSON result")
		}
		res.Structured = obj
	}
	return res, nil
}

// openCodeStream accumulates what the JSON event stream of `opencode run` reports.
type openCodeStream struct {
	req         Request
	session     string
	steps       int
	texts       []string // text parts of the current step; reset at every step_start
	lastTexts   []string // text parts of the last step that had any
	usage       Usage
	cost        float64
	lastContext int64
	errMsg      string
}

func (s *openCodeStream) consume(stdout io.Reader) json.RawMessage {
	var raw bytes.Buffer
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		raw.WriteString(line)
		raw.WriteByte('\n')
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			logf(s.req.Log, "%s\n", line)
			continue
		}
		s.handle(ev)
	}
	return raw.Bytes()
}

func (s *openCodeStream) handle(ev map[string]any) {
	if id := str(ev["sessionID"]); id != "" && s.session == "" {
		s.session = id
		if s.req.Session != nil {
			s.req.Session(id)
		}
	}
	part, _ := ev["part"].(map[string]any)
	switch str(ev["type"]) {
	case "step_start":
		s.steps++
		s.texts = nil
	case "text":
		if t := str(part["text"]); strings.TrimSpace(t) != "" {
			s.texts = append(s.texts, t)
			s.lastTexts = s.texts
			logf(s.req.Log, "[text] %s\n", truncate(strings.ReplaceAll(t, "\n", " "), 300))
		}
	case "tool_use":
		s.noteTool(part)
	case "step_finish":
		tokens, _ := part["tokens"].(map[string]any)
		cache, _ := tokens["cache"].(map[string]any)
		in, out := int64(num(tokens["input"])), int64(num(tokens["output"]))+int64(num(tokens["reasoning"]))
		cr, cw := int64(num(cache["read"])), int64(num(cache["write"]))
		s.usage.Input += in
		s.usage.Output += out
		s.usage.CacheRead += cr
		s.usage.CacheWrite += cw
		s.cost += num(part["cost"])
		s.lastContext = in + cr + cw
		if s.req.Usage != nil {
			s.req.Usage(s.usage)
		}
		if s.req.Context != nil {
			s.req.Context(ContextUsage{Tokens: s.lastContext, Model: s.req.Model})
		}
	case "error":
		e, _ := ev["error"].(map[string]any)
		data, _ := e["data"].(map[string]any)
		s.errMsg = firstNonEmptyStr(str(data["message"]), str(e["message"]), str(e["name"]), "unknown error")
		logf(s.req.Log, "[error] %s\n", s.errMsg)
	}
}

// openCodeTools maps opencode tool names onto the Claude Code names the timeline and phases know.
var openCodeTools = map[string]string{
	"bash": "Bash", "shell": "Bash", "read": "Read", "edit": "Edit", "write": "Write", "patch": "Edit", "multiedit": "MultiEdit",
	"grep": "Grep", "glob": "Glob", "list": "LS", "task": "Agent", "webfetch": "WebFetch", "todowrite": "TodoWrite",
}

func (s *openCodeStream) noteTool(part map[string]any) {
	state, _ := part["state"].(map[string]any)
	input, _ := state["input"].(map[string]any)
	name := str(part["tool"])
	if mapped, ok := openCodeTools[name]; ok {
		name = mapped
	}
	in := map[string]any{}
	for k, v := range input {
		in[k] = v
	}
	for _, key := range []string{"filePath", "path"} { // 1.x, 2.x
		if fp, ok := input[key]; ok && name != "Grep" && name != "Glob" && name != "LS" {
			in["file_path"] = fp
			break
		}
	}
	note := ToolNote(name, in)
	if str(state["status"]) == "error" {
		note += " — " + truncate(str(state["error"]), 160)
	}
	logf(s.req.Log, "[tool] %s\n", note)
	if s.req.Progress != nil {
		s.req.Progress(note)
	}
	if s.req.Event != nil {
		s.req.Event(ToolEvent{Tool: name, Detail: strings.TrimPrefix(ToolNote(name, in), name+": "), Command: str(in["command"])})
	}
}

// finalText is the answer: the text of the last step that said anything.
func (s *openCodeStream) finalText() string { return strings.Join(s.lastTexts, "\n") }

// lastJSONObject finds the last top-level JSON object in the text (the model may wrap it in prose or a fence).
func lastJSONObject(text string) (json.RawMessage, bool) {
	text = strings.TrimSpace(text)
	for end := strings.LastIndex(text, "}"); end >= 0; end = strings.LastIndex(text[:end], "}") {
		for start := strings.LastIndex(text[:end], "{"); start >= 0; start = strings.LastIndex(text[:start], "{") {
			var obj map[string]any
			if json.Unmarshal([]byte(text[start:end+1]), &obj) == nil {
				out, _ := json.Marshal(obj)
				return out, true
			}
			if start == 0 {
				break
			}
		}
		if end == 0 {
			break
		}
	}
	return nil, false
}

func withoutEnv(env []string, name string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != name {
			out = append(out, kv)
		}
	}
	return out
}
