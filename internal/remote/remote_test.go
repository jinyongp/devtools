//go:build !windows

package remote

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/testssh"
)

// The test binary is the devtools that is sent. Its directory on the host tells
// which version it plays.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__remote" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		executable, _ := os.Executable()
		found := regexp.MustCompile(`/([^/]+)-c0ffee(-[0-9a-f]{16})?-[A-Za-z]+-[a-z0-9_]+/[^/]+$`).FindStringSubmatch(executable)
		if found == nil {
			fmt.Fprintln(os.Stderr, "unknown version")
			os.Exit(1)
		}
		program := Program{Version: found[1], Commit: "c0ffee", Serve: func(_ context.Context, _ string, connection io.ReadWriter) error {
			_, err := io.Copy(io.Discard, connection)
			return err
		}}
		if err := program.Main(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const sender = "0123456789abcdef"

func testClient(t *testing.T, server *testssh.Server) *Client {
	t.Helper()
	client := &Client{Name: "builder", Build: Build{Version: "1.2.3", Commit: "c0ffee", Cache: testfs.TempDir(t), Sender: sender}}
	if server != nil {
		client.Address, client.SSH = server.Address, server.Command
		client.Sockets = SocketDirectory(server.Directory)
		if client.sockets() == "" {
			t.Fatal("the path for reused connections is too long")
		}
		t.Cleanup(func() {
			program, first := client.program()
			_ = exec.Command(program, append(first, "-o", "ControlPath="+client.sockets()+"/%C", "-O", "exit", "--", client.Address)...).Run()
			_ = os.RemoveAll(client.Sockets)
		})
	}
	return client
}

// connect returns what the user would see while it runs.
func connect(t *testing.T, client *Client) []string {
	t.Helper()
	messages, err := try(client)
	if err != nil {
		t.Fatalf("%v (%T)", err, err)
	}
	return messages
}

func try(client *Client) ([]string, error) {
	var mu sync.Mutex
	messages := []string{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctx = progress.WithObserver(ctx, func(event progress.Event) {
		mu.Lock()
		defer mu.Unlock()
		if !event.Finished {
			messages = append(messages, event.Message)
		}
	})
	session, err := client.Connect(ctx)
	if err != nil {
		return messages, err
	}
	if session.Hello.OS != runtime.GOOS || session.Hello.Arch != runtime.GOARCH {
		err = fmt.Errorf("unexpected %+v", session.Hello)
	}
	session.Close()
	return messages, err
}

// stored lists the files of devtools on the host.
func stored(t *testing.T, home string) []string {
	t.Helper()
	result := []string{}
	err := filepath.WalkDir(filepath.Join(home, Home), func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			// The host removes an earlier build just now.
			return nil
		}
		if err == nil && !entry.IsDir() {
			name, _ := filepath.Rel(filepath.Join(home, Home), path)
			result = append(result, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func hostPlatform() string {
	output, _ := exec.Command("uname", "-sm").Output()
	return strings.ReplaceAll(strings.TrimSpace(string(output)), " ", "-")
}

const sending = "Sending devtools to builder"

func TestConnectSendsDevtoolsOnce(t *testing.T) {
	t.Parallel()
	server := testssh.Start(t)
	// What an installed devtools has there, and a shell that prints something.
	installed := filepath.Join(server.Home, ".local/share/devtools/vault/key")
	if err := os.MkdirAll(filepath.Dir(installed), 0755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{installed: "installed", ".zshenv": "echo noise", ".bashrc": "echo noise; echo problem >&2"} {
		if !filepath.IsAbs(path) {
			path = filepath.Join(server.Home, path)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client := testClient(t, server)
	if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
		t.Fatal(messages)
	}
	directory := "bin/1.2.3-c0ffee-" + hostPlatform()
	want := fmt.Sprint([]string{directory + "/devtools", directory + "/lock", directory + "/lock.turnstile", directory + "/sender-" + sender})
	if got := fmt.Sprint(stored(t, server.Home)); got != want {
		t.Fatalf("%s, want %s", got, want)
	}
	for _, private := range []string{Home, Home + "/bin", Home + "/" + directory, Home + "/" + directory + "/devtools"} {
		if info, err := os.Stat(filepath.Join(server.Home, private)); err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("%s: %v %v", private, info.Mode(), err)
		}
	}
	for range 2 {
		if messages := connect(t, client); len(messages) != 0 {
			t.Fatal(messages)
		}
	}
	if body, err := os.ReadFile(installed); err != nil || string(body) != "installed" {
		t.Fatal(err)
	}
}

func TestConnectSendsDevtoolsAgainWhenItsFileIsUnusable(t *testing.T) {
	t.Parallel()
	server := testssh.Start(t)
	client := testClient(t, server)
	connect(t, client)
	path := filepath.Join(server.Home, Home, "bin/1.2.3-c0ffee-"+hostPlatform(), "devtools")
	for _, body := range []string{"", "#!/bin/sh\nexit 3\n"} {
		if err := errors.Join(os.Remove(path), os.WriteFile(path, []byte(body), 0700)); err != nil {
			t.Fatal(err)
		}
		if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
			t.Fatal(messages)
		}
	}
}

func TestConnectAtTheSameTime(t *testing.T) {
	t.Parallel()
	server := testssh.Start(t)
	client := testClient(t, server)
	var all sync.WaitGroup
	for range 6 {
		all.Go(func() {
			if _, err := try(client); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if files := stored(t, server.Home); len(files) != 4 {
		t.Fatal(files)
	}
}

func TestConnectRemovesEarlierBuilds(t *testing.T) {
	t.Parallel()
	server := testssh.Start(t)
	client := testClient(t, server)
	connect(t, client)
	other := *client
	other.Build.Version, other.Build.Sender = "1.2.4", "fedcba9876543210"
	connect(t, &other)
	builds := func() string {
		names := []string{}
		for _, file := range stored(t, server.Home) {
			if directory, found := strings.CutSuffix(file, "/devtools"); found {
				names = append(names, strings.TrimSuffix(strings.TrimPrefix(directory, "bin/"), "-c0ffee-"+hostPlatform()))
			}
		}
		return strings.Join(names, " ")
	}
	if got := builds(); got != "1.2.3 1.2.4" {
		t.Fatalf("a build of another computer: %s", got)
	}
	// 1.2.3 still runs while 1.2.5 arrives.
	running, err := client.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next := *client
	next.Build.Version = "1.2.5"
	connect(t, &next)
	if got := builds(); got != "1.2.3 1.2.4 1.2.5" {
		t.Fatalf("a running build: %s", got)
	}
	running.Close()
	for deadline := time.Now().Add(time.Minute); builds() != "1.2.4 1.2.5"; {
		// The host notices the end of a connection a little later.
		if time.Now().After(deadline) {
			t.Fatalf("an unused build: %s", builds())
		}
		connect(t, &next)
	}
}

func TestConnectToAnotherSystem(t *testing.T) {
	tools := testfs.TempDir(t)
	server := testssh.Start(t, "PATH="+tools+":/usr/bin:/bin:/usr/sbin:/sbin")
	uname := func(system, processor string) {
		t.Helper()
		script := fmt.Sprintf("#!/bin/sh\n[ $1 = -s ] && echo %s || echo %s\n", system, processor)
		if err := os.WriteFile(filepath.Join(tools, "uname"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	system, goos := "Darwin", "darwin"
	if runtime.GOOS == "darwin" {
		system, goos = "Linux", "linux"
	}
	uname(system, "aarch64")
	client := testClient(t, server)

	// The release for the other system is this test binary too.
	image, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	name := "devtools_1.2.3_" + goos + "_arm64.tar.gz"
	client.Build.keep(filepath.Join(client.Build.Cache, "1.2.3"), name, release(t, image))
	if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
		t.Fatal(messages)
	}

	// A damaged copy is downloaded again, here without success.
	t.Setenv("DEVTOOLS_RELEASE_URL", "https://127.0.0.1:1/releases")
	if err := os.WriteFile(filepath.Join(client.Build.Cache, "1.2.3", name), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(server.Home, Home)); err != nil {
		t.Fatal(err)
	}
	var download *DownloadError
	if messages, err := try(client); !errors.As(err, &download) || download.Name != name || fmt.Sprint(messages) != "[Downloading "+name+"]" {
		t.Fatalf("%v %v", messages, err)
	}

	client.Build.Version = "dev"
	var none *NoReleaseError
	if _, err := try(client); !errors.As(err, &none) || none.OS != goos || none.Arch != "arm64" {
		t.Fatal(err)
	}
	uname("FreeBSD", "amd64")
	var ready *NotReadyError
	if _, err := try(client); !errors.As(err, &ready) || ready.Reason != "devtools does not run on FreeBSD amd64" {
		t.Fatal(err)
	}
}

func release(t *testing.T, image []byte) []byte {
	t.Helper()
	var packed bytes.Buffer
	plain := gzip.NewWriter(&packed)
	files := tar.NewWriter(plain)
	err := files.WriteHeader(&tar.Header{Name: "devtools", Mode: 0755, Size: int64(len(image)), Typeflag: tar.TypeReg})
	_, writeErr := files.Write(image)
	if err := errors.Join(err, writeErr, files.Close(), plain.Close()); err != nil {
		t.Fatal(err)
	}
	return packed.Bytes()
}

func TestConnectExplainsAHostThatCannotRunDevtools(t *testing.T) {
	t.Parallel()
	server := testssh.Start(t)
	client := testClient(t, server)
	failed := func(part string) {
		t.Helper()
		var ready *NotReadyError
		if _, err := try(client); !errors.As(err, &ready) || !strings.Contains(ready.Reason, part) {
			t.Fatalf("%v, want %q", err, part)
		}
	}
	// Not a program for this system.
	client.Build.Executable = filepath.Join(testfs.TempDir(t), "devtools")
	if err := os.WriteFile(client.Build.Executable, []byte("\x7fELF nothing"), 0700); err != nil {
		t.Fatal(err)
	}
	failed("the devtools that was sent cannot run there: ")
	// A build that was replaced by another version after it started.
	if err := os.WriteFile(client.Build.Executable, []byte("#!/bin/sh\necho this is another version >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	failed("the devtools that was sent cannot run there: this is another version")
	if files := stored(t, server.Home); len(files) != 0 {
		t.Fatalf("left behind: %v", files)
	}
	client.Build.Executable = ""
	if os.Geteuid() != 0 {
		if err := errors.Join(os.RemoveAll(filepath.Join(server.Home, ".local")), os.Chmod(server.Home, 0500)); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(server.Home, 0700)
		failed("devtools could not be stored there: mkdir: ")
	}
}

func TestConnectTellsWhyAHostIsOutOfReach(t *testing.T) {
	server := testssh.Start(t)
	with := func(change func(*Client)) error {
		client := testClient(t, server)
		change(client)
		_, err := try(client)
		return err
	}
	var login *LoginError
	var unreachable *UnreachableError
	err := with(func(c *Client) { c.SSH = append([]string{"ssh", "-o", "UserKnownHostsFile=/dev/null"}, c.SSH[1:]...) })
	if !errors.As(err, &login) || login.Reason != "Host key verification failed." {
		t.Fatalf("unknown host key: %v", err)
	}
	err = with(func(c *Client) {
		c.SSH = append([]string{"ssh", "-i", filepath.Join(server.Directory, "host")}, c.SSH[1:5]...)
		c.SSH = append(c.SSH, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "UserKnownHostsFile="+filepath.Join(server.Directory, "known_hosts"))
	})
	if !errors.As(err, &login) || !strings.Contains(login.Reason, "Permission denied") {
		t.Fatalf("wrong key: %v", err)
	}
	if err = with(func(c *Client) { c.Address = "host.invalid" }); !errors.As(err, &unreachable) {
		t.Fatalf("unknown name: %v", err)
	}
	if err = with(func(c *Client) { c.Address = "-oProxyCommand=touch /tmp/x" }); err == nil || errors.As(err, &unreachable) {
		t.Fatalf("an option as the address: %v", err)
	}
	for _, said := range []string{"", "Failed to connect to new control master", "mux_client_request_session: read from master failed: Connection reset by peer"} {
		want := cmp.Or(said, "the connection ended")
		if err = with(func(c *Client) { c.SSH = []string{"sh", "-c", "echo '" + said + "' >&2; exit 255"} }); !errors.As(err, &unreachable) || unreachable.Reason != want {
			t.Fatalf("a connection that ends right after the login: %v", err)
		}
	}
	server.Stop()
	started := time.Now()
	if err = with(func(*Client) {}); !errors.As(err, &unreachable) || !strings.Contains(unreachable.Reason, "refused") || time.Since(started) > 5*time.Second {
		t.Fatalf("no server: %v after %v", err, time.Since(started))
	}
	if err = with(func(c *Client) { c.SSH = []string{"no-such-ssh"} }); !errors.Is(err, ErrNoSSH) {
		t.Fatalf("no ssh: %v", err)
	}
}

// TestConnectReplacesAStuckConnection freezes the host's end of the connection
// that earlier commands left open.
func TestConnectReplacesAStuckConnection(t *testing.T) {
	server := testssh.Start(t)
	client := testClient(t, server)
	connect(t, client)
	if !client.reusable() {
		t.Fatal("the connection was not kept")
	}
	sessions := server.Sessions()
	if len(sessions) == 0 {
		t.Fatal("no connection is open")
	}
	for _, id := range sessions {
		_ = syscall.Kill(id, syscall.SIGSTOP)
		defer syscall.Kill(id, syscall.SIGKILL)
	}
	started := time.Now()
	connect(t, client)
	if took := time.Since(started); took < reuseWait || took > reuseWait+15*time.Second {
		t.Fatal(took)
	}
	started = time.Now()
	connect(t, client)
	if took := time.Since(started); took > reuseWait {
		t.Fatalf("the new connection was not kept: %v", took)
	}
}

func TestCancelEndsTheConnection(t *testing.T) {
	server := testssh.Start(t)
	client := testClient(t, server)
	// The host never gets to the script.
	for _, name := range []string{".zshenv", ".bashrc"} {
		if err := os.WriteFile(filepath.Join(server.Home, name), []byte("sleep 30"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := time.Now()
	if _, err := client.Connect(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 4*time.Second {
		t.Fatalf("%v after %v", err, time.Since(started))
	}
}

// TestStartCommandWorksInEveryShell runs the script below each shell that a
// user can have. The first program stands in for ssh.
func TestStartCommandWorksInEveryShell(t *testing.T) {
	t.Parallel()
	for _, shell := range []string{"sh", "bash", "zsh", "dash", "ksh", "fish", "tcsh", "csh", "nu"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Skip("not installed")
			}
			home := testfs.TempDir(t)
			fake := filepath.Join(testfs.TempDir(t), "ssh")
			script := fmt.Sprintf("#!/bin/sh\nfor last; do :; done\nHOME=%s exec %s -c \"$last\"\n", home, path)
			if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			client := testClient(t, nil)
			client.Address, client.SSH = "host", []string{fake}
			if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
				t.Fatal(messages)
			}
			if messages := connect(t, client); len(messages) != 0 {
				t.Fatal(messages)
			}
		})
	}
}

func TestSenderIDStaysTheSame(t *testing.T) {
	t.Parallel()
	directory := testfs.TempDir(t)
	var mu sync.Mutex
	var all sync.WaitGroup
	seen := map[string]bool{}
	for range 8 {
		all.Go(func() {
			id, err := SenderID(directory)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			seen[id] = true
		})
	}
	all.Wait()
	if len(seen) != 1 {
		t.Fatal(seen)
	}
	if err := os.WriteFile(filepath.Join(directory, "sender"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if id, err := SenderID(directory); err != nil || !senderID.MatchString(id) {
		t.Fatal(id, err)
	}
}
