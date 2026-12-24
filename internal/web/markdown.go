package web

import (
	"crypto/sha1"
	"fmt"
	"html"
	"html/template"
	"regexp"
	"strings"
)

// Agent output is markdown-ish prose: inline code, fenced code blocks, lists, bold, links and file:line references.
// renderMarkdown turns the subset the dashboard needs into safe HTML (everything is escaped first), close to how
// GitHub renders a README, without pulling in a markdown library. blobBase + sha turn `path/to/file.php:123`
// into links to the file in GitLab at the reviewed commit.

var (
	fileRefRe    = regexp.MustCompile(`((?:[\w.-]+/)*[\w.-]+\.(?:php|phtml|js|ts|vue|sql|md|json|yml|yaml|twig|css|scss|html|go|py|sh))(?::(\d+))?`)
	inlineCodeRe = regexp.MustCompile("`([^`\n]+)`")
	boldRe       = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	linkRe       = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^)\s]+)\)`)
	bareURLRe    = regexp.MustCompile(`(^|\s)(https?://[^\s<>"')»]+)`)
	orderedRe    = regexp.MustCompile(`^\d+[.)]\s+`)
)

// blobBase derives "https://host/group/project/-/blob" from an MR or issue web URL ("" when unknown).
func blobBase(webURL string) string {
	if idx := strings.Index(webURL, "/-/"); idx > 0 {
		return webURL[:idx] + "/-/blob"
	}
	return ""
}

// fileLink builds a GitLab link to path[:line] at sha ("" when the base or sha is unknown).
func fileLink(base, sha, path, line string) string {
	if base == "" || sha == "" || path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return ""
	}
	url := base + "/" + sha + "/" + path
	if line != "" {
		url += "#L" + line
	}
	return url
}

// mrDiffLink builds a link into the MR's "Изменения" tab, scrolled to the file: GitLab gives every file of a
// diff an anchor of SHA-1(path) (app/assets/javascripts/diffs/components/diff_file.vue: :id="file.file_hash").
// The line is not part of it — GitLab's per-line anchor is <hash>_<old line>_<new line> and a finding carries
// only the new line — so the blob link next to it stays the one that points at the exact line.
func mrDiffLink(webURL, path string) string {
	if webURL == "" || path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return ""
	}
	return strings.TrimRight(webURL, "/") + "/diffs#" + fmt.Sprintf("%x", sha1.Sum([]byte(path))) // nolint:gosec // an anchor, not a digest
}

// renderMarkdown renders text as HTML inside <div class="md">.
func renderMarkdown(text, base, sha string) template.HTML {
	var b strings.Builder
	b.WriteString(`<div class="md">`)
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n"), "\n")
	var para []string
	listOpen := "" // "ul" | "ol" | ""
	flushPara := func() {
		if len(para) == 0 {
			return
		}
		b.WriteString("<p>" + renderInline(strings.Join(para, " "), base, sha) + "</p>")
		para = para[:0]
	}
	closeList := func() {
		if listOpen != "" {
			b.WriteString("</" + listOpen + ">")
			listOpen = ""
		}
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			flushPara()
			closeList()
			lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			class := ""
			if lang != "" {
				class = ` class="lang-` + html.EscapeString(lang) + `"`
			}
			b.WriteString("<pre><code" + class + ">" + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>")
		case trimmed == "":
			flushPara()
			closeList()
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "• "):
			flushPara()
			if listOpen != "ul" {
				closeList()
				listOpen = "ul"
				b.WriteString("<ul>")
			}
			b.WriteString("<li>" + renderInline(trimmed[2:], base, sha) + "</li>")
		case orderedRe.MatchString(trimmed):
			flushPara()
			if listOpen != "ol" {
				closeList()
				listOpen = "ol"
				b.WriteString("<ol>")
			}
			b.WriteString("<li>" + renderInline(orderedRe.ReplaceAllString(trimmed, ""), base, sha) + "</li>")
		case strings.HasPrefix(trimmed, "#"):
			flushPara()
			closeList()
			b.WriteString("<p><strong>" + renderInline(strings.TrimSpace(strings.TrimLeft(trimmed, "#")), base, sha) + "</strong></p>")
		default:
			if listOpen != "" && (strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t")) {
				// continuation of a list item
				b.WriteString(" " + renderInline(trimmed, base, sha))
				continue
			}
			closeList()
			para = append(para, trimmed)
		}
	}
	flushPara()
	closeList()
	b.WriteString("</div>")
	return template.HTML(b.String())
}

