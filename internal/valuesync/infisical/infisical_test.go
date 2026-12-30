package infisical

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/valuesync"
)

var remote = valuesync.Remote{Host: DefaultHost, ProjectID: "project-id", Project: "demo-1", Name: "demo", Env: "dev", Path: "/"}

// scripted answers requests by a part of their arguments and records them all.
type scripted struct {
	sync.Mutex
	answers map[string]result
	calls   []string
}

func (s *scripted) run(_ context.Context, args []string) (result, error) {
	s.Lock()
	defer s.Unlock()
	line := strings.Join(args, " ")
	s.calls = append(s.calls, line)
	best := ""
	for part := range s.answers {
		if strings.Contains(line, part) && len(part) > len(best) {
			best = part
		}
	}
	if best == "" {
		return result{code: 1, notice: []byte("unexpected request")}, nil
	}
	answer := s.answers[best]
	answer.out = slices.Clone(answer.out) // the caller clears what it read
	return answer, nil
}

func ok(text string) result               { return result{out: []byte(text)} }
func failed(code int, text string) result { return result{code: code, notice: []byte(text)} }

func failure(t *testing.T, err error) valuesync.Failure {
	t.Helper()
	var found *valuesync.Failure
	if !errors.As(err, &found) {
		t.Fatalf("got %v, want a provider failure", err)
	}
	return *found
}

func TestReadReturnsSharedValues(t *testing.T) {
	s := &scripted{answers: map[string]result{
		"export":         ok(`[{"key":"PLAIN","value":"one","type":"shared"},{"key":"REF","value":"resolved","type":"shared"},{"key":"PLAIN","value":"mine","type":"personal"},{"key":"SECRET","value":"<hidden>","type":"shared","secretValueHidden":true},{"key":"FROM","value":"import","type":"shared"},{"key":"EMPTY","value":"","type":"shared"}]`),
		"--expand=false": ok(`[{"key":"PLAIN","value":"one","type":"shared"},{"key":"REF","value":"${PLAIN}","type":"shared"},{"key":"SECRET","value":"<hidden>","type":"shared","secretValueHidden":true},{"key":"EMPTY","value":"","type":"shared"}]`),
	}}
	provider := CLI{run: s.run}
	values, err := provider.Read(context.Background(), remote, false)
	want := map[string]valuesync.RemoteValue{"PLAIN": {Text: "one"}, "REF": {Text: "resolved"}, "SECRET": {Hidden: true}, "FROM": {Text: "import"}, "EMPTY": {}}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("values %+v, error %v", values, err)
	}
	if len(s.calls) != 1 {
		t.Fatalf("a pull must read once: %q", s.calls)
	}
	for _, part := range []string{"--format=json", "--secret-overriding=false", "--projectId project-id", "--env dev", "--path /", "--domain " + DefaultHost, "--silent"} {
		if !strings.Contains(s.calls[0], part) {
			t.Errorf("request %q lacks %q", s.calls[0], part)
		}
	}

	values, err = provider.Read(context.Background(), remote, true)
	want["REF"] = valuesync.RemoteValue{Text: "resolved", Reference: true}
	want["FROM"] = valuesync.RemoteValue{Text: "import", Imported: true}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("values %+v, error %v", values, err)
	}
}

func TestReadFailures(t *testing.T) {
	const good = `[{"key":"A","value":"private-value","type":"shared"}]`
	for name, tc := range map[string]struct {
		answer       result
		code, reason string
	}{
		"earlier copy":     {result{out: []byte(good), notice: []byte("Unable to fetch the latest secret(s) due to connection error, serving secrets from last successful fetch.")}, valuesync.Unavailable, valuesync.Offline},
		"offline":          {failed(1, "error: Unable to complete api request [err=dial tcp: lookup]"), valuesync.Unavailable, valuesync.Offline},
		"no such place":    {failed(1, "[Method: GET] [Response Code: 404 Not Found]"), valuesync.AccessDenied, valuesync.NotFoundOrDenied},
		"denied":           {failed(1, "[Response Code: 403 Forbidden]"), valuesync.AccessDenied, valuesync.NotFoundOrDenied},
		"expired":          {failed(1, "[Response Code: 401 Unauthorized]"), valuesync.LoginRequired, valuesync.SessionExpired},
		"signed out":       {failed(1, `{"error":{"code":"auth_required","message":"x"}}`), valuesync.LoginRequired, valuesync.SignedOut},
		"limited":          {failed(1, "[Response Code: 429 Too Many Requests]"), valuesync.Unavailable, valuesync.RateLimited},
		"broken server":    {failed(1, "[Response Code: 502 Bad Gateway]"), valuesync.Unavailable, valuesync.ServerError},
		"unknown status":   {failed(1, "[Response Code: 418 I'm a teapot]"), valuesync.Unavailable, valuesync.InvalidResponse},
		"unknown error":    {failed(2, "panic"), valuesync.Unavailable, valuesync.InvalidResponse},
		"not JSON":         {ok("A=private-value"), valuesync.Unavailable, valuesync.InvalidResponse},
		"empty output":     {ok(""), valuesync.Unavailable, valuesync.InvalidResponse},
		"same key twice":   {ok(`[{"key":"A","value":"1","type":"shared"},{"key":"A","value":"2","type":"shared"}]`), valuesync.Unavailable, valuesync.InvalidResponse},
		"item without key": {ok(`[{"value":"1","type":"shared"}]`), valuesync.Unavailable, valuesync.InvalidResponse},
	} {
		for _, origins := range []bool{false, true} {
			s := &scripted{answers: map[string]result{"export": tc.answer}}
			values, err := CLI{run: s.run}.Read(context.Background(), remote, origins)
			got := failure(t, err)
			if values != nil || got.Code != tc.code || got.Reason != tc.reason {
				t.Errorf("%s: values %v, got %s %s, want %s %s", name, values, got.Code, got.Reason, tc.code, tc.reason)
			}
			if strings.Contains(err.Error(), "private-value") {
				t.Errorf("%s: the error holds a value", name)
			}
		}
		// Only one of two reads fails.
		s := &scripted{answers: map[string]result{"export": ok(good), "--expand=false": tc.answer}}
		if _, err := (CLI{run: s.run}).Read(context.Background(), remote, true); failure(t, err).Reason != tc.reason {
			t.Errorf("%s: a failed second read was accepted: %v", name, err)
		}
	}
}

