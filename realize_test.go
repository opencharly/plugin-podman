package podman

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opencharly/plugin-podman/params"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// artifactOf builds an image with the labels of a box and answers the directory the `artifact` store would give
// for it: an OCI image layout, read-only, with its digest.
func artifactOf(t *testing.T, d *driver, labels ...string) (spec.Directory, spec.Digest) {
	t.Helper()
	ctx := context.Background()
	context_ := t.TempDir()
	file := "FROM " + image + "\n"
	for _, label := range labels {
		file += "LABEL " + label + "\n"
	}
	file += `CMD ["sleep", "300"]` + "\n"
	if err := os.WriteFile(filepath.Join(context_, "Containerfile"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, "build", "--quiet", "--format", "oci", "-t", "localhost/box", context_); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "layout")
	if _, err := d.run(ctx, "save", "--quiet", "--format", "oci-dir", "-o", dir, "localhost/box"); err != nil {
		t.Fatal(err)
	}
	digest, err := d.run(ctx, "image", "inspect", "--format", "{{.Digest}}", "localhost/box")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, "image", "rm", "localhost/box"); err != nil {
		t.Fatal(err)
	}
	return spec.Directory(dir), spec.Digest(digest)
}

// stands gives a driver the two stores of core a realization reads.
func stands(d *driver, dir spec.Directory, secrets map[spec.Name]string) {
	d.artifact = func(context.Context, spec.Digest) (spec.Directory, error) { return dir, nil }
	d.secret = func(_ context.Context, name spec.Name) (spec.Base64, error) {
		value, ok := secrets[name]
		if !ok {
			return "", callerror.Errorf("not_found", "no secret %s", name)
		}
		return spec.Base64(base64.StdEncoding.EncodeToString([]byte(value))), nil
	}
}

// inside runs a command in the container of a deployment.
func inside(t *testing.T, d *driver, identity string, command ...string) string {
	t.Helper()
	out, err := d.run(context.Background(), append([]string{"exec", containerName(spec.Ref(identity))}, command...)...)
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}

func input(identity string, digest spec.Digest) spec.RealizeInput {
	return spec.RealizeInput{Identity: spec.Ref(identity), Body: spec.Opaque{}, Binding: []spec.Binding{},
		Artifact: spec.WireArtifactRef{Form: "image", Digest: digest}}
}

