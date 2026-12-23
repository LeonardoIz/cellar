package blobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func digestOf(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func readAll(t *testing.T, s *Store, digest string) []byte {
	t.Helper()
	f, err := s.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func assertStagingEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "blobs", "staging"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging not cleaned: %d entries", len(entries))
	}
}

func assertNoBlobs(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected published blobs: %d", len(entries))
	}
}

func TestPutAndOpen(t *testing.T) {
	s, dir := open(t)
	for _, content := range [][]byte{{}, []byte("hello"), bytes.Repeat([]byte{7}, 1<<20)} {
		b, err := s.Put(context.Background(), bytes.NewReader(content), int64(len(content))+1)
		if err != nil {
			t.Fatal(err)
		}
		if b.Digest != digestOf(content) || b.Size != int64(len(content)) {
			t.Fatalf("got %+v for %d bytes", b, len(content))
		}
		if got := readAll(t, s, b.Digest); !bytes.Equal(got, content) {
			t.Fatal("content mismatch")
		}
		info, err := os.Stat(filepath.Join(dir, "blobs", "sha256", b.Digest))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o400 {
			t.Fatalf("blob mode %o, want 400", perm)
		}
	}
	for _, d := range []string{"blobs", "blobs/sha256", "blobs/staging"} {
		info, err := os.Stat(filepath.Join(dir, d))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("%s mode %o, want 700", d, perm)
		}
	}
	assertStagingEmpty(t, dir)
}

func TestSizeLimit(t *testing.T) {
	s, dir := open(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, strings.NewReader("abc"), 3); err != nil {
		t.Fatalf("exact limit: %v", err)
	}
	if b, err := s.Put(ctx, strings.NewReader("abc"), math.MaxInt64); err != nil || b.Size != 3 {
		t.Fatalf("maximum limit: %+v, %v", b, err)
	}
	if _, err := s.Put(ctx, strings.NewReader("abcd"), 3); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over limit: got %v", err)
	}
	for _, limit := range []int64{0, -1} {
		if _, err := s.Put(ctx, strings.NewReader(""), limit); err == nil {
			t.Fatalf("limit %d accepted", limit)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	if len(entries) != 1 {
		t.Fatalf("want only the exact-limit blob, got %d", len(entries))
	}
	assertStagingEmpty(t, dir)
}

type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n > 0 {
		f.n--
		return copy(p, "partial"), nil
	}
	return 0, errors.New("boom")
}

func TestFailingReader(t *testing.T) {
	s, dir := open(t)
	if _, err := s.Put(context.Background(), &failingReader{n: 3}, 1<<20); err == nil || err.Error() != "boom" {
		t.Fatalf("got %v", err)
	}
	assertNoBlobs(t, dir)
	assertStagingEmpty(t, dir)
}

// cancelAfter cancels the context after the first read.
type cancelAfter struct{ cancel context.CancelFunc }

func (c cancelAfter) Read(p []byte) (int, error) { c.cancel(); return copy(p, "x"), nil }

func TestCancellation(t *testing.T) {
	s, dir := open(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := s.Put(ctx, cancelAfter{cancel}, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-stream: got %v", err)
	}
	if _, err := s.Put(ctx, strings.NewReader("x"), 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled: got %v", err)
	}
	assertNoBlobs(t, dir)
	assertStagingEmpty(t, dir)
}

func TestConcurrentIdenticalPuts(t *testing.T) {
	s, dir := open(t)
	content := bytes.Repeat([]byte("cellar"), 50_000)
	want := digestOf(content)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := s.Put(context.Background(), bytes.NewReader(content), int64(len(content)))
			if err == nil && b.Digest != want {
				err = errors.New("wrong digest " + b.Digest)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(readAll(t, s, want), content) {
		t.Fatal("content mismatch")
	}
	assertStagingEmpty(t, dir)
}

func TestExistingBlobNotOverwritten(t *testing.T) {
	s, dir := open(t)
	content := []byte("immutable")
	b, err := s.Put(context.Background(), bytes.NewReader(content), 100)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "blobs", "sha256", b.Digest)
	before, _ := os.Stat(path)
	if _, err := s.Put(context.Background(), bytes.NewReader(content), 100); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("published blob was replaced")
	}
}

func TestInvalidDigest(t *testing.T) {
	s, _ := open(t)
	valid := digestOf(nil)
	for _, d := range []string{"", "abc", strings.ToUpper(valid), valid + "0", valid[:63] + "g",
		"../" + valid[3:], "staging", "/etc/passwd"} {
		if _, err := s.Open(d); !errors.Is(err, ErrInvalidDigest) {
			t.Fatalf("%q: got %v", d, err)
		}
	}
	if _, err := s.Open(valid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing blob: got %v", err)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	s, dir := open(t)
	b, err := s.Put(context.Background(), strings.NewReader("durable"), 100)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s2, b.Digest); string(got) != "durable" {
		t.Fatalf("got %q", got)
	}
}

func TestPublishFailureCleansStaging(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, dir := open(t)
	objects := filepath.Join(dir, "blobs", "sha256")
	if err := os.Chmod(objects, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(objects, 0o700) })
	if _, err := s.Put(context.Background(), strings.NewReader("x"), 10); err == nil {
		t.Fatal("expected publish failure")
	}
	assertStagingEmpty(t, dir)
	assertNoBlobs(t, dir)
}
