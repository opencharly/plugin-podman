package podman

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

const image = "docker.io/library/busybox:1.37"

// liveDriver is a driver on the real podman, in a store of its own, so a test touches nothing of the
// account's containers. It skips where the host has no usable podman (C9).
func liveDriver(t *testing.T) *driver {
	t.Helper()
	d := newDriver()
	if _, err := os.Stat(d.tool); err != nil {
		t.Skipf("no podman at %s: %v", d.tool, err)
	}
	dir, err := os.MkdirTemp("/var/tmp", "podman-driver-")
	if err != nil {
		t.Fatal(err)
	}
	d.global = []string{"--root", filepath.Join(dir, "root"), "--runroot", filepath.Join(dir, "run"), "--log-level", "error"}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, args := range [][]string{{"container", "rm", "--all", "--force"}, {"image", "rm", "--all", "--force"}} {
			if _, err := d.run(ctx, args...); err != nil {
				t.Errorf("cleaning the store: %v", err)
			}
		}
		if out, err := exec.Command("podman", "unshare", "rm", "-rf", dir).CombinedOutput(); err != nil {
			t.Errorf("removing %s: %v: %s", dir, err, out)
		}
	})
	if _, err := d.run(context.Background(), "pull", "--quiet", image); err != nil {
		t.Skipf("podman cannot pull %s: %v", image, err)
	}
	return d
}

// create makes the container of a deployment as realize will: its name and its labels.
func create(t *testing.T, d *driver, identity string, command ...string) {
	t.Helper()
	args := append([]string{"create", "--name", containerName(spec.Ref(identity)),
		"--label", labelDeployment + "=" + identity, "--label", labelRevision + "=sha256:" + strings.Repeat("1", 64), image}, command...)
	if _, err := d.run(context.Background(), args...); err != nil {
		t.Fatal(err)
	}
}

func state(t *testing.T, d *driver, identity string) string {
	t.Helper()
	out, err := d.status(context.Background(), spec.NodeInput{Identity: spec.Ref(identity)})
	if err != nil {
		t.Fatal(err)
	}
	return out.State
}

func to(t *testing.T, d *driver, identity, target string) error {
	t.Helper()
	return d.transition(context.Background(), spec.TransitionInput{Identity: spec.Ref(identity), To: target})
}

func code(err error) string {
	var e *callerror.Error
	if errors.As(err, &e) {
		return e.Said.Code
	}
	return ""
}

func TestADeploymentMovesBetweenItsStates(t *testing.T) {
	d := liveDriver(t)
	if s := state(t, d, "app"); s != "absent" {
		t.Fatalf("before the container: %s", s)
	}
	for _, target := range []string{"running", "stopped"} {
		if err := to(t, d, "app", target); code(err) != "not_found" {
			t.Errorf("%s of what is not realized: %v", target, err)
		}
	}
	create(t, d, "app", "sleep", "300")
	if s := state(t, d, "app"); s != "stopped" {
		t.Fatalf("created: %s", s)
	}
	for range 2 { // a target that is reached already is reached
		if err := to(t, d, "app", "running"); err != nil {
			t.Fatal(err)
		}
		if s := state(t, d, "app"); s != "running" {
			t.Fatalf("after running: %s", s)
		}
	}
	got, err := d.venue(context.Background(), spec.NodeInput{Identity: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if name := got["container"].(map[string]any)["name"]; name != "charly-app" {
		t.Errorf("venue names %v", name)
	}
	for range 2 {
		if err := to(t, d, "app", "stopped"); err != nil {
			t.Fatal(err)
		}
		if s := state(t, d, "app"); s != "stopped" {
			t.Fatalf("after stopped: %s", s)
		}
	}
	for range 2 {
		if err := to(t, d, "app", "absent"); err != nil {
			t.Fatal(err)
		}
		if s := state(t, d, "app"); s != "absent" {
			t.Fatalf("after absent: %s", s)
		}
	}
}

func TestAContainerThatIsNotCharlysIsNeverTouched(t *testing.T) {
	d := liveDriver(t)
	name := containerName("other")
	if _, err := d.run(context.Background(), "create", "--name", name, image, "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.status(context.Background(), spec.NodeInput{Identity: "other"}); code(err) != "unavailable" {
		t.Errorf("status of a stranger's container: %v", err)
	}
	if err := to(t, d, "other", "absent"); code(err) != "unavailable" {
		t.Errorf("absent of a stranger's container: %v", err)
	}
	if _, err := d.run(context.Background(), "container", "exists", name); err != nil {
		t.Errorf("the stranger's container is gone: %v", err)
	}
}

func TestLogKeepsStdoutAndStderrApart(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "talk", "sh", "-c", "echo out; echo err >&2")
	if err := to(t, d, "talk", "running"); err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	arm := func(w spec.StreamWire) error {
		said[w.Chunk.Stream] += string(w.Chunk.Data)
		return nil
	}
	if err := d.log(context.Background(), spec.LogInput{Identity: "talk", Follow: true}, arm); err != nil {
		t.Fatal(err)
	}
	if said["stdout"] != "out\n" || said["stderr"] != "err\n" {
		t.Errorf("log said %q", said)
	}
}

func TestAnExitedContainerSaysItsCode(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "boom", "sh", "-c", "exit 7")
	if err := to(t, d, "boom", "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(context.Background(), "wait", containerName("boom")); err != nil {
		t.Fatal(err)
	}
	out, err := d.status(context.Background(), spec.NodeInput{Identity: "boom"})
	if err != nil || out.State != "stopped" || out.Message != "exited with code 7" {
		t.Errorf("status %+v, %v", out, err)
	}
}

func TestAPausedContainerRunsAndStopsAgain(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "held", "sleep", "300")
	for _, target := range []string{"running", "stopped"} {
		if err := to(t, d, "held", "running"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.run(context.Background(), "pause", containerName("held")); err != nil {
			t.Fatal(err)
		}
		if s := state(t, d, "held"); s != "paused" {
			t.Fatalf("paused: %s", s)
		}
		if err := to(t, d, "held", target); err != nil {
			t.Fatalf("%s of a paused one: %v", target, err)
		}
		if s := state(t, d, "held"); s != target {
			t.Fatalf("after %s: %s", target, s)
		}
	}
}
