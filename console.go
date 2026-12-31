package podman

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync"

	"github.com/creack/pty"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// console holds the terminal of its caller on the console of a deployment, the main process of its container, until
// that process ends (D-PODMAN-9). The caller leaves by ending its call, which ends the attached client alone: the
// deployment runs on (D-PODMAN-9).
func (d *driver) console(ctx context.Context, in spec.NodeInput, t sdk.Terminal) (err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return err
	}
	if c == nil {
		return callerror.Errorf("not_found", "%s is not realized, so it has no console", in.Identity)
	}
	if c.State.Status != "running" {
		return callerror.Errorf("unavailable", "%s does not run, so it has no console", in.Identity)
	}
	// Neither signal nor key of the client reaches the process: ending the call is the one way out.
	cmd, err := d.command(ctx, "container", "attach", "--sig-proxy=false", "--detach-keys=", containerName(in.Identity))
	if err != nil {
		return err
	}
	terminal, err := pty.Start(cmd)
	if err != nil {
		return failed(ctx, "podman attach", err, "")
	}
	defer func() {
		if closed := terminal.Close(); err == nil {
			err = closed
		}
	}()
	return d.held(ctx, in.Identity, cmd, terminal, t)
}

// held carries the terminal of a running attach both ways: every size of the caller's window, its input, and what the
// console writes. The input ending leaves the console as it is, for a caller leaves it by ending the call.
func (d *driver) held(ctx context.Context, identity spec.Ref, cmd *exec.Cmd, terminal *os.File, t sdk.Terminal) error {
	// The sizes are followed only as long as the console is held: the caller closes the terminal next, and nothing may
	// set a size on it then.
	over := make(chan struct{})
	var following sync.WaitGroup
	following.Go(func() {
		follow(over, t.Resize, func(size spec.StreamResize) {
			// a size that cannot be set leaves the one before: the console stays held
			_ = pty.Setsize(terminal, &pty.Winsize{Rows: uint16(size.Height), Cols: uint16(size.Width)})
		})
	})
	defer func() {
		close(over)
		following.Wait()
	}()
	go func() {
		if t.Input != nil {
			_, _ = io.Copy(terminal, t.Input) // it ends with the input, or with the terminal
		}
	}()
	out := t.Output
	if out == nil {
		out = io.Discard
	}
	// A terminal whose client has ended reads as an error, never as io.EOF: how the client ended says what happened.
	_, _ = io.Copy(out, terminal)
	ended := cmd.Wait()
	if ctx.Err() != nil {
		return failed(ctx, "podman attach", ctx.Err(), "")
	}
	// The client ends with the exit status of the process whose console it held: that end is no failure. One that
	// ends while the process runs has lost the console.
	c, err := d.inspect(ctx, identity)
	if err != nil {
		return err
	}
	if c != nil && c.State.Status == "running" {
		return callerror.Errorf("unavailable", "podman attach ended while %s runs: %v", identity, ended)
	}
	return nil
}

// follow hands each size of the caller's window to set, until the sizes are closed or the console is over, whichever
// comes first. A nil channel gives no size, and the console's end still ends it.
func follow(over <-chan struct{}, sizes <-chan spec.StreamResize, set func(spec.StreamResize)) {
	for {
		select {
		case <-over:
			return
		case size, more := <-sizes:
			if !more {
				return
			}
			set(size)
		}
	}
}
