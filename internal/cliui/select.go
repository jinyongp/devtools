package cliui

import (
	"fmt"
	"strings"
)

const (
	selectionRows      = 10
	selectionFilterMax = 128
	selectionHint      = "Up/Down move  Enter select  Esc cancel"
)

// Choice is one row of a Selection. A pinned choice stays listed under every
// filter.
type Choice struct {
	Label  string
	Pinned bool
}

// Selection holds the filter, cursor and drawn size of one list question. It
// returns terminal text and never reads input or writes output itself.
type Selection struct {
	label   string
	choices []Choice
	filter  []rune
	rows    []int // listed choices, by index
	matched bool  // an unpinned choice is listed
	cursor  int   // position in rows, or -1
	top     int
	painted int // lines of the last frame
}

func NewSelection(label string, choices []Choice, initial int) *Selection {
	s := &Selection{label: label, choices: append([]Choice(nil), choices...)}
	s.list()
	if initial >= 0 && initial < len(s.rows) {
		s.cursor = initial
	}
	return s
}

// list applies the filter and moves to the first match. Without a match, no
// row is chosen, so Enter cannot pick a pinned choice by accident.
func (s *Selection) list() {
	s.rows, s.matched, s.cursor, s.top = s.rows[:0], false, -1, 0
	filter := strings.ToLower(string(s.filter))
	for i, choice := range s.choices {
		match := strings.Contains(strings.ToLower(choice.Label), filter)
		if match && !choice.Pinned {
			s.matched = true
		}
		if match || choice.Pinned {
			s.rows = append(s.rows, i)
		}
	}
	if s.matched || len(s.filter) == 0 && len(s.rows) > 0 {
		s.cursor = 0
	}
}

// Move changes the cursor by one row and stops at both ends.
func (s *Selection) Move(delta int) {
	s.cursor = max(0, min(len(s.rows)-1, s.cursor+delta))
	if len(s.rows) == 0 {
		s.cursor = -1
	}
}

// Type adds one character to the filter.
func (s *Selection) Type(r rune) {
	if len(s.filter) < selectionFilterMax && r != '\n' && !escapedControl(r) {
		s.filter = append(s.filter, r)
		s.list()
	}
}

// Erase removes the last filter character.
func (s *Selection) Erase() {
	if len(s.filter) > 0 {
		s.filter = s.filter[:len(s.filter)-1]
		s.list()
	}
}

// Current returns the index of the choice under the cursor.
func (s *Selection) Current() (int, bool) {
	if s.cursor < 0 {
		return 0, false
	}
	return s.rows[s.cursor], true
}

// Frame replaces the last frame with the current one. It fits a terminal of
// the given size, so no line wraps and no row scrolls away.
func (s *Selection) Frame(width, height int) string {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	lines := []string{s.line(s.label+": "+string(s.filter), width)}
	count := min(selectionRows, height-3)
	if !s.matched && len(s.filter) > 0 {
		lines = append(lines, s.line("No matches.", width))
		count--
	}
	count = max(1, count)
	if s.cursor >= 0 {
		s.top = max(min(s.top, s.cursor), s.cursor-count+1)
	}
	for i := s.top; i < min(len(s.rows), s.top+count); i++ {
		marker := "  "
		if i == s.cursor {
			marker = "> "
		}
		lines = append(lines, s.line(marker+s.choices[s.rows[i]].Label, width))
	}
	lines = append(lines, s.line(selectionHint, width))
	frame := s.erase()
	if s.painted == 0 {
		frame = hideCursor
	}
	s.painted = len(lines)
	return frame + strings.Join(lines, "\n")
}

// Close removes the list and shows the cursor again. A completed question
// leaves its label and answer; a canceled one passes an empty answer.
func (s *Selection) Close(answer string, width int) string {
	text := s.erase() + showCursor
	s.painted = 0
	if answer != "" {
		text += s.line(s.label+": "+answer, max(width, 0)) + "\n"
	}
	return text
}

func (s *Selection) erase() string {
	if s.painted == 0 {
		return ""
	}
	up := ""
	if s.painted > 1 {
		up = fmt.Sprintf("\x1b[%dA", s.painted-1)
	}
	return "\r" + up + "\x1b[J"
}

// line keeps one row on one terminal line. The last cell stays free because
// some terminals wrap as soon as it is written.
func (s *Selection) line(text string, width int) string {
	text = strings.ReplaceAll(Escape(text), "\n", "\\n")
	if width <= 0 {
		return text
	}
	return clip(text, max(1, width-1), "…")
}