func TestADeploymentIsRealizedFromItsImage(t *testing.T) {
	d := liveDriver(t)
	dir, digest := artifactOf(t, d,
		`ai.opencharly.service='{"web":{"stop_timeout":"2s"},"db":{"stop_timeout":"1s"},"job":{}}'`,
		`ai.opencharly.mount='[{"name":"data","path":"~/data","writable":true},{"name":"ro","path":"/ro","writable":false}]'`)
	stands(d, dir, map[spec.Name]string{"api-key": "s3cret"})
	data, ro := t.TempDir(), t.TempDir()
	if _, err := d.run(context.Background(), "volume", "create", "charly-test-engine"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, args := range [][]string{{"volume", "rm", "--all", "--force"}, {"secret", "rm", "--all"}} {
			if _, err := d.run(ctx, args...); err != nil {
				t.Errorf("cleaning the store: %v", err)
			}
		}
	})
	in := input("web.app", digest)
	in.Body = spec.Opaque{"mount": map[string]any{"named": map[string]any{"path": "/named", "name": "v"}}}
	in.Volume = map[string]spec.VolumePlace{"data": {Directory: spec.Directory(data)}, "ro": {Directory: spec.Directory(ro)},
		"named": {EngineVolume: "charly-test-engine"}}
	in.Binding = []spec.Binding{
		{"name": "GREETING", "env": map[string]any{"value": "hello there"}},
		{"name": "api-key", "secret": map[string]any{}},
	}
	admitted, err := d.admit(context.Background(), spec.AdmitInput(in))
	if err != nil || admitted.Revision == "" {
		t.Fatalf("admit %+v, %v", admitted, err)
	}
	if s := state(t, d, "web.app"); s != "absent" {
		t.Fatalf("admit had an effect: %s", s)
	}
	out, err := d.realize(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if at, _ := out.Venue["container"].(map[string]any); at["name"] != "web--app" {
		t.Errorf("venue %v", out.Venue)
	}
	status, err := d.status(context.Background(), spec.NodeInput{Identity: "web.app"})
	if err != nil || status.State != "running" || status.Admitted != admitted.Revision || status.Revision != "" {
		t.Errorf("status %+v, %v", status, err)
	}
	// The revision is the admitted one until `activate` makes it the active one; only that one is activated.
	other := spec.Digest("sha256:" + strings.Repeat("9", 64))
	if err := d.activate(context.Background(), spec.ActivateInput{Identity: "web.app", Revision: other}); code(err) != "conflict" {
		t.Errorf("activate of another revision: %v", err)
	}
	for range 2 { // a revision that is active already stays so
		if err := d.activate(context.Background(), spec.ActivateInput{Identity: "web.app", Revision: admitted.Revision}); err != nil {
			t.Fatal(err)
		}
		status, err = d.status(context.Background(), spec.NodeInput{Identity: "web.app"})
		if err != nil || status.Revision != admitted.Revision || status.Admitted != "" {
			t.Errorf("status of an active deployment %+v, %v", status, err)
		}
	}
	for command, want := range map[string]string{
		"echo $GREETING":                        "hello there",
		"echo $API_KEY":                         "s3cret",
		"echo x > /root/data/f && echo written": "written",
		"echo x > /named/f && echo written":     "written",
		"echo x > /ro/f 2>/dev/null || echo ro": "ro",
		"ip route | grep -c ^default":           "1",
	} {
		if got := inside(t, d, "web.app", "sh", "-c", command); got != want {
			t.Errorf("%s: %q, want %q", command, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "f")); err != nil {
		t.Errorf("the write did not reach the volume: %v", err)
	}
	kept, err := d.run(context.Background(), "container", "inspect", "--format",
		`{{.HostConfig.RestartPolicy.Name}}`, "web--app")
	if err != nil || kept != "no" {
		t.Errorf("restart: %q, %v", kept, err)
	}
	// The main process has a terminal, which is the console of the deployment (D-PODMAN-9).
	terminal, err := d.run(context.Background(), "container", "inspect", "--format", `{{.Config.Tty}} {{.Config.OpenStdin}}`, "web--app")
	if err != nil || terminal != "true true" {
		t.Errorf("terminal: %q, %v", terminal, err)
	}
	// The record says what was realized, as the schema has it.
	held, err := d.read(context.Background(), "web.app")
	admitted, admitErr := d.admit(context.Background(), spec.AdmitInput(in))
	if err != nil || admitErr != nil || held.Stop_timeout != "2s" || held.Revision != admitted.Revision {
		t.Errorf("record %+v, admitted %+v: %v, %v", held, admitted, err, admitErr)
	}

	// A second realization replaces the container; its volumes stay.
	in.Binding = []spec.Binding{}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	if status, err := d.status(context.Background(), spec.NodeInput{Identity: "web.app"}); err != nil || status.Revision != "" || status.Admitted == "" {
		t.Errorf("a second realization is active before it is activated: %+v, %v", status, err)
	}
	if got := inside(t, d, "web.app", "sh", "-c", "cat /named/f; echo ${API_KEY:-none}"); got != "x\nnone" {
		t.Errorf("after the second realization: %q", got)
	}
	if err := to(t, d, "web.app", "absent"); err != nil {
		t.Fatal(err)
	}
	if left, err := d.run(context.Background(), "secret", "ls", "--format", "{{.Name}}"); err != nil || left != "" {
		t.Errorf("secrets left: %q, %v", left, err)
	}
	if err := d.activate(context.Background(), spec.ActivateInput{Identity: "web.app", Revision: admitted.Revision}); code(err) != "not_found" {
		t.Errorf("activate of a deployment that is gone: %v", err)
	}
}

func TestANetworkIsProvidedAndUsed(t *testing.T) {
	d := liveDriver(t)
	dir, digest := artifactOf(t, d, `ai.opencharly.service='{"web":{"stop_timeout":"1s"}}'`)
	stands(d, dir, nil)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, args := range [][]string{{"container", "rm", "--all", "--force"}, {"network", "rm", "--force", "charly-test-net"}} {
			if _, err := d.run(ctx, args...); err != nil {
				t.Errorf("cleaning the store: %v", err)
			}
		}
	})
	d.global = append(d.global, "--network-config-dir", t.TempDir())
	server := input("srv", digest)
	server.Body = spec.Opaque{"provide": map[string]any{"network": map[string]any{"test-net": map[string]any{}}}}
	user := input("use", digest)
	user.Binding = []spec.Binding{{"name": "test-net", "network": map[string]any{}}}
	for _, in := range []spec.RealizeInput{server, user} {
		if _, err := d.realize(context.Background(), in, nil); err != nil {
			t.Fatal(err)
		}
	}
	inside(t, d, "srv", "sh", "-c", "mkdir /w && echo hello >/w/i && httpd -p 80 -h /w")
	if got := inside(t, d, "use", "sh", "-c", "for i in 1 2 3 4 5; do wget -qO- -T 2 http://srv/i && break; sleep 1; done"); got != "hello" {
		t.Errorf("the user of the network: %q", got)
	}
	// Every pod keeps its way out, with a bound network or with none (D-PODMAN-2).
	if _, err := d.realize(context.Background(), input("lone", digest), nil); err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{"use", "lone"} {
		if got := inside(t, d, identity, "sh", "-c", "ip route | grep -c ^default"); got != "1" {
			t.Errorf("the default routes of %s: %q", identity, got)
		}
	}
	internal, err := d.run(context.Background(), "network", "inspect", "--format", "{{.Internal}}", "charly-test-net")
	if err != nil || internal != "false" {
		t.Errorf("the network is internal: %q, %v", internal, err)
	}
	for _, identity := range []string{"use", "srv"} {
		if err := to(t, d, identity, "absent"); err != nil {
			t.Fatal(err)
		}
	}
	if there, err := d.exists(context.Background(), "network", "charly-test-net"); err != nil || there {
		t.Errorf("the network outlived its provider: %v, %v", there, err)
	}
}

