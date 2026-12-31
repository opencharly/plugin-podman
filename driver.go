package podman

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// labelDeployment is the ownership mark of a container this driver made: the driver never touches a container
// that does not carry the identity it was asked about.
const labelDeployment = "charly.deployment"

// stopTimeout is how long a stop waits before it ends what still runs by force, where no service states one
// (D-PODMAN-8).
const stopTimeout = 90 * time.Second

// word is this driver's word: its row of the driver table is `spec.Drivers[word]`.
const word = "podman"

// row is this driver's row, which says what it serves (D-PODMAN-9).
var row = spec.Drivers[word]

// A driver runs podman for one account.
type driver struct {
	// tool is the podman command, and global are the options it takes before the subcommand.
	tool   string
	global []string
	// rootless says that the account is not root's.
	rootless bool
	// report sends core a notice of the call being served.
	report func(context.Context, spec.Event) error
	// hostPath asks core where a host path is (D-PODMAN-1).
	hostPath func(context.Context, spec.HostPath) (spec.Directory, error)
	// artifact asks core for the directory that holds a built image (D-PODMAN-2).
	artifact func(context.Context, spec.Digest) (spec.Directory, error)
	// secret asks core for the value of a secret bound to the deployment of the call (D-PODMAN-6).
	secret func(context.Context, spec.Name) (spec.Base64, error)
	// read and write are the driver's record of a deployment in the state root (D-PODMAN-7).
	read  func(context.Context, spec.Ref) (params.Record, error)
	write func(context.Context, spec.Ref, params.Record) error
}

func newDriver() *driver {
	return &driver{tool: "/usr/bin/" + string(row.Tool), rootless: os.Getuid() != 0,
		report: func(ctx context.Context, event spec.Event) error {
			executor, err := core(ctx)
			if err != nil {
				return err
			}
			return executor.Report(ctx, event)
		},
		hostPath: func(ctx context.Context, path spec.HostPath) (spec.Directory, error) {
			executor, err := core(ctx)
			if err != nil {
				return "", err
			}
			value, err := executor.Get(ctx, spec.StoreKeyWire{HostPath: path})
			if err != nil {
				return "", err
			}
			return value.HostPath, nil
		},
		artifact: func(ctx context.Context, digest spec.Digest) (spec.Directory, error) {
			executor, err := core(ctx)
			if err != nil {
				return "", err
			}
			value, err := executor.Get(ctx, spec.StoreKeyWire{Artifact: digest})
			if err != nil {
				return "", err
			}
			return value.Artifact, nil
		},
		secret: func(ctx context.Context, name spec.Name) (spec.Base64, error) {
			executor, err := core(ctx)
			if err != nil {
				return "", err
			}
			value, err := executor.Get(ctx, spec.StoreKeyWire{Secret: name})
			if err != nil {
				return "", err
			}
			if value.Secret == nil { // an empty secret has a value, the empty one
				return "", callerror.Errorf("internal", "core answers no value for the secret %s", name)
			}
			return *value.Secret, nil
		},
		read: func(ctx context.Context, identity spec.Ref) (record params.Record, err error) {
			executor, err := core(ctx)
			if err != nil {
				return record, err
			}
			value, err := executor.Get(ctx, spec.StoreKeyWire{State: &spec.StateKey{Identity: identity, Name: word}})
			if err != nil {
				return record, err
			}
			data, err := json.Marshal(value.State)
			if err == nil {
				err = json.Unmarshal(data, &record)
			}
			return record, err
		},
		write: func(ctx context.Context, identity spec.Ref, record params.Record) error {
			executor, err := core(ctx)
			if err != nil {
				return err
			}
			var state spec.Opaque
			data, err := json.Marshal(record)
			if err == nil {
				err = json.Unmarshal(data, &state)
			}
			if err != nil {
				return err
			}
			_, err = executor.Put(ctx, spec.PutInputWire{State: &state, Key: spec.StateKey{Identity: identity, Name: word}})
			return err
		}}
}

// core is the plugin's way to core's rows for the call it serves.
func core(ctx context.Context) (*sdk.Executor, error) {
	return sdk.ExecutorForInvoke(ctx, "github.com/opencharly/plugin-podman")
}

// environment is what podman needs of the account: a plugin has no environment of its own so it
// asks core where the account's places are, and a moved root moves podman with charly (D-PODMAN-1).
func (d *driver) environment(ctx context.Context) ([]string, error) {
	env := []string{"PATH=/usr/bin:/usr/sbin:/bin"}
	for _, v := range []struct {
		prefix string
		path   spec.HostPath
	}{
		{"HOME=", "~/"},
		{"XDG_RUNTIME_DIR=", "$XDG_RUNTIME_DIR"},
		{"XDG_DATA_HOME=", "$XDG_DATA_HOME"},
		{"XDG_CONFIG_HOME=", "$XDG_CONFIG_HOME"},
		{"DBUS_SESSION_BUS_ADDRESS=unix:path=", "$XDG_RUNTIME_DIR/bus"},
	} {
		place, err := d.hostPath(ctx, v.path)
		if err != nil {
			return nil, err
		}
		env = append(env, v.prefix+string(place))
	}
	return env, nil
}

