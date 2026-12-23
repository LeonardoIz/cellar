package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/store"
)

// ErrInvalid wraps every reason a backup directory is rejected, so callers can tell a bad
// backup from cancellation, a refused destination or a failing disk.
var ErrInvalid = errors.New("invalid backup")

// maxManifest bounds manifest.json, which lists one entry of about 150 bytes per blob.
// A variable only so tests can lower it.
var maxManifest int64 = 64 << 20

// minSchema is the first schema version with artifacts, which every backup lists.
const minSchema = 4

// testHookRestore runs after each named restore step.
var testHookRestore func(step string)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Restore copies the version 1 backup in, which it only reads, into dataDir: an existing,
// empty directory owned by this user, such as a freshly mounted volume, which it makes
// owner-only but never renames. An empty lost+found directory is allowed. It verifies the
// canonical manifest, the exact tree without links or special files, the schema version and
// rollback journal of the database, its integrity and foreign keys, that the blob set equals
// the digests and sizes of every artifact revision in the copied database, and the size and
// SHA-256 of every file as it copies it. A backup made by an earlier version keeps its schema:
// Cellar migrates it when it first opens it.
//
// It builds owner-only files (blobs read-only) in a private staging directory inside dataDir,
// syncs them, then publishes blobs and, last, cellar.db, each with a rename that never
// replaces an existing path. On failure or cancellation it removes everything it wrote.
// The staging directory, named with store.RestorePrefix, is made durable before anything is
// published, and store refuses to open a data directory holding one, so a restore cut off by
// a crash is never initialized or served. Restore runs offline: nothing may use dataDir.
func Restore(ctx context.Context, in, dataDir string) (m Manifest, err error) {
	data, err := emptyDestination(in, dataDir)
	if err != nil {
		return m, err
	}
	src, err := unix.Open(in, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return m, invalid("open %s: %v", in, err)
	}
	defer unix.Close(src)
	if m, err = readManifest(ctx, src); err != nil {
		return m, err
	}
	if err := checkTree(ctx, src, m); err != nil {
		return m, err
	}

	tmp, err := os.MkdirTemp(data, store.RestorePrefix+"*") // 0700
	if err != nil {
		return m, err
	}
	published := ""
	databasePublished := false
	defer func() {
		if err == nil || databasePublished {
			return
		}
		if published != "" { // move the published blobs back so cleanup stays inside our staging directory
			if rerr := unix.Renameat2(unix.AT_FDCWD, published, unix.AT_FDCWD, filepath.Join(tmp, "blobs"), unix.RENAME_NOREPLACE); rerr != nil {
				err = errors.Join(err, fmt.Errorf("partial restore left in %s: %w", published, rerr))
			}
		}
		if rerr := os.RemoveAll(tmp); rerr != nil {
			err = errors.Join(err, fmt.Errorf("partial restore left in %s: %w", tmp, rerr))
		}
	}()
	// The staging directory is the pending-restore marker: make its entry durable first.
	if err := bundle.SyncDir(data); err != nil {
		return m, err
	}

	if err := copyVerified(ctx, src, m.Database, filepath.Join(tmp, "cellar.db"), 0o600); err != nil {
		return m, err
	}
	hook("database")
	if err := checkRestoredDatabase(ctx, tmp, m); err != nil {
		return m, err
	}
	for _, d := range []string{"blobs", "blobs/sha256", "blobs/staging"} {
		if err := os.Mkdir(filepath.Join(tmp, d), 0o700); err != nil {
			return m, err
		}
	}
	for _, f := range m.Blobs {
		if err := copyVerified(ctx, src, f, filepath.Join(tmp, filepath.FromSlash(f.Path)), 0o400); err != nil {
			return m, err
		}
	}
	hook("blobs")
	if err := bundle.SyncTree(tmp); err != nil {
		return m, err
	}
	// Re-check just before publishing, so a concurrent writer is detected rather than mixed in.
	if err := checkEmpty(data, filepath.Base(tmp)); err != nil {
		return m, err
	}
	if err := ctx.Err(); err != nil {
		return m, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, filepath.Join(tmp, "blobs"), unix.AT_FDCWD, filepath.Join(data, "blobs"), unix.RENAME_NOREPLACE); err != nil {
		return m, &os.LinkError{Op: "publish", Old: filepath.Join(tmp, "blobs"), New: filepath.Join(data, "blobs"), Err: err}
	}
	published = filepath.Join(data, "blobs")
	if err := bundle.SyncDir(data); err != nil {
		return m, err
	}
	hook("published blobs")
	if err := ctx.Err(); err != nil {
		return m, err
	}
	// The database comes last: without it the directory is not a usable Cellar installation.
	if err := unix.Renameat2(unix.AT_FDCWD, filepath.Join(tmp, "cellar.db"), unix.AT_FDCWD, filepath.Join(data, "cellar.db"), unix.RENAME_NOREPLACE); err != nil {
		return m, &os.LinkError{Op: "publish", Old: filepath.Join(tmp, "cellar.db"), New: filepath.Join(data, "cellar.db"), Err: err}
	}
	databasePublished = true
	hook("published database")
	// Persist the database rename before removing the pending-restore marker.
	// If the sync fails, leave the marker in place and never roll back the blobs.
	if err := bundle.SyncDir(data); err != nil {
		return m, fmt.Errorf("cannot sync restored database directory, marker retained at %s: %w", tmp, err)
	}
	return m, errors.Join(os.Remove(tmp), bundle.SyncDir(data))
}

