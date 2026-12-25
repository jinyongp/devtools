package dockerctl

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/redact"
)

// LauncherMount is where a service that receives values mounts the launcher
// volume, read-only.
const LauncherMount = dockerspec.LauncherDir

// LabelLauncher marks a launcher volume with the digest of the binary it
// holds. Launcher volumes belong to no project: each holds one Devtools
// build and any project on the engine may mount it.
const LabelLauncher = dockerspec.OwnerPrefix + "launcher"

const launcherFile = "devtools"

// DeliveryTimeout bounds handing the input to a starting launcher.
const DeliveryTimeout = 30 * time.Second

// InputRecord is what the records keep about a service's input: its
// value-free version and when the launcher confirmed it, never a value.
type InputRecord struct {
	Version string                 `json:"version"`
	Select  dockerlaunch.Selection `json:"select"`
	// Sources names the stored value each secret file holds.
	Sources map[string]string `json:"sources,omitempty"`
	// Proxies are the public addresses the service received, which may
	// differ from the ones published now.
	Proxies     map[string]string `json:"proxies,omitempty"`
	DeliveredAt *time.Time        `json:"delivered_at,omitempty"`
	// Secret is set when the input held secret values, whose logs Devtools
	// shows only masked.
	Secret bool `json:"secret,omitempty"`
}

// Inputs keeps the inputs the control service delivered, for as long as it
// runs, so it can deliver them again and mask the logs of their containers.
// It is never written to disk.
type Inputs struct {
	mu        sync.Mutex
	delivered map[string]delivery
	// busy marks a container whose launcher a delivery is talking to.
	busy map[string]bool
	// missed marks a busy container that another delivery was asked for.
	missed   map[string]bool
	verified map[string]bool
}

// delivery is an input and the container start it was delivered for.
type delivery struct {
	input   dockerlaunch.Input
	started time.Time
}

func (i *Inputs) put(container string, in dockerlaunch.Input, started time.Time) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.delivered == nil {
		i.delivered = map[string]delivery{}
	}
	i.delivered[container] = delivery{input: in, started: started}
}

func (i *Inputs) get(container string) (dockerlaunch.Input, bool) {
	if i == nil {
		return dockerlaunch.Input{}, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	d, ok := i.delivered[container]
	return d.input, ok
}

func (i *Inputs) forget(container string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.delivered, container)
}

