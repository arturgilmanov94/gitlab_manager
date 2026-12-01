package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodeArgs(t *testing.T) {
	o := &OpenCode{Bin: "opencode"}
	v1 := openCodeCaps{Dir: true}
	got := strings.Join(o.BuildArgs(Request{Dir: "/p", Mode: ModeReadOnly, Model: "default", SessionName: "review !1"}, v1), " ")
	if got != "run --format json --dir /p --agent plan --title review !1" {
		t.Fatal(got)
	}
	got = strings.Join(o.BuildArgs(Request{Dir: "/p", Mode: ModeEdit, Model: "tn/tn-coder", ResumeSessionID: "ses_1"}, v1), " ")
	if got != "run --format json --dir /p --agent build --model tn/tn-coder --session ses_1" {
		t.Fatal(got)
	}
	// opencode 2.x: no --dir (the run works in the process's directory), a private server instead of the service.
	v2 := parseOpenCodeCaps("FLAGS\n--session, -s string\n--model, -m string\nGLOBAL FLAGS\n--standalone   Run with a private server\n")
	if v2.Dir || !v2.Standalone {
		t.Fatalf("%+v", v2)
	}
	got = strings.Join(o.BuildArgs(Request{Dir: "/p", Mode: ModeReadOnly, Model: "tn/tn-coder", ResumeSessionID: "ses_1"}, v2), " ")
	if got != "run --format json --standalone --agent plan --model tn/tn-coder --session ses_1" {
		t.Fatal(got)
	}
}

func TestOpenCodeConfigReadOnly(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_DATA_HOME", "")
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".claude", "skills"), 0o755)
	raw := OpenCodeConfig(Request{Dir: dir, ProjectRoot: "/home/me/proj", Mode: ModeReadOnly})
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err, raw)
	}
	global := raw[strings.LastIndex(raw, `"permission":{`):]
	// The catch-all must come first (opencode: the last matching rule wins) and writes must be denied after every allow.
	if !strings.Contains(global, `"bash":{"*":"ask",`) {
		t.Fatal("catch-all ask must be the first bash rule")
	}
	bash := global[strings.Index(global, `"bash":{`):]
	bash = bash[:strings.Index(bash, `"}`)]
	if strings.LastIndex(bash, `:"allow"`) > strings.Index(bash, `"* > *":"deny"`) {
		t.Fatal("no allow rule may follow the write denies")
	}
	// Anything under the home directory is denied, then the read-only commands are allowed again for the run's directories.
	homeDeny := strings.Index(bash, `"*/home/me/*":"deny"`)
	if homeDeny < strings.Index(bash, `"rg *":"allow"`) || homeDeny > strings.Index(bash, `"rg */home/me/proj*":"allow"`) ||
		!strings.Contains(bash, `"git log *`+dir+`*":"allow"`) || !strings.Contains(bash, `"*~/*":"deny"`) {
		t.Fatal("home fence is wrong: ", homeDeny)
	}
	for _, want := range []string{`"edit":"deny"`, `"sed -i*":"deny"`, `"*-delete*":"deny"`, `"git log *":"allow"`,
		`"external_directory":{"*":"deny",`, `"/home/me/proj/*":"allow"`, `"/home/me/.local/share/opencode/*":"allow"`,
		`"agent":{"plan":{"permission":{"edit":"deny"`, `"skills":{"paths":["` + dir + `/.claude/skills"]}`} {
		if !strings.Contains(raw, want) {
			t.Fatal("missing ", want)
		}
	}
	for _, bad := range []string{`"git commit`, `"rm `, `2>&1`, `"/home/me/*":"allow"`, `.claude/*":"allow"`} {
		if strings.Contains(raw, bad) {
			t.Fatal("must not be there: ", bad)
		}
	}
}

