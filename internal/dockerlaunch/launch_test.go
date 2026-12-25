package dockerlaunch

import (
	"reflect"
	"strings"
	"testing"
)

const passwd = `root:x:0:0:root:/root:/bin/sh
node:x:1000:1000::/home/node:/bin/sh
app:x:1001:1002:App:/srv/app:/bin/sh
`

const group = `root:x:0:
node:x:1000:
app:x:1002:
docker:x:999:node,app
audio:x:63:node
`

// The expectations follow the engine's user resolution: a numeric user
// without an entry gets group 0 and home /, a name must exist, an explicit
// group replaces the primary one, and named users get their memberships.
func TestResolveFollowsTheEngine(t *testing.T) {
	cases := []struct {
		spec string
		want Account
		err  string
	}{
		{"", Account{UID: 0, GID: 0, Groups: []int{}, Home: "/root"}, ""},
		{"node", Account{UID: 1000, GID: 1000, Groups: []int{999, 63}, Home: "/home/node"}, ""},
		{"1000", Account{UID: 1000, GID: 1000, Groups: []int{999, 63}, Home: "/home/node"}, ""},
		{"4242", Account{UID: 4242, GID: 0, Groups: []int{}, Home: "/"}, ""},
		{"4242:77", Account{UID: 4242, GID: 77, Groups: []int{}, Home: "/"}, ""},
		{"app:docker", Account{UID: 1001, GID: 999, Groups: []int{}, Home: "/srv/app"}, ""},
		{"ghost", Account{}, "user ghost"},
		{"node:ghosts", Account{}, "group ghosts"},
	}
	for _, c := range cases {
		got, err := Resolve(c.spec, []byte(passwd), []byte(group))
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: error %v, want %q", c.spec, err, c.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %+v %v, want %+v", c.spec, got, err, c.want)
		}
	}
}

func TestArgsRoundTrip(t *testing.T) {
	o := Options{User: "node:node", KeepHome: true, DropCaps: []string{"CHOWN", "SETPCAP"}, Argv: []string{"npm", "run", "--", "dev"}}
	got, err := ParseArgs(Args(o))
	if err != nil || !reflect.DeepEqual(got, o) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := ParseArgs([]string{"--user=x", "--"}); err == nil {
		t.Fatal("accepted no command")
	}
}

func TestReadRefusesIncompleteInput(t *testing.T) {
	for name, input := range map[string]string{
		"empty":     "",
		"truncated": `{"format":1,"env":["A=1"`,
		"format":    `{"format":2}`,
		"env":       `{"format":1,"env":["=x"]}`,
		"relative":  `{"format":1,"files":[{"target":"run/secrets/a","mode":256}]}`,
		"twice":     `{"format":1,"files":[{"target":"/run/a","mode":256},{"target":"/run/a","mode":256}]}`,
		"mode":      `{"format":1,"files":[{"target":"/run/a","mode":4096}]}`,
	} {
		if _, err := Read(strings.NewReader(input)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p, err := Read(strings.NewReader(`{"format":1,"env":["A=1"],"files":[{"target":"/run/secrets/db","uid":0,"gid":0,"mode":256,"content":"czNjcmV0"}]}`))
	if err != nil || string(p.Files[0].Content) != "s3cret" || p.Env[0] != "A=1" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestEnvironLaysValuesOverTheContainer(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/root", "MODE=compose"}
	got := Environ(base, []string{"MODE=profile", "TOKEN=t"}, "/home/node", false)
	want := []string{"PATH=/bin", "HOME=/home/node", "MODE=profile", "TOKEN=t"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if got := Environ(base, nil, "/home/node", true); got[1] != "HOME=/root" {
		t.Fatalf("declared HOME replaced: %v", got)
	}
}
