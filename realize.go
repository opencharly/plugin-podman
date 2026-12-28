package podman

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// networkName is the engine's name of a network binding. The one that provides it and the ones that use it
// know it by the same name.
func networkName(name string) string { return "charly-" + name }

// secretName is the name a deployment's secret has in podman's store. A container name has no dot, so the
// dot ends it and no other deployment's secrets share the prefix.
func secretName(identity spec.Ref, name string) string { return containerName(identity) + "." + name }

// variable is the environment variable of a bound secret (D-SEC-2).
func variable(name string) string { return strings.ToUpper(strings.ReplaceAll(name, "-", "_")) }

// refused says what the input asks for that this driver does not do yet, before any effect (D-LAW-5).
func refused(in spec.AdmitInput) error {
	switch {
	case len(in.Parent) != 0:
		return callerror.Errorf("unmet", "%s is written inside another deployment, and driver:podman realizes none inside one yet (D-NEST-5)", in.Identity)
	case len(entries(in.Body, "publish")) != 0:
		return callerror.Errorf("unmet", "%s publishes %s, and driver:podman publishes no port yet (D-PUB-1)", in.Identity,
			strings.Join(slices.Sorted(maps.Keys(entries(in.Body, "publish"))), ", "))
	case in.Artifact.Digest == "":
		return callerror.Errorf("invalid", "%s has no image to be realized from", in.Identity)
	}
	return nil
}

// entries is a map of the node's body.
func entries(body spec.Opaque, key string) map[string]any {
	m, _ := body[key].(map[string]any)
	return m
}

// revision is the digest of the input of a realization (D-LAW-7). Its maps marshal with their keys in order.
func revision(in any) (spec.Digest, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return spec.Digest("sha256:" + hex.EncodeToString(sum[:])), nil
}

// admit validates what a realization would run, without any effect, and answers its revision (§14.3).
func (d *driver) admit(ctx context.Context, in spec.AdmitInput) (_ spec.AdmitOutput, err error) {
	defer concerning(in.Identity, &err)
	if _, err := d.plan(ctx, spec.RealizeInput(in)); err != nil {
		return spec.AdmitOutput{}, err
	}
	digest, err := revision(in)
	return spec.AdmitOutput{Revision: digest, Diagnostic: []spec.Diagnostic{}}, err
}

// A plan is what a realization does, checked whole before anything changes.
type plan struct {
	dir     spec.Directory
	image   imageFacts
	binding bound
	mount   []mounted
}

// plan checks every part of the input that can be checked without an effect. `admit` answers from it, and
// `realize` makes it before it ends the container there is.
func (d *driver) plan(ctx context.Context, in spec.RealizeInput) (plan, error) {
	var p plan
	err := refused(spec.AdmitInput(in))
	if err != nil {
		return p, err
	}
	if p.dir, err = d.artifact(ctx, in.Artifact.Digest); err != nil {
		return p, err
	}
	if p.image, err = readLayout(string(p.dir)); err != nil {
		return p, err
	}
	if p.binding, err = bindings(in); err != nil {
		return p, err
	}
	if p.mount, err = d.mounts(ctx, in, p.image); err != nil {
		return p, err
	}
	return p, d.networks(ctx, in.Identity, p.binding)
}

// networks checks the networks of a realization against those podman has. A used one exists, since its node is
// realized first; a provided one is nobody else's; one that is provided no more has no other container on it
// (D-CAP-9).
func (d *driver) networks(ctx context.Context, identity spec.Ref, b bound) error {
	mine, err := d.owned(ctx, identity)
	if err != nil {
		return err
	}
	for _, network := range b.used {
		if there, err := d.exists(ctx, "network", network); err != nil {
			return err
		} else if !there {
			return callerror.Errorf("unmet", "%s is bound to the network %s, which podman does not have", identity, network)
		}
	}
	for _, network := range b.provided {
		if there, err := d.exists(ctx, "network", network); err != nil {
			return err
		} else if there && !slices.Contains(mine, network) {
			return callerror.Errorf("unmet", "%s provides the network %s, which another owns", identity, network)
		}
	}
	for _, network := range mine {
		if slices.Contains(b.provided, network) {
			continue
		}
		out, err := d.run(ctx, "container", "ls", "--all", "--filter", "network="+network, "--format", "{{.Names}}")
		if err != nil {
			return err
		}
		if others := slices.DeleteFunc(strings.Fields(out), func(n string) bool { return n == containerName(identity) }); len(others) != 0 {
			return callerror.Errorf("unmet", "%s provides the network %s no more, but %s is still on it", identity, network,
				strings.Join(others, ", "))
		}
	}
	return nil
}

