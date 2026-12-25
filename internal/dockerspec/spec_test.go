package dockerspec

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func validSpec() Spec {
	return Spec{
		Project: "shop", Service: "api", Command: "api", Kind: KindService,
		Image:   Image{Ref: "busybox:1.37"},
		Volumes: []Volume{{Type: "volume", Name: "data", Target: "/data"}},
		Secrets: []Secret{{Name: "token", Vault: "API_TOKEN", Target: "/run/secrets/token", Mode: 0o400}},
		Sync:    []Sync{{Path: "app", Target: "/app", Action: "sync"}},
		Labels:  ComposeLabels("shop", "api", "abc"),
	}
}

func TestValidateRejectsUnsafeSpecs(t *testing.T) {
	if r := validSpec().Validate(nil); len(r) != 0 {
		t.Fatal(r)
	}
	// What the message for a mount in a watched folder asks for.
	ignoring := validSpec()
	ignoring.Volumes = append(ignoring.Volumes, Volume{Type: "bind", Path: "uploads", Target: "/app/uploads"})
	ignoring.Sync[0].Ignore = []string{"uploads/"}
	if r := ignoring.Validate(nil); len(r) != 0 {
		t.Fatal(r)
	}
	cases := map[string]struct {
		change func(*Spec)
		want   string
	}{
		"reserved volume":      {func(s *Spec) { s.Volumes[0].Name = "state" }, `volumes[0] reuses volume "state"`},
		"mount type":           {func(s *Spec) { s.Volumes[0].Type = "npipe" }, `type "npipe" is not supported`},
		"bind outside":         {func(s *Spec) { s.Volumes[0] = Volume{Type: "bind", Path: "../x", Target: "/x"} }, `path must stay inside the project directory`},
		"Windows separators":   {func(s *Spec) { s.Volumes[0] = Volume{Type: "bind", Path: `data\..\..\secret`, Target: "/x"} }, `path "data\\..\\..\\secret" means something else on some hosts`},
		"Windows trailing dot": {func(s *Spec) { s.Volumes[0] = Volume{Type: "bind", Path: ".git./hooks", Target: "/x"} }, `path ".git./hooks" means something else on some hosts`},
		"watched mount": {func(s *Spec) {
			s.Volumes = append(s.Volumes, Volume{Type: "bind", Path: "src", Target: "/app"})
		}, "target /app is in the mount of ./src at /app"},
		"mount in a watched folder": {func(s *Spec) {
			s.Volumes = append(s.Volumes, Volume{Type: "bind", Path: "uploads", Target: "/app/uploads"})
		}, "copies into the mount of ./uploads at /app/uploads, which already shows changes; add uploads/ to ignore"},
		"duplicate mount": {func(s *Spec) { s.Secrets[0].Target = "/data/" }, "mounts /data twice"},
		"relative target": {func(s *Spec) { s.Volumes[0].Target = "data" }, "absolute container path"},
		"escaping sync":   {func(s *Spec) { s.Sync[0].Path = "../secrets" }, "inside the project directory"},
		"absolute sync":   {func(s *Spec) { s.Sync[0].Path = "/etc" }, "inside the project directory"},
		"rebuild":         {func(s *Spec) { s.Sync[0].Action = "rebuild" }, `action "rebuild" is not supported`},
		"exec missing":    {func(s *Spec) { s.Sync[0].Action = "sync+exec" }, "exec.command is required"},
		"extra label":     {func(s *Spec) { s.Labels["com.docker.compose.oneoff"] = "True" }, "must be \"False\""},
		"missing label":   {func(s *Spec) { delete(s.Labels, LabelContainerNumber) }, "exactly the five Compose labels"},
		"unknown kind":    {func(s *Spec) { s.Kind = "daemon" }, "must be service or job"},
		"no image":        {func(s *Spec) { s.Image.Ref = "" }, "image is missing"},
		"secret mode":     {func(s *Spec) { s.Secrets[0].Mode = 0o1777 }, "is not a file permission"},
		"self dependency": {func(s *Spec) { s.DependsOn = []Dependency{{Service: "api", Condition: "service_started"}} }, "must name another Compose service"},
		"bad condition":   {func(s *Spec) { s.DependsOn = []Dependency{{Service: "db", Condition: "service_ready"}} }, `condition "service_ready" is not supported`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spec := validSpec()
			tc.change(&spec)
			var lines []string
			for _, r := range spec.Validate(map[string]bool{"state": true}) {
				lines = append(lines, r.Error())
			}
			if !strings.Contains(strings.Join(lines, "\n"), tc.want) {
				t.Fatalf("want %q in %q", tc.want, lines)
			}
		})
	}
}

