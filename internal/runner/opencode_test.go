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
	got := strings.Join(o.BuildArgs(Request{Dir: "/p", Mode: ModeReadOnly, Model: "default", SessionName: "review !1"}), " ")
	if got != "run --format json --dir /p --agent plan --title review !1" {
		t.Fatal(got)
	}
	got = strings.Join(o.BuildArgs(Request{Dir: "/p", Mode: ModeEdit, Model: "tn/tn-coder", ResumeSessionID: "ses_1"}), " ")
	if got != "run --format json --dir /p --agent build --model tn/tn-coder --session ses_1" {
		t.Fatal(got)
	}
}

func TestOpenCodeReadOnlyConfig(t *testing.T) {
	raw := OpenCodeReadOnlyConfig()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err, raw)
	}
	// The catch-all must come first (opencode: the last matching rule wins) and writes must be denied after the allows.
	if !strings.Contains(raw, `"bash":{"*":"ask",`) {
		t.Fatal("catch-all ask must be the first bash rule: ", raw[:80])
	}
	if strings.Index(raw, `"git diff *":"allow"`) > strings.Index(raw, `"* > *":"deny"`) {
		t.Fatal("deny rules must follow the allow rules")
	}
	for _, want := range []string{`"edit":"deny"`, `"sed -i*":"deny"`, `"*-delete*":"deny"`, `"rg *":"allow"`, `"git log *":"allow"`} {
		if !strings.Contains(raw, want) {
			t.Fatal("missing", want)
		}
	}
	if strings.Contains(raw, `"git commit`) || strings.Contains(raw, `"rm `) {
		t.Fatal("write commands must not be allowed")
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

// TestOpenCodeRunFake runs a fake opencode that prints the event stream, checking the read-only config reaches it.
func TestOpenCodeRunFake(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events.jsonl")
	_ = os.WriteFile(events, []byte(openCodeEvents), 0o600)
	bin := filepath.Join(dir, "opencode")
	script := "#!/bin/sh\ncat >/dev/null\ncase \"$OPENCODE_CONFIG_CONTENT\" in *'\"plan\"'*) ;; *) echo no-config >&2; exit 3;; esac\ncat " + events + "\n"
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
