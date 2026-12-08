package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

// executionController is the live authority for one execution, independent of
// whether a terminal client or a detached supervisor owns its inherited I/O.
// The private endpoint and lease are the existing managed-process protocol.
type executionController struct {
	store          Store
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	record         Record
	probe          func(context.Context) Readiness
	probeGate      chan struct{}
	server         *http.Server
	launchRecorded func()
	stopValueWatch func()
	beginLogDrain  func()
}

func (s Store) newController(ctx context.Context, r Record) (*executionController, error) {
	r.Cleanup = initialCleanup()
	ctx, cancel := context.WithCancel(ctx)
	c := &executionController{store: s, ctx: ctx, cancel: cancel, record: r, probeGate: make(chan struct{}, 1), stopValueWatch: func() {}}
	c.probeGate <- struct{}{}
	listener, err := ports.ListenTCP(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		cancel()
		return nil, err
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		cancel()
		listener.Close()
		return nil, err
	}
	endpoint := control{ID: r.ID, Address: "http://" + listener.Addr().String(), Token: hex.EncodeToString(token[:])}
	c.server = &http.Server{ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 35 * time.Second, MaxHeaderBytes: 8192}
	c.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if q.Host != strings.TrimPrefix(endpoint.Address, "http://") || q.Header.Get("Origin") != "" || q.Method != "POST" || q.Header.Get("Authorization") != "Bearer "+endpoint.Token {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if q.URL.Path != "/status" && q.URL.Path != "/stop" && q.URL.Path != "/check" {
			http.NotFound(w, q)
			return
		}
		w.Header().Set("X-Devtools-Build", s.Build)
		c.mu.Lock()
		snapshot, check := c.record, c.probe
		c.mu.Unlock()
		if q.URL.Path == "/check" && snapshot.State == "running" && check != nil {
			select {
			case <-q.Context().Done():
				return
			case <-ctx.Done():
				return
			case <-c.probeGate:
			}
			defer func() { c.probeGate <- struct{}{} }()
			if ctx.Err() != nil {
				return
			}
			query, cancelQuery := context.WithCancel(q.Context())
			stop := context.AfterFunc(ctx, cancelQuery)
			result := check(query)
			stop()
			cancelQuery()
			c.mu.Lock()
			snapshot = c.record
			c.mu.Unlock()
			if ctx.Err() != nil || snapshot.EndedAt != nil {
				result.Ready, result.Reason = false, "process_stopped"
			}
			snapshot.Readiness = &result
		}
		w.Header().Set("Content-Type", "application/json")
		snapshot.controlObserved = true
		_ = json.NewEncoder(w).Encode(snapshot)
		if q.URL.Path == "/stop" {
			c.cancel()
		}
	})
	if err := writePrivate(s.path(r.ID, "control.json"), endpoint); err != nil {
		cancel()
		listener.Close()
		return nil, err
	}
	go func() {
		if err := c.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			// The OS runner still owns the app when the control endpoint fails.
			// Finish cleanup before releasing the execution lease.
			c.cancel()
		}
	}()
	return c, nil
}

func (c *executionController) close() {
	c.cancel()
	_ = c.server.Close()
	<-c.probeGate
	c.stopValueWatch()
}