func TestOpenCodeConfigEdit(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_DATA_HOME", "")
	raw := OpenCodeConfig(Request{Dir: "/home/me/wt/x", ProjectRoot: "/home/me/proj", Mode: ModeEdit})
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err, raw)
	}
	want := `"bash":{"*/home/me/*":"deny","*~/*":"deny","*$HOME*":"deny","*${HOME}*":"deny","*/home/me/wt/x*":"allow","*/home/me/proj*":"allow","*/home/me/.local/share/opencode*":"allow"}`
	if !strings.Contains(raw, want) {
		t.Fatal(raw)
	}
	for _, bad := range []string{`"edit"`, `"agent"`, `"skills"`, `"*":"ask"`, `"*":"allow"`} {
		if strings.Contains(raw, bad) {
			t.Fatal("must not be there: ", bad)
		}
	}
	if !strings.Contains(raw, `"external_directory":{"*":"deny","/home/me/wt/x":"allow","/home/me/wt/x/*":"allow"`) {
		t.Fatal(raw)
	}
}

func TestParseOpenCodeModels(t *testing.T) {
	got := parseOpenCodeModels("opencode/big-pickle\nopencode/beam-free\ntn/tn-coder\n\nsome warning line\n")
	if strings.Join(got, ",") != "tn/tn-coder" {
		t.Fatal(got)
	}
	// Only the built-in catalogue: better than nothing.
	if got := parseOpenCodeModels("opencode/big-pickle\nopencode/beam-free\n"); len(got) != 2 {
		t.Fatal(got)
	}
}

// openCodeEvents is a trimmed copy of a real `opencode run --format json` stream (opencode 1.19).
const openCodeEvents = `{"type":"step_start","sessionID":"ses_abc","part":{"type":"step-start"}}
{"type":"tool_use","sessionID":"ses_abc","part":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"git diff origin/develop","description":"Show diff"}}}}
{"type":"tool_use","sessionID":"ses_abc","part":{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"/p/a.go"}}}}
{"type":"text","sessionID":"ses_abc","part":{"type":"text","text":"Looking at the diff"}}
{"type":"step_finish","sessionID":"ses_abc","part":{"type":"step-finish","reason":"tool-calls","tokens":{"total":13034,"input":10231,"output":54,"reasoning":189,"cache":{"write":0,"read":2560}},"cost":0}}
{"type":"step_start","sessionID":"ses_abc","part":{"type":"step-start"}}
{"type":"text","sessionID":"ses_abc","part":{"type":"text","text":"Итог:\n` + "```json" + `\n{\"verdict\": \"ok\", \"findings\": [{\"line\": 3}]}\n` + "```" + `"}}
{"type":"step_finish","sessionID":"ses_abc","part":{"type":"step-finish","reason":"stop","tokens":{"total":13315,"input":128,"output":3,"reasoning":0,"cache":{"write":0,"read":13184}},"cost":0.01}}
`

func TestOpenCodeStream(t *testing.T) {
	var session string
	var events []ToolEvent
	var last ContextUsage
	st := &openCodeStream{req: Request{
		Session: func(id string) { session = id },
		Event:   func(ev ToolEvent) { events = append(events, ev) },
		Context: func(c ContextUsage) { last = c },
	}}
	st.consume(strings.NewReader(openCodeEvents))
	if session != "ses_abc" || st.session != "ses_abc" || st.steps != 2 {
		t.Fatal(session, st.steps)
	}
	if len(events) != 2 || events[0].Tool != "Bash" || events[0].Command != "git diff origin/develop" || events[1].Tool != "Read" || events[1].Detail != "/p/a.go" {
		t.Fatalf("%+v", events)
	}
	if st.usage.Input != 10359 || st.usage.Output != 246 || st.usage.CacheRead != 15744 || last.Tokens != 13312 {
		t.Fatalf("%+v %+v", st.usage, last)
	}
	if !strings.HasPrefix(st.finalText(), "Итог:") {
		t.Fatal(st.finalText())
	}
	obj, ok := lastJSONObject(st.finalText())
	if !ok || string(obj) != `{"findings":[{"line":3}],"verdict":"ok"}` {
		t.Fatal(string(obj))
	}
}