func hook(step string) {
	if testHookRestore != nil {
		testHookRestore(step)
	}
}

// emptyDestination returns dataDir as a clean absolute path after checking that it is a real
// directory, not a link, owned by this user, empty and not overlapping the backup in. Only
// then does it make the directory owner-only.
func emptyDestination(in, dataDir string) (string, error) {
	if in == "" || dataDir == "" {
		return "", errors.New("a backup directory and a data directory are required")
	}
	data, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(data))
	if err != nil {
		return "", fmt.Errorf("data directory parent: %w", err)
	}
	data = filepath.Join(parent, filepath.Base(data))
	var st unix.Stat_t
	if err := unix.Lstat(data, &st); err != nil {
		return "", fmt.Errorf("data directory %s: %w", data, err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return "", fmt.Errorf("data directory %s is not a directory or is a symbolic link", data)
	case int(st.Uid) != os.Geteuid():
		return "", fmt.Errorf("data directory %s is owned by user %d, not by the restoring user %d", data, st.Uid, os.Geteuid())
	}
	src, err := filepath.Abs(in)
	if err == nil {
		src, err = filepath.EvalSymlinks(src)
	}
	if err != nil {
		return "", fmt.Errorf("backup directory: %w", err)
	}
	for _, pair := range [][2]string{{src, data}, {data, src}} {
		if rel, err := filepath.Rel(pair[0], pair[1]); err != nil || filepath.IsLocal(rel) {
			return "", fmt.Errorf("backup %s and data directory %s overlap", src, data)
		}
	}
	if a, err := os.Stat(src); err == nil {
		if b, err := os.Stat(data); err == nil && os.SameFile(a, b) {
			return "", fmt.Errorf("backup %s and data directory %s are the same directory", src, data)
		}
	}
	if err := checkEmpty(data, ""); err != nil {
		return "", err
	}
	// Make the accepted directory private, as store.Open creates it; the check before
	// publishing catches anything written into it before this.
	return data, os.Chmod(data, 0o700)
}

