package configedit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
)

func TestConcurrentScopedCommandsRebaseOnLatestSource(t *testing.T) {
	text := "# retained\r\nprofile='app'\r\n[commands.a]\r\nexec=['a']\r\n[commands.b]\r\nexec=['b']\r\n"
	path, _ := fixture(t, text)
	runtime := t.TempDir()
	results := make(chan *protocol.Error, 2)
	start := make(chan struct{})
	for _, name := range []string{"a", "b"} {
		in := previewEdit(t, path, Operation{Op: "command.update", Name: name, Value: map[string]any{"exec": []any{"next-" + name}}})
		in.Runtime = runtime
		go func() { <-start; _, e := Evaluate(context.Background(), path, in); results <- e }()
	}
	close(start)
	for range 2 {
		if e := <-results; e != nil {
			t.Fatal(e, e.Details)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "next-a") || !strings.Contains(string(data), "next-b") || !strings.HasPrefix(string(data), "# retained\r\n") || strings.Contains(strings.ReplaceAll(string(data), "\r\n", ""), "\n") {
		t.Fatal("preservation", err)
	}
}

func TestScopedSourceCommentsAndIdenticalReplacement(t *testing.T) {
	text := "profile='app'\n[commands.a]\nexec=['a']\n"
	path, _ := fixture(t, text)
	in := previewEdit(t, path, Operation{Op: "command.update", Name: "a", Value: map[string]any{"exec": []any{"next"}}})
	another := filepath.Join(filepath.Dir(path), "other.toml")
	if err := os.WriteFile(another, []byte(text), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(another, path); err != nil {
		t.Fatal(err)
	}
	if _, e := Evaluate(context.Background(), path, in); e == nil || e.Code != "config_revision_conflict" {
		t.Fatal("replacement", e)
	}
	in = previewEdit(t, path, in.Operations...)
	if err := os.WriteFile(path, []byte("# external\n"+text), 0640); err != nil {
		t.Fatal(err)
	}
	if _, e := Evaluate(context.Background(), path, in); e != nil {
		t.Fatal("comment", e)
	}
	body, e := os.ReadFile(path)
	if e != nil || !strings.HasPrefix(string(body), "# external\n") {
		t.Fatal("external comment lost", e)
	}
}
