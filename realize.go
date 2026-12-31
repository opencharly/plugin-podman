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
	"fmt"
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

// variable is the environment variable of a bound secret (D-PODMAN-6).
func variable(name string) string { return strings.ToUpper(strings.ReplaceAll(name, "-", "_")) }

// refused says what the input asks for that this driver does not do yet, before any effect (D-PODMAN-2).
func refused(in spec.AdmitInput) error {
	switch {
	case len(in.Parent) != 0:
		return callerror.Errorf("unmet", "%s is written inside another deployment, and driver:podman realizes none inside one yet (D-PODMAN-2)", in.Identity)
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

// revision is the digest of the input of a realization (D-PODMAN-2). Its maps marshal with their keys in order.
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
	publish []string // one `--publish` value for each guest port that is published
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
	if p.publish, err = publications(in, p.image.endpoint); err != nil {
		return p, err
	}
	if p.mount, err = d.mounts(ctx, in, p.image); err != nil {
		return p, err
	}
	return p, d.networks(ctx, in.Identity, p.binding)
}

// publications answers the port mappings of a deployment: each entry of its `publish` has the address and the
// host port that core chose (D-PODMAN-5), and its guest side is the port of the endpoint of that name
// (D-PODMAN-5). Endpoints that share a guest port and transport share one publication.
func publications(in spec.RealizeInput, endpoint map[string]spec.Endpoint) ([]string, error) {
	var out []string
	written := entries(in.Body, "publish")
	for _, name := range slices.Sorted(maps.Keys(written)) {
		data, err := json.Marshal(written[name])
		if err != nil {
			return nil, err
		}
		var at struct {
			Address string
			Port    int
		}
		if err := json.Unmarshal(data, &at); err != nil || at.Address == "" || at.Port == 0 {
			return nil, callerror.Errorf("invalid", "%s publishes %s as %s, not at one address and host port", in.Identity, name, data)
		}
		guest, ok := endpoint[name]
		if !ok {
			return nil, callerror.Errorf("invalid", "%s publishes %s, and its image provides no such endpoint", in.Identity, name)
		}
		transport := guest.Transport
		if transport == "" {
			transport = "tcp" // the default of #Endpoint
		}
		out = append(out, fmt.Sprintf("%s:%d:%d/%s", at.Address, at.Port, guest.Port, transport))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// networks checks the networks of a realization against those podman has. A used one exists, since its node is
// realized first; a provided one is nobody else's; one that is provided no more has no other container on it
// (D-PODMAN-6).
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
	endpoint    map[string]spec.Endpoint
}

// readLayout reads an artifact's directory, an OCI image layout of one image (D-PODMAN-2): its user and the
// labels of its stack (D-PODMAN-2).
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
	var provide struct {
		Endpoint map[string]spec.Endpoint `json:"endpoint"`
	}
	for _, l := range []struct {
		word string
		into any
	}{{"service", &stack.Service}, {"mount", &stack.Mount}, {"provide", &provide}} {
		if said, ok := labels["ai.opencharly."+l.word]; ok {
			if err := json.Unmarshal([]byte(said), l.into); err != nil {
				return facts, callerror.Errorf("invalid", "the label ai.opencharly.%s of the image holds %q: %v", l.word, said, err)
			}
		}
	}
	facts.endpoint = provide.Endpoint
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

// An account is the image's user: its ids, which the pod's user namespace maps to the host user, and its home,
// which `~/` names (D-PODMAN-3).
type account struct {
	uid, gid int
	home     string
}

// account reads the image's user from the image's own `/etc/passwd` and `/etc/group`. It asks them only for what
// `user` does not say in numbers, and for the home only where `home` asks for it.
func (d *driver) account(ctx context.Context, id, user string, home bool) (account account, err error) {
	name, group, _ := strings.Cut(user, ":")
	if name == "" {
		name = "0"
	}
	uid, uidErr := strconv.Atoi(name)
	gid, gidErr := strconv.Atoi(group)
	account.uid, account.gid = uid, gid
	listed := home || uidErr != nil || (group == "" && uid != 0)
	named := group != "" && gidErr != nil
	if !listed && !named {
		return account, nil
	}
	container, err := d.run(ctx, "container", "create", id, "true")
	if err != nil {
		return account, err
	}
	// The scratch container goes even where the call is over.
	defer func() {
		_, removed := d.run(context.WithoutCancel(ctx), "container", "rm", container)
		err = errors.Join(err, removed)
	}()
	if listed {
		entry, err := d.entry(ctx, container, "/etc/passwd", name, 7)
		if err != nil {
			return account, err
		}
		switch {
		case entry != nil:
			if account.uid, err = strconv.Atoi(entry[2]); err != nil {
				return account, callerror.Errorf("invalid", "the uid of the image's user %s: %v", name, err)
			}
			if group == "" {
				if account.gid, err = strconv.Atoi(entry[3]); err != nil {
					return account, callerror.Errorf("invalid", "the gid of the image's user %s: %v", name, err)
				}
			}
			account.home = entry[5]
		case home:
			return account, callerror.Errorf("invalid", "the image's user %s has no home in its /etc/passwd", name)
		case uidErr != nil:
			return account, callerror.Errorf("invalid", "the image's user %s is not in its /etc/passwd", name)
		}
	}
	if named {
		entry, err := d.entry(ctx, container, "/etc/group", group, 4)
		if err != nil {
			return account, err
		}
		if entry == nil {
			return account, callerror.Errorf("invalid", "the image's group %s is not in its /etc/group", group)
		}
		if account.gid, err = strconv.Atoi(entry[2]); err != nil {
			return account, callerror.Errorf("invalid", "the gid of the image's group %s: %v", group, err)
		}
	}
	return account, nil
}

// entry is the line of a container's account file whose name or id is `key`, split into its fields, or nil.
func (d *driver) entry(ctx context.Context, container, file, key string, fields int) ([]string, error) {
	out, err := d.run(ctx, "container", "cp", container+":"+file, "-")
	if err != nil {
		return nil, err
	}
	archive := tar.NewReader(strings.NewReader(out))
	if _, err := archive.Next(); err != nil {
		return nil, callerror.Errorf("unavailable", "the %s of the image: %v", file, err)
	}
	lines := bufio.NewScanner(archive)
	for lines.Scan() {
		if f := strings.Split(lines.Text(), ":"); len(f) == fields && (f[0] == key || f[2] == key) {
			return f, nil
		}
	}
	return nil, lines.Err()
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

// mounts are the volumes core realized, each at the path of its mount point (D-PODMAN-3), read-only where it is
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
			// podman makes a volume that is missing, which no driver may (D-PODMAN-3).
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
// container (D-PODMAN-6).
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

// unprovide removes the networks of a deployment that it provides no more (D-PODMAN-6).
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
	var user account
	below := slices.ContainsFunc(p.mount, func(m mounted) bool { return strings.HasPrefix(m.path, "~/") })
	if d.rootless || below {
		if user, err = d.account(ctx, id, p.image.user, below); err != nil {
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
	if err := d.write(ctx, in.Identity, params.Record{Revision: digest, Admitted: true, Stop_timeout: duration(p.image.stopTimeout)}); err != nil {
		return none, err
	}
	// No engine that charly drives starts a deployment by itself (D-PODMAN-8).
	args := []string{"container", "create", "--name", name, "--restart", "no", "--interactive", "--tty",
		"--label", labelDeployment + "=" + string(in.Identity)}
	// A rootless pod's user is the host user (D-PODMAN-4): what the host fills a volume with is the workload's own
	// (D-PODMAN-4). Root's pods need no mapping, and podman has none for them.
	if d.rootless {
		args = append(args, "--userns", fmt.Sprintf("keep-id:uid=%d,gid=%d", user.uid, user.gid))
	}
	for _, m := range p.mount {
		args = append(args, "--mount", m.option(user.home))
	}
	for _, mapping := range p.publish {
		args = append(args, "--publish", mapping)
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
	// A pod reaches the internet when its host does, bound networks or none (D-PODMAN-2).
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