// An image is what an artifact says that a realization needs.
type imageFacts struct {
	user        string
	stopTimeout time.Duration
	mount       map[string]spec.LabelMount
}

// readLayout reads an artifact's directory, an OCI image layout of one image (D-PROTO-22): its user and the
// labels of its stack (D-CANDY-8).
func readLayout(dir string) (imageFacts, error) {
	var (
		index struct {
			Manifests []struct{ Digest string } `json:"manifests"`
		}
		manifest struct {
			Config struct{ Digest string } `json:"config"`
		}
		config struct {
			Config struct {
				User   string
				Labels map[string]string
			} `json:"config"`
		}
	)
	blob := func(digest string) string {
		algorithm, sum, _ := strings.Cut(digest, ":")
		return filepath.Join(dir, "blobs", filepath.Base(algorithm), filepath.Base(sum))
	}
	read := func(path string, into any) error {
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, into)
		}
		if err != nil {
			return callerror.Errorf("unavailable", "the artifact in %s: %v", dir, err)
		}
		return nil
	}
	if err := read(filepath.Join(dir, "index.json"), &index); err != nil {
		return imageFacts{}, err
	}
	if len(index.Manifests) != 1 {
		return imageFacts{}, callerror.Errorf("unavailable", "the artifact in %s names %d images, not one", dir, len(index.Manifests))
	}
	if err := read(blob(index.Manifests[0].Digest), &manifest); err != nil {
		return imageFacts{}, err
	}
	if err := read(blob(manifest.Config.Digest), &config); err != nil {
		return imageFacts{}, err
	}
	facts, err := readLabels(config.Config.Labels)
	facts.user = config.Config.User
	return facts, err
}

// readLabels reads the labels of the stack that a realization needs, each the JSON of its concern: the field of
// `#Labels` by the same word.
func readLabels(labels map[string]string) (imageFacts, error) {
	facts := imageFacts{mount: map[string]spec.LabelMount{}}
	var stack spec.Labels
	for _, l := range []struct {
		word string
		into any
	}{{"service", &stack.Service}, {"mount", &stack.Mount}} {
		if said, ok := labels["ai.opencharly."+l.word]; ok {
			if err := json.Unmarshal([]byte(said), l.into); err != nil {
				return facts, callerror.Errorf("invalid", "the label ai.opencharly.%s of the image holds %q: %v", l.word, said, err)
			}
		}
	}
	for _, m := range stack.Mount {
		facts.mount[string(m.Name)] = m
	}
	for name, service := range stack.Service {
		if service.StopTimeout == "" {
			continue
		}
		wait, err := time.ParseDuration(string(service.StopTimeout))
		if err != nil {
			return facts, callerror.Errorf("invalid", "the stop_timeout of the service %s: %v", name, err)
		}
		facts.stopTimeout = max(facts.stopTimeout, wait)
	}
	return facts, nil
}

// home is the home of the image's user, which `~/` names (D-SCH-7), as the image's own `/etc/passwd` has it.
func (d *driver) home(ctx context.Context, id, user string) (string, error) {
	name, _, _ := strings.Cut(user, ":")
	if name == "" {
		name = "0"
	}
	container, err := d.run(ctx, "container", "create", id, "true")
	if err != nil {
		return "", err
	}
	passwd, err := d.run(ctx, "container", "cp", container+":/etc/passwd", "-")
	// The scratch container goes even where the call is over.
	if _, removed := d.run(context.WithoutCancel(ctx), "container", "rm", container); removed != nil {
		return "", errors.Join(err, removed)
	}
	if err != nil {
		return "", err
	}
	archive := tar.NewReader(strings.NewReader(passwd))
	if _, err := archive.Next(); err != nil {
		return "", callerror.Errorf("unavailable", "the /etc/passwd of the image: %v", err)
	}
	lines := bufio.NewScanner(archive)
	for lines.Scan() {
		if f := strings.Split(lines.Text(), ":"); len(f) == 7 && (f[0] == name || f[2] == name) {
			return f[5], nil
		}
	}
	return "", callerror.Errorf("invalid", "the image's user %s has no home in its /etc/passwd", name)
}

// A mounted is one volume at its mount point. A path below `~/` waits for the home of the image's user.
type mounted struct {
	kind, source, path string
	readOnly           bool
}

// option is the option of `create` that mounts the volume.
func (m mounted) option(home string) string {
	path := m.path
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		path = strings.TrimSuffix(home, "/") + "/" + rest
	}
	option := "type=" + m.kind + ",source=" + m.source + ",target=" + path
	if m.readOnly {
		option += ",ro=true"
	}
	return option
}

