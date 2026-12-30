package cliui

import (
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/width"
)

type Options struct {
	Width         int
	SGR, Color    bool
	CommandShells []Shell
}

func escapedControl(r rune) bool {
	return r < 32 && r != '\n' || r >= 127 && r <= 159 || r == 0x061c || r == 0x200e || r == 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// Escape makes terminal controls visible without changing ordinary Unicode or
// paragraph newlines. Shell command blocks use a separate literal-only path.
func Escape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if escapedControl(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func cellWidth(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsMark(r) {
			continue
		}
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			n += 2
		default:
			n++
		}
	}
	return n
}

// clip shortens s to limit terminal cells and marks the cut with ellipsis.
func clip(s string, limit int, ellipsis string) string {
	if cellWidth(s) <= limit {
		return s
	}
	if cellWidth(ellipsis) > limit {
		ellipsis = ""
	}
	var clipped strings.Builder
	remaining := limit - cellWidth(ellipsis)
	for _, r := range s {
		cells := cellWidth(string(r))
		if cells > remaining {
			break
		}
		clipped.WriteRune(r)
		remaining -= cells
	}
	return clipped.String() + ellipsis
}

func plain(t Text) string {
	var b strings.Builder
	for _, s := range t.Spans {
		b.WriteString(Escape(s.Text))
	}
	return b.String()
}

func singleLine(t Text) Text {
	for i, span := range t.Spans {
		if strings.ContainsRune(span.Text, '\n') {
			t = cloneText(t)
			for j := i; j < len(t.Spans); j++ {
				t.Spans[j].Text = strings.ReplaceAll(t.Spans[j].Text, "\n", `\n`)
			}
			break
		}
	}
	return t
}

func Render(document Document, options Options) ([]byte, error) {
	if len(document.blocks) == 0 || !validateBlocks(document.blocks) {
		return nil, ErrInvalidDocument
	}
	if options.Width <= 0 {
		options.Width = 80
	}
	if options.Width > 120 {
		options.Width = 120
	}
	options.Color = options.Color && options.SGR
	options.CommandShells = append([]Shell(nil), options.CommandShells...)
	r := renderer{options: options}
	for _, block := range document.blocks {
		part := renderer{options: options}
		part.block(block, 0)
		if part.out.Len() == 0 {
			continue
		}
		if r.out.Len() > 0 {
			r.out.WriteByte('\n')
		}
		r.out.WriteString(part.out.String())
	}
	return []byte(r.out.String()), nil
}

type renderer struct {
	options Options
	out     strings.Builder
}

