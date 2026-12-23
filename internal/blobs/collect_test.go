package blobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// t0 is a fixed synthetic clock; tests age files relative to it with os.Chtimes.
var t0 = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

func age(t *testing.T, path string, d time.Duration) {
	t.Helper()
	if err := os.Chtimes(path, t0.Add(-d), t0.Add(-d)); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, data string, d time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	age(t, path, d)
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// refs is a referenced callback backed by a set.
type refs struct {
	mu    sync.Mutex
	set   map[string]bool
	calls int
}

func (r *refs) add(d string) { r.mu.Lock(); r.set[d] = true; r.mu.Unlock() }

func (r *refs) fn(_ context.Context, d string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.set[d], nil
}

func newRefs(ds ...string) *refs {
	r := &refs{set: map[string]bool{}}
	for _, d := range ds {
		r.add(d)
	}
	return r
}

func put(t *testing.T, s *Store, data string) string {
	t.Helper()
	b, err := s.Put(context.Background(), bytes.NewReader([]byte(data)), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return b.Digest
}

func TestCollectAgeBoundary(t *testing.T) {
	s, dir := open(t)
	obj := func(d string) string { return filepath.Join(dir, "blobs", "sha256", d) }
	stg := func(n string) string { return filepath.Join(dir, "blobs", "staging", n) }

	atGrace, overGrace, future := put(t, s, "a"), put(t, s, "b"), put(t, s, "c")
	age(t, obj(atGrace), Grace)
	age(t, obj(overGrace), Grace+time.Second)
	age(t, obj(future), -time.Hour) // clock skew: never old enough
	writeFile(t, stg("put-1"), "x", Grace)
	writeFile(t, stg("put-22"), "yy", Grace+time.Second)

	st, err := s.Collect(context.Background(), t0, newRefs().fn)
	if err != nil {
		t.Fatal(err)
	}
	if st != (Stats{Blobs: 1, Staging: 1, Bytes: 3}) {
		t.Fatalf("stats %+v", st)
	}
	if !exists(t, obj(atGrace)) || exists(t, obj(overGrace)) || !exists(t, obj(future)) ||
		!exists(t, stg("put-1")) || exists(t, stg("put-22")) {
		t.Fatal("wrong files removed at the grace boundary")
	}
}

func TestCollectKeepsReferencedBlobs(t *testing.T) {
	s, dir := open(t)
	// Any revision may reference a digest: old versions and other projects' duplicates
	// all resolve to one blob, and one reference is enough to keep it.
	kept, orphan := put(t, s, "old revision, shared across projects"), put(t, s, "orphan")
	for _, d := range []string{kept, orphan} {
		age(t, filepath.Join(dir, "blobs", "sha256", d), 30*24*time.Hour)
	}
	r := newRefs(kept)
	st, err := s.Collect(context.Background(), t0, r.fn)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blobs != 1 || !bytes.Equal(readAll(t, s, kept), []byte("old revision, shared across projects")) {
		t.Fatalf("stats %+v", st)
	}
	if _, err := s.Open(orphan); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("orphan: %v", err)
	}
	// Young blobs are not even looked up.
	calls := r.calls
	put(t, s, "fresh")
	if _, err := s.Collect(context.Background(), time.Now(), r.fn); err != nil || r.calls != calls {
		t.Fatalf("young blob looked up: %v, %d calls", err, r.calls-calls)
	}
}

func TestCollectLeavesUnrelatedFilesAndSymlinks(t *testing.T) {
	s, dir := open(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "precious")
	writeFile(t, target, "do not touch", 90*24*time.Hour)
	digest := digestOf([]byte("linked"))

	objects, staging := filepath.Join(dir, "blobs", "sha256"), filepath.Join(dir, "blobs", "staging")
	var keep []string
	for _, p := range []string{
		filepath.Join(objects, "notes.txt"),
		filepath.Join(objects, digestOf([]byte("x"))[:63]),
		filepath.Join(objects, strings.ToUpper(digestOf([]byte("upper")))),
		filepath.Join(objects, digest+".tmp"),
		filepath.Join(staging, "put-"),
		filepath.Join(staging, "put-12a"),
		filepath.Join(staging, "other-1"),
		filepath.Join(dir, "blobs", "stray"),
		filepath.Join(dir, "cellar.db"),
	} {
		writeFile(t, p, "unrelated", 90*24*time.Hour)
		keep = append(keep, p)
	}
	sub := filepath.Join(objects, digestOf([]byte("dir")))
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	keep = append(keep, sub)
	for _, link := range []string{filepath.Join(objects, digest), filepath.Join(staging, "put-7")} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, link)
	}
	keep = append(keep, target)

	st, err := s.Collect(context.Background(), t0, newRefs().fn)
	if err != nil || st != (Stats{}) {
		t.Fatalf("%+v %v", st, err)
	}
	for _, p := range keep {
		if !exists(t, p) {
			t.Errorf("removed %s", p)
		}
	}
	if b, _ := os.ReadFile(target); string(b) != "do not touch" {
		t.Fatal("symlink target changed")
	}
}

