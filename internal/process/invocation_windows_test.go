package process

import (
	"bytes"
	"context"
	"encoding/json"
	"golang.org/x/sys/windows"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWindowsArgvChild(t *testing.T) {
	mode := os.Getenv("DEVTOOLS_ARGV_CHILD")
	if mode == "" {
		return
	}
	switch mode {
	case "args":
		for i, arg := range os.Args {
			if arg == "--" {
				_ = json.NewEncoder(os.Stdout).Encode(os.Args[i+1:])
				os.Exit(0)
			}
		}
		os.Exit(90)
	case "streams":
		_, _ = io.Copy(os.Stdout, os.Stdin)
		_, _ = io.WriteString(os.Stderr, "diagnostic")
		os.Exit(27)
	case "positional":
		_, _ = io.WriteString(os.Stdout, os.Getenv("DEVTOOLS_ARGV_POSITIONAL"))
		os.Exit(0)
	case "sleep":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	os.Exit(91)
}
func windowsChild(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "한글 with spaces")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "child.exe")
	if err = os.WriteFile(child, body, 0600); err != nil {
		t.Fatal(err)
	}
	return dir, child
}
func TestWindowsCaseInsensitiveEnvironment(t *testing.T) {
	env := Environment([]string{`=C:=C:\work`, "Path=old", "VALUE=old"}, map[string]string{"PATH": "new", "VALUE": "new"})
	if selectedEnvironment(env, "path") != "new" || selectedEnvironment(env, "value") != "new" {
		t.Fatal("injected environment did not win")
	}
	if !strings.Contains(strings.Join(env, "\n"), `=C:=C:\work`) {
		t.Fatal("drive environment entry lost")
	}
	count := 0
	for _, entry := range env {
		key, _, _ := splitEnvironment(entry)
		if strings.EqualFold(key, "PATH") {
			count++
		}
	}
	if count != 1 {
		t.Fatal("duplicate case variants remain")
	}
	e := ValidateEnvironment(map[string]string{"Path": "secret-one", "PATH": "secret-two"})
	if e == nil || e.Code != "invalid_argument" {
		t.Fatal("ambiguous injection accepted")
	}
	encoded, _ := json.Marshal(e)
	if strings.Contains(string(encoded), "secret-") {
		t.Fatal("environment values exposed in error")
	}
	if keys, ok := e.Details["keys"].([]string); !ok || len(keys) != 2 {
		t.Fatal("conflicting key names missing")
	}
}
func TestWindowsSelectedPathAndPathext(t *testing.T) {
	dir, child := windowsChild(t)
	env := Environment(os.Environ(), map[string]string{"Path": dir, "PATHEXT": ".cmd;.exe"})
	got, e := LookPath("child", t.TempDir(), env)
	if e != nil || !strings.EqualFold(got, child) {
		t.Fatalf("PATH/PATHEXT lookup: %q %v", got, e)
	}
	got, e = LookPath(`.\child`, dir, env)
	if e != nil || !strings.EqualFold(got, child) {
		t.Fatalf("explicit relative extension lookup: %q %v", got, e)
	}
	if _, e = LookPath("child", dir, []string{"PATH=;", "PATHEXT=.EXE"}); e == nil || e.ExitCode != 127 {
		t.Fatal("implicit cwd search enabled")
	}
	if _, e = LookPath(`C:child`, dir, env); e == nil || e.Code != "invalid_argument" {
		t.Fatal("drive-relative executable accepted")
	}
}
func TestWindowsExeLiteralArgv(t *testing.T) {
	dir, child := windowsChild(t)
	args := []string{"", "two words", "한글", `a"b`, `C:\trailing\`, "%PATH%", "!bang!", "a&b", "a|b", "a^b", "(x)", "line\nfeed"}
	command := append([]string{child, "-test.run=TestWindowsArgvChild", "--"}, args...)
	env := Environment(os.Environ(), map[string]string{"DEVTOOLS_ARGV_CHILD": "args"})
	var out, diagnostic bytes.Buffer
	code, e := Execute(context.Background(), command, dir, env, nil, &out, &diagnostic)
	if e != nil || code != 0 {
		t.Fatalf("execute: %d %v %s", code, e, &diagnostic)
	}
	var got []string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, args) {
		t.Fatalf("literal argv mismatch: %q", got)
	}
}
func TestWindowsBatchLiteralDomain(t *testing.T) {
	dir, _ := windowsChild(t)
	script := filepath.Join(dir, "fixture.cmd")
	env := Environment(os.Environ(), map[string]string{"DEVTOOLS_ARGV_CHILD": "args"})
	wrapper := []byte("@\"%~dp0child.exe\" -test.run=TestWindowsArgvChild -- %*\r\n")
	for _, name := range []string{"fixture.cmd", "fixture.bat"} {
		if err := os.WriteFile(filepath.Join(dir, name), wrapper, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"fixture.cmd", []string{"", "two words", "한글", `C:\trailing\`, "!bang!", "a&b", "a|b", "a^b", "(x)", "<xml>"}},
		{"fixture.cmd.", []string{"--config", `{"build":{"devUrl":"http://127.0.0.1:1421","beforeDevCommand":"pnpm exec vite"}}`}},
		{"fixture.bat ", []string{"", "한글", `"leading and trailing"`, `a"b""c`, `C:\space here\"a\`}},
	} {
		t.Run(strings.TrimRight(tc.name, " "), func(t *testing.T) {
			checkWindowsArgv(t, append([]string{filepath.Join(dir, tc.name)}, tc.args...), tc.args, dir, env)
		})
	}
	for _, args := range [][]string{{"50%"}, {"line\nfeed"}, {"carriage\rreturn"}, {"nul\x00byte"}, {`a"b`, "x&y"}} {
		if _, e := prepareInvocation(context.Background(), append([]string{script}, args...), dir, env); e == nil || e.Code != "invalid_argument" {
			t.Fatalf("forbidden batch argument accepted: %v", e)
		}
	}
	badScript := filepath.Join(dir, "percent%script.cmd")
	if err := os.WriteFile(badScript, []byte("@exit /b 0\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, e := prepareInvocation(context.Background(), []string{badScript}, dir, env); e == nil || e.Code != "invalid_argument" {
		t.Fatal("percent script path accepted")
	}
}

func TestWindowsBatchEncodedLength(t *testing.T) {
	const interpreter = `C:\Windows\System32\cmd.exe`
	const path = `C:\fixture.cmd`
	base, err := batchCommandLine(interpreter, path, []string{""})
	if err != nil {
		t.Fatal(err)
	}
	padding := batchCommandLineLimit - int(utf16Units(base))
	line, err := batchCommandLine(interpreter, path, []string{strings.Repeat("x", padding)})
	if err != nil || utf16Units(line) != batchCommandLineLimit {
		t.Fatalf("batch line at limit: %d %v", utf16Units(line), err)
	}
	for _, input := range []string{
		strings.Repeat("x", padding) + "x",
		strings.Repeat("한", padding-1) + "🙂",
		strings.Repeat(`"`, padding/2),
	} {
		if _, err := batchCommandLine(interpreter, path, []string{input}); err == nil || err.Code != "argv_too_large" {
			t.Fatalf("encoded batch line over limit: %v", err)
		}
	}
}

func TestWindowsBatchPositionalSyntax(t *testing.T) {
	dir, _ := windowsChild(t)
	script := filepath.Join(dir, "position.cmd")
	if err := os.WriteFile(script, []byte("@set \"DEVTOOLS_ARGV_POSITIONAL=%~1\"\r\n@\"%~dp0child.exe\" -test.run=TestWindowsArgvChild\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := Environment(os.Environ(), map[string]string{"DEVTOOLS_ARGV_CHILD": "positional"})
	var output, diagnostic bytes.Buffer
	code, err := Execute(context.Background(), []string{script, `C:\fixture path\`}, dir, env, nil, &output, &diagnostic)
	if err != nil || code != 0 || output.String() != `C:\fixture path\\` {
		t.Fatalf("batch positional syntax: %d %v %q %s", code, err, &output, &diagnostic)
	}
}
func TestWindowsExplicitPowerShellAndStreams(t *testing.T) {
	dir, child := windowsChild(t)
	script := filepath.Join(dir, "fixture.ps1")
	if err := os.WriteFile(script, []byte("exit 0"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{script, script + "."} {
		if _, e := prepareInvocation(context.Background(), []string{path}, dir, os.Environ()); e == nil || e.Code != "invalid_argument" || !strings.Contains(e.Message, "-File") {
			t.Fatalf("implicit PowerShell invocation: %v", e)
		}
	}
	env := Environment(os.Environ(), map[string]string{"DEVTOOLS_ARGV_CHILD": "streams"})
	var out, diagnostic bytes.Buffer
	code, e := Execute(context.Background(), []string{child, "-test.run=TestWindowsArgvChild"}, dir, env, strings.NewReader("input"), &out, &diagnostic)
	if e != nil || code != 27 || out.String() != "input" || diagnostic.String() != "diagnostic" {
		t.Fatalf("streams/exit: %d %v %q %q", code, e, &out, &diagnostic)
	}
}
func TestWindowsCancelledBeforeCreateProcess(t *testing.T) {
	dir, child := windowsChild(t)
	env := Environment(os.Environ(), map[string]string{"DEVTOOLS_ARGV_CHILD": "sleep"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	code, e := Execute(ctx, []string{child, "-test.run=TestWindowsArgvChild"}, dir, env, nil, io.Discard, io.Discard)
	if e != nil || code != 130 {
		t.Fatalf("cancel: %d %v", code, e)
	}
}
func TestWindowsRealNpmPnpmShims(t *testing.T) {
	if os.Getenv("DEVTOOLS_TEST_PACKAGE_SHIMS") != "1" {
		t.Skip("real Node/package-manager shims are supplied by native CI")
	}
	for _, name := range []string{"npm.cmd", "pnpm.cmd"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var out, diagnostic bytes.Buffer
			code, e := Execute(context.Background(), []string{name, "--version"}, dir, os.Environ(), nil, &out, &diagnostic)
			version := strings.TrimSpace(out.String())
			if e != nil || code != 0 || version == "" {
				t.Fatalf("real %s: %d %v %s", name, code, e, &diagnostic)
			}

			manifest, err := json.Marshal(map[string]any{
				"name": "devtools-native-argv", "private": true, "packageManager": strings.TrimSuffix(name, ".cmd") + "@" + version,
			})
			if err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(dir, "package.json")
			if err := os.WriteFile(manifestPath, manifest, 0600); err != nil {
				t.Fatal(err)
			}
			const payload = `{"subject":"한글 and spaces","port":1421}`
			env := Environment(os.Environ(), map[string]string{
				"COREPACK_ENABLE_NETWORK":  "0",
				"COREPACK_ENABLE_AUTO_PIN": "0",
				"npm_config_cache":         filepath.Join(dir, "npm-cache"),
				"npm_config_offline":       "true",
			})
			if name == "npm.cmd" {
				// npm pkg set observes the JSON in the native CLI and only
				// writes this manifest. npm exec can consult the registry.
				diagnostic.Reset()
				code, failure := Execute(context.Background(), []string{name, "pkg", "set", "--json", "probe=" + payload}, dir, env, nil, io.Discard, &diagnostic)
				if failure != nil || code != 0 {
					t.Fatalf("npm pkg set: %d %v %s", code, failure, &diagnostic)
				}
				body, err := os.ReadFile(manifestPath)
				if err != nil {
					t.Fatal(err)
				}
				var updated struct {
					Probe struct {
						Subject string
						Port    int
					}
				}
				if err := json.Unmarshal(body, &updated); err != nil || updated.Probe.Subject != "한글 and spaces" || updated.Probe.Port != 1421 {
					t.Fatalf("npm did not receive the JSON argument: %+v %v", updated, err)
				}
				return
			}
			bins := filepath.Join(dir, "node_modules", ".bin")
			if err := os.MkdirAll(bins, 0700); err != nil {
				t.Fatal(err)
			}
			for file, contents := range map[string][]byte{
				filepath.Join(dir, "pnpm-workspace.yaml"): []byte("verifyDepsBeforeRun: false\nupdateNotifier: false\n"),
				filepath.Join(bins, "dvt-argv.cmd"):       []byte("@node.exe \"%~dp0argv.cjs\" %*\r\n"),
				filepath.Join(bins, "argv.cjs"):           []byte("console.log(JSON.stringify(process.argv.slice(2)))\n"),
			} {
				if err := os.WriteFile(file, contents, 0600); err != nil {
					t.Fatal(err)
				}
			}
			env = Environment(env, map[string]string{"npm_config_store_dir": filepath.Join(dir, "pnpm-store")})
			args := []string{"--config", payload}
			command := []string{name, "exec", "dvt-argv"}
			checkWindowsArgv(t, append(command, args...), args, dir, env)
		})
	}
}

func checkWindowsArgv(t *testing.T, command, expected []string, dir string, env []string) {
	t.Helper()
	var out, diagnostic bytes.Buffer
	code, e := Execute(context.Background(), command, dir, env, nil, &out, &diagnostic)
	if e != nil || code != 0 {
		t.Fatalf("execute: %d %v %s", code, e, &diagnostic)
	}
	var got []string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode argv: %v (%q)", err, &out)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("argv mismatch: got %q, want %q", got, expected)
	}
}

func TestWindowsActualPowerShellCallers(t *testing.T) {
	dir, child := windowsChild(t)
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	shells := []string{filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")}
	if modern, err := exec.LookPath("pwsh.exe"); err == nil {
		shells = append(shells, modern)
	} else if os.Getenv("CI") == "true" {
		t.Fatal("PowerShell 7 is required by native CI")
	}
	// PS5.1's legacy native parser drops empty arguments before our CLI sees
	// them. Empty argv is verified separately at our direct-executable boundary.
	script := filepath.Join(dir, "caller.ps1")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	body := "\ufeff$ErrorActionPreference = 'Stop'\r\n$OutputEncoding = [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)\r\n$env:DEVTOOLS_ARGV_CHILD = 'args'\r\n& " + quote(child) + " '-test.run=TestWindowsArgvChild' '--' 'two words' '한글' 'a&b'\r\nexit $LASTEXITCODE\r\n"
	if err := os.WriteFile(script, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	for _, shell := range shells {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			command := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script)
			command.Dir = dir
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("shell caller: %v %s", err, output)
			}
			var got []string
			if err = json.Unmarshal(bytes.TrimPrefix(output, []byte{0xef, 0xbb, 0xbf}), &got); err != nil {
				t.Fatalf("shell output: %v %q", err, output)
			}
			if !reflect.DeepEqual(got, []string{"two words", "한글", "a&b"}) {
				t.Fatalf("shell argv: %q", got)
			}
		})
	}
}