// checkEmpty requires dir to hold nothing but an empty lost+found directory and, if set, own.
func checkEmpty(dir, own string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == own && e.IsDir() {
			continue
		}
		if e.Name() == "lost+found" && e.IsDir() {
			if sub, err := os.ReadDir(filepath.Join(dir, e.Name())); err == nil && len(sub) == 0 {
				continue
			}
		}
		return fmt.Errorf("data directory %s is not empty (%s); restore only into an empty directory", dir, e.Name())
	}
	return nil
}

// openBeneath opens rel inside the backup root, refusing links, escapes and, unless dir is
// O_DIRECTORY, anything but a regular file. O_NONBLOCK keeps a FIFO from blocking the open.
func openBeneath(root int, rel string, dir int) (*os.File, error) {
	fd, err := unix.Openat2(root, rel, &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | dir),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, invalid("open %s: %v", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel)
	if dir == 0 {
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			f.Close()
			return nil, invalid("%s is not a regular file", rel)
		}
	}
	return f, nil
}

// readManifest reads manifest.json, requires the exact bytes Create writes for its value
// and checks the format, version, schema version and generated paths.
func readManifest(ctx context.Context, root int) (Manifest, error) {
	var m Manifest
	f, err := openBeneath(root, "manifest.json", 0)
	if err != nil {
		return m, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(ctxReader{ctx, f}, maxManifest+1))
	if err != nil {
		return m, err
	}
	if int64(len(b)) > maxManifest {
		return m, invalid("manifest.json exceeds %d bytes", maxManifest)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, invalid("manifest.json: %v", err)
	}
	canon, err := json.MarshalIndent(m, "", "  ")
	if err != nil || !bytes.Equal(append(canon, '\n'), b) {
		return m, invalid("manifest.json is not canonical version %d JSON", Version)
	}
	if m.Format != Format || m.Version != Version {
		return m, invalid("unsupported format %q version %d", m.Format, m.Version)
	}
	if m.SchemaVersion > store.SchemaVersion() {
		return m, invalid("schema version %d is newer than this build supports (%d); restore with the version that made the backup or a later one", m.SchemaVersion, store.SchemaVersion())
	}
	if m.SchemaVersion < minSchema {
		return m, invalid("unsupported schema version %d", m.SchemaVersion)
	}
	if _, err := time.Parse(time.RFC3339Nano, m.CreatedAt); err != nil {
		return m, invalid("created_at: %v", err)
	}
	if d := m.Database; d.Path != "cellar.db" || !validDigest(d.SHA256) || d.Size <= 0 {
		return m, invalid("invalid database entry")
	}
	if m.Blobs == nil {
		return m, invalid("the blob list is required")
	}
	for i, f := range m.Blobs {
		if !validDigest(f.SHA256) || f.Path != "blobs/sha256/"+f.SHA256 || f.Size < 0 || i > 0 && f.SHA256 <= m.Blobs[i-1].SHA256 {
			return m, invalid("manifest blob %d: digests must be valid, unique, sorted and at their generated path", i+1)
		}
	}
	return m, nil
}

func validDigest(d string) bool {
	b, err := hex.DecodeString(d)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == d
}

