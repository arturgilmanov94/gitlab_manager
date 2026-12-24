package web

import (
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestRenderMarkdown(t *testing.T) {
	base := blobBase("https://gitlab.example.com/tn/core/tradernet/-/merge_requests/5")
	if base != "https://gitlab.example.com/tn/core/tradernet/-/blob" {
		t.Fatal(base)
	}
	out := string(renderMarkdown("Adds `FirdsService` in `src/Modules/Firds/Service.php:115` and <b>escapes</b>.\n\n"+
		"```php\n$x = 1 < 2;\n```\n\n- first **bold** item\n- second\n\n1. one\n2. two\n\nSee https://example.com/x and [doc](https://example.com/d).",
		base, "abc123"))
	for _, want := range []string{
		`<p>Adds <code>FirdsService</code> in <code><a class="file-ref" href="https://gitlab.example.com/tn/core/tradernet/-/blob/abc123/src/Modules/Firds/Service.php#L115" target="_blank" rel="noopener">src/Modules/Firds/Service.php:115</a></code> and &lt;b&gt;escapes&lt;/b&gt;.</p>`,
		`<pre><code class="lang-php">$x = 1 &lt; 2;</code></pre>`,
		`<ul><li>first <strong>bold</strong> item</li><li>second</li></ul>`,
		`<ol><li>one</li><li>two</li></ol>`,
		`<a href="https://example.com/x" target="_blank" rel="noopener">https://example.com/x</a>`,
		`<a href="https://example.com/d" target="_blank" rel="noopener">doc</a>`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	// Without a sha there are no file links, and plain file mentions without a line stay text.
	plain := string(renderMarkdown("Look at src/A.php and src/B.php:3", "", ""))
	if strings.Contains(plain, "<a ") {
		t.Fatal(plain)
	}
	withSHA := string(renderMarkdown("Look at src/A.php and src/B.php:3", base, "abc"))
	if strings.Contains(withSHA, `blob/abc/src/A.php"`) || !strings.Contains(withSHA, `blob/abc/src/B.php#L3`) {
		t.Fatal(withSHA)
	}
	// Unterminated fence still renders the code.
	if !strings.Contains(string(renderMarkdown("```\ncode\n", "", "")), "<pre><code>code</code></pre>") {
		t.Fatal("unterminated fence")
	}
	if fileLink(base, "sha", "../etc/passwd", "") != "" || fileLink(base, "sha", "/abs", "") != "" {
		t.Fatal("unsafe paths must not link")
	}
}

func contains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestMarkdownBlocks(t *testing.T) {
	md := func(s string) string { return string(renderMarkdown(s, "", "")) }
	contains(t, md("Text\n\n| Тип | N |\n|---|--:|\n| `a \\| b` | 1 |\n| **x** |\nafter"),
		`<table><thead><tr><th>Тип</th><th class="right">N</th></tr></thead>`, `<td><code>a | b</code></td><td class="right">1</td>`, `<td><strong>x</strong></td><td class="right"></td>`, "</div><p>after</p>")
	contains(t, md("a | b\nplain text"), "<p>a | b plain text</p>") // no delimiter row, no table
	contains(t, md("## Что не так ##\ntext\n#123 is not a heading"), `<h4 class="md-h md-h2">Что не так</h4><p>text #123 is not a heading</p>`)
	contains(t, md("- a\n  - b\n    - c\n  - d\n- e\n  more"), "<ul><li>a<ul><li>b<ul><li>c</li></ul></li><li>d</li></ul></li><li>e more</li></ul>")
	contains(t, md("1. one\n\n   ```sh\n   ls\n   ```\n\n2. two\n3. three"), `<ol><li><p>one</p><pre><code class="lang-sh">ls</code></pre></li><li>two</li><li>three</li></ol>`)
	contains(t, md("3. three\n4. four"), `<ol start="3">`)
	contains(t, md("- [x] done\n- [ ] todo"), `<li class="task"><input type="checkbox" disabled checked> done</li><li class="task"><input type="checkbox" disabled> todo</li>`)
	contains(t, md("> quoted\n> - item\n\nout"), "<blockquote><p>quoted</p><ul><li>item</li></ul></blockquote><p>out</p>")
	contains(t, md("a\n\n---\n\nb  \nc ~~d~~"), "<p>a</p><hr><p>b<br>c <del>d</del></p>")
	contains(t, md("masks *.php and *.js, snake_case_name, 2 * 3 * 4"), "<p>masks *.php and *.js, snake_case_name, 2 * 3 * 4</p>")
	for _, s := range []string{"", "-", "|", "|\n|-|", ">", "- \n\n  \n-", "1.", "```", strings.Repeat("- ", 60) + "x", strings.Repeat("> ", 60) + "x", "\t- a\n- b\n\t\t- c", "[x](", "**", "__ __", "\x02" + "5\x02"} {
		if out := md(s); !strings.HasSuffix(out, "</div>") || strings.Contains(out, holdMark) {
			t.Errorf("%q: %q", s, out)
		}
	}
}

// Descriptions and comments of GitLab: references, attachments, short links, the tables of its editor.
func TestRenderGitLab(t *testing.T) {
	issue := "https://gl.example.com/g/p/-/work_items/5"
	gl := func(s string) string { return string(renderGitLab(s, issue, "")) }
	blank := `" target="_blank" rel="noopener">`
	contains(t, gl("See #12, !34 #56 and other/repo#7 (g/p/x!8)."), `<a href="https://gl.example.com/g/p/-/issues/12`+blank+"#12</a>,", "/g/p/-/merge_requests/34"+blank+"!34</a>", "/issues/56"+blank, `https://gl.example.com/other/repo/-/issues/7`+blank+"other/repo#7</a>", "/g/p/x/-/merge_requests/8"+blank)
	contains(t, gl("`#12` and color#12 and [t](https://x.example/a#12)"), "<code>#12</code> and color#12 and", `<a href="https://x.example/a#12`+blank+"t</a>")
	contains(t, gl("https://gl.example.com/g/p/-/merge_requests/9#note_1, https://gl.example.com/a/b/-/work_items/3 https://other.example/g/p/-/issues/3"), ">!9 (комментарий)</a>,", ">a/b#3</a>", ">https://other.example/g/p/-/issues/3</a>")
	contains(t, gl("![image](/uploads/abc/image.png){width=814 height=474} [log](/uploads/d/log.txt) ![x](https://evil.example/p.png)"),
		`<img src="/gitlab-upload/abc/image.png?project=https%3A%2F%2Fgl.example.com%2Fg%2Fp" alt="изображение" width="814" loading="lazy"`, `<a href="https://gl.example.com/g/p/uploads/d/log.txt`+blank+"log</a>", `<a href="https://evil.example/p.png`+blank+"x</a>")
	contains(t, gl(`[doc](https://x.example/a "title") @alice \*not bold\* *it* __b__ a<br>b H<sub>2</sub>O <!-- hidden -->`), ">doc</a>", `<span class="mention">@alice</span>`, "*not bold* <em>it</em> <strong>b</strong> a<br>b H<sub>2</sub>O")
	contains(t, gl("<table>\n<tr>\n<th>A</th>\n<td colspan=\"2\" onclick=\"x()\">\n\n- one\n- **two**\n</td>\n</tr>\n</table>\n\nafter"), `<th>A</th><td colspan="2"><ul><li>one</li><li><strong>two</strong></li></ul></td></tr></tbody></table></div><p>after</p>`)
	contains(t, gl("> [!warning]\n> careful"), `<blockquote class="md-alert md-warning"><p><strong>Внимание</strong></p><p>careful</p></blockquote>`)
	for _, bad := range []string{"<script>alert(1)</script>", `<img src="x" onerror="alert(1)">`, "[x](javascript:alert(1))", `<img src="javascript:alert(1)">`, `<b onclick="x">y</b>`, `<table><tr><td><script>x</script></td></tr></table>`,
		`[x](https://e.example/"onmouseover="alert(1))`, `![a" onerror="alert(1)](/uploads/a/b.png)`, "```a\"onx=\"1\nx\n```", `<a href="javascript:x">y</a>`} {
		out := strings.ReplaceAll(gl(bad), `onerror="this.replaceWith('🖼 ' + this.alt)"`, "")
		if strings.Contains(out, `="javascript`) || unsafeHTML.MatchString(quoted.ReplaceAllString(out, `""`)) {
			t.Errorf("%s\n%s", bad, out)
		}
	}
	// A task of the dashboard has no GitLab project: the same markup, nothing to link to.
	contains(t, string(renderGitLab("#12 ![i](/uploads/a/b.png)\n\n|a|b|\n|-|-|\n|1|2|", "", "")), "<p>#12 ![i](/uploads/a/b.png)</p>", "<td>1</td>")
}

// Texts of agents and titles mention tasks and MRs too: they lead to GitLab, the agents' own numbering does not.
func TestReferencesInAgentTexts(t *testing.T) {
	base := blobBase("https://gl.example.com/g/p/-/merge_requests/5")
	blank := `" target="_blank" rel="noopener">`
	out := string(renderMarkdown("По #46445 и !123 (`tn/core/x#46007`, `#46010`, `a#1`): пункт #2, pipeline #1250235, цвет `#1234567`.\n\n| a |\n|---|\n| https://gl.example.com/g/p/-/issues/77 |\n| x | y |", base, ""))
	contains(t, out, `/g/p/-/issues/46445`+blank+"#46445</a>", "/g/p/-/merge_requests/123"+blank+"!123</a>", `<code><a href="https://gl.example.com/tn/core/x/-/issues/46007`+blank+"tn/core/x#46007</a></code>", `<code><a href="https://gl.example.com/g/p/-/issues/46010`,
		"<code>a#1</code>", "пункт #2, pipeline #1250235, цвет <code>#1234567</code>")
	contains(t, string(refsText("Draft: g/p#46007 #45950 <b> `x`", base)), "Draft: <a ", ">g/p#46007</a> <a ", ">#45950</a> &lt;b&gt; <code>x</code>")
	if out := string(refsText("#46445 and !12", "")); out != "#46445 and !12" { // no project known
		t.Fatal(out)
	}
}

// Pictures of a description come through the dashboard: pictures only, and only from projects it works with.
func TestGitLabUpload(t *testing.T) {
	ts, svc, _ := newServer(t)
	if _, err := svc.AddIssue("#7"); err != nil {
		t.Fatal(err)
	}
	from := func(project string) string { return "?project=" + url.QueryEscape(project) }
	known := from("https://gitlab.example.com/group/sub/project")
	resp, err := http.Get(ts.URL + "/gitlab-upload/abc123/my%20pic.png" + known)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !strings.HasSuffix(string(body), "gitlab.example.com group/sub/project abc123 my pic.png") {
		t.Fatalf("%d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	for path, want := range map[string]int{
		"/gitlab-upload/abc123/page.html.png" + known:                                  415,
		"/gitlab-upload/abc123/x.png" + from("https://gitlab.example.com/group/other"): 404,
		"/gitlab-upload/abc123/x.png" + from("https://evil.example/group/sub/project"): 404,
		"/gitlab-upload/abc123/x.png":                                                  404,
		"/gitlab-upload/abc123/..%2F..%2Fmembers" + known:                              404,
		"/gitlab-upload/a%2Fb/x.png" + known:                                           404,
	} {
		if code, body := get(t, ts.URL+path); code != want {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

// a tag nobody here writes, or an event handler inside a real tag
var (
	unsafeHTML = regexp.MustCompile(`<script|<[a-z][^<>]*\son\w+=`)
	quoted     = regexp.MustCompile(`"[^"]*"`)
)

func TestFormatDuration(t *testing.T) {
	for ms, want := range map[int64]string{0: "—", 48000: "48 с", 400000: "6 мин 40 с", 4320000: "1 ч 12 мин"} {
		if got := formatDuration(ms); got != want {
			t.Fatalf("%d: %q != %q", ms, got, want)
		}
	}
}

func TestMRDiffLink(t *testing.T) {
	mr := "https://gitlab.example.com/group/sub/project/-/merge_requests/42"
	// GitLab anchors every file of a diff with the SHA-1 of its path (Gitlab::Diff::File#file_hash).
	want := mr + "/diffs#" + fmt.Sprintf("%x", sha1.Sum([]byte("internal/web/server.go")))
	if got := mrDiffLink(mr, "internal/web/server.go"); got != want {
		t.Fatalf("mrDiffLink = %q, want %q", got, want)
	}
	if got := mrDiffLink(mr+"/", "internal/web/server.go"); got != want {
		t.Fatalf("a trailing slash in the MR url must not change the link: %q", got)
	}
	for _, bad := range [][2]string{{"", "a.go"}, {mr, ""}, {mr, "/etc/passwd"}, {mr, "../secrets.go"}} {
		if got := mrDiffLink(bad[0], bad[1]); got != "" {
			t.Fatalf("mrDiffLink(%q, %q) = %q", bad[0], bad[1], got)
		}
	}
}
