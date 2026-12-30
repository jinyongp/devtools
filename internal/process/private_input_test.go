package process

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The child stands for a program that reads each KEY=@path argument once.
func TestPrivateInputHelper(t *testing.T) {
	behavior := os.Getenv("DEVTOOLS_TEST_PRIVATE_INPUT")
	if behavior == "" {
		t.Skip("owned subprocess only")
	}
	for _, arg := range os.Args[1:] {
		_, path, found := strings.Cut(arg, "=@")
		if !found || behavior == "ignore" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Printf("%d %x\n", len(data), data[max(0, len(data)-4):])
	}
	if behavior == "wait" {
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

func executeWithInputs(ctx context.Context, t *testing.T, behavior string, inputs [][]byte) (int, string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	var passed []string
	code, failure := ExecuteWithInputs(ctx, inputs, func(paths []string) []string {
		passed = []string{self, "-test.run=^TestPrivateInputHelper$", "--"}
		for i, path := range paths {
			passed = append(passed, fmt.Sprintf("K%d=@%s", i, path))
		}
		return passed
	}, t.TempDir(), append(os.Environ(), "DEVTOOLS_TEST_PRIVATE_INPUT="+behavior), &out, &diagnostic)
	if failure != nil {
		t.Fatal(failure)
	}
	if strings.Contains(strings.Join(passed, " "), "synthetic") {
		t.Errorf("a value is in the arguments: %q", passed)
	}
	if diagnostic.Len() > 0 {
		t.Errorf("diagnostic %q", diagnostic.String())
	}
	return code, out.String()
}

func TestExecuteWithInputs(t *testing.T) {
	// The largest does not fit into any pipe buffer.
	inputs := [][]byte{[]byte("synthetic"), {}, []byte("two\nlines\n"), bytes.Repeat([]byte("synthetic\x00"), 100_000)}
	for range 16 {
		inputs = append(inputs, []byte("synthetic"))
	}
	want := "9 65746963\n0 \n10 6e65730a\n1000000 74696300\n" + strings.Repeat("9 65746963\n", 16)
	if code, out := executeWithInputs(context.Background(), t, "read", inputs); code != 0 || out != want {
		t.Errorf("exit %d, read:\n%s", code, out)
	}
}

func TestExecuteWithInputsEndsWithTheCommand(t *testing.T) {
	large := bytes.Repeat([]byte("synthetic"), 100_000)
	started := time.Now()
	if code, _ := executeWithInputs(context.Background(), t, "ignore", [][]byte{large, large}); code != 0 {
		t.Errorf("exit %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	executeWithInputs(ctx, t, "wait", [][]byte{large})
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("took %s", elapsed)
	}
}