func (r *renderer) styled(s string, role Role, bold bool) string {
	if !r.options.SGR || s == "" {
		return s
	}
	codes := []string{}
	if bold || role == Emphasis {
		codes = append(codes, "1")
	}
	if role == Muted {
		codes = append(codes, "2")
	}
	if r.options.Color {
		code := map[Role]string{Success: "32", Warning: "33", Failure: "31", Info: "36"}[role]
		if code != "" {
			codes = append(codes, code)
		}
	}
	if len(codes) == 0 {
		return s
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + s + "\x1b[0m"
}

func (r *renderer) text(t Text, bold bool) string {
	var b strings.Builder
	for _, span := range t.Spans {
		b.WriteString(r.styled(Escape(span.Text), span.Role, bold))
	}
	return b.String()
}

// Prose wraps at whitespace; literal values keep their original logical lines.
// The slice boundaries retain semantic styles when a paragraph is wrapped.
func (r *renderer) line(t Text, indent int, bold bool) {
	r.continuedLine(t, indent, bold, false)
}

func (r *renderer) continuedLine(t Text, indent int, bold, firstAlreadyStarted bool) {
	padding := strings.Repeat(" ", indent)
	if t.Flow == Verbatim {
		lines := strings.Split(r.text(t, bold), "\n")
		for i, line := range lines {
			if i == len(lines)-1 && i > 0 && line == "" {
				break
			}
			if i != 0 || !firstAlreadyStarted {
				r.out.WriteString(padding)
			}
			r.out.WriteString(line + "\n")
		}
		return
	}
	type glyph struct {
		r    rune
		role Role
	}
	var chars []glyph
	for _, span := range t.Spans {
		for _, ch := range Escape(span.Text) {
			chars = append(chars, glyph{ch, span.Role})
		}
	}
	used := 0
	pendingSpace := false
	if !firstAlreadyStarted {
		r.out.WriteString(padding)
	}
	for i := 0; i < len(chars); {
		if chars[i].r == '\n' {
			r.out.WriteString("\n" + padding)
			used = 0
			pendingSpace = false
			i++
			continue
		}
		if unicode.IsSpace(chars[i].r) {
			pendingSpace = used > 0
			i++
			continue
		}
		end := i
		var word strings.Builder
		for end < len(chars) && !unicode.IsSpace(chars[end].r) {
			word.WriteRune(chars[end].r)
			end++
		}
		w := cellWidth(word.String())
		separator := 0
		if pendingSpace {
			separator = 1
		}
		if used > 0 && used+separator+w > r.options.Width-indent {
			r.out.WriteString("\n" + padding)
			used = 0
		} else if pendingSpace {
			r.out.WriteByte(' ')
			used++
		}
		pendingSpace = false
		for i < end {
			j := i + 1
			for j < end && chars[j].role == chars[i].role {
				j++
			}
			var span strings.Builder
			for _, c := range chars[i:j] {
				span.WriteRune(c.r)
			}
			r.out.WriteString(r.styled(span.String(), chars[i].role, bold))
			i = j
		}
		used += w
	}
	r.out.WriteByte('\n')
}

func (r *renderer) fields(fields []Field, indent int) {
	labels := make([]Text, len(fields))
	widths := make([]int, len(fields))
	labelLimit := min(40, max(0, (r.options.Width-indent-2)/2))
	labelWidth := 0
	for i, field := range fields {
		labels[i] = singleLine(field.Label)
		widths[i] = cellWidth(plain(labels[i]))
		if widths[i] <= labelLimit {
			labelWidth = max(labelWidth, widths[i])
		}
	}
	for i, field := range fields {
		valueColumn := indent + labelWidth + 2
		if widths[i] > labelLimit || field.Value.Flow == Verbatim && longestLine(field.Value) > r.options.Width-valueColumn {
			r.line(labels[i], indent, false)
			r.line(field.Value, indent+2, false)
			continue
		}
		r.out.WriteString(strings.Repeat(" ", indent) + r.text(labels[i], false) + strings.Repeat(" ", labelWidth-widths[i]+2))
		// First line shares the label; later logical lines retain the value column.
		r.continuedLine(field.Value, valueColumn, false, true)
	}
}

func longestLine(t Text) int {
	longest := 0
	for _, line := range strings.Split(plain(t), "\n") {
		longest = max(longest, cellWidth(line))
	}
	return longest
}

func (r *renderer) block(b Block, indent int) {
	switch b.kind {
	case HeadingBlock:
		r.line(b.text, indent, true)
	case ParagraphBlock:
		r.line(b.text, indent, false)
	case FieldsBlock:
		r.fields(b.fields, indent)
	case SectionBlock:
		r.line(b.text, indent, true)
		for _, child := range b.children {
			r.block(child, indent+2)
		}
	case StackBlock:
		for _, child := range b.children {
			r.block(child, indent)
		}
	case TableBlock:
		r.table(b, indent)
	case CommandLineBlock:
		r.commands(b.argv)
	}
}

func (r *renderer) table(b Block, indent int) {
	b = cloneBlock(b)
	for i := range b.columns {
		b.columns[i].Label = singleLine(b.columns[i].Label)
	}
	for i := range b.rows {
		for j := range b.rows[i].Cells {
			b.rows[i].Cells[j] = singleLine(b.rows[i].Cells[j])
		}
	}
	widths := make([]int, len(b.columns))
	selected := make([]bool, len(b.columns))
	for i, col := range b.columns {
		selected[i] = true
		s := plain(col.Label)
		widths[i] = cellWidth(s)
	}
	for _, row := range b.rows {
		for i, cell := range row.Cells {
			s := plain(cell)
			widths[i] = max(widths[i], cellWidth(s))
		}
	}
	needed := func() int {
		n, count := indent, 0
		for i, w := range widths {
			if selected[i] {
				n += w
				count++
			}
		}
		return n + max(0, count-1)*2
	}
	omitted := false
	for i := len(b.optional) - 1; i >= 0 && needed() > r.options.Width; i-- {
		if selected[b.optional[i]] {
			selected[b.optional[i]], omitted = false, true
		}
	}
	if !b.compact && len(b.columns) > 1 && needed() > r.options.Width {
		for i, row := range b.rows {
			if i != 0 {
				r.out.WriteByte('\n')
			}
			fields := make([]Field, len(row.Cells))
			for j, cell := range row.Cells {
				fields[j] = Field{Label: b.columns[j].Label, Value: cell}
			}
			r.fields(fields, indent)
			for _, detail := range row.Details {
				r.block(detail, indent+2)
			}
		}
		return
	}
	writeRow := func(cells []Text, header bool) {
		r.out.WriteString(strings.Repeat(" ", indent))
		previous := -1
		for i, cell := range cells {
			if !selected[i] {
				continue
			}
			if previous >= 0 {
				r.out.WriteString(strings.Repeat(" ", widths[previous]-cellWidth(plain(cells[previous]))+2))
			}
			r.out.WriteString(r.text(cell, header))
			previous = i
		}
		r.out.WriteByte('\n')
	}
	headers := make([]Text, len(b.columns))
	for i, col := range b.columns {
		headers[i] = col.Label
	}
	writeRow(headers, true)
	for _, row := range b.rows {
		writeRow(row.Cells, false)
		for _, detail := range row.Details {
			r.block(detail, indent+2)
		}
	}
	if omitted {
		r.line(Words("Optional columns omitted."), indent, false)
	}
}

func (r *renderer) commands(argv []string) {
	type candidate struct{ line, label string }
	var lines []candidate
	seen := map[string]bool{}
	for _, shell := range r.options.CommandShells {
		line, ok := commandLine(argv, shell)
		if !ok {
			r.out.WriteString("Arguments (not copyable)\n" + Escape(argumentDisplay(argv)) + "\n")
			return
		}
		if !seen[line] {
			seen[line] = true
			lines = append(lines, candidate{line, shellLabel(shell)})
		}
	}
	if len(lines) == 0 {
		r.out.WriteString("Arguments (not copyable)\n" + Escape(argumentDisplay(argv)) + "\n")
		return
	}
	for _, c := range lines {
		if len(lines) > 1 {
			r.out.WriteString(c.label + "\n")
		}
		r.out.WriteString("  " + c.line + "\n")
	}
}