// failed is the error of a podman command: a call that was cancelled or ran out of time answers that
// (D-PODMAN-10), any other failure is `unavailable`.
func failed(ctx context.Context, what string, err error, said string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", what, ctx.Err())
	}
	return callerror.Errorf("unavailable", "%s: %v: %s", what, err, strings.TrimSpace(said))
}

func (d *driver) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	env, err := d.environment(ctx)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, d.tool, append(append([]string{}, d.global...), args...)...)
	cmd.Env = env
	return cmd, nil
}

// run runs one podman command and answers its output.
func (d *driver) run(ctx context.Context, args ...string) (string, error) {
	cmd, err := d.command(ctx, args...)
	if err != nil {
		return "", err
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return "", failed(ctx, "podman "+args[0], err, errs.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// concerning names the deployment an error of a call is about (D-PODMAN-10).
func concerning(identity spec.Ref, err *error) {
	var said *callerror.Error
	if errors.As(*err, &said) && said.Said.Identity == "" {
		said.Said.Identity = identity
	}
}

// containerName is the name of the container of a deployment: a foreign name, the identity with each dot written
// `--` (D-PODMAN-1).
func containerName(identity spec.Ref) string { return strings.ReplaceAll(string(identity), ".", "--") }

// A container is what `inspect` says of one.
type container struct {
	State struct {
		Status   string `json:"Status"`
		ExitCode int    `json:"ExitCode"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	// record is what the driver recorded of the deployment the container realizes.
	record params.Record
}

// inspect reads the container of a deployment. It answers nil where there is none, and refuses a
// container that carries the name but not the identity: that one is not charly's to act on.
func (d *driver) inspect(ctx context.Context, identity spec.Ref) (*container, error) {
	name := containerName(identity)
	if there, err := d.exists(ctx, "container", name); err != nil || !there {
		return nil, err
	}
	out, err := d.run(ctx, "container", "inspect", name)
	if err != nil {
		return nil, err
	}
	c, err := ownContainer(identity, out)
	if err != nil {
		return nil, err
	}
	if c.record, err = d.read(ctx, identity); err != nil {
		return nil, err
	}
	return c, nil
}

// ownContainer reads the answer of `inspect` for a deployment: one container, with its identity.
func ownContainer(identity spec.Ref, out string) (*container, error) {
	name := containerName(identity)
	var all []container
	if err := json.Unmarshal([]byte(out), &all); err != nil || len(all) != 1 {
		return nil, callerror.Errorf("unavailable", "podman container inspect %s answered %s: %v", name, strconv.Itoa(len(all)), err)
	}
	if all[0].Config.Labels[labelDeployment] != string(identity) {
		return nil, callerror.Errorf("unavailable", "the container %s is not the deployment %s: it has no label %s", name, identity, labelDeployment)
	}
	return &all[0], nil
}

// activate makes the admitted revision the active one, which core asks for once the `ready` checks pass
// (D-PODMAN-7). A revision that is active already stays so.
func (d *driver) activate(ctx context.Context, in spec.ActivateInput) (err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	switch {
	case err != nil:
		return err
	case c == nil:
		return callerror.Errorf("not_found", "%s is not realized, so it has no revision to activate", in.Identity)
	case c.record.Revision != in.Revision:
		return callerror.Errorf("conflict", "%s has not admitted the revision %s", in.Identity, in.Revision)
	}
	c.record.Admitted = false
	return d.write(ctx, in.Identity, c.record)
}

// transition moves a deployment to `running`, `stopped` or `absent`. A target it is in already is reached.
func (d *driver) transition(ctx context.Context, in spec.TransitionInput) (err error) {
	defer concerning(in.Identity, &err)
	switch in.To {
	case "running", "stopped", "absent":
	default:
		return callerror.Errorf("invalid", "%q is no target state", in.To)
	}
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return err
	}
	name := containerName(in.Identity)
	switch in.To {
	case "absent":
		if c == nil {
			return d.remove(ctx, in.Identity)
		}
		if err := d.end(ctx, in.Identity, c); err != nil {
			return err
		}
		if _, err := d.run(ctx, "container", "rm", name); err != nil {
			return err
		}
		return d.remove(ctx, in.Identity)
	case "running":
		switch {
		case c == nil:
			return callerror.Errorf("not_found", "%s is not realized, so it cannot run", in.Identity)
		case c.State.Status == "paused":
			_, err = d.run(ctx, "container", "unpause", name)
		default:
			_, err = d.run(ctx, "container", "start", name)
		}
	case "stopped":
		if c == nil {
			return callerror.Errorf("not_found", "%s is not realized, so it cannot stop", in.Identity)
		}
		return d.end(ctx, in.Identity, c)
	}
	return err
}

// end asks what runs in the container to end, waits for its stop timeout, ends the rest by force, and says so
// (D-PODMAN-8). A container that does not run has nothing to end.
func (d *driver) end(ctx context.Context, identity spec.Ref, c *container) error {
	name := containerName(identity)
	switch c.State.Status {
	case "exited", "created", "configured", "stopped":
		return nil
	case "paused":
		// podman stops no paused container.
		if _, err := d.run(ctx, "container", "unpause", name); err != nil {
			return err
		}
	}
	wait, seconds, err := stopWait(name, c.record.Stop_timeout)
	if err != nil {
		return err
	}
	asked := time.Now()
	if _, err := d.run(ctx, "container", "stop", "--time", seconds, name); err != nil {
		return err
	}
	took := time.Since(asked)
	after, err := d.inspect(ctx, identity)
	if err != nil {
		return err
	}
	if forced(took, wait, after) {
		return d.report(ctx, spec.Event{Identity: identity, Activity: "stop",
			Message: spec.Text("still ran after " + wait.String() + ", so it was ended by force")})
	}
	return nil
}

// forced says whether a stop ended the container by force: it took the whole wait, and the container, where
// there still is one, died of SIGKILL (128 + 9). The exit code alone is not enough: a program may end with it
// by itself.
func forced(took, wait time.Duration, after *container) bool {
	return took >= wait && (after == nil || after.State.ExitCode == 137)
}

// stopWait is how long a stop of the container waits, and the same in the whole seconds podman takes: a part
// of one waits the next whole one.
func stopWait(name string, said spec.Duration) (time.Duration, string, error) {
	wait := stopTimeout
	if said != "" {
		var err error
		if wait, err = time.ParseDuration(string(said)); err != nil {
			return 0, "", callerror.Errorf("internal", "the record of %s holds the stop_timeout %q: %v", name, said, err)
		}
	}
	return wait, strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10), nil
}

// status reports the state of a deployment's container.
func (d *driver) status(ctx context.Context, in spec.NodeInput) (_ spec.StatusOutput, err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return spec.StatusOutput{}, err
	}
	if c == nil {
		return spec.StatusOutput{State: "absent"}, nil
	}
	return stateOf(c), nil
}

// stateOf is what `status` says of a container there is.
func stateOf(c *container) spec.StatusOutput {
	out := spec.StatusOutput{Revision: c.record.Revision}
	if c.record.Admitted {
		out = spec.StatusOutput{Admitted: c.record.Revision}
	}
	switch c.State.Status {
	case "running", "stopping":
		out.State = "running"
	case "paused":
		out.State = "paused"
	case "created", "configured", "exited", "stopped":
		out.State = "stopped"
		if c.State.ExitCode != 0 {
			out.Message = spec.Text("exited with code " + strconv.Itoa(c.State.ExitCode))
		}
	default:
		out.State = "failed"
		out.Message = spec.Text("podman says " + c.State.Status)
	}
	return out
}

// venue says where a command for the deployment runs: the container of the driver row's accesses (D-PODMAN-9).
func (d *driver) venue(ctx context.Context, in spec.NodeInput) (_ spec.VenueOutput, err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, callerror.Errorf("not_found", "%s is not realized, so it has no venue", in.Identity)
	}
	return venueOf(in.Identity, string(c.record.Isolation)), nil
}

// venueOf is the venue of a deployment's container under its stack's isolation.
func venueOf(identity spec.Ref, isolation string) spec.VenueOutput {
	at := map[string]any{"driver": word, "name": containerName(identity), "namespace": "default"}
	if isolation != "" {
		at["isolation"] = isolation
	}
	return spec.VenueOutput{"container": at, "access": accesses(isolation)}
}

// log hands on what the container has written, and with `follow` what it writes, stdout and stderr apart.
func (d *driver) log(ctx context.Context, in spec.LogInput, arm sdk.Arm) (err error) {
	defer concerning(in.Identity, &err)
	c, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return err
	}
	if c == nil {
		return callerror.Errorf("not_found", "%s is not realized, so it has no log", in.Identity)
	}
	args := []string{"container", "logs"}
	if in.Follow {
		args = append(args, "--follow")
	}
	cmd, err := d.command(ctx, append(args, containerName(in.Identity))...)
	if err != nil {
		return err
	}
	var send sync.Mutex
	cmd.Stdout = &armWriter{arm: arm, stream: "stdout", send: &send}
	cmd.Stderr = &armWriter{arm: arm, stream: "stderr", send: &send}
	if err := cmd.Run(); err != nil {
		return failed(ctx, "podman logs", err, "")
	}
	return nil
}

// An armWriter hands every piece written to it on as one chunk of a stream.
type armWriter struct {
	arm    sdk.Arm
	stream string
	send   *sync.Mutex
}

func (w *armWriter) Write(p []byte) (int, error) {
	w.send.Lock()
	defer w.send.Unlock()
	if err := w.arm(spec.StreamWire{Chunk: &spec.StreamChunk{Stream: w.stream, Data: spec.Base64(base64.StdEncoding.EncodeToString(p))}}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// accesses are the accesses of the venue of a deployment this driver creates: its row's (D-PODMAN-9), without
// `exec` under `isolation: microvm` (D-PODMAN-9).
func accesses(isolation string) []any {
	out := []any{}
	for _, a := range row.Access {
		if a != "exec" || isolation != "microvm" {
			out = append(out, a)
		}
	}
	return out
}
