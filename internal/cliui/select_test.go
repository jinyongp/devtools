package cliui

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// selectionScreen applies the few controls a Selection emits, like a terminal
// of a fixed size would, and fails when a row wraps.
type selectionScreen struct {
	t             *testing.T
	width, height int
	lines         [][]rune
	row, column   int
	hidden        bool
}

func (s *selectionScreen) write(text string) {
	s.t.Helper()
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; r {
		case '\r':
			s.column = 0
		case '\n':
			s.row, s.column = s.row+1, 0
		case '\x1b':
			end := i + 2
			for runes[end] < 0x40 {
				end++
			}
			parameter := string(runes[i+2 : end])
			switch runes[end] {
			case 'A':
				var up int
				_, _ = fmt.Sscanf(parameter, "%d", &up)
				if up >= s.height {
					s.t.Fatalf("moved %d rows up on a screen of %d", up, s.height)
				}
				s.row -= up
			case 'J':
				s.lines = append(s.lines[:s.row], s.lines[s.row][:s.column])
			case 'h', 'l':
				s.hidden = runes[end] == 'l'
			default:
				s.t.Fatalf("unexpected control %q", string(runes[i:end+1]))
			}
			i = end
			continue
		default:
			s.lines[s.row] = append(s.lines[s.row][:s.column], r)
			s.column++
			if cellWidth(string(s.lines[s.row])) >= s.width {
				s.t.Fatalf("row %q reaches the edge of %d cells", string(s.lines[s.row]), s.width)
			}
		}
		for s.row >= len(s.lines) {
			s.lines = append(s.lines, nil)
		}
	}
}

func (s *selectionScreen) text() string {
	rows := make([]string, len(s.lines))
	for i, line := range s.lines {
		rows[i] = string(line)
	}
	return strings.Join(rows, "\n")
}

func newSelectionScreen(t *testing.T, width, height int) *selectionScreen {
	return &selectionScreen{t: t, width: width, height: height, lines: [][]rune{nil}}
}

func TestSelectionScreens(t *testing.T) {
	list := NewSelection("Project", []Choice{{Label: "devtools-test"}, {Label: "devtools-docs"}, {Label: "Shop 상점"}, {Label: "Create a new project", Pinned: true}}, 0)
	screen := newSelectionScreen(t, 80, 24)
	show := func(want string) {
		t.Helper()
		screen.write(list.Frame(80, 24))
		if got := screen.text(); got != want {
			t.Fatalf("screen:\n%s\nwant:\n%s", got, want)
		}
	}
	const hint = "\nUp/Down move  Enter select  Esc cancel"
	show("Project: \n> devtools-test\n  devtools-docs\n  Shop 상점\n  Create a new project" + hint)
	if !screen.hidden {
		t.Fatal("cursor is visible while the list is drawn")
	}
	list.Move(-1)
	show("Project: \n> devtools-test\n  devtools-docs\n  Shop 상점\n  Create a new project" + hint)
	list.Move(9)
	show("Project: \n  devtools-test\n  devtools-docs\n  Shop 상점\n> Create a new project" + hint)
	for _, r := range "DOC" {
		list.Type(r)
	}
	show("Project: DOC\n> devtools-docs\n  Create a new project" + hint)
	if index, ok := list.Current(); !ok || index != 1 {
		t.Fatalf("current choice %d, %v", index, ok)
	}
	list.Type('x')
	show("Project: DOCx\nNo matches.\n  Create a new project" + hint)
	if _, ok := list.Current(); ok {
		t.Fatal("Enter would take a pinned choice nobody moved to")
	}
	list.Move(1)
	if index, ok := list.Current(); !ok || index != 3 {
		t.Fatalf("pinned choice is unreachable: %d, %v", index, ok)
	}
	for range 6 {
		list.Erase()
	}
	list.Type('상')
	show("Project: 상\n> Shop 상점\n  Create a new project" + hint)
	screen.write(list.Close("Shop 상점", 80))
	if got := screen.text(); got != "Project: Shop 상점\n" || screen.hidden {
		t.Fatalf("answered question left %q, hidden cursor %v", got, screen.hidden)
	}
}

func TestSelectionCancelLeavesNothing(t *testing.T) {
	list := NewSelection("Project", []Choice{{Label: "one"}}, 0)
	screen := newSelectionScreen(t, 40, 24)
	screen.write("notice\n" + list.Frame(40, 24) + list.Close("", 40))
	if got := screen.text(); got != "notice\n" || screen.hidden {
		t.Fatalf("canceled question left %q, hidden cursor %v", got, screen.hidden)
	}
}

func TestSelectionStartsOnTheGivenChoice(t *testing.T) {
	list := NewSelection("Profile", []Choice{{Label: "Use existing"}, {Label: "Cancel", Pinned: true}}, 1)
	if index, ok := list.Current(); !ok || index != 1 {
		t.Fatalf("started on %d, %v", index, ok)
	}
	// Typing means the person looks for a listed answer, not for Cancel.
	list.Type('u')
	if index, _ := list.Current(); index != 0 {
		t.Fatalf("filter kept the cursor on %d", index)
	}
}

func TestSelectionEscapesLabels(t *testing.T) {
	list := NewSelection("Project", []Choice{{Label: "a\x1b[2Jb\nc"}}, 0)
	frame := list.Frame(80, 24)
	if strings.Contains(frame, "\x1b[2J") || !strings.Contains(frame, `a\u001b[2Jb\nc`) {
		t.Fatalf("label controls reached the terminal: %q", frame)
	}
	list.Type('\x1b')
	list.Type('\n')
	if len(list.filter) != 0 {
		t.Fatal("a control character entered the filter")
	}
}

// Any key order keeps the chosen row on screen, inside the terminal, and
// leaves no earlier row behind.
func TestSelectionRandomKeys(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	for round := range 300 {
		choices := make([]Choice, 1+random.Intn(30))
		for i := range choices {
			choices[i] = Choice{Label: fmt.Sprintf("프로젝트-%02d-%s", i, strings.Repeat("ab", random.Intn(20))), Pinned: random.Intn(12) == 0}
		}
		width, height := 12+random.Intn(70), 5+random.Intn(20)
		list := NewSelection("Project", choices, random.Intn(len(choices)))
		screen := newSelectionScreen(t, width, height)
		for range 40 {
			screen.write(list.Frame(width, height))
			rows := strings.Split(screen.text(), "\n")
			if len(rows) > height || len(rows) > selectionRows+3 {
				t.Fatalf("round %d: %d rows on a screen of %d", round, len(rows), height)
			}
			marked := 0
			for _, row := range rows {
				if strings.HasPrefix(row, "> ") {
					marked++
				}
			}
			if _, ok := list.Current(); ok != (marked == 1) || marked > 1 {
				t.Fatalf("round %d: %d marked rows, chosen %v\n%s", round, marked, ok, screen.text())
			}
			switch random.Intn(6) {
			case 0, 1:
				list.Move(1)
			case 2:
				list.Move(-1)
			case 3:
				list.Erase()
			case 4:
				list.Type([]rune("0123ab-z프")[random.Intn(9)])
			case 5:
				list.Move(random.Intn(40) - 20)
			}
		}
		screen.write(list.Close("", width))
		if got := screen.text(); got != "" {
			t.Fatalf("round %d left %q", round, got)
		}
	}
}
