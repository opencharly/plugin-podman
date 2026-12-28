package podman

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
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
	d.report = func(context.Context, spec.Event) error { return nil }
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
// The container waits one second before a stop forces it, unless the test says another time.
func create(t *testing.T, d *driver, identity string, command ...string) {
	t.Helper()
	args := append([]string{"create", "--name", containerName(spec.Ref(identity)),
		"--label", labelDeployment + "=" + identity, "--label", labelRevision + "=sha256:" + strings.Repeat("1", 64),
		"--label", labelStopTimeout + "=1s", image}, command...)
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

// A process that ends when it is asked to is not forced; one that ignores the signal is forced after its stop
// timeout, and the driver says so (D-DEP-12).
func TestAStopForcesOnlyWhatDoesNotEndAndSaysSo(t *testing.T) {
	d := liveDriver(t)
	var said []spec.Event
	d.report = func(_ context.Context, event spec.Event) error {
		said = append(said, event)
		return nil
	}
	create(t, d, "polite", "sh", "-c", "trap 'exit 0' TERM; while true; do sleep 0.1; done")
	create(t, d, "deaf", "sh", "-c", "trap '' TERM; while true; do sleep 0.1; done")
	for _, identity := range []string{"polite", "deaf"} {
		if err := to(t, d, identity, "running"); err != nil {
			t.Fatal(err)
		}
	}
	if err := to(t, d, "polite", "stopped"); err != nil || len(said) != 0 {
		t.Fatalf("a polite stop: %v, said %v", err, said)
	}
	if err := to(t, d, "deaf", "absent"); err != nil {
		t.Fatal(err)
	}
	if len(said) != 1 || said[0].Identity != "deaf" || !strings.Contains(string(said[0].Message), "ended by force") {
		t.Fatalf("a forced stop said %v", said)
	}
	if s := state(t, d, "deaf"); s != "absent" {
		t.Fatalf("after absent: %s", s)
	}
}

// reportClient is core's side of the `report` row alone.
type reportClient struct {
	pb.CharlyClient
	sent *spec.Event
}

func (c reportClient) Report(_ context.Context, in *pb.ReportInput, _ ...grpc.CallOption) (*pb.ReportOutput, error) {
	return &pb.ReportOutput{}, json.Unmarshal(in.GetReport(), c.sent)
}

// The driver's own report goes to the `report` row under the call it serves.
func TestTheDriverReportsToCore(t *testing.T) {
	var sent spec.Event
	ctx := sdk.ContextWithExecutor(context.Background(), sdk.NewInProcExecutor(reportClient{sent: &sent}, "test"))
	ctx = sdk.ContextWithCallHeader(ctx, []byte(`{"call_id":"c-1","key":"driver:podman","deadline":"1m","grace":"1s"}`))
	if err := newDriver().report(ctx, spec.Event{Identity: "app", Activity: "stop", Message: "forced"}); err != nil {
		t.Fatal(err)
	}
	if sent.Call_id != "c-1" || sent.Identity != "app" || sent.Message != "forced" {
		t.Errorf("sent %+v", sent)
	}
}
