package podman

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
)

const image = "public.ecr.aws/docker/library/busybox:1.37"

// pulled is the image of the tests, fetched once a run and loaded into the store of each test.
var pulled struct {
	sync.Once
	dir string
	err error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if err := os.RemoveAll(pulled.dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

// records stands in for the `state` store of core.
func records(d *driver) {
	var held sync.Map
	d.read = func(_ context.Context, identity spec.Ref) (params.Record, error) {
		said, ok := held.Load(identity)
		if !ok {
			return params.Record{}, callerror.Errorf("not_found", "no record of %s", identity)
		}
		return said.(params.Record), nil
	}
	d.write = func(_ context.Context, identity spec.Ref, record params.Record) error {
		held.Store(identity, record)
		return nil
	}
}

// record writes what the driver holds of a deployment a test made by hand.
func record(t *testing.T, d *driver, identity string, said params.Record) {
	t.Helper()
	if err := d.write(context.Background(), spec.Ref(identity), said); err != nil {
		t.Fatal(err)
	}
}

// loadImage puts the image in the store of a driver. A registry that answers no pull fails the test: a test that
// cannot run its container has proven nothing.
func loadImage(t *testing.T, d *driver) {
	t.Helper()
	ctx := context.Background()
	pulled.Do(func() {
		if pulled.dir, pulled.err = os.MkdirTemp("/var/tmp", "podman-image-"); pulled.err != nil {
			return
		}
		if _, pulled.err = d.run(ctx, "pull", "--quiet", image); pulled.err == nil {
			_, pulled.err = d.run(ctx, "save", "--quiet", "-o", filepath.Join(pulled.dir, "image.tar"), image)
		}
	})
	if pulled.err != nil {
		t.Fatalf("the image %s: %v", image, pulled.err)
	}
	if _, err := d.run(ctx, "load", "--quiet", "-i", filepath.Join(pulled.dir, "image.tar")); err != nil {
		t.Fatal(err)
	}
}

// needsSession skips a test that runs containers where the account has no user session: rootless podman has no
// cgroups and no freezer there (a CI job is such a host).
func needsSession(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "bus")); os.Getenv("XDG_RUNTIME_DIR") == "" || err != nil {
		t.Skipf("no user session (XDG_RUNTIME_DIR %q has no bus): rootless podman cannot run containers here", os.Getenv("XDG_RUNTIME_DIR"))
	}
}

// liveDriver is a driver on the real podman, in a store of its own, so a test touches nothing of the account's
// containers. It skips where the host has no podman (C9).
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
	records(d)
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
	loadImage(t, d)
	return d
}

