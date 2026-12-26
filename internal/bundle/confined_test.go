package bundle

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLoadRequiresTheExactTree(t *testing.T) {
	_, plain, _ := exported(t)
	blob := blobPath(digest([]byte("second bytes")))
	mkdir := func(p string) error { return os.Mkdir(p, 0o700) }
	file := func(p string) error { return os.WriteFile(p, nil, 0o600) }
	fifo := func(p string) error { return syscall.Mkfifo(p, 0o600) }
	link := func(p string) error { return os.Symlink(filepath.Join(plain, blob), p) }
	for name, c := range map[string]struct {
		rel  string
		put  func(string) error // what takes the place of rel
		want string
	}{
		"extra file":           {"blobs/extra", file, "unexpected entry blobs/extra"},
		"extra directory":      {"objects/extra", mkdir, "unexpected entry objects/extra"},
		"extra link":           {"extra", link, "unexpected entry extra"},
		"extra fifo":           {"blobs/sha256/extra", fifo, "unexpected entry blobs/sha256/extra"},
		"missing file":         {blob, nil, "1 listed files or directories are missing"},
		"link for a file":      {blob, link, "unexpected entry " + blob},
		"directory for a file": {blob, mkdir, "unexpected entry " + blob},
		"fifo for a file":      {blob, fifo, "unexpected entry " + blob},
		"file for a directory": {"blobs", file, "unexpected entry blobs"},
		"link for a directory": {"blobs", link, "unexpected entry blobs"},
		"linked manifest":      {manifestPath, link, "open manifest.json: "},
		"manifest directory":   {manifestPath, mkdir, "manifest.json is not a regular file"},
		"manifest fifo":        {manifestPath, fifo, "manifest.json is not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, plain)
			p := filepath.Join(dir, c.rel)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if c.put != nil {
				if err := c.put(p); err != nil {
					t.Fatal(err)
				}
			}
			b, err := Load(context.Background(), dir)
			if err == nil {
				b.Close()
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want ErrInvalid with %q", err, c.want)
			}
		})
	}
}

// swap moves dir away and leaves a link to it in its place, returning where it went.
func swap(t *testing.T, dir string) string {
	t.Helper()
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, dir); err != nil {
		t.Fatal(err)
	}
	return moved
}

func TestLoadedBundleSurvivesSwappedDirectories(t *testing.T) {
	_, plain, _ := exported(t)
	ctx := context.Background()
	dir := clone(t, plain)
	b := must(Load(ctx, dir))
	defer b.Close()
	blob := digest([]byte("second bytes"))

	// The root stays the directory that was opened, wherever its name points now.
	moved := swap(t, dir)
	r := must(b.OpenBlob(ctx, blob))
	defer r.Close()
	if data := must(io.ReadAll(r)); string(data) != "second bytes" {
		t.Fatalf("read %q", data)
	}
	swap(t, filepath.Join(moved, "blobs"))
	if _, err := b.OpenBlob(ctx, blob); !errors.Is(err, ErrInvalid) {
		t.Fatalf("read through a swapped directory: %v", err)
	}
}

func TestOpenBeneathRefusesEscapes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "outside"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "root"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := must(os.Open(filepath.Join(dir, "root")))
	defer root.Close()
	for _, rel := range []string{"../outside", filepath.Join(dir, "outside")} {
		if f, err := OpenBeneath(int(root.Fd()), rel, 0, bad); !errors.Is(err, ErrInvalid) {
			f.Close()
			t.Fatalf("%s: err = %v, want ErrInvalid", rel, err)
		}
	}
}

// hookContext calls hook with the number of each Err check, which CheckTree makes after
// opening a directory and before reading it.
type hookContext struct {
	context.Context
	checks int
	hook   func(check int)
}

func (c *hookContext) Err() error {
	c.checks++
	c.hook(c.checks)
	return c.Context.Err()
}

func TestCheckTreeDuringTheWalk(t *testing.T) {
	want := map[string]bool{"a": true, "a/f": false, "b": true, "b/f": false}
	setup := func(t *testing.T) (string, int) {
		dir := t.TempDir()
		for _, d := range []string{"a", "b"} {
			if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, d, "f"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fd := must(unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0))
		t.Cleanup(func() { unix.Close(fd) })
		return dir, fd
	}
	t.Run("directory swapped once listed", func(t *testing.T) {
		dir, fd := setup(t)
		ctx := &hookContext{Context: context.Background(), hook: func(check int) {
			if check == 2 { // inside the first directory, with the second listed but not open
				swap(t, filepath.Join(dir, "a"))
				swap(t, filepath.Join(dir, "b"))
			}
		}}
		if err := CheckTree(ctx, fd, want, bad); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), ": open ") {
			t.Fatalf("err = %v, want a refused open", err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		_, fd := setup(t)
		inner, cancel := context.WithCancel(context.Background())
		ctx := &hookContext{Context: inner, hook: func(check int) {
			if check == 2 {
				cancel()
			}
		}}
		if err := CheckTree(ctx, fd, want, bad); !errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v, want only cancellation", err)
		}
	})
}
