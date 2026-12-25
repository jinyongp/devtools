package dockerspec

import "testing"

func TestPostgresAuthFollowsTheImageConventions(t *testing.T) {
	secret := Secret{Name: "db_password", Vault: "DB_PASSWORD", Target: "/run/secrets/db_password", Mode: 0o400}
	spec := func(env map[string]string, target string) Spec {
		return Spec{Env: env, Secrets: []Secret{secret}, Volumes: []Volume{{Type: "volume", Name: "pgdata", Target: target}}}
	}
	file := map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password"}
	pg18 := []string{"PATH=/usr/bin", "PGDATA=/var/lib/postgresql/18/docker"}
	found := func(role string) DBAuth {
		return DBAuth{Secret: "db_password", Vault: "DB_PASSWORD", Target: "/run/secrets/db_password", Volume: "pgdata", Role: role}
	}
	cases := []struct {
		name     string
		spec     Spec
		imageEnv []string
		want     DBAuth
		ok       bool
	}{
		{"default data directory", spec(file, "/var/lib/postgresql/data"), nil, found("postgres"), true},
		{"image moves PGDATA under the volume", spec(file, "/var/lib/postgresql"), pg18, found("postgres"), true},
		{"image PGDATA outside the volume", spec(file, "/var/lib/postgresql/data"), pg18, DBAuth{}, false},
		{"service PGDATA wins over the image", spec(map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password", "PGDATA": "/data/pg"}, "/data"), pg18, found("postgres"), true},
		{"named role", spec(map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password", "POSTGRES_USER": "app"}, "/var/lib/postgresql/data"), nil, found("app"), true},
		{"role a shell could read otherwise", spec(map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password", "POSTGRES_USER": "a;b"}, "/var/lib/postgresql/data"), nil, DBAuth{}, false},
		{"password file is not a Compose secret", spec(map[string]string{"POSTGRES_PASSWORD_FILE": "/etc/pw"}, "/var/lib/postgresql/data"), nil, DBAuth{}, false},
		{"plain password", spec(map[string]string{"POSTGRES_PASSWORD": "x"}, "/var/lib/postgresql/data"), nil, DBAuth{}, false},
		{"no data volume", Spec{Env: file, Secrets: []Secret{secret}}, nil, DBAuth{}, false},
		{"a project folder holds the data", Spec{Env: file, Secrets: []Secret{secret}, Volumes: []Volume{{Type: "bind", Path: "data/pg", Target: "/var/lib/postgresql/data"}}}, nil, DBAuth{Secret: "db_password", Vault: "DB_PASSWORD", Target: "/run/secrets/db_password", Volume: "./data/pg", Role: "postgres"}, true},
	}
	for _, c := range cases {
		got, ok := c.spec.PostgresAuth(c.imageEnv, nil)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
	// Values Devtools injects are what the service sees first.
	injected := []struct {
		name     string
		spec     Spec
		injected []string
		want     DBAuth
		ok       bool
	}{
		{"injected values win over Compose and the image", spec(map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password", "POSTGRES_USER": "compose"}, "/data"), []string{"POSTGRES_USER=app", "PGDATA=/data/pg", "PGPORT=6543"}, DBAuth{Secret: "db_password", Vault: "DB_PASSWORD", Target: "/run/secrets/db_password", Volume: "pgdata", Role: "app", Port: "6543"}, true},
		{"injected password file", spec(nil, "/var/lib/postgresql"), []string{"POSTGRES_PASSWORD_FILE=/run/secrets/db_password"}, found("postgres"), true},
		{"port a shell could read otherwise", spec(file, "/var/lib/postgresql/data"), []string{"PGPORT=1 -h x"}, DBAuth{}, false},
	}
	for _, c := range injected {
		got, ok := c.spec.PostgresAuth(pg18, c.injected)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