// checkTree requires exactly the manifest's files and their directories, nothing else.
func checkTree(ctx context.Context, root int, m Manifest) error {
	want := map[string]bool{"manifest.json": false, "cellar.db": false, "blobs": true, "blobs/sha256": true}
	for _, f := range m.Blobs {
		want[f.Path] = false
	}
	seen := 0
	var walk func(dir string) error
	walk = func(dir string) error {
		d, err := openBeneath(root, dir, unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		defer d.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := d.ReadDir(256)
			for _, e := range entries {
				rel := path.Join(dir, e.Name())
				isDir, ok := want[rel]
				if !ok || isDir != e.IsDir() || !isDir && !e.Type().IsRegular() {
					return invalid("unexpected entry %s", rel)
				}
				if seen++; isDir {
					if err := walk(rel); err != nil {
						return err
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := walk("."); err != nil {
		return err
	}
	if seen != len(want) {
		return invalid("%d listed files or directories are missing", len(want)-seen)
	}
	return nil
}

// copyVerified copies want from the backup root to a new file at dst with mode perm, syncs
// it, and fails unless the bytes have the recorded size and SHA-256.
func copyVerified(ctx context.Context, root int, want bundle.File, dst string, perm os.FileMode) error {
	src, err := openBeneath(root, want.Path, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	// Read one byte past the size to detect a longer file.
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(ctxReader{ctx, src}, want.Size+1))
	if err == nil && (n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256) {
		err = invalid("%s does not match its recorded size and SHA-256", want.Path)
	}
	if err == nil && perm != 0o600 {
		err = out.Chmod(perm)
	}
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// checkRestoredDatabase requires the copy in dir to use a rollback journal, have exactly the
// schema of the manifest's version, pass the integrity and foreign key checks, and reference exactly the manifest's blobs.
func checkRestoredDatabase(ctx context.Context, dir string, m Manifest) error {
	// Bytes 18 and 19 of the header are 1 for a rollback journal and 2 for WAL.
	f, err := os.Open(filepath.Join(dir, "cellar.db"))
	if err != nil {
		return err
	}
	hdr := make([]byte, 20)
	_, err = io.ReadFull(f, hdr)
	f.Close()
	if err != nil || !bytes.HasPrefix(hdr, []byte("SQLite format 3\x00")) {
		return invalid("cellar.db is not a SQLite database")
	}
	if hdr[18] != 1 || hdr[19] != 1 {
		return invalid("cellar.db does not use a rollback journal")
	}
	if err := checkDatabase(ctx, dir, m.SchemaVersion); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return invalid("cellar.db: %v", err)
	}
	ro, err := store.OpenVersion(ctx, dir, m.SchemaVersion)
	if err != nil {
		return err
	}
	defer ro.Close()
	rows, err := ro.QueryContext(ctx, `SELECT digest, min(size), max(size) FROM artifact_revisions GROUP BY digest ORDER BY digest`)
	if err != nil {
		return err
	}
	var got []bundle.File
	for rows.Next() {
		var f bundle.File
		var max int64
		if err := rows.Scan(&f.SHA256, &f.Size, &max); err != nil {
			rows.Close()
			return err
		}
		if f.Size != max {
			rows.Close()
			return invalid("blob %s is recorded with different sizes", f.SHA256)
		}
		f.Path = "blobs/sha256/" + f.SHA256
		got = append(got, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !slices.Equal(got, m.Blobs) {
		return invalid("the manifest's blobs differ from the artifact revisions in cellar.db")
	}
	return nil
}

// sameSchema compares the copy's schema objects with those of a fresh database of that
// version created in a scratch directory next to it, so a matching user_version cannot hide
// missing or altered tables, indexes or triggers. It ignores only the statistics tables that
// SQLite's ANALYZE creates (names starting with sqlite_ are reserved to SQLite).
func sameSchema(ctx context.Context, ro *sql.DB, dir string, version int) error {
	scratch, err := os.MkdirTemp(dir, "schema-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := store.CreateVersion(ctx, scratch, version); err != nil {
		return err
	}
	ref, err := store.OpenVersion(ctx, scratch, version)
	if err != nil {
		return err
	}
	defer ref.Close()
	const q = `SELECT group_concat(type || ' ' || name || ' ' || tbl_name || ' ' || coalesce(sql, ''), char(10))
		FROM (SELECT * FROM sqlite_schema
			WHERE NOT (type = 'table' AND name IN ('sqlite_stat1', 'sqlite_stat2', 'sqlite_stat3', 'sqlite_stat4'))
			ORDER BY type, name)`
	var want, got string
	if err := ref.QueryRowContext(ctx, q).Scan(&want); err != nil {
		return err
	}
	if err := ro.QueryRowContext(ctx, q).Scan(&got); err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("schema differs from schema version %d", version)
	}
	return nil
}