// mounts are the volumes core realized, each at the path of its mount point (D-VOL-2), read-only where it is
// not writable. The node's entry goes before the image's.
func (d *driver) mounts(ctx context.Context, in spec.RealizeInput, image imageFacts) ([]mounted, error) {
	var all []mounted
	for _, name := range slices.Sorted(maps.Keys(in.Volume)) {
		entry, _ := entries(in.Body, "mount")[name].(map[string]any)
		declared, isDeclared := image.mount[name]
		path, _ := entry["path"].(string)
		if path == "" {
			path = string(declared.Path)
		}
		if !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "~/") {
			return nil, callerror.Errorf("invalid", "the mount %s of %s has no absolute path: %q", name, in.Identity, path)
		}
		writable, said := entry["writable"].(bool)
		if !said {
			writable = !isDeclared || declared.Writable
		}
		place := in.Volume[name]
		m := mounted{kind: "bind", source: string(place.Directory), path: path, readOnly: !writable}
		if place.EngineVolume != "" {
			// podman makes a volume that is missing, which no driver may (D-VOL-8).
			m.kind, m.source = "volume", string(place.EngineVolume)
			if there, err := d.exists(ctx, "volume", m.source); err != nil {
				return nil, err
			} else if !there {
				return nil, callerror.Errorf("unmet", "the mount %s of %s: podman has no volume %s", name, in.Identity, m.source)
			}
		}
		if strings.Contains(m.source+path, ",") {
			return nil, callerror.Errorf("invalid", "the mount %s of %s: podman takes no path with a comma", name, in.Identity)
		}
		all = append(all, m)
	}
	return all, nil
}

// exists says whether podman has the object of a kind.
func (d *driver) exists(ctx context.Context, kind, name string) (bool, error) {
	cmd, err := d.command(ctx, kind, "exists", name)
	if err != nil {
		return false, err
	}
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, failed(ctx, "podman "+kind+" exists "+name, err, "")
	}
	return true, nil
}

// A bound is what the bindings of a realization are: the variables, the secrets and the networks of its
// container (D-CAP-9).
type bound struct {
	env, secret, used, provided []string
}

// bindings reads the bindings of the three types the driver's row lists: `env`, `secret` and `network`, and the
// networks the node provides.
func bindings(in spec.RealizeInput) (bound, error) {
	var b bound
	for _, name := range slices.Sorted(maps.Keys(entries(spec.Opaque(entries(in.Body, "provide")), "network"))) {
		b.provided = append(b.provided, networkName(name))
	}
	for _, binding := range in.Binding {
		name, _ := binding["name"].(string)
		switch {
		case binding["env"] != nil:
			env, _ := binding["env"].(map[string]any)
			value, ok := env["value"].(string)
			if !ok {
				return b, callerror.Errorf("invalid", "the env binding %s of %s has no text value", name, in.Identity)
			}
			// The value stands on the command line, never in the environment of podman itself, where a name
			// such as `XDG_RUNTIME_DIR` would move podman. It is no secret.
			b.env = append(b.env, name+"="+value)
		case binding["secret"] != nil:
			b.secret = append(b.secret, name)
		case binding["network"] != nil:
			if network := networkName(name); !slices.Contains(b.provided, network) {
				b.used = append(b.used, network)
			}
		}
	}
	return b, nil
}

// owned are the networks that a deployment provides now, by their label.
func (d *driver) owned(ctx context.Context, identity spec.Ref) ([]string, error) {
	out, err := d.run(ctx, "network", "ls", "--filter", "label="+labelDeployment+"="+string(identity), "--format", "{{.Name}}")
	return strings.Fields(out), err
}

// provide makes the networks the node provides that it does not have yet.
func (d *driver) provide(ctx context.Context, identity spec.Ref, networks []string) error {
	mine, err := d.owned(ctx, identity)
	if err != nil {
		return err
	}
	for _, network := range networks {
		if slices.Contains(mine, network) {
			continue
		}
		if _, err := d.run(ctx, "network", "create", "--label", labelDeployment+"="+string(identity), network); err != nil {
			return err
		}
	}
	return nil
}

// unprovide removes the networks of a deployment that it provides no more (D-CAP-9).
func (d *driver) unprovide(ctx context.Context, identity spec.Ref, keep []string) error {
	mine, err := d.owned(ctx, identity)
	if err != nil {
		return err
	}
	for _, network := range mine {
		if !slices.Contains(keep, network) {
			if _, err := d.run(ctx, "network", "rm", network); err != nil {
				return err
			}
		}
	}
	return nil
}

// duration writes a wait as a `#Duration`, in the whole seconds or milliseconds it is, and nothing for none.
func duration(wait time.Duration) spec.Duration {
	switch {
	case wait <= 0:
		return ""
	case wait%time.Second == 0:
		return spec.Duration(strconv.FormatInt(int64(wait/time.Second), 10) + "s")
	}
	return spec.Duration(strconv.FormatInt(wait.Milliseconds(), 10) + "ms")
}