func TestCollectRefusesSymlinkedStoreDirectory(t *testing.T) {
	s, dir := open(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "put-1")
	writeFile(t, victim, "outside the store", 90*24*time.Hour)
	staging := filepath.Join(dir, "blobs", "staging")
	if err := os.Remove(staging); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, staging); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Collect(context.Background(), t0, newRefs().fn); err == nil {
		t.Fatal("collected through a symlinked directory")
	}
	if !exists(t, victim) {
		t.Fatal("removed a file outside the store")
	}
}

func TestCollectFailsClosed(t *testing.T) {
	s, dir := open(t)
	var ds []string
	for i := range 5 {
		d := put(t, s, fmt.Sprint("orphan ", i))
		age(t, filepath.Join(dir, "blobs", "sha256", d), 48*time.Hour)
		ds = append(ds, d)
	}
	boom := errors.New("database unavailable")
	st, err := s.Collect(context.Background(), t0, func(context.Context, string) (bool, error) { return false, boom })
	if !errors.Is(err, boom) || st.Blobs != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	for _, d := range ds {
		if _, err := s.Open(d); err != nil {
			t.Fatalf("blob removed after a lookup error: %v", err)
		}
	}

	stg := filepath.Join(dir, "blobs", "staging", "put-9")
	writeFile(t, stg, "x", 48*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Collect(ctx, t0, newRefs().fn); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled collection: %v", err)
	}
	if !exists(t, stg) {
		t.Fatal("cancelled collection removed a file")
	}
}

func TestHoldExcludesCollectionAcrossHandles(t *testing.T) {
	s1, dir := open(t)
	s2, err := Open(dir) // a second handle, as another process would have
	if err != nil {
		t.Fatal(err)
	}
	d := put(t, s1, "orphan")
	path := filepath.Join(dir, "blobs", "sha256", d)
	age(t, path, 48*time.Hour)

	ctx := context.Background()
	r1, err := s1.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s2.Hold(ctx) // shared holders do not exclude each other
	if err != nil {
		t.Fatal(err)
	}
	r1()
	for _, s := range []*Store{s1, s2} {
		if _, err := s.Collect(ctx, t0, newRefs().fn); !errors.Is(err, ErrBusy) {
			t.Fatalf("collection with a holder (a backup, say): %v", err)
		}
	}
	if !exists(t, path) {
		t.Fatal("removed while held")
	}
	r2()
	if st, err := s2.Collect(ctx, t0, newRefs().fn); err != nil || st.Blobs != 1 {
		t.Fatalf("%+v %v", st, err)
	}

	// A holder waits while a collection holds the lock exclusively, and honours its context.
	f, err := os.OpenFile(filepath.Join(dir, "blobs", "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s1.Hold(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hold during collection: %v", err)
	}
	time.AfterFunc(30*time.Millisecond, func() { f.Close() })
	release, err := s1.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// An old orphan keeps its modification time when a write reuses it, so only the lock,
// not the grace period, protects it between Put and commit.
func TestCollectSparesReusedOldOrphan(t *testing.T) {
	s, dir := open(t)
	d := put(t, s, "reused")
	path := filepath.Join(dir, "blobs", "sha256", d)
	age(t, path, 365*24*time.Hour)
	r := newRefs()

	ctx := context.Background()
	release, err := s.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := put(t, s, "reused"); got != d {
		t.Fatal("digest changed")
	}
	if fi, _ := os.Stat(path); !fi.ModTime().Equal(t0.Add(-365 * 24 * time.Hour)) {
		t.Fatal("reuse changed the modification time; this test no longer covers the race")
	}
	if _, err := s.Collect(ctx, t0, r.fn); !errors.Is(err, ErrBusy) {
		t.Fatalf("collected during a write: %v", err)
	}
	r.add(d) // commit
	release()
	if st, err := s.Collect(ctx, t0, r.fn); err != nil || st.Blobs != 0 || !exists(t, path) {
		t.Fatalf("%+v %v", st, err)
	}
}

// Writers and collectors race on old orphans; every committed digest must survive.
func TestConcurrentReuseAndCollection(t *testing.T) {
	s, dir := open(t)
	other, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const n = 40
	contents := make([]string, n)
	for i := range contents {
		contents[i] = fmt.Sprint("content ", i)
		age(t, filepath.Join(dir, "blobs", "sha256", put(t, s, contents[i])), 48*time.Hour)
	}
	r := newRefs()
	stg := filepath.Join(dir, "blobs", "staging", "put-9")
	writeFile(t, stg, "x", 48*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	var collectors sync.WaitGroup
	for range 2 {
		collectors.Add(1)
		go func() {
			defer collectors.Done()
			for ctx.Err() == nil {
				if _, err := other.Collect(ctx, t0, r.fn); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, context.Canceled) {
					t.Error(err)
					return
				}
			}
		}()
	}
	var writers sync.WaitGroup
	for i := range contents {
		writers.Add(1)
		go func() {
			defer writers.Done()
			release, err := s.Hold(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			b, err := s.Put(context.Background(), bytes.NewReader([]byte(contents[i])), 1<<20)
			if err != nil {
				t.Error(err)
				return
			}
			r.add(b.Digest)
		}()
	}
	writers.Wait()
	cancel()
	collectors.Wait()
	for _, c := range contents {
		if !bytes.Equal(readAll(t, s, digestOf([]byte(c))), []byte(c)) {
			t.Fatal("committed blob lost")
		}
	}
}

// oldFiles places an old staging file and an old blob-named file under root, as a store would hold them.
func oldFiles(t *testing.T, root string) []string {
	t.Helper()
	var ps []string
	for _, p := range []string{filepath.Join(root, "staging", "put-1"), filepath.Join(root, "sha256", digestOf([]byte("o")))} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, p, "outside the store", 90*24*time.Hour)
		ps = append(ps, p)
	}
	return ps
}

