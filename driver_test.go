package podman

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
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
// needsSession skips a test that runs containers where the account has no user session: rootless podman has no
// cgroups and no freezer there (a CI job is such a host).
func needsSession(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "bus")); os.Getenv("XDG_RUNTIME_DIR") == "" || err != nil {
		t.Skipf("no user session (XDG_RUNTIME_DIR %q has no bus): rootless podman cannot run containers here", os.Getenv("XDG_RUNTIME_DIR"))
	}
}

func liveDriver(t *testing.T) *driver {
	t.Helper()
	needsSession(t)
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
	d.hostPath = places(t, nil)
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
	if _, err := d.venue(context.Background(), spec.NodeInput{Identity: "app"}); code(err) != "not_found" {
		t.Errorf("venue of what is not realized: %v", err)
	}
	if err := d.log(context.Background(), spec.LogInput{Identity: "app"}, nil); code(err) != "not_found" {
		t.Errorf("log of what is not realized: %v", err)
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
	if _, err := d.venue(context.Background(), spec.NodeInput{Identity: "other"}); code(err) != "unavailable" {
		t.Errorf("venue of a stranger's container: %v", err)
	}
	if err := d.log(context.Background(), spec.LogInput{Identity: "other"}, nil); code(err) != "unavailable" {
		t.Errorf("log of a stranger's container: %v", err)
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
	refuse := func(spec.StreamWire) error { return errors.New("the caller takes no more") }
	if err := d.log(context.Background(), spec.LogInput{Identity: "talk"}, refuse); code(err) != "unavailable" {
		t.Errorf("a log its caller refuses: %v", err)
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

// places answers host paths as core does for this account, with moved roots in place of the account's.
func places(t *testing.T, moved map[spec.HostPath]string) func(context.Context, spec.HostPath) (spec.Directory, error) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	run := os.Getenv("XDG_RUNTIME_DIR")
	at := map[spec.HostPath]string{"~/": u.HomeDir, "$XDG_RUNTIME_DIR": run, "$XDG_RUNTIME_DIR/bus": run + "/bus",
		"$XDG_DATA_HOME": filepath.Join(u.HomeDir, ".local/share"), "$XDG_CONFIG_HOME": filepath.Join(u.HomeDir, ".config")}
	for path, place := range moved {
		at[path] = place
	}
	return func(_ context.Context, path spec.HostPath) (spec.Directory, error) {
		place, ok := at[path]
		if !ok {
			return "", callerror.Errorf("unavailable", "%s has no root on this host", path)
		}
		return spec.Directory(place), nil
	}
}

// A moved data root moves podman's store with it (D-PROTO-24).
func TestAMovedDataRootMovesTheStore(t *testing.T) {
	needsSession(t)
	d := newDriver()
	if _, err := os.Stat(d.tool); err != nil {
		t.Skipf("no podman at %s: %v", d.tool, err)
	}
	dir, err := os.MkdirTemp("/var/tmp", "podman-driver-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("podman", "unshare", "rm", "-rf", dir).CombinedOutput(); err != nil {
			t.Errorf("removing %s: %v: %s", dir, err, out)
		}
	})
	d.hostPath = places(t, map[spec.HostPath]string{"$XDG_DATA_HOME": filepath.Join(dir, "data")})
	d.global = []string{"--runroot", filepath.Join(dir, "run"), "--log-level", "error"}
	root, err := d.run(context.Background(), "info", "--format", "{{.Store.GraphRoot}}")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "data", "containers", "storage"); root != want {
		t.Errorf("the store is %s, want %s", root, want)
	}
}

// A host path core cannot resolve fails the call as core says.
func TestAHostPathCoreCannotResolveFailsTheCall(t *testing.T) {
	d := newDriver()
	d.hostPath = func(_ context.Context, path spec.HostPath) (spec.Directory, error) {
		return "", callerror.Errorf("unavailable", "%s has no root on this host", path)
	}
	if _, err := d.status(context.Background(), spec.NodeInput{Identity: "app"}); code(err) != "unavailable" {
		t.Errorf("got %v", err)
	}
}

// getClient is core's side of the `host_path` store alone.
type getClient struct {
	pb.CharlyClient
}

func (getClient) Get(_ context.Context, in *pb.GetInput, _ ...grpc.CallOption) (*pb.GetOutput, error) {
	var key spec.StoreKeyWire
	if err := json.Unmarshal(in.GetGet(), &key); err != nil {
		return nil, err
	}
	out, err := json.Marshal(spec.StoreValueWire{HostPath: spec.Directory("/at/" + string(key.HostPath))})
	return &pb.GetOutput{Get: out}, err
}

// The driver asks the `host_path` store under the call it serves.
func TestTheDriverAsksCoreForHostPaths(t *testing.T) {
	ctx := sdk.ContextWithExecutor(context.Background(), sdk.NewInProcExecutor(getClient{}, "test"))
	ctx = sdk.ContextWithCallHeader(ctx, []byte(`{"call_id":"c-1","key":"driver:podman","deadline":"1m","grace":"1s"}`))
	env, err := newDriver().environment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"XDG_DATA_HOME=/at/$XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS=unix:path=/at/$XDG_RUNTIME_DIR/bus"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %v", want, env)
		}
	}
}

// A cancelled or expired call answers so (D-PROTO-8).
func TestACancelledFollowIsCancelled(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "app", "sh", "-c", "echo out; sleep 300")
	if err := to(t, d, "app", "running"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := d.log(ctx, spec.LogInput{Identity: "app", Follow: true}, func(spec.StreamWire) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled follow answered %v", err)
	}
}

