// Package blobs stores private, immutable, content-addressed bytes under a Cellar data directory.
//
// Layout: <dir>/blobs/sha256/<64 lowercase hex> for published blobs,
// <dir>/blobs/staging for in-progress writes on the same filesystem and
// <dir>/blobs/lock, the advisory lock that coordinates writers with collection.
package blobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var (
	// ErrTooLarge means the reader produced more bytes than the caller allowed.
	ErrTooLarge = errors.New("blobs: content exceeds size limit")
	// ErrInvalidDigest means a digest is not 64 lowercase hex characters.
	ErrInvalidDigest = errors.New("blobs: invalid digest")
	// ErrBusy means another holder of the store lock prevented collection.
	ErrBusy = errors.New("blobs: store is in use")
)

// Grace is how old an unreferenced blob or staging file must be before Collect removes it.
const Grace = 24 * time.Hour

// Blob identifies stored content by its SHA-256 digest (lowercase hex) and byte size.
type Blob struct {
	Digest string
	Size   int64
}

// Store writes and opens blobs. It is safe for concurrent use.
type Store struct {
	dataDir string
	objects string
	staging string
}

// Open creates the blob directories under dataDir if needed. It refuses a store whose
// blobs, sha256 or staging entry exists but is not a real directory, such as a symbolic link.
func Open(dataDir string) (*Store, error) {
	s := &Store{dataDir: dataDir, objects: filepath.Join(dataDir, "blobs", "sha256"), staging: filepath.Join(dataDir, "blobs", "staging")}
	data, err := openDir(unix.AT_FDCWD, dataDir, true)
	if err != nil {
		return nil, err
	}
	defer unix.Close(data)
	root, err := mkdirAt(data, "blobs")
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	for _, name := range []string{"sha256", "staging"} {
		fd, err := mkdirAt(root, name)
		if err != nil {
			return nil, err
		}
		unix.Close(fd)
	}
	// Make the directory entries themselves durable.
	for _, fd := range []int{data, root} {
		if err := unix.Fsync(fd); err != nil {
			return nil, &fs.PathError{Op: "sync", Path: dataDir, Err: err}
		}
	}
	return s, nil
}