func TestANetworkOfADeploymentGoesWithIt(t *testing.T) {
	d := liveDriver(t)
	dir, digest := artifactOf(t, d, `ai.opencharly.service='{"web":{"stop_timeout":"1s"}}'`)
	stands(d, dir, nil)
	d.global = append(d.global, "--network-config-dir", t.TempDir())
	t.Cleanup(func() {
		for _, args := range [][]string{{"container", "rm", "--all", "--force"}, {"network", "prune", "--force"}} {
			if _, err := d.run(context.Background(), args...); err != nil {
				t.Errorf("cleaning the store: %v", err)
			}
		}
	})
	there := func() bool {
		is, err := d.exists(context.Background(), "network", "charly-test-gone")
		if err != nil {
			t.Fatal(err)
		}
		return is
	}
	provides := spec.Opaque{"provide": map[string]any{"network": map[string]any{"test-gone": map[string]any{}}}}
	in := input("srv", digest)
	in.Body = provides
	for range 2 {
		if _, err := d.realize(context.Background(), in, nil); err != nil {
			t.Fatal(err)
		}
	}
	other := input("other", digest)
	other.Body = provides
	if _, err := d.admit(context.Background(), spec.AdmitInput(other)); code(err) != "unmet" {
		t.Errorf("admit, the network of another: %v", err)
	}
	if _, err := d.realize(context.Background(), other, nil); code(err) != "unmet" {
		t.Errorf("a second deployment provides the network of the first: %v", err)
	}
	// A node that binds the network it provides is on it once.
	in.Binding = []spec.Binding{{"name": "test-gone", "network": map[string]any{}}}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Errorf("a node bound to its own network: %v", err)
	}
	in.Binding = nil
	// While another pod is on it, it cannot be dropped, and nothing changes.
	user := input("use", digest)
	user.Binding = []spec.Binding{{"name": "test-gone", "network": map[string]any{}}}
	if _, err := d.realize(context.Background(), user, nil); err != nil {
		t.Fatal(err)
	}
	dropped := input("srv", digest)
	if _, err := d.admit(context.Background(), spec.AdmitInput(dropped)); code(err) != "unmet" {
		t.Errorf("admit, a network in use: %v", err)
	}
	if _, err := d.realize(context.Background(), dropped, nil); code(err) != "unmet" {
		t.Errorf("realize, a network in use: %v", err)
	}
	if s := state(t, d, "srv"); s != "running" {
		t.Errorf("the provider after a refusal: %s", s)
	}
	// A network podman does not have is refused before the container goes.
	missing := input("use", digest)
	missing.Binding = []spec.Binding{{"name": "nowhere", "network": map[string]any{}}}
	if _, err := d.realize(context.Background(), missing, nil); code(err) != "unmet" {
		t.Errorf("a network that is not there: %v", err)
	}
	if s := state(t, d, "use"); s != "running" {
		t.Errorf("the user after a refusal: %s", s)
	}
	if err := to(t, d, "use", "absent"); err != nil {
		t.Fatal(err)
	}
	// The next realization provides it no more.
	in.Body = spec.Opaque{}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	if there() {
		t.Error("the network outlived the realization that stopped providing it")
	}
	// A realization that failed after it made the network leaves it, and `absent` removes it without a container.
	if err := d.provide(context.Background(), "half", []string{"charly-test-gone"}); err != nil {
		t.Fatal(err)
	}
	if err := to(t, d, "half", "absent"); err != nil {
		t.Fatal(err)
	}
	if there() {
		t.Error("the network outlived `absent`")
	}
}