// The venue serves what the driver row gives (D-DRV-3), and nothing else.
func TestTheRowIsTheDriverTables(t *testing.T) {
	if row.Subsystem != "pod" || newDriver().tool != "/usr/bin/"+string(row.Tool) {
		t.Errorf("row %+v, tool %s", row, newDriver().tool)
	}
	if got := accesses(); len(got) != len(row.Access) || len(got) == 0 {
		t.Errorf("accesses %v of row %v", got, row.Access)
	}
}

// Every state podman names has its state of the deployment, and one it does not know is `failed`.
func TestEveryContainerStateHasADeploymentState(t *testing.T) {
	for status, want := range map[string]string{
		"running": "running", "stopping": "running", "paused": "paused", "created": "stopped",
		"configured": "stopped", "exited": "stopped", "stopped": "stopped", "removing": "failed",
	} {
		c := &container{}
		c.State.Status = status
		out := stateOf(c)
		if string(out.State) != want {
			t.Errorf("%s: %s, want %s", status, out.State, want)
		}
		if want == "failed" && out.Message != "podman says removing" {
			t.Errorf("an unknown state says %q", out.Message)
		}
	}
}

// A target that is no state fails before anything runs.
func TestAnUnknownTargetIsInvalid(t *testing.T) {
	d := &driver{tool: "/nonexistent"}
	if err := d.transition(context.Background(), spec.TransitionInput{Identity: "app", To: "sideways"}); code(err) != "invalid" {
		t.Errorf("got %v", err)
	}
}

// A stop timeout that is no duration fails, and stops nothing.
func TestAMalformedStopTimeoutIsInternal(t *testing.T) {
	d := &driver{tool: "/nonexistent"}
	c := &container{}
	c.State.Status = "running"
	c.Config.Labels = map[string]string{labelStopTimeout: "soon"}
	if err := d.end(context.Background(), "app", c); code(err) != "internal" {
		t.Errorf("got %v", err)
	}
}

// `inspect` answers the one container of the deployment, or the call fails.
func TestOnlyTheOneContainerOfTheDeploymentIsRead(t *testing.T) {
	own := `{"Config":{"Labels":{"charly.deployment":"app"}}}`
	if c, err := ownContainer("app", "["+own+"]"); err != nil || c == nil {
		t.Errorf("its own container: %v", err)
	}
	for _, said := range []string{"no json", "[]", "[" + own + "," + own + "]", "[{}]"} {
		if _, err := ownContainer("app", said); code(err) != "unavailable" {
			t.Errorf("%s: %v", said, err)
		}
	}
}

// A stop waits the recorded time, 90 seconds where none is, and podman takes whole seconds (D-DEP-12).
func TestAStopWaitsItsTimeoutInWholeSeconds(t *testing.T) {
	for said, want := range map[string]string{"": "90", "1s": "1", "1500ms": "2", "2m": "120"} {
		if _, seconds, err := stopWait("charly-app", map[string]string{labelStopTimeout: said}); err != nil || seconds != want {
			t.Errorf("%q: %s, %v, want %s", said, seconds, err, want)
		}
	}
}

// A podman that cannot be run is not the same as no container.
func TestAPodmanThatCannotBeRunIsUnavailable(t *testing.T) {
	d := &driver{tool: "/nonexistent", hostPath: places(t, nil)}
	if out, err := d.status(context.Background(), spec.NodeInput{Identity: "app"}); code(err) != "unavailable" {
		t.Errorf("status %+v, %v", out, err)
	}
}

// downClient is a core whose store answers no call.
type downClient struct {
	pb.CharlyClient
}

func (downClient) Get(context.Context, *pb.GetInput, ...grpc.CallOption) (*pb.GetOutput, error) {
	return nil, errors.New("core is gone")
}

// The driver fails where it cannot reach core: with no call to serve, and where core answers no path.
func TestADriverThatCannotReachCoreFails(t *testing.T) {
	d := newDriver()
	if err := d.report(context.Background(), spec.Event{}); err == nil {
		t.Error("a report with no call to serve")
	}
	if _, err := d.hostPath(context.Background(), "~/"); err == nil {
		t.Error("a host path with no call to serve")
	}
	ctx := sdk.ContextWithExecutor(context.Background(), sdk.NewInProcExecutor(downClient{}, "test"))
	ctx = sdk.ContextWithCallHeader(ctx, []byte(`{"call_id":"c-1","key":"driver:podman","deadline":"1m","grace":"1s"}`))
	if place, err := d.hostPath(ctx, "~/"); err == nil {
		t.Errorf("a core that answers no path gave %q", place)
	}
}

// A container whose stop time is no duration is not removed.
func TestAMalformedStopTimeoutKeepsTheContainer(t *testing.T) {
	d := liveDriver(t)
	name := containerName("soon")
	if _, err := d.run(context.Background(), "create", "--name", name, "--label", labelDeployment+"=soon",
		"--label", labelStopTimeout+"=soon", image, "sleep", "300"); err != nil {
		t.Fatal(err)
	}
	if err := to(t, d, "soon", "running"); err != nil {
		t.Fatal(err)
	}
	if err := to(t, d, "soon", "absent"); code(err) != "internal" {
		t.Errorf("absent: %v", err)
	}
	if s := state(t, d, "soon"); s != "running" {
		t.Errorf("after it: %s", s)
	}
}