func TestOpenCodeErrorEvent(t *testing.T) {
	st := &openCodeStream{}
	st.consume(strings.NewReader(`{"type":"error","sessionID":"ses_x","error":{"name":"UnknownError","data":{"message":"Model not found"}}}` + "\n"))
	if st.errMsg != "Model not found" {
		t.Fatal(st.errMsg)
	}
}

// openCodeEventsV2 is a trimmed copy of a real stream of opencode 2.4: the shell tool and `path` instead of bash and `filePath`.
const openCodeEventsV2 = `{"type":"tool_use","sessionID":"ses_v2","part":{"type":"tool","tool":"shell","state":{"status":"completed","input":{"command":"ls"}}}}
{"type":"tool_use","sessionID":"ses_v2","part":{"type":"tool","tool":"read","state":{"status":"error","input":{"path":"/etc/hostname"},"error":"Permission denied: external_directory"}}}
`

func TestOpenCodeStreamV2(t *testing.T) {
	var events []ToolEvent
	st := &openCodeStream{req: Request{Event: func(ev ToolEvent) { events = append(events, ev) }}}
	st.consume(strings.NewReader(openCodeEventsV2))
	if len(events) != 2 || events[0].Tool != "Bash" || events[0].Command != "ls" || events[1].Tool != "Read" || events[1].Detail != "/etc/hostname" {
		t.Fatalf("%+v", events)
	}
}

// TestOpenCodeRunFake runs a fake opencode that prints the event stream, checking the fence reaches it.
func TestOpenCodeRunFake(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events.jsonl")
	_ = os.WriteFile(events, []byte(openCodeEvents), 0o600)
	bin := filepath.Join(dir, "opencode")
	script := "#!/bin/sh\ncat >/dev/null\ncase \"$OPENCODE_CONFIG_CONTENT\" in *'\"plan\"'*external_directory*) ;; *) echo no-config >&2; exit 3;; esac\n[ \"$OPENCODE_DISABLE_CLAUDE_CODE_SKILLS\" = 1 ] || exit 5\ncat " + events + "\n"
	_ = os.WriteFile(bin, []byte(script), 0o755)
	res, err := (&OpenCode{Bin: bin}).Run(t.Context(), Request{Dir: dir, Prompt: "p", Mode: ModeReadOnly, Schema: []byte(`{"type":"object"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "ses_abc" || string(res.Structured) != `{"findings":[{"line":3}],"verdict":"ok"}` || res.NumTurns != 2 {
		t.Fatalf("%+v", res)
	}
}

func TestWithExtraEnv(t *testing.T) {
	got := withExtraEnv([]string{"PATH=/bin", "TN_AI_KEY=from-shell"}, map[string]string{"TN_AI_KEY": "from-env-file", "OTHER": "x"})
	if strings.Join(got, " ") != "PATH=/bin TN_AI_KEY=from-shell OTHER=x" {
		t.Fatal(got)
	}
}

// TestOpenCodeRunGetsEnvFileKey: a key that exists only in the dashboard's .env reaches opencode.
func TestOpenCodeRunGetsEnvFileKey(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\n[ \"$MRR_TEST_KEY\" = secret ] || exit 4\necho '{\"type\":\"text\",\"sessionID\":\"s\",\"part\":{\"text\":\"ok\"}}'\n"), 0o755)
	OpenCodeExtraEnv = func() map[string]string { return map[string]string{"MRR_TEST_KEY": "secret"} }
	defer func() { OpenCodeExtraEnv = nil }()
	res, err := (&OpenCode{Bin: bin}).Run(t.Context(), Request{Dir: dir, Prompt: "p", Mode: ModeEdit})
	if err != nil || res.Text != "ok" {
		t.Fatal(err, res)
	}
}
