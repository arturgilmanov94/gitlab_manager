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
	"sort"
	"strings"
	"time"
)

// OpenCode runs the opencode CLI (`opencode run --format json`) with whatever providers and models the developer
// configured for it (~/.config/opencode/opencode.json — a custom OpenAI-compatible endpoint, for instance). It is
// offered only when the binary is found. Models are given as provider/model; "default" uses opencode's own.
//
// Read-only runs use opencode's built-in `plan` agent (edit tools are denied there) and additionally restrict its
// shell to the read-only commands below through OPENCODE_CONFIG_CONTENT: anything else asks, and a headless run
// rejects every ask, so the agent gets "permission rejected" instead of changing the tree. Edit runs use `build`.
type OpenCode struct{ Bin string }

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
func (o *OpenCode) BuildArgs(req Request) []string {
	args := []string{"run", "--format", "json", "--dir", req.Dir}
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

// OpenCodeReadOnlyConfig is the inline opencode config of read-only runs: the plan agent's shell may run only
// read-only programs; output redirections and the write options of find/sed/git are denied. In opencode the last
// matching rule wins, so the order of the keys matters (and is kept by building the JSON by hand).
func OpenCodeReadOnlyConfig() string {
	type rule struct{ pattern, action string }
	rules := []rule{{"*", "ask"}}
	var git, tools []string
	for sub := range readOnlyGit {
		git = append(git, sub)
	}
	for name := range readOnlyTools {
		tools = append(tools, name)
	}
	sort.Strings(git)
	sort.Strings(tools)
	for _, sub := range git {
		rules = append(rules, rule{"git " + sub, "allow"}, rule{"git " + sub + " *", "allow"},
			rule{"git --no-pager " + sub, "allow"}, rule{"git --no-pager " + sub + " *", "allow"})
	}
	for _, name := range tools {
		rules = append(rules, rule{name, "allow"}, rule{name + " *", "allow"})
	}
	for _, sub := range []string{"mr view", "mr diff", "mr list", "api"} {
		rules = append(rules, rule{"glab " + sub + " *", "allow"})
	}
	rules = append(rules, rule{"glab api *-X*", "ask"}, rule{"glab api *--method*", "ask"},
		rule{"* > *", "deny"}, rule{"*>>*", "deny"}, rule{"* >*", "deny"}, rule{"*-delete*", "deny"},
		rule{"*-exec*", "deny"}, rule{"*-fprint*", "deny"}, rule{"sed -i*", "deny"}, rule{"sed * -i*", "deny"},
		rule{"*--in-place*", "deny"}, rule{"*--output*", "deny"},
		// stderr to /dev/null is harmless and very common in inspecting commands.
		rule{"* 2>/dev/null", "allow"}, rule{"* 2> /dev/null", "allow"}, rule{"* 2>&1", "allow"})
	var b strings.Builder
	b.WriteString(`{"agent":{"plan":{"permission":{"edit":"deny","bash":{`)
	for i, r := range rules {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(MarshalPlain(r.pattern))
		b.WriteString(`:"` + r.action + `"`)
	}
	b.WriteString(`}}}}}`)
	return b.String()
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
	args := o.BuildArgs(req)
	bin := agentBin(o.Bin)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = req.Dir
	env := agentEnv(os.Environ(), bin)
	if OpenCodeExtraEnv != nil {
		env = withExtraEnv(env, OpenCodeExtraEnv())
	}
	if req.Mode != ModeEdit {
		env = append(withoutEnv(env, "OPENCODE_CONFIG_CONTENT"), "OPENCODE_CONFIG_CONTENT="+OpenCodeReadOnlyConfig())
	}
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
	if err := cmd.Start(); err != nil {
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
	"bash": "Bash", "read": "Read", "edit": "Edit", "write": "Write", "patch": "Edit", "multiedit": "MultiEdit",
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
	if fp, ok := input["filePath"]; ok {
		in["file_path"] = fp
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
