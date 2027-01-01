package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jinyongp/devtools/internal/cli"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netsetup"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/privilege"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/proxy"
	"github.com/jinyongp/devtools/internal/remoterun"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/truststore"
	"github.com/jinyongp/devtools/internal/vault"
	"golang.org/x/term"
)

var version = "dev"
var commit = "unknown"

func main() {
	remoterun.Enter()
	if len(os.Args) == 2 && os.Args[1] == "__resume-installation" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		version, commit := buildVersion()
		cli.RunInstallationWorker(ctx, version, commit)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "__remote" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		version, commit := buildVersion()
		if err := remoterun.Main(ctx, os.Args[2:], version, commit, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == cli.RemoteProbeCommand {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		version, commit := buildVersion()
		cli.RunRemoteProbe(ctx, version, commit, os.Args[2:])
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "__values-restart" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if cli.ServeValueRestart(ctx, os.Args[2], os.Args[3]) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "__vault-native-unwrap" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if vault.NativeUnlockHelper(ctx, os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == dockerlaunch.Command {
		os.Exit(dockerlaunch.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) == 3 && os.Args[1] == "__vault-session" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if vault.ServeKeySession(ctx, os.Args[2]) != nil {
			os.Exit(1)
		}
		return
	}
	if windowsNetworkHelperEntry() {
		return
	}
	if windowsInstallerEntry() {
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "__install-storage" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if cli.RunInstallStorage(ctx, os.Stdout, version, commit) != nil {
			os.Exit(1)
		}
		return
	}
	if code := cli.InternalPlatformPreflight(os.Args[1:], os.Stderr); code != 0 {
		os.Exit(code)
	}
	if len(os.Args) == 2 && os.Args[1] == "__trust-check" {
		data, e := io.ReadAll(io.LimitReader(os.Stdin, 65536))
		if e != nil {
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(truststore.CheckPublic(data))
		return
	}
	if (len(os.Args) == 4 || len(os.Args) == 5) && os.Args[1] == "__exposure-provider" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		os.Exit(expose.RunCloudflaredSupervisor(ctx, os.Args[2], os.Args[3], os.Stdin, os.Stdout, os.Stderr, os.Args[4:]...))
	}
	if len(os.Args) == 3 && (os.Args[1] == "__install-prepare" || os.Args[1] == "__install-commit" || os.Args[1] == "__install-rollback") {
		d, e := paths.Current()
		if e != nil || d.IsolatedRoot != "" {
			os.Exit(3)
		}
		m := netsetup.Manager{Data: d.Data, Terminal: term.IsTerminal(int(os.Stderr.Fd()))}
		if os.Args[1] == "__install-prepare" {
			if m.PrepareReplacement(context.Background(), os.Args[2]) != nil {
				os.Exit(3)
			}
		} else if m.CommitReplacement(os.Args[2], os.Args[1] == "__install-rollback") != nil {
			os.Exit(3)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "__network-helper" && os.Args[2] == "netsetup" {
		if os.Geteuid() != 0 || os.Getenv("DEVTOOLS_ISOLATED_ROOT") != "" {
			os.Exit(3)
		}
		var request netsetup.Request
		decoder := json.NewDecoder(io.LimitReader(os.Stdin, 65536))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			os.Exit(2)
		}
		executable, e := os.Executable()
		if e != nil || (netsetup.SystemApply(context.Background(), request, executable)) != nil {
			os.Exit(3)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "__network-helper" && os.Args[2] == "hosts" {
		if os.Geteuid() != 0 || os.Getenv("DEVTOOLS_ISOLATED_ROOT") != "" {
			os.Exit(3)
		}
		var request hosts.Request
		body, err := io.ReadAll(io.LimitReader(os.Stdin, privilege.BoundedBodySize+1))
		if err != nil || len(body) > privilege.BoundedBodySize {
			os.Exit(2)
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			os.Exit(2)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if request.ReportProgress {
			fmt.Fprintln(os.Stderr, "Updating the OS hosts file...")
		}
		if problem := (hosts.System{}).Apply(ctx, request); problem != nil {
			switch problem.Code {
			case "hosts_busy":
				os.Exit(privilege.HostsLockTimeoutExitCode)
			case "canceled":
				os.Exit(130)
			}
			os.Exit(3)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "__network-helper" && os.Args[2] == "trust" {
		if os.Geteuid() != 0 || os.Getenv("DEVTOOLS_ISOLATED_ROOT") != "" {
			os.Exit(3)
		}
		var request truststore.Request
		decoder := json.NewDecoder(io.LimitReader(os.Stdin, 1<<20))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			os.Exit(2)
		}
		if (truststore.System{}).Apply(context.Background(), request) != nil {
			os.Exit(3)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "__proxy-serve" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if (proxy.Manager{Data: os.Args[2], Build: proxy.RuntimeBuild(version, commit)}).Serve(ctx, os.Args[3]) != nil {
			os.Exit(1)
		}
		return
	}

	if len(os.Args) == 5 && os.Args[1] == "__process-launch" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		lease, err := services.OpenInheritedLease(os.Args[4])
		if err != nil {
			os.Exit(1)
		}
		defer lease.Close()
		if cli.ServePreparedProcessWithLease(ctx, os.Args[2], os.Args[3], lease, proxy.RuntimeBuild(version, commit)) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 5 && os.Args[1] == "__process-serve" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		lease, leaseErr := services.OpenInheritedLease(os.Args[4])
		if leaseErr != nil {
			os.Exit(1)
		}
		defer lease.Close()
		if cli.ServeProcessWithLease(ctx, os.Args[2], os.Args[3], lease, proxy.RuntimeBuild(version, commit)) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "__process-serve" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		if cli.ServeProcess(ctx, os.Args[2], os.Args[3]) != nil {
			os.Exit(1)
		}
		return
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case sig := <-signals:
			cancel(process.SignalError{Signal: sig.(syscall.Signal)})
		case <-ctx.Done():
		}
	}()
	releaseVersion, releaseCommit := buildVersion()
	code := cli.New(releaseVersion, releaseCommit).RunNative(ctx, os.Args[1:], cli.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr})
	if len(os.Args) > 1 && os.Args[1] == "__complete" {
		// The shell is waiting for this one-shot process to exit.
		// The completion handler has canceled its bounded observations.
		os.Exit(code)
	}
	signal.Stop(signals)
	cancel(nil)
	os.Exit(code)
}
