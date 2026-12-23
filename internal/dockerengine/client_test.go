package dockerengine

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestImage is a small multi-platform image pinned by its index digest.
const TestImage = "busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

const socket = "/var/run/docker.sock"

// RequireEngine skips without a local engine and pulls the test image for
// this platform.
func requireEngine(t *testing.T) *Client {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the Engine integration runs on Linux")
	}
	if _, err := os.Stat(socket); err != nil {
		t.Skip("no Docker engine socket")
	}
	if out, err := exec.Command("docker", "pull", "--quiet", "--platform", "linux/"+runtime.GOARCH, TestImage).CombinedOutput(); err != nil {
		t.Fatalf("pull %s: %v %s", TestImage, err, out)
	}
	return New(socket)
}

func owned(t *testing.T) (string, map[string]string) {
	t.Helper()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "dvt-engine-test-" + hex.EncodeToString(b)
	return name, map[string]string{"io.github.jinyongp.devtools.test": name}
}

func tarOf(t *testing.T, files map[string]string) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for name, body := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Uid: 1000, Gid: 1000, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = writer.Write([]byte(body))
	}
	_ = writer.Close()
	return &buffer
}

func TestEngineLifecycle(t *testing.T) {
	client := requireEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name, labels := owned(t)
	t.Cleanup(func() {
		ctx := context.Background()
		if list, err := client.ListContainers(ctx, labels); err == nil {
			for _, c := range list {
				_ = client.RemoveContainer(ctx, c.ID)
			}
		}
		if list, err := client.ListVolumes(ctx, labels); err == nil {
			for _, v := range list {
				_ = client.RemoveVolume(ctx, v.Name)
			}
		}
	})

	image, err := client.InspectImage(ctx, TestImage)
	if err != nil || !strings.HasPrefix(image.ID, "sha256:") || image.Platform() != "linux/"+runtime.GOARCH && !strings.HasPrefix(image.Platform(), "linux/"+runtime.GOARCH+"/") {
		t.Fatalf("image %+v %v", image, err)
	}
	if _, err := client.InspectImage(ctx, "dvt-no-such-image:never"); !IsNotFound(err) {
		t.Fatalf("missing image: %v", err)
	}
	volume, err := client.CreateVolume(ctx, name, labels)
	if err != nil || volume.Labels["io.github.jinyongp.devtools.test"] != name {
		t.Fatalf("volume %+v %v", volume, err)
	}
	config := ContainerConfig{
		Image:      image.ID,
		Cmd:        []string{"sh", "-c", "cat /app/a.txt; echo err >&2; exit 3"},
		Labels:     labels,
		HostConfig: HostConfig{Mounts: []Mount{{Type: "volume", Source: name, Target: "/app"}, {Type: "tmpfs", Target: "/scratch"}}},
	}
	id, err := client.CreateContainer(ctx, name, config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateContainer(ctx, name, config); !IsConflict(err) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := client.CopyTo(ctx, id, "/app", tarOf(t, map[string]string{"a.txt": "from archive\n"}), false); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"/bin/rm": true, "/no/such": false} {
		if got, err := client.PathExists(ctx, id, path); err != nil || got != want {
			t.Fatalf("%s exists %v %v", path, got, err)
		}
	}
	before, err := client.InspectContainer(ctx, id)
	if err != nil || !before.Started().IsZero() || before.State.Status != "created" {
		t.Fatalf("created %+v %v", before.State, err)
	}
	if err := client.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	code, err := client.WaitContainer(ctx, id)
	if err != nil || code != 3 {
		t.Fatalf("wait %d %v", code, err)
	}
	var stdout, stderr bytes.Buffer
	if err := client.Logs(ctx, id, 0, &stdout, &stderr); err != nil || stdout.String() != "from archive\n" || stderr.String() != "err\n" {
		t.Fatalf("logs %q %q %v", stdout.String(), stderr.String(), err)
	}
	after, err := client.InspectContainer(ctx, id)
	if err != nil || after.Started().IsZero() || after.State.ExitCode != 3 || after.Config.Labels["io.github.jinyongp.devtools.test"] != name {
		t.Fatalf("after %+v %v", after.State, err)
	}
	list, err := client.ListContainers(ctx, labels)
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Fatalf("list %+v %v", list, err)
	}
	if err := client.RemoveContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := client.InspectContainer(ctx, id); !IsNotFound(err) {
		t.Fatalf("removed container: %v", err)
	}
	// The named volume outlives its container and keeps the copied file.
	if volumes, err := client.ListVolumes(ctx, labels); err != nil || len(volumes) != 1 {
		t.Fatalf("volumes %+v %v", volumes, err)
	}
	if err := client.RemoveVolume(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := client.InspectNetwork(ctx, "bridge"); err != nil {
		t.Fatal(err)
	}
}

func TestDemultiplex(t *testing.T) {
	frame := func(stream byte, body string) []byte {
		header := []byte{stream, 0, 0, 0, 0, 0, 0, byte(len(body))}
		return append(header, body...)
	}
	input := append(append(frame(1, "out\n"), frame(2, "err\n")...), frame(1, "more")...)
	var stdout, stderr bytes.Buffer
	if err := Demultiplex(bytes.NewReader(input), &stdout, &stderr); err != nil || stdout.String() != "out\nmore" || stderr.String() != "err\n" {
		t.Fatalf("%q %q %v", stdout.String(), stderr.String(), err)
	}
	if err := Demultiplex(bytes.NewReader(input[:5]), &stdout, &stderr); err == nil {
		t.Fatal("truncated header accepted")
	}
}