// openDir opens name relative to dirfd as a directory. Unless follow is set, it fails
// with ELOOP or ENOTDIR instead of following a symbolic link in the last component.
func openDir(dirfd int, name string, follow bool) (int, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !follow {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Openat(dirfd, name, flags, 0)
	if err != nil {
		return -1, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return fd, nil
}

// mkdirAt creates name in dirfd with owner-only permissions if absent and opens it
// without following a link.
func mkdirAt(dirfd int, name string) (int, error) {
	if err := unix.Mkdirat(dirfd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, &fs.PathError{Op: "mkdir", Path: name, Err: err}
	}
	return openDir(dirfd, name, false)
}

// openBlobs opens <dataDir>/blobs without following a link at blobs, so a replaced
// store directory cannot redirect locking or collection outside the trusted data directory.
func (s *Store) openBlobs() (int, error) {
	data, err := openDir(unix.AT_FDCWD, s.dataDir, true)
	if err != nil {
		return -1, err
	}
	defer unix.Close(data)
	return openDir(data, "blobs", false)
}

// Hold takes the store's shared lock, waiting while a collection runs, and returns its
// release. Writers hold it from before Put until the reference to the blob is committed;
// backups hold it while they copy blobs. Collect never runs while any holder, in this or
// another process on the same local filesystem, has it.
func (s *Store) Hold(ctx context.Context) (release func(), err error) {
	root, err := s.openBlobs()
	if err != nil {
		return nil, err
	}
	f, err := lockFile(root)
	unix.Close(root)
	if err != nil {
		return nil, err
	}
	const poll = 20 * time.Millisecond
	for {
		// Each holder has its own open file description, so releasing one never drops another's lock.
		err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, fmt.Errorf("blobs: lock: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// lockFile opens or creates the lock file in the blobs directory root, never through a link.
func lockFile(root int) (*os.File, error) {
	fd, err := unix.Openat(root, "lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: "lock", Err: err}
	}
	return os.NewFile(uintptr(fd), "lock"), nil
}

// Stats counts what one collection removed.
type Stats struct {
	Blobs   int   // unreferenced published blobs
	Staging int   // abandoned staging files
	Bytes   int64 // their combined size
}

// Collect removes abandoned staging files and published blobs that referenced reports
// as unused, when either is older than Grace at now. It takes the store lock exclusively
// without waiting and returns ErrBusy if any writer or backup holds it, so no write can
// be between staging and commit while it runs: a blob that an in-flight write reused
// stays referenced however old its modification time is.
//
// It works relative to directory descriptors opened from dataDir without following
// links at blobs, sha256, staging, lock or any file it removes, so a store directory
// replaced by a link, before or after Open, makes it fail instead of reaching outside.
// It only considers regular files with the names Put creates and stops at the first
// error, including any from referenced, without removing anything further. A nil
// referenced is an error. Memory use is bounded by a fixed directory batch size.
func (s *Store) Collect(ctx context.Context, now time.Time, referenced func(ctx context.Context, digest string) (bool, error)) (Stats, error) {
	var st Stats
	if referenced == nil {
		return st, errors.New("blobs: collect needs a referenced callback")
	}
	root, err := s.openBlobs()
	if err != nil {
		return st, err
	}
	defer unix.Close(root)
	f, err := lockFile(root)
	if err != nil {
		return st, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return st, ErrBusy
		}
		return st, fmt.Errorf("blobs: lock: %w", err)
	}
	cutoff := now.Add(-Grace)
	if err := sweep(ctx, root, "staging", cutoff, isStagingName, nil, &st.Staging, &st.Bytes); err != nil {
		return st, err
	}
	return st, sweep(ctx, root, "sha256", cutoff, ValidDigest, referenced, &st.Blobs, &st.Bytes)
}

// sweep removes regular files in the directory name under root whose name matches and
// that are strictly older than cutoff and, when referenced is not nil, unreferenced.
func sweep(ctx context.Context, root int, name string, cutoff time.Time, match func(string) bool,
	referenced func(context.Context, string) (bool, error), count *int, bytes *int64) error {
	dfd, err := openDir(root, name, false)
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(dfd), name)
	defer d.Close()
	for {
		entries, err := d.ReadDir(256)
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !e.Type().IsRegular() || !match(e.Name()) {
				continue
			}
			var fi unix.Stat_t
			if err := unix.Fstatat(dfd, e.Name(), &fi, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
				continue
			} else if err != nil {
				return &fs.PathError{Op: "lstat", Path: e.Name(), Err: err}
			}
			if fi.Mode&unix.S_IFMT != unix.S_IFREG || !time.Unix(fi.Mtim.Unix()).Before(cutoff) {
				continue
			}
			if referenced != nil {
				used, err := referenced(ctx, e.Name())
				if err != nil {
					return err
				}
				if used {
					continue
				}
			}
			// unlinkat removes the name in this directory only; it never follows a link.
			if err := unix.Unlinkat(dfd, e.Name(), 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return &fs.PathError{Op: "remove", Path: e.Name(), Err: err}
			}
			*count++
			*bytes += fi.Size
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// isStagingName matches the names os.CreateTemp gives Put's staging files.
func isStagingName(name string) bool {
	rest, ok := strings.CutPrefix(name, "put-")
	return ok && rest != "" && strings.Trim(rest, "0123456789") == ""
}

// Put stores up to maxSize bytes under their digest, probing one extra byte for overflow.
// Existing blobs are never overwritten; storing identical content again returns the same Blob.
// Callers must Hold the store until the blob is referenced, or Collect may remove it.
func (s *Store) Put(ctx context.Context, r io.Reader, maxSize int64) (Blob, error) {
	if maxSize <= 0 {
		return Blob{}, fmt.Errorf("blobs: size limit must be positive, got %d", maxSize)
	}
	if err := ctx.Err(); err != nil {
		return Blob{}, err
	}
	tmp, err := os.CreateTemp(s.staging, "put-*")
	if err != nil {
		return Blob{}, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // always drop the staging name; the published name is a separate hard link
	defer tmp.Close()

	h := sha256.New()
	readLimit := maxSize
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(ContextReader(ctx, r), readLimit))
	if err != nil {
		return Blob{}, err
	}
	if n > maxSize {
		return Blob{}, ErrTooLarge
	}
	if err := tmp.Chmod(0o400); err != nil {
		return Blob{}, err
	}
	if err := tmp.Sync(); err != nil {
		return Blob{}, err
	}
	if err := tmp.Close(); err != nil {
		return Blob{}, err
	}
	if err := ctx.Err(); err != nil {
		return Blob{}, err
	}

	b := Blob{Digest: hex.EncodeToString(h.Sum(nil)), Size: n}
	// Link, unlike rename, fails if the target exists, so published bytes are never replaced.
	// A concurrent identical write that wins the race has already published a complete, synced file.
	if err := os.Link(tmpName, s.path(b.Digest)); err != nil && !errors.Is(err, os.ErrExist) {
		return Blob{}, err
	}
	if err := SyncDir(s.objects); err != nil {
		return Blob{}, err
	}
	return b, nil
}

// Open returns the blob with the given digest for reading.
// It returns an error wrapping fs.ErrNotExist if the blob is absent.
func (s *Store) Open(digest string) (*os.File, error) {
	if !ValidDigest(digest) {
		return nil, ErrInvalidDigest
	}
	return os.Open(s.path(digest))
}

func (s *Store) path(digest string) string { return filepath.Join(s.objects, digest) }

// ValidDigest reports whether d is a SHA-256 digest in lowercase hex.
func ValidDigest(d string) bool {
	if len(d) != sha256.Size*2 {
		return false
	}
	for _, c := range []byte(d) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// SyncDir makes the entries of directory dir durable.
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ContextReader returns a reader of r that fails once ctx is done.
// shortcut: a Read already blocked in the underlying reader is not interrupted; callers must close the source on cancel if it can block indefinitely.
func ContextReader(ctx context.Context, r io.Reader) io.Reader { return ctxReader{ctx, r} }

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
