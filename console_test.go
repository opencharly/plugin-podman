package podman

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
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
	out.await(t, "#")
	if _, err := io.WriteString(typed, "stty size; echo told-$((6*7))\r"); err != nil {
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
