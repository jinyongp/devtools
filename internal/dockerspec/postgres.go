package dockerspec

import (
	"path"
	"regexp"
	"strings"

	"github.com/jinyongp/devtools/internal/lazyregexp"
)

// DBAuth is a PostgreSQL service whose superuser password is read from a
// Compose secret when its data directory is first initialized. The data
// volume keeps that password: a later secret reaches the file but not the
// database.
type DBAuth struct {
	// Secret is the Compose secret named by POSTGRES_PASSWORD_FILE, and
	// Vault the profile secret it holds.
	Secret string `json:"secret"`
	Vault  string `json:"vault"`
	// Target is where the secret file is in the container.
	Target string `json:"target"`
	// Volume is the Compose volume that holds the data directory, or the
	// project folder when it is bound to one.
	Volume string `json:"volume"`
	// Role is the PostgreSQL role the password belongs to.
	Role string `json:"role"`
	// Port is PGPORT when the service moves it.
	Port string `json:"port,omitempty"`
}

var (
	rolePattern       = lazyregexp.New(`^[A-Za-z_][A-Za-z0-9_$.-]{0,62}$`)
	secretFilePattern = regexp.MustCompile(`^/run/secrets/[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	portPattern       = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
)

// PostgresAuth finds the initial password file and the data volume of a
// service that uses the PostgreSQL image's conventions. A name is looked up
// as the service sees it: the values Devtools injects, then the Compose
// environment, then the image's own.
func (s Spec) PostgresAuth(imageEnv, injected []string) (DBAuth, bool) {
	find := func(list []string, name string) (string, bool) {
		for _, kv := range list {
			if key, value, ok := strings.Cut(kv, "="); ok && key == name {
				return value, true
			}
		}
		return "", false
	}
	lookup := func(name string) string {
		if v, ok := find(injected, name); ok {
			return v
		}
		if v, ok := s.Env[name]; ok {
			return v
		}
		v, _ := find(imageEnv, name)
		return v
	}
	file := lookup("POSTGRES_PASSWORD_FILE")
	if file == "" {
		return DBAuth{}, false
	}
	auth := DBAuth{Target: path.Clean(file), Role: lookup("POSTGRES_USER")}
	// The file is named to a shell inside the container.
	if !secretFilePattern.MatchString(auth.Target) {
		return DBAuth{}, false
	}
	for _, secret := range s.Secrets {
		if path.Clean(secret.Target) == auth.Target {
			auth.Secret, auth.Vault = secret.Name, secret.Vault
		}
	}
	if auth.Secret == "" {
		return DBAuth{}, false
	}
	if auth.Role == "" {
		auth.Role = "postgres"
	}
	if !rolePattern.MatchString(auth.Role) {
		return DBAuth{}, false
	}
	if port := lookup("PGPORT"); port != "" {
		if !portPattern.MatchString(port) {
			return DBAuth{}, false
		}
		auth.Port = port
	}
	data := lookup("PGDATA")
	if data == "" {
		data = "/var/lib/postgresql/data"
	}
	data = path.Clean(data)
	for _, v := range s.Volumes {
		target := path.Clean(v.Target)
		if data != target && !strings.HasPrefix(data, target+"/") {
			continue
		}
		switch {
		case v.Type == "volume" && v.Name != "":
			auth.Volume = v.Name
		case v.Type == "bind":
			auth.Volume = v.Folder()
		}
	}
	if auth.Volume == "" {
		return DBAuth{}, false
	}
	return auth, true
}
