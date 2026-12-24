package web

import (
	"crypto/sha1"
	"fmt"
	"html/template"
	"regexp"
	"strings"
)

// Agent output and GitLab texts are markdown. renderMarkdown turns the subset the dashboard needs into safe HTML without
// pulling in a markdown library: headings, paragraphs, nested lists and task lists, tables, quotes, fenced code, bold,
// links. Everything a text says is escaped, only tags written here reach the page. blobBase + sha turn
// `path/to/file.php:123` into links to the file in GitLab at the reviewed commit. renderGitLab adds what only GitLab
// texts have: attachments, #12 / !12 references, <details>, HTML tables.

var (
	fileRefRe    = regexp.MustCompile(`((?:[\w.-]+/)*[\w.-]+\.(?:php|phtml|js|ts|vue|sql|md|json|yml|yaml|twig|css|scss|html|go|py|sh))(?::(\d+))?`)
	inlineCodeRe = regexp.MustCompile("`([^`\n]+)`")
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
	return textRenderer(base, sha).render(text)
}

// textRenderer renders what agents write. base also tells the GitLab project their #12345 and !123 belong to.
func textRenderer(base, sha string) *mdRenderer {
	return &mdRenderer{base: base, sha: sha, project: strings.TrimSuffix(base, "/-/blob")}
}

// refsText is a line of text (a title, a question) with its code spans and links to the tasks and MRs it mentions.
func refsText(text, base string) template.HTML {
	return template.HTML(textRenderer(base, "").inline(strings.NewReplacer(holdMark, "", breakMark, "").Replace(text)))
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

// inlineText is a one-line text of an agent with `code` spans shown as code; everything else is escaped.
func inlineText(text string) template.HTML {
	return template.HTML(inlineCodeRe.ReplaceAllString(template.HTMLEscapeString(text), "<code>$1</code>"))
}