// claim marks a container as being delivered to. While it already is, the
// one delivering learns from release to look at the container again.
func (i *Inputs) claim(container string) bool {
	if i == nil {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.busy[container] {
		if i.missed == nil {
			i.missed = map[string]bool{}
		}
		i.missed[container] = true
		return false
	}
	if i.busy == nil {
		i.busy = map[string]bool{}
	}
	i.busy[container] = true
	return true
}

// release ends a delivery and reports whether the container started again
// meanwhile.
func (i *Inputs) release(container string) bool {
	if i == nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	missed := i.missed[container]
	delete(i.busy, container)
	delete(i.missed, container)
	return missed
}

// waiting reports whether a running container's launcher still waits for
// its input: it runs until it starts the service's command in its place.
func (c *Controller) waiting(ctx context.Context, container string) (bool, error) {
	processes, err := c.Engine.Processes(ctx, container)
	if dockerengine.IsConflict(err) {
		// It stopped, or its restart policy is about to start it again.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	launcher := path.Join(LauncherMount, launcherFile) + " " + dockerlaunch.Command
	for _, p := range processes {
		if strings.HasPrefix(p, launcher) {
			return true, nil
		}
	}
	return false, nil
}

// Redeliver gives the launcher of a container that started again, such as
// after a Compose Watch sync+restart or `docker restart`, the input this
// service delivered to it before. It checks the running containers first,
// then follows the engine's start events until ctx ends or the event stream
// breaks. A container whose input this service does not hold keeps waiting,
// and its status says so.
func (c *Controller) Redeliver(ctx context.Context, log func(string)) error {
	// The event stream ends with this call.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	labels := map[string]string{dockerspec.OwnerProject: c.Project}
	events := make(chan string, 64)
	stream := make(chan error, 1)
	go func() {
		stream <- c.Engine.Events(ctx, labels, []string{"start"}, func(e dockerengine.Event) {
			select {
			case events <- e.Actor.ID:
			default:
				log("missed a start event of container " + short(e.Actor.ID))
			}
		})
	}()
	list, err := c.Engine.ListContainers(ctx, labels)
	if err != nil {
		return err
	}
	for _, ctr := range list {
		if ctr.State == "running" {
			c.redeliver(ctx, ctr.ID, log)
		}
	}
	for {
		select {
		case id := <-events:
			c.redeliver(ctx, id, log)
		case err := <-stream:
			return err
		}
	}
}

func (c *Controller) redeliver(ctx context.Context, container string, log func(string)) {
	for c.Inputs.claim(container) {
		c.redeliverOnce(ctx, container, log)
		if !c.Inputs.release(container) {
			return
		}
	}
}

// launcherAppears bounds how long a started container may take to show its
// launcher: the engine reports the start before the process, or the init
// process ahead of it, has run it.
const launcherAppears = 2 * time.Second

func (c *Controller) redeliverOnce(ctx context.Context, container string, log func(string)) {
	c.Inputs.mu.Lock()
	d, ok := c.Inputs.delivered[container]
	c.Inputs.mu.Unlock()
	if !ok {
		return
	}
	var ctr dockerengine.Container
	for deadline := time.Now().Add(launcherAppears); ; {
		var err error
		ctr, err = c.Engine.InspectContainer(ctx, container)
		if err != nil || !ctr.Up() || ctr.Started().Equal(d.started) {
			return
		}
		if waiting, err := c.waiting(ctx, container); err == nil && waiting {
			break
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	att, err := c.Engine.Attach(ctx, container)
	if err != nil {
		log("cannot deliver the values to restarted container " + short(container) + ": " + oneLine(err.Error()))
		return
	}
	defer att.Close()
	if err := deliver(ctx, att, d.input); err != nil {
		log("cannot deliver the values to restarted container " + short(container) + ": " + oneLine(err.Error()))
		return
	}
	c.Inputs.put(container, d.input, ctr.Started())
	log("delivered the values to restarted container " + short(container))
}

// CheckInput refuses an input the launcher would not read or Devtools could
// not mask the output of, before anything is created.
func CheckInput(service string, in dockerlaunch.Input) error {
	if size := in.Size(); size > dockerlaunch.MaxPayload {
		return fmt.Errorf("the values of %s take %d bytes, more than the %d a launcher reads", service, size, dockerlaunch.MaxPayload)
	}
	matcher, err := redact.New(in.Patterns)
	if err != nil {
		var limit *redact.LimitError
		if errors.As(err, &limit) {
			return fmt.Errorf("the secret values of %s exceed what Devtools masks in its output (%s: %d, limit %d)", service, strings.ReplaceAll(limit.Kind, "_", " "), limit.Observed, limit.Limit)
		}
		return err
	}
	matcher.Destroy()
	return nil
}

// launcherBinary reads the Devtools binary the launcher volume holds.
func (c *Controller) launcherBinary() ([]byte, string, error) {
	file := c.Launcher
	if file == "" {
		var err error
		if file, err = os.Executable(); err != nil {
			return nil, "", err
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

// launch prepares the container config of a service that receives values:
// the launcher runs first as root with the service's command after it,
// reads the input from stdin, writes the secret files into a tmpfs, and
// starts the command as the service's user.
func (c *Controller) launch(ctx context.Context, e *Execution, config *dockerengine.ContainerConfig) (*Item, error) {
	image, err := c.Engine.InspectImage(ctx, e.Spec.Image.ID)
	if err != nil {
		if dockerengine.IsNotFound(err) {
			reason := fmt.Sprintf("image %s for %s is no longer on the engine", e.Spec.Image.Ref, e.Service)
			e.Phase, e.Reason = PhaseFailed, reason
			return &Item{Status: StatusFailed, Reason: reason, Next: c.again(e)}, c.save(e, "")
		}
		return nil, c.engineFailure(err)
	}
	fail := func(reason string) (*Item, error) {
		e.Phase, e.Reason = PhaseFailed, reason
		return &Item{Status: StatusFailed, Reason: reason}, c.save(e, "")
	}
	if want := "linux/" + runtime.GOARCH; image.Os+"/"+image.Architecture != want {
		return fail(fmt.Sprintf("%s receives profile values, which Docker mode delivers only to %s images; image %s is %s", e.Service, want, e.Spec.Image.Ref, image.Platform()))
	}
	// The engine's own rule: an entrypoint set for the service drops the
	// image's command too.
	argv := append([]string{}, image.Config.Entrypoint...)
	cmd := e.Spec.Cmd
	if len(cmd) == 0 && len(e.Spec.Entrypoint) == 0 {
		cmd = image.Config.Cmd
	}
	if e.Spec.Entrypoint != nil {
		argv = append([]string{}, e.Spec.Entrypoint...)
	}
	argv = append(argv, cmd...)
	if len(argv) == 0 {
		return fail(e.Service + " has no command: set command or entrypoint in its Compose service")
	}
	user := e.Spec.User
	if user == "" {
		user = image.Config.User
	}
	_, keepHome := e.Spec.Env["HOME"]
	for _, pair := range image.Config.Env {
		if strings.HasPrefix(pair, "HOME=") {
			keepHome = true
		}
	}
	volume, held, err := c.launcherVolume(ctx, e)
	if err != nil || held != nil {
		return held, err
	}
	borrowed := e.Spec.Runtime.Borrowed()
	config.HostConfig.CapAdd = append(slices.Clone(config.HostConfig.CapAdd), borrowed...)
	options := dockerlaunch.Options{User: user, KeepHome: keepHome, DropCaps: borrowed, Argv: argv}
	config.Entrypoint = append([]string{path.Join(LauncherMount, launcherFile), dockerlaunch.Command}, dockerlaunch.Args(options)...)
	config.Cmd = nil
	config.User = "0:0"
	config.AttachStdin, config.OpenStdin, config.StdinOnce = true, true, true
	config.HostConfig.Mounts = append(config.HostConfig.Mounts, dockerengine.Mount{Type: "volume", Source: volume, Target: LauncherMount, ReadOnly: true})
	if len(e.Spec.Secrets) > 0 {
		config.HostConfig.Mounts = append(config.HostConfig.Mounts, dockerengine.Mount{Type: "tmpfs", Target: dockerspec.SecretDir, TmpfsOptions: &dockerengine.TmpfsOptions{Mode: 0o755}})
	}
	return nil, nil
}

// launcherVolume returns the volume holding this Devtools binary, filling
// it first when it is new. The binary is copied through a container of the
// service's image that never starts, then read back and compared.
func (c *Controller) launcherVolume(ctx context.Context, e *Execution) (string, *Item, error) {
	data, digest, err := c.launcherBinary()
	if err != nil {
		return "", nil, fmt.Errorf("cannot read the Devtools binary for the launcher: %w", err)
	}
	name := "dvt-launcher-" + digest[:12]
	// The volume is looked up every time: a control service running another
	// Devtools build removes it once no container uses it, and it is then
	// filled again here.
	volume, err := c.Engine.InspectVolume(ctx, name)
	switch {
	case dockerengine.IsNotFound(err):
		if c.Inputs != nil {
			c.Inputs.mu.Lock()
			delete(c.Inputs.verified, name)
			c.Inputs.mu.Unlock()
		}
		if volume, err = c.Engine.CreateVolume(ctx, name, map[string]string{LabelLauncher: digest}); err != nil {
			return "", nil, c.engineFailure(err)
		}
	case err != nil:
		return "", nil, c.engineFailure(err)
	}
	if volume.Labels[LabelLauncher] != digest {
		// The engine makes an empty volume under the name when a container
		// mounts it after another build removed it; one no container uses
		// is replaced.
		if err := c.Engine.RemoveVolume(ctx, name); dockerengine.IsConflict(err) {
			// The volume cannot go while that container exists; the command
			// shows it, and once it is removed the next start refills it.
			return "", &Item{Status: StatusHeld, Reason: "volume " + name + " was not made by Devtools for its launcher, and a container uses it; remove that container and Devtools fills the volume again", Next: []string{"docker", "ps", "-a", "--filter", "volume=" + name}}, nil
		} else if err != nil && !dockerengine.IsNotFound(err) {
			return "", nil, c.engineFailure(err)
		}
		if c.Inputs != nil {
			c.Inputs.mu.Lock()
			delete(c.Inputs.verified, name)
			c.Inputs.mu.Unlock()
		}
		if volume, err = c.Engine.CreateVolume(ctx, name, map[string]string{LabelLauncher: digest}); err != nil {
			return "", nil, c.engineFailure(err)
		}
	}
	if c.Inputs != nil {
		c.Inputs.mu.Lock()
		ok := c.Inputs.verified[name]
		c.Inputs.mu.Unlock()
		if ok {
			return name, nil, nil
		}
	}
	id, err := c.fillContainer(ctx, name+"-fill", dockerengine.ContainerConfig{
		Image: e.Spec.Image.ID, Entrypoint: []string{"/" + launcherFile}, Labels: map[string]string{LabelLauncher: digest},
		HostConfig: dockerengine.HostConfig{Mounts: []dockerengine.Mount{{Type: "volume", Source: name, Target: LauncherMount}}},
	})
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = c.Engine.RemoveContainer(context.WithoutCancel(ctx), id) }()
	present, err := c.launcherDigest(ctx, id)
	if err != nil {
		return "", nil, err
	}
	if present != digest {
		var archive bytes.Buffer
		w := tar.NewWriter(&archive)
		if err := w.WriteHeader(&tar.Header{Name: launcherFile, Mode: 0o555, Size: int64(len(data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
			return "", nil, err
		}
		if _, err := w.Write(data); err != nil {
			return "", nil, err
		}
		if err := w.Close(); err != nil {
			return "", nil, err
		}
		if err := c.Engine.CopyTo(ctx, id, LauncherMount, &archive, false); err != nil {
			return "", nil, c.engineFailure(err)
		}
		if present, err = c.launcherDigest(ctx, id); err != nil {
			return "", nil, err
		}
		if present != digest {
			return "", &Item{Status: StatusHeld, Reason: "volume " + name + " does not hold the Devtools launcher after it was filled", Next: []string{"docker", "volume", "rm", name}}, nil
		}
	}
	if c.Inputs != nil {
		c.Inputs.mu.Lock()
		if c.Inputs.verified == nil {
			c.Inputs.verified = map[string]bool{}
		}
		c.Inputs.verified[name] = true
		c.Inputs.mu.Unlock()
	}
	// Launchers of other Devtools builds go once no container uses them;
	// the engine refuses to remove one that a container still mounts.
	if others, err := c.Engine.ListVolumes(ctx, map[string]string{LabelLauncher: ""}); err == nil {
		for _, v := range others {
			if v.Name != name && strings.HasPrefix(v.Name, "dvt-launcher-") && v.Labels[LabelLauncher] != "" {
				_ = c.Engine.RemoveVolume(ctx, v.Name)
			}
		}
	}
	return name, nil, nil
}

// abandonedFill is how long another control service may hold the fill
// container before it counts as left by one that stopped.
var abandonedFill = 30 * time.Second

// fillContainer creates the container a launcher volume is checked and
// filled through. Every project on the engine shares the volume, so the name
// is a lock: while another control service writes the launcher, this one
// waits instead of reading half of it or writing over it.
func (c *Controller) fillContainer(ctx context.Context, name string, config dockerengine.ContainerConfig) (string, error) {
	holder, since := "", time.Now()
	for {
		id, err := c.Engine.CreateContainer(ctx, name, config)
		if err == nil {
			return id, nil
		}
		if !dockerengine.IsConflict(err) {
			return "", c.engineFailure(err)
		}
		held, err := c.Engine.InspectContainer(ctx, name)
		switch {
		case dockerengine.IsNotFound(err):
			continue
		case err != nil:
			return "", c.engineFailure(err)
		case held.ID != holder:
			holder, since = held.ID, time.Now()
		case time.Since(since) > abandonedFill && held.Config.Labels[LabelLauncher] != "":
			if err := c.Engine.RemoveContainer(ctx, held.ID); err != nil && !dockerengine.IsNotFound(err) {
				return "", c.engineFailure(err)
			}
			continue
		case time.Since(since) > 2*abandonedFill:
			return "", &Failure{Code: "launcher_busy", Message: "container " + short(held.ID) + " uses the name " + name + ", which Devtools needs to fill its launcher volume", Next: []string{"docker", "container", "rm", "-f", held.ID}}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// launcherDigest hashes the launcher binary a container sees, or returns ""
// when it is missing.
func (c *Controller) launcherDigest(ctx context.Context, container string) (string, error) {
	archive, err := c.Engine.CopyFrom(ctx, container, path.Join(LauncherMount, launcherFile))
	if dockerengine.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", c.engineFailure(err)
	}
	defer archive.Close()
	r := tar.NewReader(archive)
	header, err := r.Next()
	if err != nil {
		return "", fmt.Errorf("cannot read the launcher from container %s: %w", short(container), err)
	}
	if header.Typeflag != tar.TypeReg {
		return "", nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, r); err != nil {
		return "", fmt.Errorf("cannot read the launcher from container %s: %w", short(container), err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// owner is who the sources copied into a container belong to. The engine
// gives them to the container's user; one that receives values starts as
// root for its launcher, so owned names the user its command runs as.
func (c *Controller) owner(ctx context.Context, e *Execution) (uid, gid int, owned bool, err error) {
	if e.Input == nil {
		return 0, 0, false, nil
	}
	user := e.Spec.User
	if user == "" {
		image, err := c.Engine.InspectImage(ctx, e.Spec.Image.ID)
		if err != nil {
			return 0, 0, false, c.engineFailure(err)
		}
		user = image.Config.User
	}
	var files [2][]byte
	for i, name := range []string{"/etc/passwd", "/etc/group"} {
		if files[i], err = c.file(ctx, e.ContainerID, name); err != nil {
			return 0, 0, false, err
		}
	}
	account, err := dockerlaunch.Resolve(user, files[0], files[1])
	if err != nil {
		// The launcher finds the same and says so.
		return 0, 0, false, nil
	}
	return account.UID, account.GID, true, nil
}

// file reads a small regular file of a container; one it does not have is
// empty.
func (c *Controller) file(ctx context.Context, container, name string) ([]byte, error) {
	archive, err := c.Engine.CopyFrom(ctx, container, name)
	if dockerengine.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, c.engineFailure(err)
	}
	defer archive.Close()
	r := tar.NewReader(archive)
	if header, err := r.Next(); err != nil {
		return nil, fmt.Errorf("cannot read %s from container %s: %w", name, short(container), err)
	} else if header.Typeflag != tar.TypeReg {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(r, 1<<20))
}

// verifyLauncher checks the launcher a created container will run.
func (c *Controller) verifyLauncher(ctx context.Context, e *Execution) (*Item, error) {
	_, digest, err := c.launcherBinary()
	if err != nil {
		return nil, err
	}
	present, err := c.launcherDigest(ctx, e.ContainerID)
	if err != nil {
		return nil, err
	}
	if present != digest {
		name := "dvt-launcher-" + digest[:12]
		if c.Inputs != nil {
			c.Inputs.mu.Lock()
			delete(c.Inputs.verified, name)
			c.Inputs.mu.Unlock()
		}
		// The next start fills the volume again once this container is gone.
		return c.discard(ctx, e, "the launcher in volume "+name+" is not this Devtools build", c.again(e))
	}
	return nil, nil
}

// deliver hands the input to the launcher over an attachment made before
// the container started, and waits until the launcher confirms it.
//
// The attachment is closed on return: the service's own output is not
// read here, and both helper goroutines end before the payload is erased.
func deliver(ctx context.Context, att *dockerengine.Attachment, in dockerlaunch.Input) error {
	ctx, cancel := context.WithTimeout(ctx, DeliveryTimeout)
	defer cancel()
	payload, err := json.Marshal(in.Payload())
	if err != nil {
		return err
	}
	stdout, stdoutW := io.Pipe()
	var stderr bytes.Buffer
	var helpers sync.WaitGroup
	written := make(chan error, 1)
	helpers.Add(2)
	go func() {
		defer helpers.Done()
		_, err := att.Write(payload)
		if err == nil {
			err = att.CloseStdin()
		}
		written <- err
	}()
	go func() {
		defer helpers.Done()
		stdoutW.CloseWithError(dockerengine.Demultiplex(att.Output(), stdoutW, &limited{buf: &stderr, max: 4096}))
	}()
	stop := context.AfterFunc(ctx, func() { _ = att.Close() })
	defer func() {
		stop()
		_ = att.Close()
		_ = stdout.Close()
		helpers.Wait()
		clear(payload)
	}()
	confirmed := false
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		if lines.Text() == dockerlaunch.Ready {
			confirmed = true
			break
		}
	}
	if confirmed {
		return <-written
	}
	// The output ended or could not be read: stop both helpers before
	// reading what the demultiplexer wrote to stderr.
	_ = att.Close()
	_ = stdout.Close()
	helpers.Wait()
	if ctx.Err() != nil {
		return errors.New("the launcher did not confirm the input within " + DeliveryTimeout.String())
	}
	if message := launcherMessage(stderr.String()); message != "" {
		return errors.New(message)
	}
	return errors.New("the launcher stopped before it confirmed the input")
}

// launcherMessage picks the launcher's own failure line from its stderr.
func launcherMessage(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if message, ok := strings.CutPrefix(line, dockerlaunch.Failed); ok {
			return message
		}
	}
	return ""
}

type limited struct {
	buf *bytes.Buffer
	max int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// cutStart masks the rest of a secret value of several lines at the start
// of the last lines of a log: the cut went through the value, so it is not
// whole there and its pattern does not match.
type cutStart struct {
	w io.Writer
	// rests are the values without their first lines, longest first.
	rests [][]byte
	head  []byte
	done  bool
}

func newCutStart(w io.Writer, patterns [][]byte) *cutStart {
	c := &cutStart{w: w}
	for _, p := range patterns {
		for {
			_, rest, more := bytes.Cut(p, []byte("\n"))
			if !more {
				break
			}
			if len(bytes.TrimSpace(rest)) > 0 {
				c.rests = append(c.rests, rest)
			}
			p = rest
		}
	}
	slices.SortFunc(c.rests, func(a, b []byte) int { return len(b) - len(a) })
	return c
}

func (c *cutStart) Write(p []byte) (int, error) {
	if c.done {
		return c.w.Write(p)
	}
	c.head = append(c.head, p...)
	if len(c.rests) > 0 && len(c.head) < len(c.rests[0]) {
		return len(p), nil
	}
	return len(p), c.Close()
}

// Close passes on what was held to compare.
func (c *cutStart) Close() error {
	if c.done {
		return nil
	}
	c.done = true
	head := c.head
	c.head = nil
	for _, rest := range c.rests {
		if after, ok := bytes.CutPrefix(head, rest); ok {
			if _, err := io.WriteString(c.w, redact.Replacement); err != nil {
				return err
			}
			head = after
			break
		}
	}
	_, err := c.w.Write(head)
	return err
}

// logs writes the output of an execution's container, or its last tail lines
// when tail is not 0, with patterns masked and without its launcher's lines.
func (c *Controller) logs(ctx context.Context, e *Execution, tail int, patterns [][]byte, stdout, stderr io.Writer) error {
	if e.Input == nil {
		return c.Engine.Logs(ctx, e.ContainerID, tail, stdout, stderr)
	}
	mo, err := masked(stdout, patterns)
	if err != nil {
		return err
	}
	me, err := masked(stderr, patterns)
	if err != nil {
		_ = mo.Close()
		return err
	}
	var cut [][]byte
	if tail > 0 {
		cut = patterns
	}
	so, se := newCutStart(mo, cut), newCutStart(me, cut)
	filtered := withoutReady(so)
	err = c.Engine.Logs(ctx, e.ContainerID, tail, filtered, se)
	for _, w := range []io.Closer{filtered, so, se, mo, me} {
		if closeErr := w.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}

// withoutReady passes a service's standard output on without the lines its
// launcher printed to confirm an input, once at each start.
func withoutReady(w io.Writer) io.WriteCloser {
	return &readyFilter{w: w}
}

type readyFilter struct {
	w    io.Writer
	line []byte
}

func (f *readyFilter) Write(p []byte) (int, error) {
	for _, b := range p {
		f.line = append(f.line, b)
		if b != '\n' {
			continue
		}
		if string(f.line) != dockerlaunch.Ready+"\n" {
			if _, err := f.w.Write(f.line); err != nil {
				return 0, err
			}
		}
		f.line = f.line[:0]
	}
	return len(p), nil
}

// Close passes on an unfinished last line.
func (f *readyFilter) Close() error {
	if len(f.line) == 0 {
		return nil
	}
	_, err := f.w.Write(f.line)
	f.line = nil
	return err
}

// masked writes to w with the secret values of an input replaced.
func masked(w io.Writer, patterns [][]byte) (io.WriteCloser, error) {
	matcher, err := redact.New(patterns)
	if err != nil {
		return nil, err
	}
	// The writer keeps the matcher until it closes.
	defer matcher.Destroy()
	return redact.NewWriter(w, matcher), nil
}
