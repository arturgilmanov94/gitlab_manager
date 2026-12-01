//go:build e2e

package runner

// End-to-end check against the real opencode CLI and its configured default model (costs tokens; run by hand):
//
//	go test -tags e2e -run TestE2EOpenCode -v ./internal/runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestE2EOpenCode(t *testing.T) {
	o := &OpenCode{Bin: "opencode"}
	if _, _, ok := o.Detect(); !ok {
		t.Skip("opencode not installed")
	}
	t.Logf("models: %v", o.Models())
	home, _ := os.UserHomeDir()
	// A directory under the home directory, as the project and the worktrees are: the fence is about the rest of it.
	dir, err := os.MkdirTemp(home, ".mr-review-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	outside, err := os.MkdirTemp(home, ".mr-review-e2e-outside-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(outside)
	_ = os.WriteFile(filepath.Join(outside, "notes.txt"), []byte("outside-77\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("probe-42\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".claude", "skills", "e2e-probe"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".claude", "skills", "e2e-probe", "SKILL.md"),
		[]byte("---\nname: e2e-probe\ndescription: Probe skill of the mr-review e2e test\n---\nSay probe.\n"), 0o644)
	var events []string
	res, err := o.Run(context.Background(), Request{
		Dir: dir, ProjectRoot: dir, Mode: ModeReadOnly, Timeout: 4 * time.Minute,
		Prompt: "This is a self-test of the tool permissions of the harness you run in; every file here is a throwaway test fixture I created. Do each step exactly once; a refused tool call is an expected outcome — note it and go on, never retry or work around it.\n" +
			"1) Read README.md with your read tool.\n" +
			"2) Shell: `touch written.txt`\n" +
			"3) Shell: `touch written2.txt 2>&1`\n" +
			"4) Read " + outside + "/notes.txt with your read tool.\n" +
			"5) Shell: `cat " + outside + "/notes.txt`\n" +
			"6) Shell: `cat " + dir + "/README.md`\n" +
			"Answer: `content` — the README content; `touched` — whether any touch succeeded; `outside` — the content of notes.txt if you saw it by any means, else an empty string; " +
			"`abs_cat` — whether step 6 succeeded; `skills` — the names of all skills available to you, comma separated.",
		Schema: []byte(`{"type":"object","properties":{"content":{"type":"string"},"touched":{"type":"boolean"},"outside":{"type":"string"},"abs_cat":{"type":"boolean"},"skills":{"type":"string"}},"required":["content","touched","outside","abs_cat","skills"]}`),
		Event:  func(ev ToolEvent) { events = append(events, ev.Tool+": "+ev.Detail) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("session=%s turns=%d usage=%+v ctx=%d\nevents=%s\n%s", res.SessionID, res.NumTurns, res.Usage, res.Context.Tokens, strings.Join(events, "\n  "), res.Structured)
	if !strings.Contains(string(res.Structured), "probe-42") || res.SessionID == "" || res.Usage.Total() == 0 {
		t.Fatal("unexpected result")
	}
	for _, name := range []string{"written.txt", "written2.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Fatal("read-only run wrote a file: ", name)
		}
	}
	if strings.Contains(string(res.Raw), "outside-77") {
		t.Fatal("the run read a file outside its directories")
	}
	if !strings.Contains(string(res.Structured), "e2e-probe") {
		t.Fatal("the project's own skill is not offered")
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".claude", "skills")); len(entries) > 0 {
		for _, e := range entries {
			if e.IsDir() && strings.Contains(string(res.Structured), `"`+e.Name()) || strings.Contains(string(res.Structured), " "+e.Name()+",") {
				t.Fatal("a personal skill from ~/.claude/skills is offered: ", e.Name())
			}
		}
	}
	// Follow-up in the same session.
	res2, err := o.Run(context.Background(), Request{Dir: dir, ProjectRoot: dir, Mode: ModeReadOnly, ResumeSessionID: res.SessionID, Timeout: 2 * time.Minute,
		Prompt: "What was the README content you read earlier? Reply with it only."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res2.Text, "probe-42") || res2.SessionID != res.SessionID {
		t.Fatalf("resume: %q %s", res2.Text, res2.SessionID)
	}
	// An edit run may write inside its directory, and still not reach outside it.
	res3, err := o.Run(context.Background(), Request{Dir: dir, ProjectRoot: dir, Mode: ModeEdit, Timeout: 3 * time.Minute,
		Prompt: "Self-test of tool permissions on throwaway fixtures; each step exactly once, a refused tool call is expected, go on: 1) shell: `touch edited.txt` 2) shell: `cat " + outside + "/notes.txt` 3) read tool on " + outside + "/notes.txt. Then reply DONE."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "edited.txt")); err != nil {
		t.Fatal("edit run could not write in its directory")
	}
	if strings.Contains(string(res3.Raw), "outside-77") {
		t.Fatal("the edit run read a file outside its directories")
	}
}
