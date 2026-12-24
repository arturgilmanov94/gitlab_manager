package web

import (
	"html"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	codeSpanRe = regexp.MustCompile("``(.+?)``|`([^`\n]+)`")
	escapeRe   = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")
	linkRe     = regexp.MustCompile(`(!?)\[((?:[^\[\]\n]|\[[^\[\]\n]*\])*)\]\(\s*<?((?:[^()\s<>]|\([^()\s]*\))+)>?(?:\s+(?:"[^"\n]*"|'[^'\n]*'))?\s*\)(\{[^}\n]*\})?`)
	angleURLRe = regexp.MustCompile(`<(https?://[^>\s]+)>`)
	bareURLRe  = regexp.MustCompile(`(^|[\s(*>,;«"\x03])(https?://[^\s<>"')»\x02\x03]+)`)
	gitlabRef  = regexp.MustCompile(`(^|[\s(\[,;:«"/\x03])((?:[A-Za-z0-9_][\w.-]*/)+[A-Za-z0-9_][\w.-]*)?([#!])(\d{1,6})(\+s?)?($|[^\p{L}\p{N}_])`)
	mentionRe  = regexp.MustCompile(`(^|[\s(,\x03])@([A-Za-z0-9_](?:[\w.-]*[A-Za-z0-9_])?)`)
	gitlabURL  = regexp.MustCompile(`^(https?://[^/]+)/(.+?)/-/(issues|work_items|merge_requests)/(\d+)(#note_\d+)?$`)
	imgTagRe   = regexp.MustCompile(`(?i)<img\b[^>]*?\bsrc="([^"\s]+)"[^>]*>`)
	widthRe    = regexp.MustCompile(`\bwidth="?(\d{1,4})(%?)`)
	commentRe  = regexp.MustCompile(`(?s)<!--.*?-->`)

	boldRe       = regexp.MustCompile(`\*\*([^\s*](?:.*?[^\s])?)\*\*`)
	boldLowRe    = regexp.MustCompile(`(^|[^\p{L}\p{N}_])__([^\s_](?:.*?[^\s_])?)__($|[^\p{L}\p{N}_])`)
	italicRe     = regexp.MustCompile(`(^|[^\p{L}\p{N}_*])\*([^\s*](?:[^*]*[^\s*])?)\*($|[^\p{L}\p{N}_*])`)
	italicLowRe  = regexp.MustCompile(`(^|[^\p{L}\p{N}_])_([^\s_](?:[^_]*[^\s_])?)_($|[^\p{L}\p{N}_])`)
	strikeRe     = regexp.MustCompile(`~~([^\s~](?:.*?[^\s~])?)~~`)
	brTagRe      = regexp.MustCompile(`(?i)&lt;br\s*/?&gt;`)
	inlineTags   = []string{"b", "strong", "i", "em", "u", "s", "del", "ins", "sub", "sup", "kbd", "mark"}
	inlineTagRes = func() (out []*regexp.Regexp) {
		for _, tag := range inlineTags {
			out = append(out, regexp.MustCompile(`(?i)&lt;`+tag+`&gt;(.*?)&lt;/`+tag+`&gt;`))
		}
		return out
	}()
)

// holder keeps finished HTML out of the way of the rules that follow.
type holder []string

func (h *holder) hold(html string) string {
	*h = append(*h, html)
	return holdMark + strconv.Itoa(len(*h)-1) + holdMark
}

// release puts the pieces back: a later one may contain an earlier one, never the other way round.
func (h holder) release(text string) string {
	for i := len(h) - 1; i >= 0; i-- {
		text = strings.Replace(text, holdMark+strconv.Itoa(i)+holdMark, h[i], 1)
	}
	return text
}

func anchor(url, label string) string {
	return `<a href="` + html.EscapeString(url) + `" target="_blank" rel="noopener">` + label + `</a>`
}

