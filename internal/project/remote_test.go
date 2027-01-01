package project

import (
	"fmt"
	"testing"
)

func TestPlacesOfACommand(t *testing.T) {
	const hosts = "[remote.hosts.builder]\nhost_env = \"BUILDER_HOST\"\n[remote.hosts.mac]\nhost_env = \"MAC_HOST\"\n"
	for _, test := range []struct{ name, remote, command, want string }{
		{"nothing set", "", "", "[local]"},
		{"hosts alone change nothing", "[remote]\nexclude = []\n" + hosts, "", "[local]"},
		{"project", "[remote]\nrun_on = [\"builder\", \"mac\", \"local\"]\n" + hosts, "", "[builder mac local]"},
		{"command before project", "[remote]\nrun_on = [\"builder\"]\n" + hosts, "run_on = [\"mac\"]\n", "[mac]"},
		{"command that stays", "[remote]\nrun_on = [\"builder\"]\n" + hosts, "run_on = [\"local\"]\n", "[local]"},
		{"a command with a port runs here", "[ports.web]\n[remote]\nrun_on = [\"builder\"]\n" + hosts, "serve = [\"web\"]\n", "[local]"},
		{"a command with a binding runs here", "[ports.web]\n[remote]\nrun_on = [\"builder\"]\n" + hosts, "bind = { PORT = { port = \"web\" } }\n", "[local]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			text := "profile = \"app\"\n" + test.remote + "[commands.x]\nexec = [\"true\"]\n" + test.command
			got, err := parse([]byte(text), "/project/devtools.toml", "/project")
			if err != nil {
				t.Fatal(err)
			}
			if places := fmt.Sprint(got.Places(got.Commands["x"])); places != test.want {
				t.Fatalf("places: %s, want %s", places, test.want)
			}
		})
	}
}

// An absent list of files that stay here differs from an empty one.
func TestExcludeCanBeEmpty(t *testing.T) {
	for text, missing := range map[string]bool{"[remote]\nrun_on = [\"local\"]\n": true, "[remote]\nexclude = []\n": false} {
		got, err := parse([]byte("profile = \"app\"\n"+text), "/project/devtools.toml", "/project")
		if err != nil {
			t.Fatal(err)
		}
		if (got.Remote.Exclude == nil) != missing {
			t.Fatalf("%q: %#v", text, got.Remote.Exclude)
		}
	}
}

func TestRemoteSettingsThatCannotWork(t *testing.T) {
	const base = "profile = \"app\"\n[ports.web]\n[remote.hosts.builder]\nhost_env = \"BUILDER_HOST\"\n"
	command := func(fields string) string { return base + "[commands.x]\nexec = [\"true\"]\n" + fields }
	for name, text := range map[string]string{
		"an address in the file":          base + "[remote.hosts.other]\nhost = \"user@example.com\"\n",
		"a host without a variable":       base + "[remote.hosts.other]\n",
		"an address as the variable":      base + "[remote.hosts.other]\nhost_env = \"user@example.com\"\n",
		"a host called local":             base + "[remote.hosts.local]\nhost_env = \"X\"\n",
		"an unknown place of the project": "profile = \"app\"\n[remote]\nrun_on = [\"builder\"]\n",
		"an unknown place of a command":   command("run_on = [\"mac\"]\n"),
		"no place":                        command("run_on = []\n"),
		"a place twice":                   command("run_on = [\"builder\", \"builder\"]\n"),
		"a port on a host":                command("serve = [\"web\"]\nrun_on = [\"builder\", \"local\"]\n"),
		"a binding on a host":             command("bind = { PORT = { port = \"web\" } }\nrun_on = [\"builder\"]\n"),
		"an input above the folder":       command("inputs = [\"../secret\"]\n"),
		"an absolute input":               command("inputs = [\"/etc/passwd\"]\n"),
		"the folder itself":               command("outputs = [\".\"]\n"),
		"the Git directory":               command("outputs = [\".git/config\"]\n"),
		"an empty output":                 command("outputs = [\"\"]\n"),
		"a pattern of two lines":          base + "[remote]\nexclude = [\"a\\nb\"]\n",
		"an unknown field":                base + "[remote]\nmode = \"first\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse([]byte(text), "/project/devtools.toml", "/project"); err == nil || err.Code != "invalid_config" {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
	if _, err := parse([]byte(command("inputs = [\"certs/dev.pem\", \"data/\"]\noutputs = [\"dist/\", \"...\"]\nrun_on = [\"builder\"]\n")), "/project/devtools.toml", "/project"); err != nil {
		t.Fatal(err)
	}
}