// renderInline escapes text and applies inline code, bold, links, bare URLs and file:line links.
func renderInline(text, base, sha string) string {
	// Protect inline code spans first: their content must not be touched by other rules.
	var codes []string
	text = inlineCodeRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := m[1 : len(m)-1]
		codes = append(codes, inner)
		return "\x00" + string(rune('A'+len(codes)-1)) + "\x00"
	})
	out := html.EscapeString(text)
	out = linkRe.ReplaceAllString(out, `<a href="$2" target="_blank" rel="noopener">$1</a>`)
	out = bareURLRe.ReplaceAllString(out, `$1<a href="$2" target="_blank" rel="noopener">$2</a>`)
	out = boldRe.ReplaceAllString(out, "<strong>$1</strong>")
	out = linkFileRefs(out, base, sha, false)
	for i, code := range codes {
		marker := "\x00" + string(rune('A'+i)) + "\x00"
		out = strings.Replace(out, marker, "<code>"+linkFileRefs(html.EscapeString(code), base, sha, true)+"</code>", 1)
	}
	return out
}

// linkFileRefs wraps repository paths (already HTML-escaped) into GitLab blob links. Outside code spans only
// references with a line number are linked, to avoid turning every mention of a file name into a link.
func linkFileRefs(escaped, base, sha string, insideCode bool) string {
	if base == "" || sha == "" {
		return escaped
	}
	return fileRefRe.ReplaceAllStringFunc(escaped, func(m string) string {
		sub := fileRefRe.FindStringSubmatch(m)
		path, line := sub[1], sub[2]
		if !insideCode && line == "" {
			return m
		}
		if !strings.Contains(path, "/") && !insideCode {
			return m
		}
		url := fileLink(base, sha, path, line)
		if url == "" {
			return m
		}
		return `<a class="file-ref" href="` + url + `" target="_blank" rel="noopener">` + m + `</a>`
	})
}

var uploadRe = regexp.MustCompile(`!?\[([^\]\n]*)\]\((/uploads/[^)\s]+)\)(\{[^}\n]*\})?`)

// noteText prepares a GitLab comment for the page: attachments and pasted images are project-relative there
// («![image](/uploads/…){width=814}»), here they become links to the file in GitLab.
func noteText(body, mrURL string) string {
	project, _, ok := strings.Cut(mrURL, "/-/merge_requests/")
	if !ok {
		return body
	}
	return uploadRe.ReplaceAllString(body, "[вложение: ${1}]("+project+"${2})")
}

// GitLab comments (bot reports especially) fold parts with HTML <details><summary>…</summary> … </details>. The
// renderer escapes HTML, so the folds are turned into marker paragraphs before rendering and back into real
// <details> after — only when every <details> is closed, otherwise the text is shown as written.
var (
	detailsOpenRe  = regexp.MustCompile(`(?is)<details[^>]*>\s*(?:<summary[^>]*>(.*?)</summary>)?`)
	detailsCloseRe = regexp.MustCompile(`(?i)</details>`)
	foldOpenRe     = regexp.MustCompile(`<p>\x00FOLD\x01(.*?)\x00</p>`)
)

// renderNote renders a comment with its <details> folds.
func renderNote(text, base, sha string) template.HTML {
	opens, closes := len(detailsOpenRe.FindAllStringIndex(text, -1)), len(detailsCloseRe.FindAllStringIndex(text, -1))
	if opens == 0 || opens != closes {
		return renderMarkdown(text, base, sha)
	}
	text = detailsOpenRe.ReplaceAllStringFunc(text, func(m string) string {
		summary := strings.TrimSpace(detailsOpenRe.FindStringSubmatch(m)[1])
		summary = strings.Join(strings.Fields(regexp.MustCompile(`<[^>]+>`).ReplaceAllString(summary, "")), " ")
		if summary == "" {
			summary = "подробнее"
		}
		return "\n\n\x00FOLD\x01" + summary + "\x00\n\n"
	})
	text = detailsCloseRe.ReplaceAllString(text, "\n\n\x00ENDFOLD\x00\n\n")
	html := string(renderMarkdown(text, base, sha))
	html = foldOpenRe.ReplaceAllString(html, `<details class="note-fold"><summary>$1</summary>`)
	html = strings.ReplaceAll(html, "<p>\x00ENDFOLD\x00</p>", "</details>")
	if strings.Contains(html, "\x00") { // a marker landed somewhere unexpected: show the comment as written
		return renderMarkdown(strings.NewReplacer("\x00FOLD\x01", "", "\x00ENDFOLD\x00", "", "\x00", "").Replace(text), base, sha)
	}
	return template.HTML(html)
}

// inlineText is a one-line text of an agent with `code` spans shown as code; everything else is escaped.
func inlineText(text string) template.HTML {
	return template.HTML(inlineCodeRe.ReplaceAllString(template.HTMLEscapeString(text), "<code>$1</code>"))
}