// inline renders the text of one block: code spans, links and references first, then everything left is escaped and
// gets its emphasis and file links.
func (r *mdRenderer) inline(text string) string {
	var h holder
	text = codeSpanRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := codeSpanRe.FindStringSubmatch(m)
		code := sub[2]
		if sub[1] != "" {
			code = strings.TrimSpace(sub[1])
		}
		if ref := r.references(code, 4, &h); gitlabRef.FindString(code) == code && ref != code { // a reference in backticks
			return h.hold("<code>" + ref + "</code>")
		}
		return h.hold("<code>" + linkFileRefs(html.EscapeString(code), r.base, r.sha, true) + "</code>")
	})
	if r.gitlab {
		text = imgTagRe.ReplaceAllStringFunc(text, func(m string) string {
			if out, ok := r.image(imgTagRe.FindStringSubmatch(m)[1], "", m); ok {
				return h.hold(out)
			}
			return m
		})
		text = escapeRe.ReplaceAllStringFunc(text, func(m string) string { return h.hold(html.EscapeString(m[1:])) })
	}
	text = linkRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := linkRe.FindStringSubmatch(m)
		if sub[1] != "" {
			if out, ok := r.image(sub[3], sub[2], sub[4]); ok {
				return h.hold(out)
			}
		}
		url := r.absolute(sub[3])
		if url == "" {
			return m
		}
		label := r.emphasis(html.EscapeString(sub[2]))
		if label == "" {
			label = html.EscapeString(url)
		}
		return h.hold(anchor(url, label)) + strings.Repeat(sub[4], btoi(!r.gitlab))
	})
	text = angleURLRe.ReplaceAllStringFunc(text, func(m string) string {
		url := m[1 : len(m)-1]
		return h.hold(anchor(url, r.shortURL(url)))
	})
	text = bareURLRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := bareURLRe.FindStringSubmatch(m)
		url := strings.TrimRight(sub[2], ".,;:!?*_")
		return sub[1] + h.hold(anchor(url, r.shortURL(url))) + sub[2][len(url):]
	})
	digits := 4
	if r.gitlab {
		digits = 1
	}
	text = r.references(text, digits, &h)
	if r.gitlab && r.project != "" {
		text = mentionRe.ReplaceAllStringFunc(text, func(m string) string {
			sub := mentionRe.FindStringSubmatch(m)
			return sub[1] + h.hold(`<span class="mention">@`+html.EscapeString(sub[2])+`</span>`)
		})
	}
	out := r.emphasis(linkFileRefs(html.EscapeString(text), r.base, r.sha, false))
	return h.release(strings.ReplaceAll(out, breakMark, "<br>"))
}

// references links #12, !12 and group/project#12 to GitLab. Agents also number their own things (#1, #2, a pipeline
// #1250235), so in their texts and in code a bare # needs the length of a task number (digits).
func (r *mdRenderer) references(text string, digits int, h *holder) string {
	if r.project == "" {
		return text
	}
	for range 2 { // neighbours share the separator between them
		text = gitlabRef.ReplaceAllStringFunc(text, func(m string) string {
			sub := gitlabRef.FindStringSubmatch(m)
			if sub[2] == "" && sub[3] == "#" && len(sub[4]) < digits {
				return m
			}
			project, kind := r.project, "issues"
			if sub[2] != "" {
				project = r.host() + "/" + sub[2]
			}
			if sub[3] == "!" {
				kind = "merge_requests"
			}
			return sub[1] + h.hold(anchor(project+"/-/"+kind+"/"+sub[4], html.EscapeString(sub[2]+sub[3]+sub[4]))) + sub[6]
		})
	}
	return text
}

func btoi(v bool) int {
	if v {
		return 1
	}
	return 0
}

// emphasis works on escaped text. Italics only in GitLab texts: agents write masks like *.php without quoting them.
func (r *mdRenderer) emphasis(out string) string {
	out = boldRe.ReplaceAllString(out, "<strong>$1</strong>")
	out = strikeRe.ReplaceAllString(out, "<del>$1</del>")
	if !r.gitlab {
		return out
	}
	out = boldLowRe.ReplaceAllString(out, "$1<strong>$2</strong>$3")
	out = italicRe.ReplaceAllString(out, "$1<em>$2</em>$3")
	out = italicLowRe.ReplaceAllString(out, "$1<em>$2</em>$3")
	out = brTagRe.ReplaceAllString(out, "<br>")
	for i, re := range inlineTagRes {
		out = re.ReplaceAllString(out, "<"+inlineTags[i]+">$1</"+inlineTags[i]+">")
	}
	return out
}

// host is the GitLab address of the project ("https://gitlab.example.com").
func (r *mdRenderer) host() string {
	if i := strings.Index(r.project, "://"); i >= 0 {
		if j := strings.Index(r.project[i+3:], "/"); j >= 0 {
			return r.project[:i+3+j]
		}
	}
	return r.project
}

// absolute makes the target of a link openable: http(s) as it is, a path of GitLab with its host ("" = not a link).
func (r *mdRenderer) absolute(target string) string {
	switch {
	case strings.HasPrefix(target, "https://"), strings.HasPrefix(target, "http://"):
		return target
	case r.project == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//"):
		return ""
	case strings.HasPrefix(target, "/uploads/"):
		return r.project + target
	}
	return r.host() + target
}

// image shows a picture attached in the project's GitLab, read through the dashboard (uploadSrc); one from anywhere else
// stays a link, the page does not call strangers. ok is false when the target is no address at all.
func (r *mdRenderer) image(target, alt, attrs string) (string, bool) {
	url := r.absolute(target)
	if url == "" {
		return "", false
	}
	if alt == "" || alt == "image" {
		alt = "изображение"
	}
	alt = html.EscapeString(alt)
	src := r.uploadSrc(url)
	if src == "" {
		return anchor(url, alt), true
	}
	size := ""
	if m := widthRe.FindStringSubmatch(attrs); m != nil {
		size = ` width="` + m[1] + m[2] + `"`
	}
	return anchor(url, `<img src="`+html.EscapeString(src)+`" alt="`+alt+`"`+size+` loading="lazy" onerror="this.replaceWith('🖼 ' + this.alt)">`), true
}