func (c *executionController) run(ctx context.Context, args []string, dir string, env []string, in io.Reader, out, diagnostic io.Writer) (int, *protocol.Error) {
	ctx = c.store.observeOwnership(ctx, c.record.ID, applicationRecovery)
	ctx = process.WithCleanupStarted(ctx, func() {
		if c.beginLogDrain != nil {
			c.beginLogDrain()
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.record.Cleanup.State, c.record.Cleanup.Reason = "pending", "owned_processes_stopping"
		c.record.State = "stopping"
	})
	return process.ExecuteOwned(ctx, args, dir, env, in, out, diagnostic, func() *protocol.Error {
		now := time.Now().UTC()
		c.mu.Lock()
		next := c.record
		if selection, ok := ctx.Value(environmentSelectionKey{}).(environmentSelection); ok {
			next.Env, next.Inject = selection.Env, &selection.Inject
		}
		config := process.ReadyProbe(ctx)
		next.ReadyConfigured = config != nil
		next.StartedAt, next.State = &now, "running"
		next.Outage = false
		if next.InputSnapshotID != "" {
			next.LaunchPhase = "spawned"
		}
		// The app already owns its process scope. On Unix it may receive
		// terminal SIGINT directly while this callback is waiting on storage.
		publish, cancel := context.WithTimeout(ctx, executionFinalizeTimeout)
		defer cancel()
		if err := writePrivateContext(publish, c.store.path(next.ID, "record.json"), next); err != nil {
			c.mu.Unlock()
			return protocol.WithEffects(storageErrorAt("write_execution_record", err), "partial")
		}
		c.record = next
		if config != nil {
			preparedEnv := append([]string{}, env...)
			c.probe = func(query context.Context) Readiness {
				return runProbe(c.store.observeOwnership(query, next.ID, readinessRecovery), *config, dir, preparedEnv)
			}
		}
		c.mu.Unlock()
		if c.launchRecorded != nil {
			c.launchRecorded()
		}
		if next.Mode == "managed" {
			c.stopValueWatch = c.store.startValueWatch(ctx, func() Record { c.mu.Lock(); defer c.mu.Unlock(); return c.record }, func(status ValueWatchStatus) {
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.record.EndedAt == nil {
					c.record.ValueWatch = &status
				}
			})
		}
		return nil
	})
}

// Bound storage waits after an execution crosses the native spawn boundary.
const executionFinalizeTimeout = 2 * time.Second

func (c *executionController) finish(code int, condition *protocol.Error, releaseClaim func()) error {
	stopped := c.ctx.Err() != nil
	// Readiness probes own separate process groups/Jobs. Finish them before
	// terminal publication, while retaining the application's actual outcome.
	c.cancel()
	<-c.probeGate
	c.probeGate <- struct{}{}
	if releaseClaim != nil {
		releaseClaim()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := &c.record
	finalize, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), executionFinalizeTimeout)
	defer cancel()
	c.store.finishInputPhase(finalize, r)
	now := time.Now().UTC()
	r.EndedAt, r.State, r.ExitCode = &now, "exited", &code
	r.Cleanup.State, r.Cleanup.Reason = "complete", "owned_scope_released"
	if condition != nil && (condition.Code == "process_cleanup_incomplete" || condition.Code == "launch_outcome_unknown") {
		r.Cleanup.State, r.Cleanup.Reason = "unknown", condition.Code
	}
	if condition != nil && (condition.Code == "launch_outcome_unknown" || condition.Code == "output_protection_failed" || condition.Code == "process_cleanup_incomplete") {
		r.State, r.Reason, r.ExitCode = "failed", condition.Code, nil
	} else if stopped {
		r.State, r.Reason = "stopped", "stop_requested"
	} else if condition != nil {
		r.State, r.Reason, r.ExitCode = "failed", condition.Code, nil
	} else if code != 0 {
		r.Reason = "nonzero_exit"
	}
	if r.StartedAt == nil {
		r.ExitCode = nil
	}
	return writePrivateContext(finalize, c.store.path(r.ID, "record.json"), *r)
}

