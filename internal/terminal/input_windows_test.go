package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type consolePromptWriter struct {
	run   func()
	wrote bool
}

func (w *consolePromptWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.run()
	}
	return len(p), nil
}

type failingConsoleWriter struct{}

func (failingConsoleWriter) Write([]byte) (int, error) { return 0, errors.New("fixture") }

func TestWindowsConsoleChild(t *testing.T) {
	scenario := os.Getenv("DEVTOOLS_CONSOLE_FIXTURE")
	if scenario == "" || scenario == "keys" {
		return
	}
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	var before uint32
	if err = windows.GetConsoleMode(h, &before); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	writer := &consolePromptWriter{run: func() {
		var quiet uint32
		if windows.GetConsoleMode(h, &quiet) != nil || quiet&windows.ENABLE_ECHO_INPUT != 0 || quiet&windows.ENABLE_LINE_INPUT != 0 {
			t.Fatal("prompt exposed before quiet console")
		}
		var chars []uint16
		switch scenario {
		case "success":
			chars = utf16.Encode([]rune("한글😀\bX\r"))
		case "ctrl-c":
			chars = []uint16{3}
		case "eof":
			chars = []uint16{26}
		case "cancel":
			cancel()
			return
		case "timeout":
			return
		case "invalid-unicode":
			chars = []uint16{0xd800, 13}
		case "too-long":
			chars = utf16.Encode([]rune(strings.Repeat("x", 65)))
		default:
			t.Fatal("unknown scenario")
		}
		records := make([]consoleInputRecord, len(chars))
		for i, c := range chars {
			records[i] = consoleInputRecord{kind: 1, down: 1, repeat: 1, character: c}
		}
		writeConsoleRecords(t, h, records)
	}}
	var sink io.Writer = writer
	if scenario == "writer-error" {
		sink = failingConsoleWriter{}
	}
	value, e := ReadSecret(ctx, f, sink, "Passphrase: ", 64)
	var after uint32
	if windows.GetConsoleMode(h, &after) != nil || before != after {
		t.Fatal("console mode not restored")
	}
	want := map[string]error{
		"cancel": context.Canceled, "timeout": context.DeadlineExceeded, "ctrl-c": ErrInterrupted,
		"eof": ErrRead, "invalid-unicode": ErrRead, "writer-error": ErrWrite, "too-long": ErrTooLong,
	}[scenario]
	if !errors.Is(e, want) {
		t.Fatalf("console input returned %v, want %v", e, want)
	}
	if scenario == "success" && string(value) != "한글X" || scenario != "success" && value != nil {
		t.Fatal("console input contract failed")
	}
}

func writeConsoleRecords(t *testing.T, h windows.Handle, records []consoleInputRecord) {
	t.Helper()
	var count uint32
	ok, _, err := consoleKernel.NewProc("WriteConsoleInputW").Call(uintptr(h), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 || int(count) != len(records) {
		t.Fatal("inject failed", err)
	}
}

// TestWindowsKeysChild runs in its own console, started by the test below.
func TestWindowsKeysChild(t *testing.T) {
	if os.Getenv("DEVTOOLS_CONSOLE_FIXTURE") != "keys" {
		return
	}
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	input, output := windows.Handle(in.Fd()), windows.Handle(out.Fd())
	var inputBefore, outputBefore, mode uint32
	if windows.GetConsoleMode(input, &inputBefore) != nil || windows.GetConsoleMode(output, &outputBefore) != nil {
		t.Fatal("console mode unavailable")
	}
	press := func(key, character, repeat uint16) consoleInputRecord {
		return consoleInputRecord{kind: 1, down: 1, repeat: repeat, key: key, character: character}
	}
	writeConsoleRecords(t, input, []consoleInputRecord{press(13, 13, 1)}) // typed before the question
	restore, ok := OpenScreen(out)
	if !ok || windows.GetConsoleMode(output, &mode) != nil || mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
		t.Fatal("cursor movement is unavailable")
	}
	keys, err := OpenKeys(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	released := press(virtualKeyUp, 0, 1)
	released.down = 0
	writeConsoleRecords(t, input, []consoleInputRecord{
		press(virtualKeyUp, 0, 1), released, press(virtualKeyDown, 0, 2), press(0x25, 0, 1), press(0x10, 0, 1),
		press('A', 'a', 1), press(0, 0xd83d, 1), press(0, 0xde00, 1), press(0, 0xde00, 1),
		press(8, 8, 1), press(27, 27, 1), press(13, 13, 1), press('C', 3, 1),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, want := range []Key{{Code: KeyUp}, {Code: KeyDown}, {Code: KeyDown}, {Rune: 'a'}, {Rune: 0x1f600}, {Code: KeyBackspace}, {Code: KeyEscape}, {Code: KeyEnter}} {
		if got, err := keys.Next(ctx); err != nil || got != want {
			t.Fatalf("key %d = %+v, %v; want %+v", i, got, err, want)
		}
	}
	if _, err := keys.Next(ctx); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("Ctrl-C returned %v", err)
	}
	keys.Close()
	restore()
	if windows.GetConsoleMode(input, &mode) != nil || mode != inputBefore || windows.GetConsoleMode(output, &mode) != nil || mode != outputBefore {
		t.Fatal("console modes not restored")
	}
}

func TestWindowsKeysInOwnConsole(t *testing.T) { runConsoleChild(t, "keys", "^TestWindowsKeysChild$") }

func runConsoleChild(t *testing.T, scenario, child string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, binary, "-test.run="+child, "-test.v")
	command.Env = append(os.Environ(), "DEVTOOLS_CONSOLE_FIXTURE="+scenario)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
	var out bytes.Buffer
	command.Stdout = &out
	command.Stderr = &out
	if err = command.Run(); err != nil {
		t.Fatalf("console fixture failed: %v %s", err, out.String())
	}
}

func TestWindowsConsoleInputRestoresMode(t *testing.T) {
	for _, scenario := range []string{"success", "ctrl-c", "cancel", "timeout", "eof", "writer-error", "invalid-unicode", "too-long"} {
		t.Run(scenario, func(t *testing.T) { runConsoleChild(t, scenario, "^TestWindowsConsoleChild$") })
	}
}
