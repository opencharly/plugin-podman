package podman

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/callerror"
	"github.com/opencharly/spec/spec"
)

// into copies an archive into a directory of a deployment.
func into(d *driver, identity, directory string, archive io.Reader) error {
	return d.copy(context.Background(), spec.CopyInput{Identity: spec.Ref(identity), Into: spec.AbsPath(directory)}, sdk.Terminal{Input: archive})
}

// from copies a path of a deployment and answers the entries of its archive, each with its mode and content. The input of
// the call never ends, as that of a caller who waits for the archive.
func from(t *testing.T, d *driver, identity, path string) ([]string, error) {
	t.Helper()
	open, end := io.Pipe()
	t.Cleanup(func() { _ = end.Close() }) // it never fails
	var out bytes.Buffer
	if err := d.copy(context.Background(), spec.CopyInput{Identity: spec.Ref(identity), From: spec.AbsPath(path)}, sdk.Terminal{Input: open, Output: &out}); err != nil {
		return nil, err
	}
	var entries []string
	for archive := tar.NewReader(&out); ; {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			slices.Sort(entries)
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(archive)
		if err != nil {
			return nil, err
		}
		entries = append(entries, strings.TrimSpace(h.Name+" "+h.FileInfo().Mode().String()+" "+h.Linkname+string(content)))
	}
}

// siteArchive is an archive of the directory site with a file and a link to it.
func siteArchive(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	archive := tar.NewWriter(&out)
	for _, h := range []tar.Header{
		{Name: "site/", Typeflag: tar.TypeDir, Mode: 0o750},
		{Name: "site/index", Typeflag: tar.TypeReg, Mode: 0o640, Size: 5},
		{Name: "site/link", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: "index"},
	} {
		if err := archive.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte("hello")[:h.Size]); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestACopyGoesBothWaysAndStartsNothing (D-PODMAN-9): with a deployment that is stopped and with one that runs.
func TestACopyGoesBothWaysAndStartsNothing(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "files", "sleep", "300")
	want := []string{"site/ drwxr-x---", "site/index -rw-r----- hello", "site/link Lrwxrwxrwx index"}
	for _, is := range []string{"stopped", "running"} {
		if err := to(t, d, "files", is); err != nil {
			t.Fatal(err)
		}
		if err := into(d, "files", "/tmp", bytes.NewReader(siteArchive(t))); err != nil {
			t.Fatalf("into a deployment that is %s: %v", is, err)
		}
		if got, err := from(t, d, "files", "/tmp/site"); err != nil || !slices.Equal(got, want) {
			t.Errorf("from a deployment that is %s: %q, %v, want %q", is, got, err, want)
		}
		if now := state(t, d, "files"); now != is {
			t.Errorf("a deployment that was %s is %s after the copies", is, now)
		}
	}
	if out := inside(t, d, "files", "cat", "/tmp/site/link"); out != "hello" {
		t.Errorf("the deployment reads %q", out)
	}
}

// TestACopyOfWhatIsNotThere (D-PODMAN-9): what is not there is `not_found`, and nothing makes it.
func TestACopyOfWhatIsNotThere(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "files", "true")
	whole := siteArchive(t)
	_, missing := from(t, d, "files", "/gone")
	_, unrealized := from(t, d, "nothing", "/etc")
	for says, err := range map[string]error{
		"files has no directory /gone":       into(d, "files", "/gone", bytes.NewReader(whole)),
		"files has no directory /etc/passwd": into(d, "files", "/etc/passwd", bytes.NewReader(whole)),
		"files has no /gone":                 missing,
		"nothing is not realized":            unrealized,
	} {
		var said *callerror.Error
		if code(err) != "not_found" || !strings.Contains(err.Error(), says) || !errors.As(err, &said) || said.Said.Identity == "" {
			t.Errorf("want not_found and %q of a named deployment, got %v", says, err)
		}
	}
	if _, err := from(t, d, "files", "/gone"); code(err) != "not_found" {
		t.Errorf("the copy into /gone made it: %v", err)
	}
}

// TestACopyThatBreaksOffFails: podman itself ends without an error when an archive is cut off.
func TestACopyThatBreaksOffFails(t *testing.T) {
	d := liveDriver(t)
	create(t, d, "files", "true")
	for _, size := range []int{512, 700} { // at the end of the first entry, which podman takes for a whole archive, and in the second
		err := into(d, "files", "/tmp", io.MultiReader(bytes.NewReader(siteArchive(t)[:size]), broken{}))
		if want := "files: unavailable: podman cp: the caller went away"; err == nil || err.Error() != want {
			t.Errorf("a copy that breaks off after %d bytes: %v, want %s", size, err, want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := io.MultiReader(bytes.NewReader(siteArchive(t)[:512]), broken{then: cancel}) // the call ends, and its input with it
	if err := d.copy(ctx, spec.CopyInput{Identity: "files", Into: "/tmp"}, sdk.Terminal{Input: ended}); !errors.Is(err, context.Canceled) {
		t.Errorf("a copy whose call has ended: %v", err)
	}
}

// broken is an input that does not end but fails.
type broken struct{ then func() }

func (b broken) Read([]byte) (int, error) {
	if b.then != nil {
		b.then()
	}
	return 0, errors.New("the caller went away")
}
