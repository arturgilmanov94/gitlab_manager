package prompts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Read-only prompts carry the short-comment rules and, when the file exists, the developer's own style.
func TestCommentStyleRule(t *testing.T) {
	defer func(old string) { CommentStyleFile = old }(CommentStyleFile)
	CommentStyleFile = filepath.Join(t.TempDir(), "style.md")
	if r := readOnlyRules(); !strings.Contains(r, "GITLAB COMMENT STYLE") || strings.Contains(r, "developer's comment style") {
		t.Fatalf("no file: %s", r)
	}
	if err := os.WriteFile(CommentStyleFile, []byte("пишу коротко, без воды\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := readOnlyRules(); !strings.Contains(r, "--- developer's comment style ---\nпишу коротко, без воды\n--- end ---") {
		t.Fatalf("with file: %s", r)
	}
	if !strings.Contains(string(ReviewSchema), `"comment"`) {
		t.Fatal("findings must have a comment field")
	}
}

// Every schema handed to an agent is valid JSON whose `required` names existing properties.
func TestSchemasAreConsistent(t *testing.T) {
	for name, raw := range map[string][]byte{"plan": PlanSchema, "bug": BugSchema, "implement": ImplementSchema, "stand": StandSchema,
		"review": ReviewSchema, "verify": VerifySchema, "task review": TaskReviewSchema, "task verify": TaskVerifySchema} {
		var check func(path string, v map[string]any)
		check = func(path string, v map[string]any) {
			props, _ := v["properties"].(map[string]any)
			required, _ := v["required"].([]any)
			if len(props) != len(required) {
				t.Errorf("%s%s: %d properties, %d required", name, path, len(props), len(required))
			}
			for _, r := range required {
				if props[r.(string)] == nil {
					t.Errorf("%s%s: required %q has no property", name, path, r)
				}
			}
			for key, p := range props {
				child := p.(map[string]any)
				if items, ok := child["items"].(map[string]any); ok && items["type"] == "object" {
					check(path+"."+key, items)
				}
			}
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		check("", schema)
	}
	for _, s := range [][]byte{TaskReviewSchema, TaskVerifySchema} {
		if !strings.Contains(string(s), `"requirements", `) || strings.Count(string(s), `"requirements": {`) != 1 {
			t.Fatalf("%s", s)
		}
	}
}
