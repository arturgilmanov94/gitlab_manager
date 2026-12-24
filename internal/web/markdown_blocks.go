package web

import (
	"fmt"
	"html"
	"html/template"
	"regexp"
	"strings"
	"unicode/utf8"
)

// mdRenderer holds what links need. project is the web URL of the GitLab project the text comes from ("" = unknown);
// gitlab switches on the markup only people write there.
type mdRenderer struct {
	base, sha string
	project   string
	gitlab    bool
}

const (
	holdMark  = "\x02" // \x02<n>\x02 stands for a finished piece of HTML while the text around it is processed
	breakMark = "\x03" // a hard line break
)

var (
	headingRe    = regexp.MustCompile(`^(#{1,6})\s+(.*?)(?:\s+#+)?$`)
	ruleRe       = regexp.MustCompile(`^(?:(?:\*\s*){3,}|(?:-\s*){3,}|(?:_\s*){3,})$`)
	setextRe     = regexp.MustCompile(`^(?:=+|-{2,})$`)
	listItemRe   = regexp.MustCompile(`^(\s*)([-*+•]|\d{1,9}[.)])(?:(\s+)(.*))?$`)
	taskRe       = regexp.MustCompile(`^\[([ xX~])\]\s+`)
	tableDelimRe = regexp.MustCompile(`^\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?$`)
	fenceRe      = regexp.MustCompile("^(`{3,}|~{3,})\\s*([^`\\s]*)")
	alertRe      = regexp.MustCompile(`(?i)^\[!(note|tip|important|warning|caution)\]\s*(.*)$`)
)

func (r *mdRenderer) render(text string) template.HTML {
	text = strings.NewReplacer("\r\n", "\n", holdMark, "", breakMark, "").Replace(text)
	lines := strings.Split(strings.Trim(text, "\n"), "\n")
	return template.HTML(`<div class="md">` + r.blocks(lines, false, 0) + "</div>")
}

// indentOf is the width of the leading whitespace (a tab counts up to the next multiple of four).
func indentOf(line string) int {
	width := 0
	for _, c := range line {
		switch c {
		case ' ':
			width++
		case '\t':
			width += 4 - width%4
		default:
			return width
		}
	}
	return width
}

// dedent drops up to width columns of leading whitespace.
func dedent(line string, width int) string {
	at := 0
	for i, c := range line {
		if at >= width || (c != ' ' && c != '\t') {
			return line[i:]
		}
		if c == ' ' {
			at++
		} else {
			at += 4 - at%4
		}
	}
	return ""
}

func blank(line string) bool { return strings.TrimSpace(line) == "" }

func orderedMarker(marker string) bool { return marker[0] >= '0' && marker[0] <= '9' }

