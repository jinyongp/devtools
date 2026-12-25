package dockerctl

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// dbAuth finds the PostgreSQL password file and data volume of a service
// execution as the service sees its environment: injected names the values
// Devtools delivered to it, when they are at hand.
func (c *Controller) dbAuth(ctx context.Context, e Execution, injected []string) (dockerspec.DBAuth, bool, error) {
	if e.Kind != dockerspec.KindService || len(e.Spec.Secrets) == 0 || e.Input == nil {
		return dockerspec.DBAuth{}, false, nil
	}
	var imageEnv []string
	if e.Spec.Image.ID != "" {
		image, err := c.Engine.InspectImage(ctx, e.Spec.Image.ID)
		if err != nil && !dockerengine.IsNotFound(err) {
			return dockerspec.DBAuth{}, false, c.engineFailure(err)
		}
		imageEnv = image.Config.Env
	}
	auth, ok := e.Spec.PostgresAuth(imageEnv, injected)
	if !ok || e.Volumes[auth.Volume] == "" {
		return dockerspec.DBAuth{}, false, nil
	}
	return auth, true, nil
}

// trackDBAuth brings a service's record up to the stored value its input
// names now. A data volume seen for the first time was initialized with the
// file its container received only when Devtools created it and that
// container is the first that ran on it, or when it is a project folder that
// was empty before the container; otherwise which password it keeps is not
// known.
func trackDBAuth(state *ProjectState, e Execution, auth dockerspec.DBAuth, source string, first bool) DBAuthRecord {
	volume := e.Volumes[auth.Volume]
	rec, ok := state.DBAuth[e.Service]
	if !ok || rec.Volume != volume {
		initialized := ""
		created, ok := state.Volumes[auth.Volume]
		if (ok && created.Name == volume && first || contains(e.Empty, auth.Volume)) && e.Input != nil {
			initialized = e.Input.Sources[auth.Secret]
		}
		rec = DBAuthRecord{Volume: volume, Initialized: initialized}
	}
	// The role and port may come from injected values; the record keeps only
	// names.
	auth.Role, auth.Port = "", ""
	rec.Auth, rec.Current = auth, source
	if state.DBAuth == nil {
		state.DBAuth = map[string]DBAuthRecord{}
	}
	state.DBAuth[e.Service] = rec
	return rec
}

// firstOn reports whether no container of another request than e's ran, or
// may have run, on the engine volume e mounts for a Compose volume. A request
// that failed before its start leaves the volume empty, and one that also
// starts a job on the volume gives every container the same secret.
func (c *Controller) firstOn(e Execution, volume string) (bool, error) {
	executions, err := c.Store.Executions()
	if err != nil {
		return false, err
	}
	for _, other := range executions {
		if other.RequestID != e.RequestID && other.Volumes[volume] == e.Volumes[volume] && (other.StartedAt != nil || other.Intent == "start") {
			return false, nil
		}
	}
	return true, nil
}

// followDBAuth records, for every PostgreSQL service the request carries
// values for, the password its data volume keeps and the one the profile
// holds now, and points out where they differ.
func (c *Controller) followDBAuth(ctx context.Context, state *ProjectState, r Request, items []Item) error {
	changed := false
	for service, in := range r.Inputs {
		id, ok := state.Services[service]
		if !ok {
			continue
		}
		e, found, err := c.Store.Execution(id)
		if err != nil {
			return err
		}
		if !found || e.ContainerID == "" {
			continue
		}
		// The request already took effect: an engine that cannot be asked
		// now leaves the record as it was rather than failing it.
		auth, ok, err := c.dbAuth(ctx, e, in.Env)
		source := in.Sources[auth.Secret]
		if err != nil || !ok || source == "" {
			continue
		}
		// Only the request that started a container on an empty folder knows
		// what the database there was initialized with: by a later one,
		// another profile may have used the folder.
		if e.RequestID != r.RequestID {
			e.Empty = nil
		}
		first, err := c.firstOn(e, auth.Volume)
		if err != nil {
			return err
		}
		rec := trackDBAuth(state, e, auth, source, first)
		changed = true
		if rec.Current == rec.Initialized {
			continue
		}
		reason, next := c.dbAuthNotice(e, rec)
		for i := range items {
			// A held or failed item keeps the guidance that resolves it.
			if items[i].Service != service || items[i].Status != StatusStarted && items[i].Status != StatusReplaced && items[i].Status != StatusRunning {
				continue
			}
			if items[i].Reason != "" && items[i].Reason != "dependency" {
				reason = items[i].Reason + "; " + reason
			}
			items[i].Reason, items[i].Next = reason, next
		}
	}
	if !changed {
		return nil
	}
	return c.Store.SaveProject(*state)
}

// place names where a record's database keeps its data.
func (r DBAuthRecord) place() string {
	if strings.HasPrefix(r.Volume, "./") {
		return "folder " + r.Volume
	}
	return "volume " + r.Volume
}

// dbAuthNotice explains a data volume that keeps an earlier password, with
// the one command that moves it on.
func (c *Controller) dbAuthNotice(e Execution, rec DBAuthRecord) (string, []string) {
	lead := "secret " + rec.Auth.Vault + " changed, and PostgreSQL in " + rec.place() + " keeps the password it was initialized with"
	if rec.Initialized == "" {
		lead = rec.place() + " existed before Devtools followed its PostgreSQL password, so it may keep an earlier one than secret " + rec.Auth.Vault
	}
	if e.Input == nil || e.Input.Sources[rec.Auth.Secret] != rec.Current {
		var args []string
		if e.Input != nil {
			args = e.Input.Select.Args
		}
		return lead + "; replace " + e.Command + " so it receives the new one, then set it in the database", c.again(&e, args...)
	}
	return lead + "; set it in the database so the services that read it can connect", c.guide("project", "password", e.Command)
}

