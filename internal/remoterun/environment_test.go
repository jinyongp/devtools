package remoterun

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

func TestExistingPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("paths of Windows are not read yet")
	}
	root := testfs.TempDir(t)
	for _, name := range []string{"bin", "Application Support/x", "a,b", "한글"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for value, want := range map[string]string{
		"":                                       "",
		"/":                                      "",
		"R/bin":                                  "R/bin",
		"R/bin/":                                 "R/bin",
		"R/missing":                              "",
		"R/missing:R/bin:/nowhere/at/all":        "R/bin",
		"--require R/bin --other":                "R/bin",
		"--require=R/bin,R/a,b":                  "R/bin|R/a,b",
		"R/Application Support/x":                "R/Application Support/x",
		"x R/Application Support/x R/bin":        "R/Application Support/x|R/bin",
		`-I"R/bin" -L'R/한글'`:                     "R/bin|R/한글",
		"R/bin R/bin":                            "R/bin",
		"https://example.com/usr/bin":            "",
		"unix:R/bin":                             "R/bin",
		"file://R/bin":                           "R/bin",
		"relativeR/bin":                          "",
		"R/Application":                          "",
		"R/bin;R/Application Support\nR/missing": "R/bin|R/Application Support",
	} {
		got := strings.ReplaceAll(strings.Join(existingPaths(strings.ReplaceAll(value, "R", root)), "|"), root, "R")
		if got != want {
			t.Errorf("%q: found %q, want %q", value, got, want)
		}
	}
}

func TestVariables(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("paths of Windows are not read yet")
	}
	here, project := testfs.TempDir(t), filepath.Join(testfs.TempDir(t), "app")
	if err := os.MkdirAll(filepath.Join(project, "node_modules"), 0700); err != nil {
		t.Fatal(err)
	}
	environment := []string{
		"HOME=/home/me", "PATH=/usr/bin", "SSH_AUTH_SOCK=/x", "DEVTOOLS_ISOLATED_ROOT=/y", "DEVTOOLS_TASK_CONTEXT=secret", "DEVTOOLS_FORMAT=json",
		"NODE_ENV=production", "EMPTY=", "LINES=a\nb=c", "JAVA_HOME=" + here, "BOTH=/usr",
		"OPTIONS=--require " + project + "/later.js", "MODULES=" + project + "/node_modules:" + project + "2", "MIXED=" + project + ":" + here,
		"TOP=" + project, "GONE=/nowhere/at/all",
	}
	sent := Variables(environment, []string{project})
	// The other side has /usr, but not the directory from here.
	if err := os.Remove(here); err != nil {
		t.Fatal(err)
	}
	got, left := received(sent, []string{project}, "/remote/app")
	want := []string{
		"DEVTOOLS_FORMAT=json", "NODE_ENV=production", "EMPTY=", "LINES=a\nb=c", "BOTH=/usr", "OPTIONS=--require /remote/app/later.js",
		"MODULES=/remote/app/node_modules:" + project + "2", "TOP=/remote/app", "GONE=/nowhere/at/all",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if !slices.Equal(left, []string{"JAVA_HOME", "MIXED"}) {
		t.Errorf("left out %q", left)
	}
}

func TestMoved(t *testing.T) {
	for value, want := range map[string]string{
		"/p/app": "/r", "/p/app/": "/r/", "/p/app/x:/p/app/y": "/r/x:/r/y", "/p/app2": "/p/app2", "/p/app-x/y": "/p/app-x/y",
		"/other/p/app": "/other/p/app", "a=/p/app b": "a=/r b", "file:///p/app/x": "file:///r/x", "/p/app.": "/p/app.", "nothing": "nothing",
	} {
		if got := moved(value, []string{"/p/app"}, "/r"); got != want {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
}
