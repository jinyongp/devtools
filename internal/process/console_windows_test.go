package process

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// consoleNode is the program in the console of these tests.
func consoleNode(mode string) int {
	for i, id := range []uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		handle, _ := windows.GetStdHandle(id)
		var settings uint32
		var size windows.ConsoleScreenBufferInfo
		if windows.GetConsoleMode(handle, &settings) != nil {
			fmt.Printf("%d pipe\n", i)
		} else if windows.GetConsoleScreenBufferInfo(handle, &size) == nil {
			fmt.Printf("%d console %dx%d\n", i, size.Window.Right-size.Window.Left+1, size.Window.Bottom-size.Window.Top+1)
		} else {
			fmt.Printf("%d keys\n", i)
		}
	}
	fmt.Fprintln(os.Stderr, "errors")
	switch mode {
	case "read":
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		fmt.Printf("read %q %v\n", line, err)
		return 7
	case "catch":
		caught := make(chan os.Signal, 1)
		signal.Notify(caught)
		fmt.Println("waits")
		fmt.Println("caught", <-caught)
		return 9
	case "wait":
		fmt.Println("waits")
		time.Sleep(30 * time.Second)
	case "much":
		for i := range 20000 {
			fmt.Println("line", i)
		}
	}
	return 0
}

func TestConsoleNode(t *testing.T) {
	if mode := os.Getenv("DEVTOOLS_CONSOLE_NODE"); mode != "" {
		os.Exit(consoleNode(mode))
	}
}

// shown collects what another terminal would show.
type shown struct {
	mu    sync.Mutex
	text  strings.Builder
	ended chan struct{}
}

func follow(from io.Reader) *shown {
	s := &shown{ended: make(chan struct{})}
	go func() {
		defer close(s.ended)
		buffer := make([]byte, 32<<10)
		for {
			n, err := from.Read(buffer)
			s.mu.Lock()
			s.text.Write(buffer[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return s
}

func (s *shown) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

func (s *shown) until(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(s.String(), text); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%q does not come: %q", text, s)
		}
	}
}

func TestConsole(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, mode string
		// pipes are the streams that are not the console.
		pipes [3]bool
		// answers tells that there is another terminal, and mute that it never
		// answers.
		answers, mute bool
		act           func(t *testing.T, c *Console, s *shown, cancel func())
		want          []string
		code          int
	}{
		{name: "all", mode: "read", answers: true, act: types("typed\r"), want: []string{"0 keys\r\n", "1 console 100x30\r\n", "2 console 100x30\r\n", "errors\r\n", `read "typed\r\n" <nil>`}, code: 7},
		{name: "a terminal without answers", mode: "read", answers: true, mute: true, act: types("typed\r"), want: []string{`read "typed\r\n" <nil>`}, code: 7},
		{name: "input from a pipe", mode: "read", pipes: [3]bool{true, false, false}, want: []string{"0 pipe\r\n", "1 console 100x30\r\n", `read "piped\n" <nil>`}, code: 7},
		{name: "output to a pipe", mode: "read", pipes: [3]bool{false, true, false}, answers: true, act: types("typed\r"), want: []string{"errors\r\n"}, code: 7},
		{name: "everything else to pipes", mode: "read", pipes: [3]bool{false, true, true}, answers: true, act: types("typed\r"), code: 7},
		{name: "Ctrl-C", mode: "wait", answers: true, act: types("\x03"), code: 0xc000013a},
		{name: "Ctrl-C that is caught", mode: "catch", answers: true, act: types("\x03"), want: []string{"caught interrupt"}, code: 9},
		{name: "stopped", mode: "wait", answers: true, act: func(_ *testing.T, _ *Console, _ *shown, cancel func()) { cancel() }, code: 130},
		{name: "stopped and caught", mode: "catch", answers: true, act: func(_ *testing.T, _ *Console, _ *shown, cancel func()) { cancel() }, want: []string{"caught terminated"}, code: 130},
		{name: "another size", mode: "wait", answers: true, act: func(t *testing.T, c *Console, s *shown, cancel func()) {
			c.Resize(120, 40)
			time.Sleep(200 * time.Millisecond)
			cancel()
		}, code: 130},
		{name: "much", mode: "much", answers: true, want: []string{"line 19999"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			console, err := NewConsole(100, 30, c.answers)
			if err != nil {
				t.Fatal(err)
			}
			s := follow(console)
			ctx, cancel := context.WithCancel(WithConsole(t.Context(), console))
			defer cancel()
			var files [3]*os.File
			outputs := []*shown{}
			for i := range files {
				if !c.pipes[i] {
					continue
				}
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				if files[i] = write; i == 0 {
					files[i] = read
					_, _ = write.WriteString("piped\n")
					defer write.Close()
				} else {
					outputs = append(outputs, follow(read))
				}
				defer files[i].Close()
			}
			if c.answers && !c.mute {
				go func() {
					s.until(t, "\x1b[6n")
					_, _ = console.Write([]byte("\x1b[7;1R"))
				}()
			}
			if c.act != nil {
				go func() {
					if c.mode == "read" {
						time.Sleep(500 * time.Millisecond)
					} else {
						s.until(t, "waits")
					}
					c.act(t, console, s, cancel)
				}()
			}
			environment := append(os.Environ(), "DEVTOOLS_CONSOLE_NODE="+c.mode)
			began := time.Now()
			code, failure := ExecuteOwned(ctx, []string{program, "-test.run=^TestConsoleNode$"}, t.TempDir(), environment, files[0], files[1], files[2], nil)
			took := time.Since(began)
			_ = console.Close()
			select {
			case <-s.ended:
			case <-time.After(20 * time.Second):
				t.Error("the output does not end")
			}
			t.Logf("%v: %#x %.600q", took, code, s)
			if failure != nil || code != c.code {
				t.Errorf("exit code %#x, %v", code, failure)
			}
			for _, text := range c.want {
				if !strings.Contains(s.String(), text) {
					t.Errorf("%q is missing", text)
				}
			}
			if strings.Contains(s.String(), "\x1b[6n") != c.answers || strings.Contains(s.String(), "\x1b[2J") || strings.Contains(s.String(), "\x1b[?1004h") {
				t.Error("the other terminal gets what it should not")
			}
			for _, output := range outputs {
				t.Logf("pipe: %q", output)
			}
			if c.mode != "much" {
				return
			}
			text := s.String()
			for i := range 20000 {
				if !strings.Contains(text, fmt.Sprintf("line %d\r\n", i)) && i != 19999 {
					t.Fatalf("line %d is missing: %.300q", i, text[max(0, len(text)-300):])
				}
			}
		})
	}
}

func types(keys string) func(*testing.T, *Console, *shown, func()) {
	return func(_ *testing.T, c *Console, _ *shown, _ func()) { _, _ = c.Write([]byte(keys)) }
}