// create makes the container of a deployment as realize will: its name and its labels.
// The container waits one second before a stop forces it.
func create(t *testing.T, d *driver, identity string, command ...string) {
	t.Helper()
	args := append([]string{"create", "--name", containerName(spec.Ref(identity)),
		"--label", labelDeployment + "=" + identity, image}, command...)
	record(t, d, identity, params.Record{Revision: spec.Digest("sha256:" + strings.Repeat("1", 64)), Stop_timeout: "1s"})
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
	var said *callerror.Error
	if _, err := d.venue(context.Background(), spec.NodeInput{Identity: "app"}); !errors.As(err, &said) || said.Said.Identity != "app" {
		t.Errorf("the error names no deployment: %v", err)
	}
	for _, call := range []error{
		to(t, d, "app", "running"),
		d.log(context.Background(), spec.LogInput{Identity: "app"}, nil),
	} {
		if !errors.As(call, &said) || said.Said.Identity != "app" {
			t.Errorf("the error names no deployment: %v", call)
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
	want := spec.VenueOutput{"container": map[string]any{"driver": "podman", "name": "app", "namespace": "default"},
		"access": rowAccess()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("venue %v, want %v", got, want)
	}
	out, err := d.status(context.Background(), spec.NodeInput{Identity: "app"})
	if err != nil || out.Revision != spec.Digest("sha256:"+strings.Repeat("1", 64)) ||
		out.Admitted != "" || out.Message != "" {
		t.Errorf("status %+v, %v", out, err)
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
	var said *callerror.Error
	if _, err := d.status(context.Background(), spec.NodeInput{Identity: "other"}); code(err) != "unavailable" ||
		!errors.As(err, &said) || said.Said.Identity != "other" {
		t.Errorf("status of a stranger's container: %v", err)
	}
	if _, err := d.venue(context.Background(), spec.NodeInput{Identity: "other"}); code(err) != "unavailable" {
		t.Errorf("venue of a stranger's container: %v", err)
	}
	if err := d.log(context.Background(), spec.LogInput{Identity: "other"}, nil); code(err) != "unavailable" {
		t.Errorf("log of a stranger's container: %v", err)
	}
	if _, err := from(t, d, "other", "/etc"); code(err) != "unavailable" {
		t.Errorf("copy from a stranger's container: %v", err)
	}
	if err := to(t, d, "other", "absent"); code(err) != "unavailable" {
		t.Errorf("absent of a stranger's container: %v", err)
	}
	if _, err := d.run(context.Background(), "container", "exists", name); err != nil {
		t.Errorf("the stranger's container is gone: %v", err)
	}
}

// decoded is the data of a chunk, which the contract carries as base64 (#StreamChunk).
func decoded(t *testing.T, w spec.StreamWire) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(string(w.Chunk.Data))
	if err != nil {
		t.Errorf("a chunk that is no base64: %q", w.Chunk.Data)
	}
	return string(data)
}

func TestLogKeepsStdoutAndStderrApart(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "talk", "sh", "-c", "echo out; echo err >&2")
	if err := to(t, d, "talk", "running"); err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	arm := func(w spec.StreamWire) error {
		said[w.Chunk.Stream] += decoded(t, w)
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
// timeout, and the driver says so (D-PODMAN-8).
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
	asked := time.Now()
	for range 2 { // a second stop finds nothing to end, so it says nothing
		if err := to(t, d, "deaf", "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	// its recorded second, not podman's own ten
	if took := time.Since(asked); took < time.Second || took > 8*time.Second {
		t.Errorf("the stop took %s", took)
	}
	if len(said) != 1 || said[0].Identity != "deaf" || said[0].Activity != "stop" ||
		!strings.Contains(string(said[0].Message), "ended by force") {
		t.Fatalf("a forced stop said %v", said)
	}
	// a program that ends by itself with the code of a kill was not forced
	if _, err := d.run(context.Background(), "create", "--name", "quitter", "--label", labelDeployment+"=quitter",
		image, "sh", "-c", "trap 'exit 137' TERM; while true; do sleep 0.1; done"); err != nil {
		t.Fatal(err)
	}
	record(t, d, "quitter", params.Record{Stop_timeout: "20s"})
	for _, target := range []string{"running", "stopped"} {
		if err := to(t, d, "quitter", target); err != nil {
			t.Fatal(err)
		}
	}
	if len(said) != 1 {
		t.Fatalf("a program that quit said %v", said[1:])
	}
	if err := to(t, d, "deaf", "absent"); err != nil {
		t.Fatal(err)
	}
	if s := state(t, d, "deaf"); s != "absent" {
		t.Fatalf("after absent: %s", s)
	}
}

// A log ends with what is written, unless it follows; and both streams reach the caller one chunk at a time.
func TestALogFollowsOnlyWhereAsked(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "slow", "sh", "-c", "echo one; sleep 3; echo two")
	if err := to(t, d, "slow", "running"); err != nil {
		t.Fatal(err)
	}
	read := func(follow bool) string {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		said := ""
		if err := d.log(ctx, spec.LogInput{Identity: "slow", Follow: follow}, func(w spec.StreamWire) error {
			said += decoded(t, w)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return said
	}
	if said := read(true); said != "one\ntwo\n" {
		t.Errorf("a follow said %q", said)
	}
	create(t, d, "busy", "sh", "-c", "for i in $(seq 500); do echo o; echo e >&2; done; sleep 300")
	if err := to(t, d, "busy", "running"); err != nil {
		t.Fatal(err)
	}
	chunks := 0 // the race detector fails the test where two streams hand on at once
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := d.log(ctx, spec.LogInput{Identity: "busy"}, func(spec.StreamWire) error {
		chunks++
		return nil
	}); err != nil {
		t.Fatalf("a log of a running container: %v", err)
	}
}

// The venue is that of the isolation the container records (D-PODMAN-9).
func TestAMicroVMContainerHasItsVenue(t *testing.T) {
	d := liveDriver(t)
	if _, err := d.run(context.Background(), "create", "--name", "deep", "--label", labelDeployment+"=deep",
		image, "true"); err != nil {
		t.Fatal(err)
	}
	record(t, d, "deep", params.Record{Isolation: "microvm"})
	got, err := d.venue(context.Background(), spec.NodeInput{Identity: "deep"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, venueOf("deep", "microvm")) {
		t.Errorf("venue %v", got)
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

// A moved data root moves podman's store with it (D-PODMAN-1).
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
	want := []string{"PATH=/usr/bin:/usr/sbin:/bin", "HOME=/at/~/", "XDG_RUNTIME_DIR=/at/$XDG_RUNTIME_DIR",
		"XDG_DATA_HOME=/at/$XDG_DATA_HOME", "XDG_CONFIG_HOME=/at/$XDG_CONFIG_HOME",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/at/$XDG_RUNTIME_DIR/bus"}
	if !slices.Equal(env, want) {
		t.Errorf("environment %v, want %v", env, want)
	}
}

// A cancelled or expired call answers so (D-PODMAN-10).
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

// The venue serves what the driver row gives (D-PODMAN-9), and nothing else.
func TestTheRowIsTheDriverTables(t *testing.T) {
	if row.Subsystem != "pod" || newDriver().tool != "/usr/bin/"+string(row.Tool) {
		t.Errorf("row %+v, tool %s", row, newDriver().tool)
	}
	if got := accesses(""); !reflect.DeepEqual(got, rowAccess()) || len(got) == 0 {
		t.Errorf("accesses %v of row %v", got, row.Access)
	}
}

// rowAccess is the accesses of the driver row as a venue carries them.
func rowAccess() []any {
	out := []any{}
	for _, a := range row.Access {
		out = append(out, a)
	}
	return out
}

// A microVM venue serves no `exec` (D-PODMAN-9); no other isolation takes an access away.
func TestAMicroVMVenueServesNoExec(t *testing.T) {
	for isolation, exec := range map[string]bool{"": true, "userns": true, "microvm": false} {
		out := venueOf("web.db", isolation)
		at := out["container"].(map[string]any)
		if said, _ := at["isolation"].(string); said != isolation || at["name"] != "web--db" {
			t.Errorf("%q: container %v", isolation, at)
		}
		got := out["access"].([]any)
		has := slices.ContainsFunc(got, func(a any) bool { return fmt.Sprint(a) == "exec" })
		if has != exec || len(got) < len(row.Access)-1 {
			t.Errorf("%q: accesses %v", isolation, got)
		}
	}
}

// A stop was forced where it took the whole wait and what is left, if anything, died of SIGKILL.
func TestForcedIsAWholeWaitAndAKill(t *testing.T) {
	killed, clean := &container{}, &container{}
	killed.State.ExitCode = 137
	for name, c := range map[string]struct {
		took  time.Duration
		after *container
		want  bool
	}{
		"killed":           {2 * time.Second, killed, true},
		"gone after it":    {2 * time.Second, nil, true},
		"ended at once":    {time.Second / 10, killed, false},
		"gone at once":     {time.Second / 10, nil, false},
		"ended on its own": {2 * time.Second, clean, false},
	} {
		if got := forced(c.took, time.Second, c.after); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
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
		if want != "failed" && out.Message != "" {
			t.Errorf("%s: a clean end says %q", status, out.Message)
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
	c.record.Stop_timeout = "soon"
	if err := d.end(context.Background(), "app", c); code(err) != "internal" {
		t.Errorf("got %v", err)
	}
}

// A container is a foreign name of its deployment: the identity with each dot written `--` (D-PODMAN-1).
func TestTheContainerIsNamedAfterTheDeployment(t *testing.T) {
	for identity, want := range map[spec.Ref]string{"app": "app", "web.proxy": "web--proxy", "a.b.c": "a--b--c"} {
		if got := containerName(identity); got != want {
			t.Errorf("%s: %s, want %s", identity, got, want)
		}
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

// A stop waits the recorded time, 90 seconds where none is, and podman takes whole seconds (D-PODMAN-8).
func TestAStopWaitsItsTimeoutInWholeSeconds(t *testing.T) {
	for said, want := range map[spec.Duration]string{"": "90", "1s": "1", "1500ms": "2", "2m": "120"} {
		if _, seconds, err := stopWait("app", said); err != nil || seconds != want {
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

// secretClient is core's `secret` store alone: it answers the value it holds under each name.
type secretClient struct {
	pb.CharlyClient
	held map[spec.Name]spec.Base64
}

func (c secretClient) Get(_ context.Context, in *pb.GetInput, _ ...grpc.CallOption) (*pb.GetOutput, error) {
	var key spec.StoreKeyWire
	if err := json.Unmarshal(in.GetGet(), &key); err != nil {
		return nil, err
	}
	answer := spec.StoreValueWire{}
	if value, ok := c.held[key.Secret]; ok {
		answer.Secret = &value
	}
	out, err := json.Marshal(answer)
	return &pb.GetOutput{Get: out}, err
}

// The driver takes a secret's value as core answers it: an empty one is a value, and no answer is an error.
func TestTheDriverTakesASecretAsCoreAnswersIt(t *testing.T) {
	core := secretClient{held: map[spec.Name]spec.Base64{"token": "eHk=", "empty": ""}}
	ctx := sdk.ContextWithExecutor(context.Background(), sdk.NewInProcExecutor(core, "test"))
	ctx = sdk.ContextWithCallHeader(ctx, []byte(`{"call_id":"c-1","key":"driver:podman","deadline":"1m","grace":"1s"}`))
	d := newDriver()
	for name, want := range core.held {
		if got, err := d.secret(ctx, name); err != nil || got != want {
			t.Errorf("the secret %s: %q, %v", name, got, err)
		}
	}
	if got, err := d.secret(ctx, "gone"); err == nil {
		t.Errorf("a secret core has no value for: %q", got)
	}
}

// stateClient is core's `state` store alone: it keeps what is put and answers it.
type stateClient struct {
	pb.CharlyClient
	held map[spec.StateKey]spec.Opaque
}

func (c stateClient) Put(_ context.Context, in *pb.PutInput, _ ...grpc.CallOption) (*pb.PutOutput, error) {
	var put struct {
		State spec.Opaque   `json:"state"`
		Key   spec.StateKey `json:"key"`
	}
	if err := json.Unmarshal(in.GetPut(), &put); err != nil {
		return nil, err
	}
	c.held[put.Key] = put.State
	out, err := json.Marshal(spec.PutOutput{Digest: spec.Digest("sha256:" + strings.Repeat("2", 64))})
	return &pb.PutOutput{Put: out}, err
}

func (c stateClient) Get(_ context.Context, in *pb.GetInput, _ ...grpc.CallOption) (*pb.GetOutput, error) {
	var key spec.StoreKeyWire
	if err := json.Unmarshal(in.GetGet(), &key); err != nil {
		return nil, err
	}
	state, ok := c.held[*key.State]
	if !ok {
		return nil, errors.New("no such record")
	}
	out, err := json.Marshal(spec.StoreValueWire{State: &state})
	return &pb.GetOutput{Get: out}, err
}

// The driver keeps its record in the `state` store, under the deployment and its own word (D-PODMAN-7).
func TestTheDriverKeepsItsRecordInTheStateStore(t *testing.T) {
	core := stateClient{held: map[spec.StateKey]spec.Opaque{}}
	ctx := sdk.ContextWithExecutor(context.Background(), sdk.NewInProcExecutor(core, "test"))
	ctx = sdk.ContextWithCallHeader(ctx, []byte(`{"call_id":"c-1","key":"driver:podman","deadline":"1m","grace":"1s"}`))
	d := newDriver()
	want := params.Record{Revision: spec.Digest("sha256:" + strings.Repeat("1", 64)), Stop_timeout: "3s"}
	if err := d.write(ctx, "web.app", want); err != nil {
		t.Fatal(err)
	}
	if _, ok := core.held[spec.StateKey{Identity: "web.app", Name: "podman"}]; !ok {
		t.Errorf("held %v", core.held)
	}
	if got, err := d.read(ctx, "web.app"); err != nil || got != want {
		t.Errorf("read %+v, %v, want %+v", got, err, want)
	}
	if _, err := d.read(ctx, "other"); err == nil {
		t.Error("a record that is not there")
	}
	if _, err := d.read(context.Background(), "web.app"); err == nil {
		t.Error("a record with no call to serve")
	}
	if err := d.write(context.Background(), "web.app", want); err == nil {
		t.Error("a write with no call to serve")
	}
}

// A container the driver has no record of is not reported.
func TestAContainerWithoutARecordFails(t *testing.T) {
	d := liveDriver(t)
	if _, err := d.run(context.Background(), "create", "--name", "bare", "--label", labelDeployment+"=bare", image, "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.status(context.Background(), spec.NodeInput{Identity: "bare"}); code(err) != "not_found" {
		t.Errorf("status: %v", err)
	}
	if err := d.activate(context.Background(), spec.ActivateInput{Identity: "bare"}); code(err) != "not_found" {
		t.Errorf("activate: %v", err)
	}
}

// A container whose stop time is no duration is not removed.
func TestAMalformedStopTimeoutKeepsTheContainer(t *testing.T) {
	d := liveDriver(t)
	name := containerName("soon")
	if _, err := d.run(context.Background(), "create", "--name", name, "--label", labelDeployment+"=soon",
		image, "sleep", "300"); err != nil {
		t.Fatal(err)
	}
	record(t, d, "soon", params.Record{Stop_timeout: "soon"})
	// a container that does not run has nothing to end, so its stop time is not read
	if err := to(t, d, "soon", "stopped"); err != nil {
		t.Errorf("stopped, before it ran: %v", err)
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