// blocks renders lines; tight leaves a paragraph without <p> (list items, cells). Nesting is bounded by depth.
func (r *mdRenderer) blocks(lines []string, tight bool, depth int) string {
	var b strings.Builder
	var para []string
	flush := func() {
		if len(para) == 0 {
			return
		}
		text := r.inline(joinLines(para))
		if tight {
			if b.Len() > 0 {
				b.WriteString(" ")
			}
			b.WriteString(text)
		} else {
			b.WriteString("<p>" + text + "</p>")
		}
		para = nil
	}
	if depth > 12 {
		return r.inline(joinLines(lines))
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		if m := fenceRe.FindStringSubmatch(trimmed); m != nil {
			flush()
			indent, code := indentOf(line), []string{}
			for i++; i < len(lines); i++ {
				end := strings.TrimSpace(lines[i])
				if strings.HasPrefix(end, m[1]) && strings.Trim(end, m[1][:1]) == "" {
					break
				}
				code = append(code, dedent(lines[i], indent))
			}
			class := ""
			if m[2] != "" {
				class = ` class="lang-` + html.EscapeString(m[2]) + `"`
			}
			b.WriteString("<pre><code" + class + ">" + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>")
			continue
		}
		if len(para) > 0 && setextRe.MatchString(trimmed) {
			level := 2
			if trimmed[0] == '=' {
				level = 1
			}
			text := joinLines(para)
			para = nil
			b.WriteString(r.heading(level, text))
			continue
		}
		if ruleRe.MatchString(trimmed) {
			flush()
			b.WriteString("<hr>")
			continue
		}
		if m := headingRe.FindStringSubmatch(trimmed); m != nil {
			flush()
			b.WriteString(r.heading(len(m[1]), m[2]))
			continue
		}
		if i+1 < len(lines) && strings.Contains(trimmed, "|") {
			if out, used := r.table(lines[i:]); used > 0 {
				flush()
				b.WriteString(out)
				i += used - 1
				continue
			}
		}
		if strings.HasPrefix(trimmed, ">") {
			flush()
			var quote []string
			for ; i < len(lines) && !blank(lines[i]); i++ {
				l := strings.TrimSpace(lines[i])
				if strings.HasPrefix(l, ">") {
					l = strings.TrimPrefix(l[1:], " ")
				}
				quote = append(quote, l)
			}
			i--
			b.WriteString(r.quote(quote, depth))
			continue
		}
		if m := listItemRe.FindStringSubmatch(line); m != nil && (len(para) == 0 || m[4] != "" && (!orderedMarker(m[2]) || m[2][:len(m[2])-1] == "1")) {
			flush()
			out, used := r.list(lines[i:], depth)
			b.WriteString(out)
			i += used - 1
			continue
		}
		if r.gitlab && strings.HasPrefix(strings.ToLower(trimmed), "<table") {
			if out, used := r.htmlTable(lines[i:], depth); used > 0 {
				flush()
				b.WriteString(out)
				i += used - 1
				continue
			}
		}
		if r.gitlab && (trimmed == "[[_TOC_]]" || trimmed == "[TOC]") {
			flush()
			continue
		}
		para = append(para, line)
	}
	flush()
	return b.String()
}

// joinLines makes one paragraph: a line break is a space, two trailing spaces or a backslash make a real break.
func joinLines(lines []string) string {
	var b strings.Builder
	for i, line := range lines {
		text := strings.TrimSpace(line)
		last := i == len(lines)-1
		hard := !last && (strings.HasSuffix(line, "  ") || strings.HasSuffix(text, `\`))
		if hard {
			text = strings.TrimSuffix(text, `\`)
		}
		b.WriteString(text)
		if hard {
			b.WriteString(breakMark)
		} else if !last {
			b.WriteString(" ")
		}
	}
	return b.String()
}

// heading keeps the page's own h1/h2 for the page: the text's levels start at h3, the class carries the real one.
func (r *mdRenderer) heading(level int, text string) string {
	tag := min(level+2, 6)
	return fmt.Sprintf(`<h%d class="md-h md-h%d">%s</h%d>`, tag, level, r.inline(text), tag)
}

var alertNames = map[string]string{"note": "Примечание", "tip": "Совет", "important": "Важно", "warning": "Внимание", "caution": "Осторожно"}

func (r *mdRenderer) quote(lines []string, depth int) string {
	if m := alertRe.FindStringSubmatch(strings.TrimSpace(lines[0])); m != nil {
		kind := strings.ToLower(m[1])
		title := m[2]
		if title == "" {
			title = alertNames[kind]
		}
		return `<blockquote class="md-alert md-` + kind + `"><p><strong>` + r.inline(title) + "</strong></p>" + r.blocks(lines[1:], false, depth+1) + "</blockquote>"
	}
	return "<blockquote>" + r.blocks(lines, false, depth+1) + "</blockquote>"
}

// list renders the list at the start of lines and returns how many lines it took. What is indented under an item
// belongs to it; a blank line does not end the list when it goes on after it.
func (r *mdRenderer) list(lines []string, depth int) (string, int) {
	first := listItemRe.FindStringSubmatch(lines[0])
	ordered, indent := orderedMarker(first[2]), indentOf(lines[0])
	var items [][]string
	i, content := 0, 0
	for i < len(lines) {
		line := lines[i]
		if blank(line) {
			next := i + 1
			for next < len(lines) && blank(lines[next]) {
				next++
			}
			if next == len(lines) {
				break
			}
			m := listItemRe.FindStringSubmatch(lines[next])
			sibling := m != nil && indentOf(lines[next]) < indent+2 && orderedMarker(m[2]) == ordered && !ruleRe.MatchString(strings.TrimSpace(lines[next]))
			if indentOf(lines[next]) < indent+2 && !sibling {
				break
			}
			if !sibling {
				items[len(items)-1] = append(items[len(items)-1], "")
			}
			i = next
			continue
		}
		if indentOf(line) >= indent+2 && len(items) > 0 {
			items[len(items)-1] = append(items[len(items)-1], dedent(line, content))
			i++
			continue
		}
		trimmed := strings.TrimSpace(line)
		m := listItemRe.FindStringSubmatch(line)
		if m == nil || ruleRe.MatchString(trimmed) {
			// A line that goes on without indentation continues the text of the item; anything else ends the list.
			if len(items) == 0 || ruleRe.MatchString(trimmed) || blank(lines[i-1]) || headingRe.MatchString(trimmed) || fenceRe.MatchString(trimmed) ||
				strings.HasPrefix(trimmed, ">") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "\x00") {
				break
			}
			items[len(items)-1] = append(items[len(items)-1], line)
			i++
			continue
		}
		if orderedMarker(m[2]) != ordered {
			break
		}
		content = indentOf(line) + utf8.RuneCountInString(m[2]) + 1
		items = append(items, []string{m[4]})
		i++
	}
	var b strings.Builder
	open, end := "<ul>", "</ul>"
	if ordered {
		open, end = "<ol>", "</ol>"
		if start := strings.TrimLeft(first[2][:len(first[2])-1], "0"); start != "1" && start != "" {
			open = `<ol start="` + start + `">`
		}
	}
	b.WriteString(open)
	for _, item := range items {
		loose := false
		for _, l := range item[1:] {
			loose = loose || l == ""
		}
		box := ""
		if m := taskRe.FindStringSubmatch(item[0]); m != nil {
			item[0] = item[0][len(m[0]):]
			box = `<input type="checkbox" disabled>`
			if m[1] == "x" || m[1] == "X" {
				box = `<input type="checkbox" disabled checked>`
			}
			b.WriteString(`<li class="task">` + box + " ")
		} else {
			b.WriteString("<li>")
		}
		b.WriteString(r.blocks(item, !loose, depth+1) + "</li>")
	}
	b.WriteString(end)
	return b.String(), i
}

// splitCells splits a table row at the pipes that are not escaped.
func splitCells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	if strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		line = line[:len(line)-1]
	}
	parts := strings.Split(strings.ReplaceAll(line, `\|`, "\x04"), "|")
	for i := range parts {
		parts[i] = strings.ReplaceAll(strings.TrimSpace(parts[i]), "\x04", "|")
	}
	return parts
}

// table renders a pipe table at the start of lines (0 = there is none).
func (r *mdRenderer) table(lines []string) (string, int) {
	delim := strings.TrimSpace(lines[1])
	if !strings.Contains(delim, "|") || !tableDelimRe.MatchString(delim) {
		return "", 0
	}
	head, rules := splitCells(lines[0]), splitCells(delim)
	if len(head) != len(rules) {
		return "", 0
	}
	cell := func(tag string, col int, text string) string {
		align := ""
		switch left, right := strings.HasPrefix(rules[col], ":"), strings.HasSuffix(rules[col], ":"); {
		case left && right:
			align = ` class="center"`
		case right:
			align = ` class="right"`
		}
		return "<" + tag + align + ">" + r.inline(text) + "</" + tag + ">"
	}
	var b strings.Builder
	b.WriteString(`<div class="md-table"><table><thead><tr>`)
	for col, text := range head {
		b.WriteString(cell("th", col, text))
	}
	b.WriteString("</tr></thead><tbody>")
	used := 2
	for ; used < len(lines) && strings.Contains(lines[used], "|") && !blank(lines[used]); used++ {
		row := splitCells(lines[used])
		b.WriteString("<tr>")
		for col := range head {
			text := ""
			if col < len(row) {
				text = row[col]
			}
			b.WriteString(cell("td", col, text))
		}
		b.WriteString("</tr>")
	}
	b.WriteString("</tbody></table></div>")
	return b.String(), used
}

var (
	htmlRowRe  = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	htmlCellRe = regexp.MustCompile(`(?is)<(td|th)\b([^>]*)>(.*?)</(?:td|th)>`)
	htmlSpanRe = regexp.MustCompile(`(?i)\b(colspan|rowspan)="?(\d{1,2})\b`)
)

// htmlTable renders the <table> GitLab's rich text editor writes when cells hold lists or paragraphs. Only the
// structure is taken from the HTML, the cells are markdown.
func (r *mdRenderer) htmlTable(lines []string, depth int) (string, int) {
	used := 0
	for used < len(lines) && !strings.Contains(strings.ToLower(lines[used]), "</table>") {
		used++
	}
	if used == len(lines) {
		return "", 0
	}
	used++
	rows := htmlRowRe.FindAllStringSubmatch(strings.Join(lines[:used], "\n"), -1)
	if len(rows) == 0 {
		return "", 0
	}
	var b strings.Builder
	b.WriteString(`<div class="md-table"><table><tbody>`)
	for _, row := range rows {
		b.WriteString("<tr>")
		for _, c := range htmlCellRe.FindAllStringSubmatch(row[1], -1) {
			tag, spans := strings.ToLower(c[1]), ""
			for _, s := range htmlSpanRe.FindAllStringSubmatch(c[2], -1) {
				spans += " " + strings.ToLower(s[1]) + `="` + s[2] + `"`
			}
			b.WriteString("<" + tag + spans + ">" + r.blocks(strings.Split(strings.Trim(c[3], "\n"), "\n"), true, depth+1) + "</" + tag + ">")
		}
		b.WriteString("</tr>")
	}
	b.WriteString("</tbody></table></div>")
	return b.String(), used
}