func TestSignIn(t *testing.T) {
	const eu = "https://eu.infisical.com"
	session := func(status, domain string) result {
		return ok(`{"sessions":[{"status":"` + status + `","domain":"` + domain + `","email":"private@example.invalid"}]}`)
	}
	for name, tc := range map[string]struct {
		host         string
		version      result
		status       result
		want         string
		code, reason string
		fix          string
	}{
		"current host":       {"", ok("infisical version 0.46.4\n"), session("authenticated", eu), eu, "", "", ""},
		"named host":         {eu, ok("infisical version 1.0.0\n"), session("authenticated", eu), eu, "", "", ""},
		"signed out":         {"", ok("infisical version 0.46.4\n"), result{code: 1, out: []byte(`{"sessions": []}`)}, "", valuesync.LoginRequired, valuesync.SignedOut, "infisical login"},
		"another host":       {eu, ok("infisical version 0.46.4\n"), failed(1, "profile belongs to a different instance"), "", valuesync.LoginRequired, valuesync.SignedOut, "infisical login --domain " + eu},
		"expired":            {"", ok("infisical version 0.46.4\n"), session("expired", DefaultHost), "", valuesync.LoginRequired, valuesync.SessionExpired, "infisical login"},
		"rejected elsewhere": {"", ok("infisical version 0.46.4\n"), session("rejected", eu), "", valuesync.LoginRequired, valuesync.SessionExpired, "infisical login --domain " + eu},
		"no host":            {"", ok("infisical version 0.46.4\n"), session("authenticated", ""), "", valuesync.Unavailable, valuesync.InvalidResponse, ""},
		"too old":            {"", ok("infisical version 0.41.0\n"), failed(1, "unknown command"), "", valuesync.CLIOutdated, valuesync.VersionMismatched, ""},
		"unknown version":    {"", ok("infisical version devel\n"), session("authenticated", eu), "", valuesync.CLIOutdated, valuesync.VersionMismatched, ""},
	} {
		s := &scripted{answers: map[string]result{"--version": tc.version, "login status": tc.status}}
		host, err := CLI{run: s.run}.SignIn(context.Background(), tc.host)
		if tc.code == "" {
			if err != nil || host != tc.want {
				t.Errorf("%s: host %q, error %v", name, host, err)
			}
			continue
		}
		got := failure(t, err)
		if host != "" || got.Code != tc.code || got.Reason != tc.reason {
			t.Errorf("%s: host %q, got %+v", name, host, got)
		}
		if tc.fix != "" && strings.Join(got.Fix, " ") != tc.fix {
			t.Errorf("%s: fix %q, want %q", name, got.Fix, tc.fix)
		}
		if tc.code == valuesync.CLIOutdated && got.Required != MinimumVersion {
			t.Errorf("%s: required version %q", name, got.Required)
		}
	}
}

func TestProjects(t *testing.T) {
	for name, tc := range map[string]struct {
		answer result
		want   []valuesync.Project
		reason string
	}{
		"listed":       {ok(`[{"id":"1","name":"Demo","slug":"demo-1","environments":[{"id":"e","name":"Development","slug":"dev"},{"slug":"prod"}]},{"id":"2","slug":"bare"}]`), []valuesync.Project{{ID: "1", Slug: "demo-1", Name: "Demo", Envs: []string{"dev", "prod"}}, {ID: "2", Slug: "bare", Name: "bare", Envs: []string{}}}, ""},
		"none":         {ok(`[]`), []valuesync.Project{}, ""},
		"without slug": {ok(`[{"id":"1"}]`), nil, valuesync.InvalidResponse},
		"not JSON":     {ok(`No projects`), nil, valuesync.InvalidResponse},
		"signed out":   {failed(1, `{"error":{"code":"auth_required"}}`), nil, valuesync.SignedOut},
	} {
		s := &scripted{answers: map[string]result{"projects get": tc.answer}}
		got, err := CLI{run: s.run}.Projects(context.Background(), DefaultHost)
		if tc.reason != "" {
			if failure(t, err).Reason != tc.reason {
				t.Errorf("%s: %v", name, err)
			}
		} else if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, error %v", name, got, err)
		}
	}
}

