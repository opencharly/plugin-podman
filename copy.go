package podman

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// copy unpacks the archive of its caller in a directory of the deployment, or answers a file or directory of it as an
// archive (D-PODMAN-9). podman reaches the files of a container that is stopped, and leaves it stopped. It takes an archive
// that breaks off for a whole one, so the end of the input decides whether a copy into the deployment has worked.
func (d *driver) copy(ctx context.Context, in spec.CopyInput, t sdk.Terminal) (err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return err
	}
	if c == nil {
		return callerror.Errorf("not_found", "%s is not realized, so it has no files", in.Identity)
	}
	args := []string{"-", containerName(in.Identity) + ":" + string(in.Into)}
	if in.From != "" {
		args = []string{containerName(in.Identity) + ":" + string(in.From), "-"}
	}
	cmd, err := d.command(ctx, append([]string{"container", "cp"}, args...)...)
	if err != nil {
		return err
	}
	var said bytes.Buffer
	cmd.Stderr = &said
	if in.From != "" {
		cmd.Stdout = t.Output
	}
	input := &wholeInput{from: t.Input}
	if in.Into != "" {
		cmd.Stdin = input
	}
	err = cmd.Run()
	switch {
	case input.broken != nil && ctx.Err() == nil:
		return callerror.Errorf("unavailable", "podman cp: %v", input.broken)
	case err == nil:
		return nil
	case strings.Contains(said.String(), "destination must be a directory"):
		return callerror.Errorf("not_found", "%s has no directory %s", in.Identity, in.Into)
	case strings.Contains(said.String(), "could not be found on container"):
		return callerror.Errorf("not_found", "%s has no %s", in.Identity, in.From)
	}
	return failed(ctx, "podman cp", err, said.String())
}

// wholeInput is an input that keeps the error which broke it off, and none when it came to its end.
type wholeInput struct {
	from   io.Reader
	broken error
}

func (w *wholeInput) Read(p []byte) (int, error) {
	n, err := w.from.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		w.broken = err
	}
	return n, err
}