func TestCollectRefusesReplacedStoreDirectories(t *testing.T) {
	for _, name := range []string{"blobs", "blobs/sha256", "blobs/staging"} {
		t.Run(name, func(t *testing.T) {
			s, dir := open(t)
			outside := t.TempDir()
			victims := oldFiles(t, outside)
			// The replacement link points at a directory shaped like the one it replaces.
			target := outside
			if name != "blobs" {
				target = filepath.Join(outside, filepath.Base(name))
			}
			p := filepath.Join(dir, name)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Collect(context.Background(), t0, newRefs().fn); err == nil {
				t.Fatal("collected through a symlinked directory")
			}
			if name == "blobs" {
				if _, err := s.Hold(context.Background()); err == nil {
					t.Fatal("locked through a symlinked blobs directory")
				}
				if exists(t, filepath.Join(outside, "lock")) {
					t.Fatal("created a lock outside the store")
				}
			}
			for _, v := range victims {
				if !exists(t, v) {
					t.Fatalf("removed %s outside the store", v)
				}
			}
		})
	}
}

func TestLockRefusesSymlink(t *testing.T) {
	s, dir := open(t)
	outside := filepath.Join(t.TempDir(), "target")
	lock := filepath.Join(dir, "blobs", "lock")
	os.Remove(lock)
	if err := os.Symlink(outside, lock); err != nil { // dangling: O_CREAT must not create the target
		t.Fatal(err)
	}
	if _, err := s.Hold(context.Background()); err == nil {
		t.Fatal("held a symlinked lock")
	}
	if _, err := s.Collect(context.Background(), t0, newRefs().fn); err == nil {
		t.Fatal("collected under a symlinked lock")
	}
	if exists(t, outside) {
		t.Fatal("created the lock target outside the store")
	}
}

func TestOpenRejectsUnsafeLayout(t *testing.T) {
	for _, name := range []string{"blobs", "blobs/sha256", "blobs/staging"} {
		t.Run(name, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, p); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); err == nil {
				t.Fatal("opened a store through a symlink")
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Fatalf("created %v outside the store", entries)
			}
		})
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "blobs"), "not a directory", 0)
	if _, err := Open(dir); err == nil {
		t.Fatal("opened a store whose blobs is a file")
	}
}

func TestCollectNilReferencedRemovesNothing(t *testing.T) {
	s, dir := open(t)
	d := put(t, s, "orphan")
	keep := []string{filepath.Join(dir, "blobs", "sha256", d), filepath.Join(dir, "blobs", "staging", "put-3")}
	age(t, keep[0], 90*24*time.Hour)
	writeFile(t, keep[1], "x", 90*24*time.Hour)
	if st, err := s.Collect(context.Background(), t0, nil); err == nil || st != (Stats{}) {
		t.Fatalf("%+v %v", st, err)
	}
	for _, p := range keep {
		if !exists(t, p) {
			t.Fatalf("removed %s", p)
		}
	}
}
