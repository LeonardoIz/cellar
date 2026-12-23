// Package backup writes a consistent copy of a Cellar data directory to a new directory.
//
// Layout of a backup directory, version 1:
//
//	manifest.json          format, version, schema version, creation time and an index of the files below
//	cellar.db              the database at one snapshot, copied with SQLite's online backup API, rollback journal mode
//	blobs/sha256/<digest>  the bytes of every artifact revision in cellar.db, once per digest
//
// Nothing else is copied: no unreferenced or staged blobs, lock file, WAL or shared-memory
// file, and no configuration or credential kept outside the data directory.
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
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/store"
)

// Format and Version identify the backup layout in manifest.json.
const (
	Format  = "cellar-backup"
	Version = 1
)

// Manifest is the content of manifest.json. Paths are relative and use slashes. Blobs are
// sorted by digest and each one's SHA256 equals the digest in its path.
type Manifest struct {
	Format        string        `json:"format"`
	Version       int           `json:"version"`
	SchemaVersion int           `json:"schema_version"`
	CreatedAt     string        `json:"created_at"`
	Database      bundle.File   `json:"database"`
	Blobs         []bundle.File `json:"blobs"`
}

// stepPages is how many database pages each online backup step copies between cancellation checks.
var stepPages int32 = 256

// Test hooks: testHookSnapshot runs once the read snapshot is pinned and testHookStep after each backup step.
var testHookSnapshot, testHookStep func()

// Create backs up the database db, opened with store.OpenExisting on dataDir, and the blob
// store bs of dataDir to out, which must not exist, must be outside dataDir and whose parent
// must exist. It holds the blob store's shared lock, so collection cannot run, from before
// the database snapshot until every blob that the copied database references is copied and
// verified. It checks the copy's schema version, integrity and foreign keys, builds the
// backup in a private sibling directory and publishes it with one rename that never
// replaces an existing path. On failure it removes everything it wrote.
func Create(ctx context.Context, db *sql.DB, bs *blobs.Store, dataDir, out string) (m Manifest, err error) {
	out, err = bundle.FreshDestination(dataDir, out)
	if err != nil {
		return m, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(out), ".cellar-backup-*") // 0700
	if err != nil {
		return m, err
	}
	defer func() {
		if err != nil {
			if rerr := os.RemoveAll(tmp); rerr != nil {
				err = errors.Join(err, fmt.Errorf("partial backup left in %s: %w", tmp, rerr))
			}
		}
	}()

	release, err := bs.Hold(ctx)
	if err != nil {
		return m, err
	}
	defer release()
	m = Manifest{Format: Format, Version: Version, SchemaVersion: store.SchemaVersion(),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	dbPath := filepath.Join(tmp, "cellar.db")
	if err := copyDatabase(ctx, db, dbPath); err != nil {
		return m, fmt.Errorf("database backup: %w", err)
	}
	if m.Blobs, err = copyBlobs(ctx, bs, tmp); err != nil {
		return m, err
	}
	if m.Database, err = hashFile(ctx, dbPath, "cellar.db"); err != nil {
		return m, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	if int64(len(b))+1 > maxManifest {
		return m, fmt.Errorf("manifest.json would exceed %d bytes, the most Restore accepts", maxManifest)
	}
	if err := writeFile(filepath.Join(tmp, "manifest.json"), bytes.NewReader(append(b, '\n'))); err != nil {
		return m, err
	}
	if err := bundle.SyncTree(tmp); err != nil {
		return m, err
	}
	if err := ctx.Err(); err != nil {
		return m, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, out, unix.RENAME_NOREPLACE); err != nil {
		return m, &os.LinkError{Op: "publish", Old: tmp, New: out, Err: err}
	}
	return m, bundle.SyncDir(filepath.Dir(out))
}

// copyDatabase copies db to a new owner-only file at path from one pinned read snapshot,
// leaves it in rollback journal mode and checks it.
func copyDatabase(ctx context.Context, db *sql.DB, path string) error {
	// SQLite keeps the mode of an existing file, and of its journal, so create it owner-only first.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	// The first read starts the snapshot; every backup step copies pages from it, so
	// concurrent commits neither appear in the copy nor restart it.
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&n); err != nil {
		return err
	}
	if testHookSnapshot != nil {
		testHookSnapshot()
	}
	uri := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=rw"
	err = conn.Raw(func(dc any) error {
		src, ok := dc.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return fmt.Errorf("the SQLite driver does not support online backup")
		}
		bk, err := src.NewBackup(uri)
		if err != nil {
			return err
		}
		for more := true; more; {
			if err = ctx.Err(); err != nil {
				break
			}
			if more, err = bk.Step(stepPages); err != nil {
				break
			}
			if testHookStep != nil {
				testHookStep()
			}
		}
		return errors.Join(err, bk.Finish())
	})
	if err != nil {
		return err
	}
	return checkDatabase(ctx, filepath.Dir(path))
}

