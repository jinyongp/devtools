package dockerctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// ControlService is the Compose service this controller runs in.
const ControlService = "docker-control"

// hostCheckout finds where the checkout is on the engine's host. This
// process sees it only at Workspace, but the engine knows what it mounted
// there: the source as the client that created this container named it, which
// the engine accepts again on every platform.
func (c *Controller) hostCheckout(ctx context.Context) (string, error) {
	if c.Checkout != "" {
		return c.Checkout, nil
	}
	list, err := c.Engine.ListContainers(ctx, map[string]string{dockerspec.LabelProject: c.Project, dockerspec.LabelService: ControlService})
	if err != nil {
		return "", c.engineFailure(err)
	}
	for _, summary := range list {
		if summary.State != "running" || summary.Labels[dockerspec.LabelOneoff] == "True" {
			continue
		}
		ctr, err := c.Engine.InspectContainer(ctx, summary.ID)
		if dockerengine.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", c.engineFailure(err)
		}
		if source := ctr.BindSource(c.Workspace); source != "" {
			return source, nil
		}
	}
	return "", &Failure{Code: "checkout_unknown", Message: "The engine does not show which host folder " + ControlService + " mounts at " + c.Workspace + "; bind the project directory there in the Compose file, as the examples do, then recreate it.", Next: []string{"docker", "compose", "-p", c.Project, "up", "-d", "--wait", "--force-recreate", ControlService}}
}

var windowsPath = regexp.MustCompile(`^([A-Za-z]:\\|\\\\)`)

// hostPath names a project path below the checkout on the host, which may be
// a Windows one.
func hostPath(checkout, name string) string {
	if name == "." {
		return checkout
	}
	separator := "/"
	if windowsPath.MatchString(checkout) {
		separator = `\`
	}
	return strings.TrimSuffix(checkout, separator) + separator + strings.ReplaceAll(name, "/", separator)
}

// bindMounts are the engine mounts of the project folders a service binds.
func (c *Controller) bindMounts(ctx context.Context, spec dockerspec.Spec) ([]dockerengine.Mount, error) {
	var out []dockerengine.Mount
	checkout := ""
	for _, v := range spec.Volumes {
		if v.Type != "bind" {
			continue
		}
		if checkout == "" {
			var err error
			if checkout, err = c.hostCheckout(ctx); err != nil {
				return nil, err
			}
		}
		mount := dockerengine.Mount{Type: "bind", Source: hostPath(checkout, v.Path), Target: v.Target, ReadOnly: v.ReadOnly}
		// Only a path that is missing here is created: when the checkout
		// moved, the engine then refuses its old place instead of making an
		// empty folder there.
		if v.Create && c.absent(v) {
			mount.BindOptions = &dockerengine.BindOptions{CreateMountpoint: true}
		}
		out = append(out, mount)
	}
	return out, nil
}

// folder records a bound project folder as the storage an execution uses,
// and whether it held nothing yet, so a database in it is known to be new. A
// path that must exist and does not is explained before the engine refuses it.
func (c *Controller) folder(ctx context.Context, state *ProjectState, e *Execution, v dockerspec.Volume) (*Item, error) {
	name := v.Folder()
	if e.Volumes[name] != "" {
		return nil, nil
	}
	gone := c.absent(v)
	if gone && !v.Create {
		e.Phase, e.Reason = PhaseFailed, name+" does not exist in the project directory, and its mount in "+e.Service+" sets create_host_path: false; create it, then start again"
		return &Item{Status: StatusFailed, Reason: e.Reason, Next: c.again(e)}, c.save(e, "")
	}
	executions, err := c.Store.Executions()
	if err != nil {
		return nil, err
	}
	var used time.Time
	for _, x := range executions {
		if x.Volumes[name] != "" && x.StartedAt != nil && x.StartedAt.After(used) {
			used = *x.StartedAt
		}
		if x.ID == e.ID || x.gone() {
			continue
		}
		// The Compose file rules this out between its services, but a
		// container may still run as an earlier version declared it. The one
		// e replaces stops before e starts, so e cannot change its mounts.
		if o := x.overlaps(v, x.ID != e.PreviousID); o != "" {
			e.Reason = fmt.Sprintf("container %s of %s still mounts %s as the Compose file declared it before, which must not overlap a writable mount of %s; stop it, then start again", short(x.ContainerID), x.Command, o, name)
			return &Item{Status: StatusHeld, Reason: e.Reason, Next: c.guide("project", "down", x.Command)}, c.Store.SaveExecution(*e)
		}
	}
	elsewhere, err := c.Store.Elsewhere()
	if err != nil {
		return nil, err
	}
	for _, x := range elsewhere.Bound {
		o := x.overlaps(v, true)
		if o == "" {
			continue
		}
		// Only its own profile updates that record.
		if _, err := c.Engine.InspectContainer(ctx, x.ContainerID); dockerengine.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, c.engineFailure(err)
		}
		e.Reason = fmt.Sprintf("container %s mounts %s, which must not overlap a writable mount of %s, and %s", short(x.ContainerID), o, name, c.foreign(elsewhere.Containers[x.ContainerID]))
		return &Item{Status: StatusHeld, Reason: e.Reason, Next: []string{"docker", "container", "rm", "-f", "-v", x.ContainerID}}, c.Store.SaveExecution(*e)
	}
	// Every profile of this checkout shares the folder: after another one
	// ran on it, which password a database there keeps is not known.
	fresh := gone || c.holdsNothing(v)
	if fresh || elsewhere.Folders[name].After(used) {
		maps.DeleteFunc(state.DBAuth, func(_ string, rec DBAuthRecord) bool { return rec.Volume == name })
	}
	if fresh {
		e.Empty = append(e.Empty, name)
	}
	e.Volumes[name] = name
	return nil, nil
}

// gone reports an execution without a container left to stop.
func (e Execution) gone() bool {
	return e.Removed || e.ContainerID == "" || e.Phase == PhaseRemovedOutside
}

// overlaps names the folder of e that a writable mount can turn into a link
// before the other one is mounted: v inside a writable folder of e or, when
// asked, a folder of e inside a writable v.
func (e Execution) overlaps(v dockerspec.Volume, inside bool) string {
	for _, o := range e.Spec.Volumes {
		if o.Type == "bind" && (!o.ReadOnly && dockerspec.Below(v.Path, o.Path) || inside && !v.ReadOnly && dockerspec.Below(o.Path, v.Path)) {
			return o.Folder()
		}
	}
	return ""
}

// unseen names a bound path that this process may not look at, so it cannot
// tell whether it exists.
func (c *Controller) unseen(spec dockerspec.Spec) string {
	for _, v := range spec.Volumes {
		if v.Type != "bind" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(c.Workspace, filepath.FromSlash(v.Path))); errors.Is(err, fs.ErrPermission) {
			return v.Folder()
		}
	}
	return ""
}

// absent reports a bound path that is not in the checkout.
func (c *Controller) absent(v dockerspec.Volume) bool {
	_, err := os.Lstat(filepath.Join(c.Workspace, filepath.FromSlash(v.Path)))
	return errors.Is(err, fs.ErrNotExist)
}

// holdsNothing reports a folder with nothing but the files that keep an
// empty folder in Git.
func (c *Controller) holdsNothing(v dockerspec.Volume) bool {
	entries, err := os.ReadDir(filepath.Join(c.Workspace, filepath.FromSlash(v.Path)))
	return err == nil && !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
		return entry.Name() != ".gitkeep" && entry.Name() != ".gitignore"
	})
}
