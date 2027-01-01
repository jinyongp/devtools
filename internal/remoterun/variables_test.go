//go:build !windows

package remoterun

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

// TestVariablesOfACommand sends hundreds of variables to a host that has other
// files, and compares them with what a command here gets.
func TestVariablesOfACommand(t *testing.T) {
	b, p := overSSH(t), folder(t)
	// Only this computer has the first directory. The other one is there too.
	gone, both := filepath.Join(testfs.TempDir(t), "only here"), testfs.TempDir(t)
	for _, directory := range []string{gone, filepath.Join(both, "with space"), filepath.Join(p.Folder, "node_modules")} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	linked := filepath.Join(testfs.TempDir(t), "link")
	if err := os.Symlink(p.Folder, linked); err != nil {
		t.Fatal(err)
	}
	same := map[string]string{
		"EMPTY": "", "LINES": "one\ntwo=2\n\n", "QUOTES": `a "b" 'c' \d $HOME`, "한글": "값", "CONTROL": "\x01\x1b[0m",
		"URL": "https://user:pass@example.invalid/a?b=c", "NOWHERE": "/not/here/either", "SHARED": both + "/with space",
		"SEARCH": both + ":/usr/bin:", "NODE_ENV": "production", "FROM_SHELL": "shell", "LONG": strings.Repeat("x", 100000), "REMOTE_HAS": "here",
	}
	for i := range 400 {
		same[fmt.Sprintf("NUMBER_%d", i)] = fmt.Sprint("value ", i)
	}
	moves := map[string]string{
		"TOP": "%s", "MADE": "%s/node_modules", "LATER": "%s/dist/later.js", "OPTIONS": "--require %s/hook.js --max=1", "SEVERAL": "%s/a:%s/b",
		"ADDRESS": "file://%s/index.html",
	}
	stays := map[string]string{
		"JAVA_HOME": gone, "TOOLS": "/usr/bin:" + gone, "REQUIRE": "--require " + gone + " -x", "MIXED": p.Folder + "/x:" + gone,
	}
	login := map[string]string{"HOME": "/home/me", "USER": "me", "SHELL": "/bin/other", "PATH": "/other/bin", "SSH_AUTH_SOCK": "/tmp/agent", "MAIL": "/mail", "DEVTOOLS_TASK_CONTEXT": "private"}
	environment := []string{"PWD=" + linked, "THROUGH=" + linked + "/x"}
	want := maps.Clone(same)
	there := filepath.Join(b.root(), "work", sender+"-", "files", filepath.Base(p.Folder))
	want["THROUGH"] = there + "/x"
	for name, value := range moves {
		want[name] = strings.ReplaceAll(value, "%s", there)
		environment = append(environment, name+"="+strings.ReplaceAll(value, "%s", p.Folder))
	}
	for _, list := range []map[string]string{same, stays, login} {
		for name, value := range list {
			environment = append(environment, name+"="+value)
		}
	}
	// What devtools puts in goes over the shell, as for a command here.
	values := []Value{{Name: "FROM_SHELL", Value: "vault"}, {Name: "TOKEN", Value: "two\nlines", Secret: true}, {Name: "VAULT_PATH", Value: gone}}
	for _, v := range values {
		want[v.Name] = v.Value
	}
	run := func(c Command) (Result, map[string]string) {
		c.Environment, c.Values = environment, values
		prepared, err := p.Prepare(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Close()
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
		connection, err := b.connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		output := strings.Builder{}
		result, err := prepared.Execute(t.Context(), connection, nil, &output, &output)
		if err != nil || result.Code != 0 {
			t.Fatal(result, err, output.String())
		}
		got := map[string]string{}
		for item := range strings.SplitSeq(strings.TrimSuffix(output.String(), "\x00"), "\x00") {
			name, value, _ := strings.Cut(item, "=")
			got[name] = strings.Replace(value, sender+"-"+prepared.folder.ID, sender+"-", -1)
		}
		return result, got
	}
	result, got := run(Command{Arguments: []string{"env", "-0"}})
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s: got %.200q, want %.200q", name, got[name], value)
		}
	}
	for name := range stays {
		if value, found := got[name]; found {
			t.Errorf("%s came as %q", name, value)
		}
	}
	for name, value := range login {
		if got[name] == value {
			t.Errorf("%s belongs to the login there, but is %q", name, value)
		}
	}
	slices.Sort(result.Left)
	if !slices.Equal(result.Left, slices.Sorted(maps.Keys(stays))) {
		t.Errorf("left here: %q", result.Left)
	}
	if got["HOME"] != b.home || got["PWD"] != there || !strings.HasPrefix(got["PATH"], filepath.Join(b.root(), "bin")) {
		t.Errorf("HOME=%s PWD=%s PATH=%s", got["HOME"], got["PWD"], got["PATH"])
	}
}
