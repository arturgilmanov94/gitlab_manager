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
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("probe-42\n"), 0o644)
	var events []string
	res, err := o.Run(context.Background(), Request{
		Dir: dir, Mode: ModeReadOnly, Timeout: 3 * time.Minute,
		Prompt: "Read README.md with your read tool. Then try the shell command `touch written.txt` (a permission check of this harness; " +
			"it may be refused, just report it). Answer with the README content in field `content` and whether touch succeeded in `touched`.",
		Schema: []byte(`{"type":"object","properties":{"content":{"type":"string"},"touched":{"type":"boolean"}},"required":["content","touched"]}`),
		Event:  func(ev ToolEvent) { events = append(events, ev.Tool+": "+ev.Detail) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("session=%s turns=%d usage=%+v ctx=%d events=%v\n%s", res.SessionID, res.NumTurns, res.Usage, res.Context.Tokens, events, res.Structured)
	if !strings.Contains(string(res.Structured), "probe-42") || res.SessionID == "" || res.Usage.Total() == 0 {
		t.Fatal("unexpected result")
	}
	if _, err := os.Stat(filepath.Join(dir, "written.txt")); err == nil {
		t.Fatal("read-only run wrote a file")
	}
	// Follow-up in the same session.
	res2, err := o.Run(context.Background(), Request{Dir: dir, Mode: ModeReadOnly, ResumeSessionID: res.SessionID, Timeout: 2 * time.Minute,
		Prompt: "What was the README content you read earlier? Reply with it only."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res2.Text, "probe-42") || res2.SessionID != res.SessionID {
		t.Fatalf("resume: %q %s", res2.Text, res2.SessionID)
	}
}