func TestWhatCannotBeRealizedIsRefusedBeforeAnyEffect(t *testing.T) {
	d := newDriver()
	for what, change := range map[string]func(*spec.RealizeInput){
		"inside another": func(in *spec.RealizeInput) { in.Parent = spec.VenueOutput{"container": map[string]any{}} },
		"no image":       func(in *spec.RealizeInput) { in.Artifact.Digest = "" },
	} {
		in := input("app", "sha256:0")
		change(&in)
		_, err := d.admit(context.Background(), spec.AdmitInput(in))
		if err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("admit, %s: %v", what, err)
		}
		if _, err := d.realize(context.Background(), in, nil); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("realize, %s: %v", what, err)
		}
	}
}

// One publication for each guest port: the address and host port are core's, the guest side the endpoint's.
func TestEachGuestPortIsPublishedOnce(t *testing.T) {
	endpoint := map[string]spec.Endpoint{"web": {Port: 80}, "api": {Port: 80, Transport: "tcp"}, "dns": {Port: 53, Transport: "udp"}}
	at := func(port int) map[string]any { return map[string]any{"address": "127.0.0.1", "port": port} }
	in := input("app", "sha256:0")
	in.Body = spec.Opaque{"publish": map[string]any{"web": at(41000), "api": at(41000), "dns": at(41001)}}
	got, err := publications(in, endpoint)
	if want := []string{"127.0.0.1:41000:80/tcp", "127.0.0.1:41001:53/udp"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("publications %v, %v, want %v", got, err, want)
	}
	for what, c := range map[string]struct {
		name  string
		entry any
	}{
		"its image provides no such endpoint": {"gone", at(41000)},
		"not at one address and host port":    {"web", map[string]any{"address": "127.0.0.1"}},
		"as {\"port\":41000}":                 {"web", map[string]any{"port": 41000}},
		`"port":"auto"`:                       {"web", map[string]any{"address": "127.0.0.1", "port": "auto"}},
	} {
		in.Body = spec.Opaque{"publish": map[string]any{c.name: c.entry}}
		if _, err := publications(in, endpoint); code(err) != "invalid" || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// A value that has no JSON form is said, not published.
	in.Body = spec.Opaque{"publish": map[string]any{"web": func() {}}}
	if _, err := publications(in, endpoint); err == nil {
		t.Error("a publication that has no JSON form")
	}
}

// A published port of a realized pod answers on the host, also after a stop and a start.
func TestAPublishedPortAnswers(t *testing.T) {
	d := liveDriver(t)
	directory, digest := artifactOf(t, d, `ai.opencharly.provide='{"endpoint":{"web":{"port":8080}}}'`,
		`charly.test=publish`)
	d.artifact = func(context.Context, spec.Digest) (spec.Directory, error) { return directory, nil }
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	in := input("app", digest)
	at := map[string]any{"address": "127.0.0.1", "port": port}
	in.Body = spec.Opaque{"publish": map[string]any{"gone": at}}
	if _, err := d.admit(context.Background(), spec.AdmitInput(in)); code(err) != "invalid" {
		t.Errorf("admit of an endpoint the image does not provide: %v", err)
	}
	in.Body = spec.Opaque{"publish": map[string]any{"web": at}}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	// `httpd` returns once it listens, so one request answers.
	serve := func() {
		t.Helper()
		if _, err := d.run(context.Background(), "container", "exec", containerName("app"), "sh", "-c",
			"echo hello >/tmp/page && httpd -p 8080 -h /tmp"); err != nil {
			t.Fatal(err)
		}
		out, err := d.run(context.Background(), "container", "port", containerName("app"))
		if want := fmt.Sprintf("8080/tcp -> 127.0.0.1:%d", port); err != nil || strings.TrimSpace(out) != want {
			t.Errorf("podman maps %q, %v, want %q", out, err, want)
		}
		client := http.Client{Timeout: 10 * time.Second}
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/page", port))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		if closed := response.Body.Close(); err != nil || closed != nil || string(body) != "hello\n" {
			t.Errorf("the page %q, %v, %v", body, err, closed)
		}
	}
	serve()
	for _, target := range []string{"stopped", "running"} {
		if err := to(t, d, "app", target); err != nil {
			t.Fatal(err)
		}
	}
	serve()
}