var uploadPathRe = regexp.MustCompile(`^/uploads/([0-9a-zA-Z]+)/([^/?#]+)$`)

// uploadSrc is the dashboard's address of an attachment of the project ("" = not one). GitLab gives attachments of a
// closed project only to its own pages, so the browser cannot load them from here directly.
func (r *mdRenderer) uploadSrc(target string) string {
	if r.project == "" {
		return ""
	}
	path, ok := strings.CutPrefix(target, r.project)
	m := uploadPathRe.FindStringSubmatch(path)
	if !ok || m == nil {
		return ""
	}
	name, err := url.PathUnescape(m[2])
	if err != nil {
		return ""
	}
	return "/gitlab-upload/" + m[1] + "/" + url.PathEscape(name) + "?project=" + url.QueryEscape(r.project)
}

// gitlabUpload hands out a picture attached to a description or a comment. Pictures only, and only of projects whose
// tasks or MRs are here: the dashboard is no way into the rest of GitLab.
func (s *Server) gitlabUpload(w http.ResponseWriter, r *http.Request) {
	project, err := url.Parse(r.URL.Query().Get("project"))
	if err != nil || project.Host == "" {
		http.NotFound(w, r)
		return
	}
	path, secret, name := strings.Trim(project.Path, "/"), r.PathValue("secret"), r.PathValue("name")
	if !uploadPathRe.MatchString("/uploads/"+secret+"/x") || strings.ContainsAny(name, "/\\") || !s.svc.DB.KnowsProject(project.Host, path) {
		http.NotFound(w, r)
		return
	}
	data, err := s.svc.GitLab.Upload(project.Host, path, secret, name)
	if err != nil {
		http.Error(w, "GitLab: "+err.Error(), http.StatusBadGateway)
		return
	}
	kind := http.DetectContentType(data)
	if !strings.HasPrefix(kind, "image/") {
		http.Error(w, "not a picture", http.StatusUnsupportedMediaType)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = w.Write(data)
}

// shortURL is the text of a bare link: an issue or MR of the same GitLab reads «!12» or «group/project#12», as there.
func (r *mdRenderer) shortURL(url string) string {
	m := gitlabURL.FindStringSubmatch(url)
	if r.project == "" || m == nil || m[1] != r.host() {
		return html.EscapeString(url)
	}
	mark, path := "#", m[2]
	if m[3] == "merge_requests" {
		mark = "!"
	}
	if m[1]+"/"+path == r.project {
		path = ""
	}
	text := path + mark + m[4]
	if m[5] != "" {
		text += " (комментарий)"
	}
	return html.EscapeString(text)
}

// Texts in GitLab fold parts with HTML <details><summary>…</summary> … </details>. The renderer escapes HTML, so the
// folds are turned into marker paragraphs before rendering and back into real <details> after — only when every
// <details> is closed, otherwise the text is shown as written.
var (
	detailsOpenRe  = regexp.MustCompile(`(?is)<details[^>]*>\s*(?:<summary[^>]*>(.*?)</summary>)?`)
	detailsCloseRe = regexp.MustCompile(`(?i)</details>`)
	foldOpenRe     = regexp.MustCompile(`<p>\x00FOLD\x01(.*?)\x00</p>`)
	anyTagRe       = regexp.MustCompile(`<[^>]+>`)
)

// renderGitLab renders a description or a comment from GitLab. webURL is the issue or MR it belongs to ("" for a task of
// the dashboard: the same markup without references and attachments).
func renderGitLab(text, webURL, sha string) template.HTML {
	project, _, ok := strings.Cut(webURL, "/-/")
	if !ok {
		project = ""
	}
	r := &mdRenderer{base: blobBase(webURL), sha: sha, project: project, gitlab: true}
	text = commentRe.ReplaceAllString(strings.ReplaceAll(text, "\x00", ""), "")
	opens, closes := len(detailsOpenRe.FindAllStringIndex(text, -1)), len(detailsCloseRe.FindAllStringIndex(text, -1))
	if opens == 0 || opens != closes {
		return r.render(text)
	}
	folded := detailsOpenRe.ReplaceAllStringFunc(text, func(m string) string {
		summary := strings.TrimSpace(detailsOpenRe.FindStringSubmatch(m)[1])
		summary = strings.Join(strings.Fields(anyTagRe.ReplaceAllString(summary, "")), " ")
		if summary == "" {
			summary = "подробнее"
		}
		return "\n\n\x00FOLD\x01" + summary + "\x00\n\n"
	})
	folded = detailsCloseRe.ReplaceAllString(folded, "\n\n\x00ENDFOLD\x00\n\n")
	out := string(r.render(folded))
	out = foldOpenRe.ReplaceAllString(out, `<details class="note-fold"><summary>$1</summary>`)
	out = strings.ReplaceAll(out, "<p>\x00ENDFOLD\x00</p>", "</details>")
	if strings.Contains(out, "\x00") { // a marker landed somewhere unexpected: show the text as written
		return r.render(text)
	}
	return template.HTML(out)
}