func TestLauncherBorrowsOnlyWhatTheServiceGaveUp(t *testing.T) {
	for _, tc := range []struct {
		drop, add []string
		want      string
	}{
		{nil, nil, ""},
		{[]string{"NET_RAW"}, nil, ""},
		{[]string{"cap_chown"}, nil, "CHOWN"},
		{[]string{"ALL"}, nil, "CHOWN DAC_OVERRIDE KILL SETGID SETUID SETPCAP"},
		{[]string{"all"}, []string{"CAP_SETUID", "setgid"}, "CHOWN DAC_OVERRIDE KILL SETPCAP"},
	} {
		if got := strings.Join((Runtime{CapDrop: tc.drop, CapAdd: tc.add}).Borrowed(), " "); got != tc.want {
			t.Errorf("drop %v add %v: borrowed %q, want %q", tc.drop, tc.add, got, tc.want)
		}
	}
}

func TestVolumeNameIsOutsideComposeNamespace(t *testing.T) {
	request := "0b6d6f0e-5d0a-4b1f-9c43-2d1f8f8a9e10"
	name, err := VolumeName("shop", "data", request)
	if err != nil {
		t.Fatal(err)
	}
	if name != "dvt-shop-data-0b6d6f0e5d0a4b1f9c432d1f8f8a9e10" || strings.HasPrefix(name, "shop_") {
		t.Fatal(name)
	}
	if other, _ := VolumeName("shop", "data", "1b6d6f0e-5d0a-4b1f-9c43-2d1f8f8a9e10"); other == name {
		t.Fatal("a new request must not reuse an existing volume name")
	}
	if _, err := VolumeName("shop", "data", "not-a-uuid"); err == nil {
		t.Fatal("accepted a non-UUID request")
	}
	labels := VolumeLabels("engine-1", "shop", "data", request)
	if _, ok := labels[LabelProject]; ok {
		t.Fatal("Devtools volumes must not carry the Compose project label")
	}
}

type fakeImages struct {
	info     ImageInfo
	commands map[string]bool
	err      error
}

func (f fakeImages) Resolve(context.Context, string) (ImageInfo, error) { return f.info, f.err }
func (f fakeImages) HasCommand(_ context.Context, _ string, name string) (bool, error) {
	return f.commands[name], nil
}

func TestPinFixesImageAndRequiresRmForWatch(t *testing.T) {
	images := fakeImages{info: ImageInfo{ID: "sha256:abc", Platform: "linux/arm64"}, commands: map[string]bool{"rm": true}}
	spec, rejections, err := Pin(context.Background(), validSpec(), images)
	if err != nil || len(rejections) != 0 || spec.Image.ID != "sha256:abc" || spec.Image.Platform != "linux/arm64" {
		t.Fatalf("%+v %v %v", spec.Image, rejections, err)
	}
	images.commands = nil
	if _, rejections, err := Pin(context.Background(), validSpec(), images); err != nil || len(rejections) != 1 || !strings.Contains(rejections[0].Error(), "needs rm in image busybox:1.37") {
		t.Fatalf("%v %v", rejections, err)
	}
	noWatch := validSpec()
	noWatch.Sync = nil
	if _, rejections, err := Pin(context.Background(), noWatch, images); err != nil || len(rejections) != 0 {
		t.Fatalf("rm is required only with develop.watch: %v %v", rejections, err)
	}
	missing := errors.New("no such image")
	if _, _, err := Pin(context.Background(), validSpec(), fakeImages{err: missing}); !errors.Is(err, missing) {
		t.Fatal(err)
	}
}