// layout writes an artifact's directory by hand: an OCI image layout of one image with a user and labels.
func layout(t *testing.T, user string, labels map[string]string) spec.Directory {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, value any) {
		data, err := json.Marshal(value)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, name), data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write("blobs/sha256/config", map[string]any{"config": map[string]any{"User": user, "Labels": labels}})
	write("blobs/sha256/manifest", map[string]any{"config": map[string]any{"digest": "sha256:config"}})
	write("index.json", map[string]any{"manifests": []any{map[string]any{"digest": "sha256:manifest"}}})
	return spec.Directory(dir)
}

func TestAnArtifactThatCannotBeReadIsRefused(t *testing.T) {
	for what, labels := range map[string]map[string]string{
		"the label ai.opencharly.service":     {"ai.opencharly.service": "x"},
		"the label ai.opencharly.mount":       {"ai.opencharly.mount": "x"},
		"the label ai.opencharly.provide":     {"ai.opencharly.provide": "x"},
		"the stop_timeout of the service web": {"ai.opencharly.service": `{"web":{"stop_timeout":"soon"}}`},
	} {
		if _, err := readLayout(string(layout(t, "", labels))); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// The longest stop timeout counts, in whatever order the services are read.
	several := string(layout(t, "", map[string]string{"ai.opencharly.service": `{"a":{"stop_timeout":"1s"},"b":{"stop_timeout":"3s"},"c":{"stop_timeout":"2s"},"d":{}}`}))
	for range 50 {
		if facts, err := readLayout(several); err != nil || facts.stopTimeout != 3*time.Second {
			t.Fatalf("several services: %v, %v", facts.stopTimeout, err)
		}
	}
	facts, err := readLayout(string(layout(t, "box", map[string]string{"ai.opencharly.home": "/root"})))
	if err != nil || facts.stopTimeout != 0 || facts.user != "box" {
		t.Errorf("an image with no label of the stack: %+v, %v", facts, err)
	}
	for what, spoil := range map[string]func(string) error{
		"index.json":            func(dir string) error { return os.Remove(filepath.Join(dir, "index.json")) },
		"blobs/sha256/manifest": func(dir string) error { return os.Remove(filepath.Join(dir, "blobs/sha256/manifest")) },
		"blobs/sha256/config":   func(dir string) error { return os.Remove(filepath.Join(dir, "blobs/sha256/config")) },
		"names 0 images": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "index.json"), []byte(`{}`), 0o600)
		},
	} {
		dir := string(layout(t, "", nil))
		if err := spoil(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := readLayout(dir); code(err) != "unavailable" || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestAMountThatCannotBeMadeIsRefused(t *testing.T) {
	d := liveDriver(t)
	directory := spec.VolumePlace{Directory: spec.Directory(t.TempDir())}
	for what, c := range map[string]struct {
		path  string
		place spec.VolumePlace
	}{
		"has no absolute path":        {"data", directory},
		"takes no path with a comma":  {"/a,b", directory},
		"podman has no volume absent": {"/v", spec.VolumePlace{EngineVolume: "absent"}},
	} {
		in := input("app", "sha256:0")
		in.Body = spec.Opaque{"mount": map[string]any{"m": map[string]any{"path": c.path}}}
		in.Volume = map[string]spec.VolumePlace{"m": c.place}
		if _, err := d.mounts(context.Background(), in, imageFacts{}); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// A mount point the image says is only read is mounted so, unless the node writes `writable`.
	in := input("app", "sha256:0")
	in.Volume = map[string]spec.VolumePlace{"m": directory}
	declared := imageFacts{mount: map[string]spec.LabelMount{"m": {Name: "m", Path: "~/d"}}}
	for writable, want := range map[any]string{nil: ",target=/h/d,ro=true", true: ",target=/h/d"} {
		in.Body = spec.Opaque{}
		if writable != nil {
			in.Body = spec.Opaque{"mount": map[string]any{"m": map[string]any{"writable": writable}}}
		}
		all, err := d.mounts(context.Background(), in, declared)
		if err != nil || len(all) != 1 || !strings.HasSuffix(all[0].option("/h/"), want) {
			t.Errorf("writable %v: %+v, %v", writable, all, err)
		}
	}
}

func TestTheHomeIsThatOfTheImagesUser(t *testing.T) {
	d := liveDriver(t)
	// Only a mount point below `~/` asks for it: a user without one realizes all the same.
	dir, digest := artifactOf(t, d, "a=b\nUSER 4242")
	stands(d, dir, nil)
	in := input("homeless", digest)
	in.Volume = nil
	in.Body = spec.Opaque{}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Errorf("a user with no home and no mount below it: %v", err)
	}
	if _, err := d.run(context.Background(), "container", "rm", "--force", "homeless"); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]account{"": {0, 0, "/root"}, "nobody": {65534, 65534, "/home"},
		"65534:65534": {65534, 65534, "/home"}, "nobody:root": {65534, 0, "/home"}, "65534:7": {65534, 7, "/home"}} {
		if got, err := d.account(context.Background(), image, user, true); err != nil || got != want {
			t.Errorf("the account %q with its home: %v, %v", user, got, err)
		}
	}
	// Without a home, an id needs no entry, and numbers need no file.
	for user, want := range map[string]account{"": {}, "4242": {uid: 4242}, "7:8": {uid: 7, gid: 8},
		"65534": {65534, 65534, "/home"}, "nobody": {65534, 65534, "/home"}, "7:root": {uid: 7}, "7:nobody": {uid: 7, gid: 65534}} {
		if got, err := d.account(context.Background(), image, user, false); err != nil || got != want {
			t.Errorf("the account %q: %v, %v", user, got, err)
		}
	}
	// An id with its group asks no file of the image: it may have none.
	bare := t.TempDir()
	if err := os.WriteFile(filepath.Join(bare, "Containerfile"), []byte("FROM "+image+"\nRUN rm /etc/passwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := d.run(context.Background(), "build", "--quiet", bare)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.account(context.Background(), id, "7:8", false); err != nil || got != (account{uid: 7, gid: 8}) {
		t.Errorf("the account of an image without /etc/passwd: %v, %v", got, err)
	}
	for user, home := range map[string]bool{"stranger": false, "4242": true, "nobody:strangers": false} {
		if _, err := d.account(context.Background(), image, user, home); code(err) != "invalid" {
			t.Errorf("the account %q that the image does not have: %v", user, err)
		}
	}
	if left, err := d.run(context.Background(), "container", "ls", "--all", "--quiet"); err != nil || left != "" {
		t.Errorf("containers left: %q, %v", left, err)
	}
}

func TestABindingThatCannotBeAppliedIsAnError(t *testing.T) {
	d := liveDriver(t)
	dir, digest := artifactOf(t, d, `ai.opencharly.service='{"web":{"stop_timeout":"1s"}}'`)
	stands(d, dir, nil)
	if _, err := d.realize(context.Background(), input("app", digest), nil); err != nil {
		t.Fatal(err)
	}
	wrong := input("app", digest)
	wrong.Binding = []spec.Binding{{"name": "N", "env": map[string]any{"value": 1}}}
	if _, err := d.admit(context.Background(), spec.AdmitInput(wrong)); err == nil {
		t.Error("admit passes what realize refuses")
	}
	for what, binding := range map[string]spec.Binding{
		"has no text value": {"name": "N", "env": map[string]any{"value": 1}},
		"no secret lost":    {"name": "lost", "secret": map[string]any{}},
		"no secret gone":    {"name": "gone", "secret": map[string]any{}},
	} {
		in := input("app", digest)
		in.Binding = []spec.Binding{binding}
		var said *callerror.Error
		_, err := d.realize(context.Background(), in, nil)
		if err == nil || !strings.Contains(err.Error(), what) || !errors.As(err, &said) || said.Said.Identity != "app" {
			t.Errorf("%s: %v", what, err)
		}
	}
	// What is refused before the container goes has ended nothing.
	if s := state(t, d, "app"); s != "running" {
		t.Errorf("a realization that fails ends the container there is: %s", s)
	}
	// A name that podman itself reads moves nothing of podman.
	named := input("app", digest)
	named.Binding = []spec.Binding{{"name": "XDG_RUNTIME_DIR", "env": map[string]any{"value": "/nonexistent"}}}
	if _, err := d.realize(context.Background(), named, nil); err != nil {
		t.Errorf("a variable that podman reads: %v", err)
	}
	if got := inside(t, d, "app", "sh", "-c", "echo $XDG_RUNTIME_DIR"); got != "/nonexistent" {
		t.Errorf("the variable of the pod: %q", got)
	}
	d.secret = func(context.Context, spec.Name) (spec.Base64, error) { return "!", nil }
	if _, err := d.value(context.Background(), "bad"); code(err) != "internal" {
		t.Errorf("a value that is not base64: %v", err)
	}
	d.artifact = func(context.Context, spec.Digest) (spec.Directory, error) {
		return "", callerror.Errorf("not_found", "no artifact")
	}
	if _, err := d.realize(context.Background(), input("app", digest), nil); code(err) != "not_found" {
		t.Errorf("an image the store does not hold: %v", err)
	}
}

func TestOnlyTheDeploymentsSecretsAreForgotten(t *testing.T) {
	d := liveDriver(t)
	stands(d, "", map[spec.Name]string{"k": "v"})
	t.Cleanup(func() {
		if _, err := d.run(context.Background(), "secret", "rm", "--all"); err != nil {
			t.Errorf("cleaning the store: %v", err)
		}
	})
	for _, identity := range []spec.Ref{"web", "web.proxy"} {
		if err := d.keep(context.Background(), identity, "k", "v"); err != nil {
			t.Fatal(err)
		}
	}
	// `absent` of a deployment that has no container removes what is left of it.
	if err := to(t, d, "web", "absent"); err != nil {
		t.Fatal(err)
	}
	left, err := d.run(context.Background(), "secret", "ls", "--format", "{{.Name}}")
	if err != nil || left != "web--proxy.k" {
		t.Errorf("secrets left: %q, %v", left, err)
	}
}

// The revision is the digest of the input (D-PODMAN-2): the same input has the same one, another input another.
func TestTheRevisionIsTheDigestOfTheInput(t *testing.T) {
	d := liveDriver(t)
	dir := layout(t, "", nil)
	of := func(change func(*spec.RealizeInput)) spec.Digest {
		in := input("app", "sha256:0")
		change(&in)
		d.artifact = func(context.Context, spec.Digest) (spec.Directory, error) { return dir, nil }
		out, err := d.admit(context.Background(), spec.AdmitInput(in))
		if err != nil || !strings.HasPrefix(string(out.Revision), "sha256:") || len(out.Revision) != 71 {
			t.Fatalf("admit %+v, %v", out, err)
		}
		return out.Revision
	}
	same := of(func(*spec.RealizeInput) {})
	if again := of(func(*spec.RealizeInput) {}); again != same {
		t.Errorf("the same input: %s and %s", same, again)
	}
	for what, change := range map[string]func(*spec.RealizeInput){
		"another image":   func(in *spec.RealizeInput) { in.Artifact.Digest = "sha256:1" },
		"another binding": func(in *spec.RealizeInput) { in.Binding = []spec.Binding{{"name": "A"}} },
		"another body":    func(in *spec.RealizeInput) { in.Body = spec.Opaque{"a": "b"} },
	} {
		if other := of(change); other == same {
			t.Errorf("%s has the revision %s too", what, other)
		}
	}
}

// The record is the plugin's own shape, and every wait it writes is a `#Duration`.
func TestTheRecordIsTheSchemas(t *testing.T) {
	v, err := sdk.NewSchemaValidator(os.DirFS("."), "schema")
	if err != nil {
		t.Fatal(err)
	}
	revision := spec.Digest("sha256:" + strings.Repeat("1", 64))
	for wait, want := range map[time.Duration]spec.Duration{
		0: "", 2 * time.Second: "2s", 90 * time.Second: "90s", 1500 * time.Millisecond: "1500ms", 2 * time.Hour: "7200s",
	} {
		said := duration(wait)
		if said != want {
			t.Errorf("%v: %q, want %q", wait, said, want)
		}
		if err := v.Validate("#Record", params.Record{Revision: revision, Stop_timeout: said}); err != nil {
			t.Errorf("%v: %v", wait, err)
		}
	}
	if v.Validate("#Record", params.Record{}) == nil {
		t.Error("a record without a revision")
	}
}

// A realization whose record cannot be written starts nothing.
func TestARecordThatCannotBeWrittenStartsNothing(t *testing.T) {
	d := liveDriver(t)
	dir, digest := artifactOf(t, d)
	stands(d, dir, nil)
	d.write = func(context.Context, spec.Ref, params.Record) error {
		return callerror.Errorf("unavailable", "the state root is full")
	}
	if _, err := d.realize(context.Background(), input("app", digest), nil); code(err) != "unavailable" {
		t.Errorf("realize: %v", err)
	}
	if s := state(t, d, "app"); s != "absent" {
		t.Errorf("after it: %s", s)
	}
}

func TestAVolumeIsTheHostUsersAndTheBoxUsers(t *testing.T) {
	d := liveDriver(t)
	for _, user := range []string{"2000:2000", "0:0"} {
		dir, digest := artifactOf(t, d, "a=b\nUSER "+user)
		stands(d, dir, nil)
		data := t.TempDir()
		if err := os.WriteFile(filepath.Join(data, "filled"), []byte("host\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		in := input("owner", digest)
		in.Body = spec.Opaque{"mount": map[string]any{"data": map[string]any{"path": "/data", "name": "v"}}}
		in.Volume = map[string]spec.VolumePlace{"data": {Directory: spec.Directory(data)}}
		if _, err := d.realize(context.Background(), in, nil); err != nil {
			t.Fatal(err)
		}
		if got := inside(t, d, "owner", "sh", "-c", "echo box >>/data/filled && echo new >/data/made && id -u"); got != strings.Split(user, ":")[0] {
			t.Errorf("the box user %s writes what the host filled: %q", user, got)
		}
		// The host user still writes what the box made.
		if err := os.WriteFile(filepath.Join(data, "made"), []byte("host\n"), 0o644); err != nil {
			t.Errorf("the host user writes what %s made: %v", user, err)
		}
		if _, err := d.run(context.Background(), "container", "rm", "--force", "owner"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRootsPodsGetNoUserNamespace(t *testing.T) {
	d := liveDriver(t)
	d.rootless = false
	dir, digest := artifactOf(t, d, "a=b\nUSER 4242")
	stands(d, dir, nil)
	in := input("rootful", digest)
	in.Body = spec.Opaque{}
	if _, err := d.realize(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	if got := inside(t, d, "rootful", "cat", "/proc/self/uid_map"); strings.Fields(got)[0] != "0" || strings.Fields(got)[1] != strconv.Itoa(os.Getuid()) {
		t.Errorf("the mapping of the pod: %q", got)
	}
	// A mount point below `~/` still asks the image for the user's home.
	in.Body = spec.Opaque{"mount": map[string]any{"data": map[string]any{"path": "~/data", "name": "v"}}}
	in.Volume = map[string]spec.VolumePlace{"data": {Directory: spec.Directory(t.TempDir())}}
	if _, err := d.realize(context.Background(), in, nil); code(err) != "invalid" {
		t.Errorf("a user with no home: %v", err)
	}
}