// Password sets the password of a PostgreSQL service's role to the stored
// value its running container received, inside that container, and records
// that its data volume now keeps it. inputs carries the values the
// devtools service read for it, to see whether they moved on again.
func (c *Controller) Password(ctx context.Context, command string, inputs map[string]dockerlaunch.Input) (Item, error) {
	c.mu().Lock()
	defer c.mu().Unlock()
	if err := c.resolve(true); err != nil {
		return Item{}, err
	}
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return Item{}, err
	}
	target, err := c.current(state, command)
	if err != nil {
		return Item{}, err
	}
	notRunning := &Failure{Code: "service_not_running", Message: command + " is not running; start it first", Next: c.guide("project", "up", command)}
	if target == nil || target.ContainerID == "" {
		return Item{}, notRunning
	}
	e := *target
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) || err == nil && !ctr.Up() {
		return Item{}, notRunning
	}
	if err != nil {
		return Item{}, c.engineFailure(err)
	}
	// The running container's environment is the one it received: held
	// since its start, or read again with the same version.
	given := inputs[e.Service]
	received, known := c.Inputs.get(e.ContainerID)
	if !known && e.Input != nil && given.Version != "" && given.Version == e.Input.Version {
		received, known = given, true
	}
	// Injected values may name the role, its port or the file; without the
	// ones the container received, the database is not to be guessed at.
	if !known && e.Spec.Values.Inject {
		if given.Version == "" {
			return Item{}, &Failure{Code: "values_unavailable", Message: "the values " + command + " received are needed to find its database role; unlock the vault and run this again", Next: c.guide("vault", "unlock")}
		}
		return Item{}, &Failure{Code: "password_not_delivered", Message: "the values of " + command + " changed after it started; replace it, then set the password", Next: append(c.guide("project", "up", command), e.Input.Select.Args...)}
	}
	auth, ok, err := c.dbAuth(ctx, e, received.Env)
	if err != nil {
		return Item{}, err
	}
	if !ok {
		return Item{}, &Failure{Code: "not_postgres", Message: command + " does not initialize PostgreSQL from a Compose secret named by POSTGRES_PASSWORD_FILE into a data volume"}
	}
	// The role and port reach psql's command line.
	for _, p := range received.Patterns {
		for name, value := range map[string]string{"POSTGRES_USER": auth.Role, "PGPORT": auth.Port} {
			if value != "" && string(p) == value {
				return Item{}, &Failure{Code: "role_is_secret", Message: name + " of " + command + " is stored as a secret, and Devtools names it on psql's command line; store it as a variable", Next: c.guide("var", "set", name, "--stdin")}
			}
		}
	}
	item := Item{Command: command, Service: e.Service, Status: StatusRunning, ExecutionID: e.ID, ContainerID: e.ContainerID}
	source := given.Sources[auth.Secret]
	if source == "" {
		source = e.Input.Sources[auth.Secret]
	}
	if source == "" {
		return Item{}, &Failure{Code: "password_not_delivered", Message: "Devtools does not know which " + auth.Vault + " " + command + " received; replace it", Next: append(c.guide("project", "up", command), e.Input.Select.Args...)}
	}
	first, err := c.firstOn(e, auth.Volume)
	if err != nil {
		return Item{}, err
	}
	rec := trackDBAuth(&state, e, auth, source, first)
	if err := c.Store.SaveProject(state); err != nil {
		return Item{}, err
	}
	if rec.Current == rec.Initialized && rec.Initialized != "" {
		item.Reason = "PostgreSQL in " + rec.place() + " already uses secret " + auth.Vault
		return item, nil
	}
	if e.Input == nil || e.Input.Sources[auth.Secret] != rec.Current {
		reason, next := c.dbAuthNotice(e, rec)
		return Item{}, &Failure{Code: "password_not_delivered", Message: reason, Next: next}
	}
	// The script names only the file and the role: psql reads the password
	// from the file, and it is never in a command line or the exec's
	// configuration.
	// Terse errors leave out the statement, and what remains is masked.
	script := `printf '\\set pw ` + "`cat %s`" + `\nALTER ROLE :"role" PASSWORD :'"'"'pw'"'"';\n' "$1" | psql -X -q -v ON_ERROR_STOP=1 -v VERBOSITY=terse -v role="$2" -U "$2" -d postgres ${3:+-p "$3"}`
	patterns := given.Patterns
	if known {
		patterns = received.Patterns
	}
	var stderr bytes.Buffer
	me, err := masked(&limited{buf: &stderr, max: 4096}, patterns)
	if err != nil {
		return Item{}, err
	}
	code, err := c.Engine.Exec(ctx, e.ContainerID, "0", []string{"sh", "-c", script, "sh", auth.Target, auth.Role, auth.Port}, io.Discard, me)
	if cerr := me.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		if dockerengine.IsNotFound(err) || dockerengine.IsConflict(err) {
			return Item{}, notRunning
		}
		return Item{}, c.engineFailure(err)
	}
	if code != 0 {
		return Item{}, &Failure{Code: "password_refused", Message: "PostgreSQL in " + e.Service + " did not take secret " + auth.Vault + ": " + oneLine(stderr.String())}
	}
	rec.Initialized = rec.Current
	state.DBAuth[e.Service] = rec
	if err := c.Store.SaveProject(state); err != nil {
		return Item{}, err
	}
	item.Changed = true
	item.Reason = "PostgreSQL in " + rec.place() + " now uses secret " + auth.Vault
	return item, nil
}