func (s Store) serveExecution(ctx context.Context, id string, inherited *os.File, execute Execute) error {
	if !validID(id) {
		return errors.New("invalid ID")
	}
	_, hasMarker, markerErr := s.readLaunchMarker(id)
	if markerErr != nil {
		return markerErr
	}
	var lease *lockedLease
	if hasMarker {
		if inherited == nil {
			return errors.New("inherited lease required")
		}
		var err error
		lease, err = adoptInheritedLease(inherited, s.leasePath(id))
		if err != nil {
			return err
		}
	} else {
		if inherited != nil {
			return errors.New("unexpected inherited lease")
		}
		var acquired bool
		var err error
		lease, acquired, err = tryLease(s.leasePath(id), true)
		if err != nil || !acquired {
			return errors.New("lease unavailable")
		}
	}
	defer lease.unlockClose()
	r, condition := s.readContext(ctx, id)
	if condition != nil || r.EndedAt != nil {
		return errors.New("invalid execution")
	}
	r.Mode = "managed"
	c, err := s.newController(ctx, r)
	if err != nil {
		return err
	}
	defer c.close()
	var output io.Writer = io.Discard
	if r.Capture {
		logCtx, cancelLog := context.WithCancelCause(c.ctx)
		defer cancelLog(nil)
		output = &boundedLog{ctx: logCtx, path: s.path(id, "output.log")}
		// The child may exit with an output copy still waiting on storage.
		// Start the drain budget when owned-scope cleanup begins.
		var logDrain *time.Timer
		c.beginLogDrain = func() {
			logDrain = time.AfterFunc(executionFinalizeTimeout, func() {
				cancelLog(context.DeadlineExceeded)
			})
		}
		defer func() {
			if logDrain != nil {
				logDrain.Stop()
			}
		}()
	}
	code := 0
	runner := func(ctx context.Context, args []string, dir string, env []string, in io.Reader, out, diagnostic io.Writer) (int, *protocol.Error) {
		if condition := process.ValidateManaged(args, dir, env); condition != nil {
			return 0, condition
		}
		var condition *protocol.Error
		code, condition = c.run(ctx, args, dir, env, in, out, diagnostic)
		return code, condition
	}
	condition = execute(c.ctx, r, runner, output)
	return c.finish(code, condition, nil)
}