// checkDatabase switches the copy in dir to rollback journal mode, so it needs no WAL or
// shared-memory file, and checks its schema version and objects, integrity and foreign keys.
// Create and Restore share it, so Create never publishes a database that Restore rejects.
func checkDatabase(ctx context.Context, dir string) error {
	path := filepath.Join(dir, "cellar.db")
	rw, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=rw")
	if err != nil {
		return err
	}
	var mode string
	err = rw.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&mode)
	if cerr := rw.Close(); err == nil {
		err = cerr
	}
	if err == nil && mode != "delete" {
		err = fmt.Errorf("journal mode is %q", mode)
	}
	if err != nil {
		return err
	}
	ro, err := store.OpenExisting(ctx, dir)
	if err != nil {
		return err
	}
	defer ro.Close()
	if err := sameSchema(ctx, ro, dir); err != nil {
		return err
	}
	var result string
	if err := ro.QueryRowContext(ctx, `SELECT group_concat(integrity_check, '; ') FROM pragma_integrity_check`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity check failed: %s", result)
	}
	var violations int
	if err := ro.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		return err
	}
	if violations != 0 {
		return fmt.Errorf("foreign key check found %d violations", violations)
	}
	return nil
}

// copyBlobs copies every blob that the database copy in tmp references into tmp/blobs/sha256
// and verifies each one's digest and size.
func copyBlobs(ctx context.Context, bs *blobs.Store, tmp string) ([]bundle.File, error) {
	ro, err := store.OpenExisting(ctx, tmp)
	if err != nil {
		return nil, err
	}
	defer ro.Close()
	rows, err := ro.QueryContext(ctx, `SELECT digest, min(size), max(size) FROM artifact_revisions GROUP BY digest ORDER BY digest`)
	if err != nil {
		return nil, err
	}
	files := []bundle.File{}
	for rows.Next() {
		var f bundle.File
		var max int64
		if err := rows.Scan(&f.SHA256, &f.Size, &max); err != nil {
			rows.Close()
			return nil, err
		}
		if f.Size != max {
			rows.Close()
			return nil, fmt.Errorf("blob %s is recorded with different sizes", f.SHA256)
		}
		f.Path = "blobs/sha256/" + f.SHA256
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, d := range []string{"blobs", "blobs/sha256"} {
		if err := os.Mkdir(filepath.Join(tmp, d), 0o700); err != nil {
			return nil, err
		}
	}
	for _, want := range files {
		src, err := bs.Open(want.SHA256)
		if err != nil {
			return nil, fmt.Errorf("blob %s unavailable: %w", want.SHA256, err)
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() != want.Size {
			src.Close()
			return nil, fmt.Errorf("blob %s is not a regular file of the recorded size", want.SHA256)
		}
		dst := filepath.Join(tmp, filepath.FromSlash(want.Path))
		err = writeFile(dst, ctxReader{ctx, io.LimitReader(src, want.Size)})
		src.Close()
		if err != nil {
			return nil, err
		}
		// Hash the written copy, so the backup holds what was verified.
		got, err := hashFile(ctx, dst, want.Path)
		if err != nil {
			return nil, err
		}
		if got != want {
			return nil, fmt.Errorf("blob %s does not match its recorded digest and size", want.SHA256)
		}
	}
	return files, nil
}

// writeFile creates a new owner-only file at path, fills it from r and syncs it.
func writeFile(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func hashFile(ctx context.Context, path, rel string) (bundle.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return bundle.File{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, f})
	if err != nil {
		return bundle.File{}, err
	}
	return bundle.File{Path: rel, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// ctxReader stops reading once ctx is done.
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