// value is the value of a secret bound to the deployment of the call.
func (d *driver) value(ctx context.Context, name spec.Name) (string, error) {
	said, err := d.secret(ctx, name)
	if err != nil {
		return "", err
	}
	value, err := base64.StdEncoding.DecodeString(string(said))
	if err != nil {
		return "", callerror.Errorf("internal", "the secret %s is not base64", name)
	}
	return string(value), nil
}

// keep hands a secret's value to podman's secret store on its standard input.
func (d *driver) keep(ctx context.Context, identity spec.Ref, name, value string) error {
	cmd, err := d.command(ctx, "secret", "create", "--replace", secretName(identity, name), "-")
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(value)
	if out, err := cmd.CombinedOutput(); err != nil {
		return failed(ctx, "podman secret create "+secretName(identity, name), err, string(out))
	}
	return nil
}

// forget removes the secrets of a deployment from podman's store.
func (d *driver) forget(ctx context.Context, identity spec.Ref) error {
	out, err := d.run(ctx, "secret", "ls", "--format", "{{.Name}}")
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, secretName(identity, "")) {
			if _, err := d.run(ctx, "secret", "rm", name); err != nil {
				return err
			}
		}
	}
	return nil
}

// realize brings a deployment to life from its image: a new container in place of the one it had, whose
// volumes stay.
func (d *driver) realize(ctx context.Context, in spec.RealizeInput, _ sdk.Arm) (_ spec.RealizeOutput, err error) {
	defer concerning(in.Identity, &err)
	var none spec.RealizeOutput
	p, err := d.plan(ctx, in)
	if err != nil {
		return none, err
	}
	had, err := d.inspect(ctx, in.Identity)
	if err != nil {
		return none, err
	}
	digest, err := revision(spec.AdmitInput(in))
	if err != nil {
		return none, err
	}
	id, err := d.run(ctx, "pull", "--quiet", "oci:"+string(p.dir))
	if err != nil {
		return none, err
	}
	home := ""
	if slices.ContainsFunc(p.mount, func(m mounted) bool { return strings.HasPrefix(m.path, "~/") }) {
		if home, err = d.home(ctx, id, p.image.user); err != nil {
			return none, err
		}
	}
	values := map[string]string{}
	for _, name := range p.binding.secret {
		if values[name], err = d.value(ctx, spec.Name(name)); err != nil {
			return none, err
		}
	}
	if err := d.provide(ctx, in.Identity, p.binding.provided); err != nil {
		return none, err
	}

	// From here on the container there is goes.
	name := containerName(in.Identity)
	if had != nil {
		if err := d.end(ctx, in.Identity, had); err != nil {
			return none, err
		}
		if _, err := d.run(ctx, "container", "rm", name); err != nil {
			return none, err
		}
		if err := d.forget(ctx, in.Identity); err != nil {
			return none, err
		}
	}
	// The record stands before the container it describes does.
	if err := d.write(ctx, in.Identity, params.Record{Revision: digest, Stop_timeout: duration(p.image.stopTimeout)}); err != nil {
		return none, err
	}
	// No engine that charly drives starts a deployment by itself (D-DEP-11).
	args := []string{"container", "create", "--name", name, "--restart", "no",
		"--label", labelDeployment + "=" + string(in.Identity)}
	for _, m := range p.mount {
		args = append(args, "--mount", m.option(home))
	}
	for _, env := range p.binding.env {
		args = append(args, "--env", env)
	}
	for _, secret := range p.binding.secret {
		if err := d.keep(ctx, in.Identity, secret, values[secret]); err != nil {
			return none, err
		}
		args = append(args, "--secret", secretName(in.Identity, secret)+",type=env,target="+variable(secret))
	}
	// A pod reaches the internet when its host does, bound networks or none (D-HW-1).
	for _, network := range append(slices.Clone(p.binding.provided), p.binding.used...) {
		args = append(args, "--network", network)
	}
	if _, err := d.run(ctx, append(args, id)...); err != nil {
		return none, err
	}
	if err := d.unprovide(ctx, in.Identity, p.binding.provided); err != nil {
		return none, err
	}
	if _, err := d.run(ctx, "container", "start", name); err != nil {
		return none, err
	}
	return spec.RealizeOutput{Venue: venueOf(in.Identity, "")}, nil
}

// remove takes away what belongs to a deployment whose container is gone: its secrets, and the networks it
// provided.
func (d *driver) remove(ctx context.Context, identity spec.Ref) error {
	if err := d.forget(ctx, identity); err != nil {
		return err
	}
	return d.unprovide(ctx, identity, nil)
}