func TestSlowAndCanceledRequests(t *testing.T) {
	waiting := CLI{limit: 10 * time.Millisecond, run: func(ctx context.Context, _ []string) (result, error) {
		<-ctx.Done()
		return result{}, unavailable(valuesync.InvalidResponse)
	}}
	if _, err := waiting.Read(context.Background(), remote, true); failure(t, err).Reason != valuesync.Timeout {
		t.Fatalf("got %v", err)
	}
	waiting.limit = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if _, err := waiting.Read(ctx, remote, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

// The test binary stands in for the infisical command.
func TestMain(m *testing.M) {
	switch os.Getenv("DEVTOOLS_TEST_INFISICAL") {
	case "":
		os.Exit(m.Run())
	case "echo":
		token, set := os.LookupEnv("INFISICAL_TOKEN")
		_ = json.NewEncoder(os.Stdout).Encode([]map[string]string{
			{"key": "ARGS", "value": strings.Join(os.Args[1:], " ")},
			{"key": "TOKEN", "value": token + map[bool]string{true: "set"}[set]},
			{"key": "UPDATE", "value": os.Getenv("INFISICAL_DISABLE_UPDATE_CHECK")},
			{"key": "KEPT", "value": os.Getenv("INFISICAL_PROFILE")},
			{"key": "TASK", "value": os.Getenv("DEVTOOLS_TASK_CONTEXT")},
		})
	case "large":
		_, _ = io.CopyN(os.Stdout, zeros{}, 64<<20)
	case "slow":
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

type zeros struct{}

func (zeros) Read(data []byte) (int, error) { return len(data), nil }

func install(t *testing.T, behavior string) {
	t.Helper()
	name := "infisical"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err = os.WriteFile(filepath.Join(directory, name), program, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
	t.Setenv("DEVTOOLS_TEST_INFISICAL", behavior)
}

func TestRunsTheInstalledCommand(t *testing.T) {
	install(t, "echo")
	t.Setenv("INFISICAL_TOKEN", "service-token")
	t.Setenv("INFISICAL_DISABLE_UPDATE_CHECK", "0")
	t.Setenv("INFISICAL_PROFILE", "work")
	t.Setenv("DEVTOOLS_TASK_CONTEXT", "private")
	values, err := CLI{}.Read(context.Background(), remote, false)
	if err != nil {
		t.Fatal(err)
	}
	if values["TOKEN"].Text != "" || values["UPDATE"].Text != "1" || values["KEPT"].Text != "work" || values["TASK"].Text != "" {
		t.Errorf("environment: %+v", values)
	}
	if !strings.HasPrefix(values["ARGS"].Text, "secrets-manager secrets export ") {
		t.Errorf("arguments: %q", values["ARGS"].Text)
	}
}

func TestLimitsTheInstalledCommand(t *testing.T) {
	install(t, "large")
	if _, err := (CLI{}).Read(context.Background(), remote, false); failure(t, err).Reason != valuesync.InvalidResponse {
		t.Errorf("large output: %v", err)
	}
	t.Setenv("DEVTOOLS_TEST_INFISICAL", "slow")
	started := time.Now()
	if _, err := (CLI{limit: 200 * time.Millisecond}).Read(context.Background(), remote, false); failure(t, err).Reason != valuesync.Timeout {
		t.Errorf("slow command: %v", err)
	}
	if waited := time.Since(started); waited > 20*time.Second {
		t.Errorf("the slow command ran for %s", waited)
	}
}

func TestMissingCommand(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := CLI{}.SignIn(context.Background(), "")
	got := failure(t, err)
	if got.Code != valuesync.CLIMissing || got.Reason != valuesync.CommandNotFound || got.Help == "" {
		t.Fatalf("got %+v", got)
	}
	if runtime.GOOS == "linux" && got.Fix != nil {
		t.Fatalf("suggested a tool that is not installed: %q", got.Fix)
	}
}

func TestUpdateCommandFollowsTheInstallation(t *testing.T) {
	for path, want := range map[string]string{
		"/home/linuxbrew/.linuxbrew/Cellar/infisical/0.41.0/bin/infisical": "brew upgrade infisical",
		"/usr/lib/node_modules/@infisical/cli/bin/infisical":               "npm install -g @infisical/cli@latest",
		"/usr/local/bin/infisical":                                         "",
	} {
		if got := strings.Join(updateCommand(path), " "); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}
