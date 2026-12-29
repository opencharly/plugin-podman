package podman

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
)

// seen collects what a console writes and says when it holds a text.
type seen struct {
	mu   sync.Mutex
	said strings.Builder
	more chan struct{}
}

func (s *seen) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.said.Write(p)
	s.mu.Unlock()
	select {
	case s.more <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (s *seen) await(t *testing.T, want string) {
	t.Helper()
	over := time.After(30 * time.Second)
	for {
		s.mu.Lock()
		said := s.said.String()
		s.mu.Unlock()
		if strings.Contains(said, want) {
			return
		}
		select {
		case <-s.more:
		case <-over:
			t.Fatalf("the console wrote %q, not %q", said, want)
		}
	}
}

// withTerminal makes a running container as realize does, with a terminal, whose main process is command.
func withTerminal(t *testing.T, d *driver, identity string, command ...string) {
	t.Helper()
	args := append([]string{"create", "--interactive", "--tty", "--name", containerName(spec.Ref(identity)),
		"--label", labelDeployment + "=" + identity, image}, command...)
	record(t, d, identity, recordOfTest())
	if _, err := d.run(context.Background(), args...); err != nil {
		t.Fatal(err)
	}
	if err := to(t, d, identity, "running"); err != nil {
		t.Fatal(err)
	}
}

func TestAConsoleIsTheMainProcessAndLeavingItLeavesItRunning(t *testing.T) {
	d := liveDriver(t)
	withTerminal(t, d, "shell", "sh")
	sizes := make(chan spec.StreamResize, 1)
	sizes <- spec.StreamResize{Height: 31, Width: 99}
	in, typed := io.Pipe()
	out := &seen{more: make(chan struct{}, 1)}
	ctx, leave := context.WithCancel(context.Background())
	held := make(chan error, 1)
	go func() {
		held <- d.console(ctx, spec.NodeInput{Identity: "shell"}, sdk.Terminal{Input: in, Output: out, Resize: sizes})
	}()
	// The size reaches the container on its own way, before or after what is typed: the shell says it at once, and
	// again when the size arrives (SIGWINCH).
	if _, err := io.WriteString(typed, "trap 'stty size' WINCH; stty size; echo told-$((6*7))\r"); err != nil {
		t.Fatal(err)
	}
	out.await(t, "31 99")
	out.await(t, "told-42")
	if err := typed.Close(); err != nil { // the input ending leaves the console as it is
		t.Fatal(err)
	}
	select {
	case err := <-held:
		t.Fatalf("the end of the input ended the console: %v", err)
	case <-time.After(time.Second):
	}
	leave()
	if err := <-held; !errors.Is(err, context.Canceled) {
		t.Errorf("leaving: %v", err)
	}
	out2, err := d.status(context.Background(), spec.NodeInput{Identity: "shell"})
	if err != nil || out2.State != "running" {
		t.Errorf("the deployment after leaving: %+v, %v", out2, err)
	}
}

func TestAConsoleEndsWithItsProcess(t *testing.T) {
	d := liveDriver(t)
	withTerminal(t, d, "once", "sh", "-c", "read x; exit 3")
	out := &seen{more: make(chan struct{}, 1)}
	err := d.console(context.Background(), spec.NodeInput{Identity: "once"},
		sdk.Terminal{Input: strings.NewReader("go\r"), Output: out})
	if err != nil {
		t.Errorf("the console of a process that ended: %v", err)
	}
}

func TestNoConsoleWhereNothingRuns(t *testing.T) {
	d := liveDriver(t)
	if err := d.console(context.Background(), spec.NodeInput{Identity: "nobody"}, sdk.Terminal{}); code(err) != "not_found" {
		t.Errorf("an unrealized deployment: %v", err)
	}
	create(t, d, "idle", "sh")
	if err := d.console(context.Background(), spec.NodeInput{Identity: "idle"}, sdk.Terminal{}); code(err) != "unavailable" {
		t.Errorf("a stopped deployment: %v", err)
	}
}

func recordOfTest() params.Record {
	return params.Record{Revision: spec.Digest("sha256:" + strings.Repeat("1", 64)), Stop_timeout: "1s"}
}

func TestAConsoleOfAProcessThatEndsWellIsNoFailureAndNeedsNoStreams(t *testing.T) {
	d := liveDriver(t)
	withTerminal(t, d, "done", "sh", "-c", "sleep 2")
	if err := d.console(context.Background(), spec.NodeInput{Identity: "done"}, sdk.Terminal{}); err != nil {
		t.Errorf("the console of a process that ended well: %v", err)
	}
}

func TestAClientThatIsLostWhileTheProcessRunsIsAFailure(t *testing.T) {
	d := liveDriver(t)
	withTerminal(t, d, "lost", "sh")
	out := &seen{more: make(chan struct{}, 1)}
	in, typed := io.Pipe()
	defer func() {
		if err := typed.Close(); err != nil {
			t.Error(err)
		}
	}()
	held := make(chan error, 1)
	go func() {
		held <- d.console(context.Background(), spec.NodeInput{Identity: "lost"}, sdk.Terminal{Input: in, Output: out})
	}()
	if _, err := io.WriteString(typed, "echo held-$((6*7))\r"); err != nil {
		t.Fatal(err)
	}
	out.await(t, "held-42")
	if said, err := exec.Command("pkill", "-KILL", "-f", "container attach --sig-proxy=false --detach-keys= lost").CombinedOutput(); err != nil {
		t.Fatalf("ending the client: %v: %s", err, said)
	}
	if err := <-held; code(err) != "unavailable" {
		t.Errorf("a client that is lost: %v", err)
	}
}

// Core asks a driver for the methods its describe lists, so the method is served only when it is listed (D-PROTO-5).
func TestTheDriverServesAConsole(t *testing.T) {
	said, err := NewServer().Describe(context.Background(), &pb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	var out spec.DescribeOutput
	if err := json.Unmarshal(said.Describe, &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(out.Method.Driver[string(word)], spec.Word("console")) {
		t.Errorf("describe lists %v", out.Method.Driver)
	}
}

func TestTheWindowIsFollowedUntilTheSizesOrTheConsoleEnd(t *testing.T) {
	ended := func(over chan struct{}, sizes chan spec.StreamResize) []spec.StreamResize {
		t.Helper()
		var said []spec.StreamResize
		done := make(chan struct{})
		go func() {
			defer close(done)
			follow(over, sizes, func(size spec.StreamResize) { said = append(said, size) })
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the window is still followed")
		}
		return said
	}
	closed := make(chan spec.StreamResize, 1)
	closed <- spec.StreamResize{Height: 24, Width: 80}
	close(closed)
	if said := ended(make(chan struct{}), closed); len(said) != 1 || said[0].Width != 80 {
		t.Errorf("sizes that end: %v", said)
	}
	over := make(chan struct{})
	close(over)
	if said := ended(over, nil); len(said) != 0 {
		t.Errorf("a console that ended with no window: %v", said)
	}
}