// RunForeground uses the same execution records, lease, control and completion
// rules as detached runs, while preserving the caller's streams and terminal.
// Callers decide whether tracking is required before invoking this method.
func (s Store) RunForeground(ctx context.Context, prepared execution.Prepared, replacement *ForegroundReplacement, parent []string, in io.Reader, out, diagnostic io.Writer, enter func(context.Context) (context.Context, *protocol.Error)) (int, *protocol.Error) {
	command := prepared.Command
	input := prepared.Input.Metadata()
	deadline := input.PrepareDeadline
	if deadline.IsZero() {
		deadline = time.Now().Add(execution.DefaultPreparationTimeout)
	}
	startupCtx, cancelStartup := context.WithDeadline(ctx, deadline)
	defer cancelStartup()
	if replacement != nil && startupCtx.Err() != nil {
		return 0, foregroundVerificationFailure(startupCtx, command, replacement.previous, nil, "preparing the replacement")
	}
	var releaseLaunch func()
	if len(prepared.Assignments) > 0 {
		var err *protocol.Error
		releaseLaunch, err = s.lockForegroundLaunch(startupCtx, command)
		if err != nil {
			return 0, err
		}
		defer releaseLaunch()
	}
	var previous Record
	if replacement != nil {
		var err *protocol.Error
		finish := progress.Begin(ctx, "Verifying the execution to replace")
		previous, err = s.recheckForegroundReplacement(startupCtx, prepared, replacement)
		finish()
		if err != nil {
			return 0, err
		}
	}
	r := Record{ID: command.ExecutionID, Mode: "foreground", Profile: command.Project.Profile, Directory: command.Project.Root, Command: command.Name, Env: command.Env, Inject: &command.Inject, Selection: command.Selection, IsolatedRoot: s.IsolatedRoot, CreatedAt: time.Now().UTC(), State: "starting"}
	r.Previous = previous.ID
	r.EnvOverride, r.BundleOverride = command.EnvOverride, command.BundleOverride
	r.ProxyMode = command.Network != nil
	if command.Network != nil {
		r.NetworkSnapshotID = command.Network.ID
	}
	r.Cleanup = initialCleanup()
	if len(prepared.Assignments) > 0 {
		r.Instance = prepared.Assignments[0].Instance.ID
	}
	r.InputVersion = input.Delivery.Clone()
	finishRegistration := progress.Begin(ctx, "Registering the new execution")
	lease, condition := s.prepareLaunchContext(startupCtx, r, command.Network)
	finishRegistration()
	if condition != nil {
		if startupCtx.Err() != nil {
			return 0, foregroundWaitFailure(startupCtx, condition, "registering the new execution")
		}
		if condition.Details == nil {
			condition.Details = map[string]any{}
		}
		condition.Details["phase"] = "register_execution"
		return 0, condition
	}
	defer lease.unlockClose()
	c, err := s.newController(ctx, r)
	if err != nil {
		now := time.Now().UTC()
		r.EndedAt, r.State, r.Reason = &now, "failed", "control_start_failed"
		finalize, cancel := context.WithTimeout(context.WithoutCancel(ctx), executionFinalizeTimeout)
		_ = writePrivateContext(finalize, s.path(r.ID, "record.json"), r)
		cancel()
		condition := storageErrorAt("start_execution_control", err)
		condition.Details["phase"] = "register_execution"
		return 0, condition
	}
	defer c.close()
	c.launchRecorded = releaseLaunch
	portStore := s.Ports()
	portStore.Owner = ports.RunOwner{Kind: "foreground", Command: command.Name, ExecutionID: r.ID}
	releaseClaims := func() {}
	defer func() { releaseClaims() }()
	runner := func(ctx context.Context, args []string, dir string, env []string, in io.Reader, out, diagnostic io.Writer) (int, *protocol.Error) {
		// Execute has opened and validated the frozen input, protected the
		// streams and admitted its value snapshot before calling this runner.
		networkDeps := execution.Dependencies{Ports: portStore}
		portCtx, cancelPort := context.WithDeadline(ctx, deadline)
		defer cancelPort()
		if previous.ID != "" && (previous.EndedAt == nil || previous.State == "interrupted") {
			if condition := execution.ValidateNetwork(command, networkDeps); condition != nil {
				return 0, condition
			}
			if portCtx.Err() != nil {
				return 0, foregroundWaitFailure(portCtx, nil, "preparing to stop the previous execution")
			}
			finish := progress.Begin(ctx, "Stopping the previous execution")
			stopped, condition := s.stopForegroundPredecessor(ctx, previous, portStore, prepared.Assignments)
			finish()
			if condition != nil {
				return 0, condition
			}
			if stopped {
				if err := c.noteForegroundOutage(ctx); err != nil {
					return 0, err
				}
			}
			// Once stopping the predecessor has started, let the new execution
			// finish claiming its ports on a separate, bounded handoff budget.
			var cancel context.CancelFunc
			portCtx, cancel = context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
		}
		finish := progress.Begin(ctx, "Claiming ports for the new execution")
		claim, condition := portStore.ClaimPrepared(portCtx, prepared.Assignments)
		finish()
		if condition != nil {
			return 0, condition
		}
		releaseClaims = sync.OnceFunc(claim)
		// Network mutations have their own locks and can complete during
		// predecessor cleanup. Verify the snapshot at the spawn boundary.
		if condition := execution.ValidateNetwork(command, networkDeps); condition != nil {
			return 0, condition
		}
		if portCtx.Err() != nil {
			return 0, foregroundWaitFailure(portCtx, nil, "preparing the new process launch")
		}
		defer progress.Suspend(ctx)()
		owned, condition := enter(ctx)
		if condition != nil {
			return 0, condition
		}
		return c.run(owned, args, dir, env, in, out, diagnostic)
	}
	code, condition := prepared.ExecuteForegroundService(c.ctx, parent, runner, in, out, diagnostic)
	if c.record.Outage && c.record.StartedAt == nil {
		if condition == nil {
			condition = protocol.ContextError(c.ctx.Err())
			if condition == nil {
				condition = failure("process_not_running")
			}
		}
		condition = foregroundOutage(condition, c.record)
	}
	defer progress.Begin(ctx, "Releasing service ports and saving execution status")()
	// Keep the service claims until both the app and its in-flight readiness
	// probe have finished. The caller also releases on preparation failures.
	if err := c.finish(code, condition, func() {
		releaseClaims()
		prepared.Release()
	}); err != nil {
		if condition == nil {
			condition = protocol.ContextError(ctx.Err())
			if condition == nil && code == 130 {
				condition = protocol.ContextError(context.Canceled)
			}
			if condition == nil {
				condition = storageErrorAt("finish_foreground_execution", err)
			}
		}
		condition = protocol.WithEffects(condition, "unknown")
	}
	return code, condition
}

func (c *executionController) noteForegroundOutage(ctx context.Context) *protocol.Error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.record.Outage = true
	if err := writePrivateContext(ctx, c.store.path(c.record.ID, "record.json"), c.record); err != nil {
		return storageErrorAt("write_execution_record", err)
	}
	return nil
}
