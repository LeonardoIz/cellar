package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

type fixture struct {
	ctx     context.Context
	dir     string
	db      *store.DB
	svc     *core.Service
	arts    *core.Artifacts
	bs      *blobs.Store
	owner   core.Principal
	token   string
	art     core.Artifact
	doc     core.Object
	project string
}

// setup builds a data directory with documents, a deduplicated artifact history, an
// unreferenced blob, a staging file and unrelated files that a backup must leave out.
func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), dir: t.TempDir()}
	f.db = must(store.Open(f.ctx, f.dir))
	t.Cleanup(func() { f.db.Close() })
	f.svc = core.New(f.db)
	f.bs = must(blobs.Open(f.dir))
	f.arts = must(core.NewArtifacts(f.svc, f.bs, 1<<20))
	f.token = must(f.svc.BootstrapOwner(f.ctx, false))
	f.owner = must(f.svc.Authenticate(f.ctx, f.token))
	p := must(f.svc.CreateProject(f.ctx, f.owner, "alpha", "Alpha"))
	f.project = p.ID
	f.doc = must(f.svc.CreateObject(f.ctx, f.owner, p.ID, "", core.Draft{Type: core.TypeDocument, Title: "Doc", Body: "body"}))
	f.art = must(f.arts.Create(f.ctx, f.owner, p.ID, "", core.ArtifactInput{Filename: "a.txt"}, strings.NewReader("first bytes")))
	f.art = must(f.arts.Update(f.ctx, f.owner, p.ID, f.art.ID, "", 1, core.ArtifactInput{Filename: "a.txt"}, strings.NewReader("second bytes")))
	must(f.arts.Create(f.ctx, f.owner, p.ID, "", core.ArtifactInput{Filename: "b.txt"}, strings.NewReader("first bytes")))

	release := must(f.bs.Hold(f.ctx))
	must(f.bs.Put(f.ctx, strings.NewReader("orphan bytes"), 100))
	release()
	for name, content := range map[string]string{"blobs/staging/put-123": "staged", "secrets.env": "KEY=secret", "cellar.db.tmp": "tmp"} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) backup(ctx context.Context, out string) (Manifest, error) {
	ro, err := store.OpenExisting(f.ctx, f.dir)
	if err != nil {
		return Manifest{}, err
	}
	defer ro.Close()
	return Create(ctx, ro, f.bs, f.dir, out)
}

// tree reads every file under root, checking owner-only permissions on the way.
func tree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case d.IsDir() && fi.Mode().Perm() != 0o700, d.Type().IsRegular() && fi.Mode().Perm() != 0o600:
			t.Errorf("%s has mode %v", rel, fi.Mode())
		case !d.IsDir() && !d.Type().IsRegular():
			t.Errorf("%s is not a regular file", rel)
		}
		if d.Type().IsRegular() {
			files[filepath.ToSlash(rel)] = must(os.ReadFile(path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	if entries := must(os.ReadDir(dir)); len(entries) != 0 {
		t.Fatalf("%s not cleaned up: %v", dir, entries)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBackupCopiesDatabaseAndReferencedBlobsOnly(t *testing.T) {
	f := setup(t)
	out := filepath.Join(t.TempDir(), "backup")
	m, err := f.backup(f.ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	files := tree(t, out)
	first, second := digest("first bytes"), digest("second bytes")
	want := []string{"blobs/sha256/" + min(first, second), "blobs/sha256/" + max(first, second), "cellar.db", "manifest.json"}
	if got := slices.Sorted(func(yield func(string) bool) {
		for k := range files {
			if !yield(k) {
				return
			}
		}
	}); !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
	if string(files["blobs/sha256/"+second]) != "second bytes" {
		t.Fatal("blob bytes differ")
	}

	var onDisk Manifest
	if err := json.Unmarshal(files["manifest.json"], &onDisk); err != nil {
		t.Fatal(err)
	}
	db := files["cellar.db"]
	h := sha256.Sum256(db)
	if onDisk.Format != Format || onDisk.Version != Version || onDisk.SchemaVersion != store.SchemaVersion() ||
		onDisk.Database.Path != "cellar.db" || onDisk.Database.SHA256 != hex.EncodeToString(h[:]) || onDisk.Database.Size != int64(len(db)) ||
		len(onDisk.Blobs) != 2 || onDisk.Blobs[0].SHA256 != min(first, second) || onDisk.Blobs[0].Size != map[string]int64{first: 11, second: 12}[onDisk.Blobs[0].SHA256] ||
		onDisk.Blobs[0].Path != "blobs/sha256/"+onDisk.Blobs[0].SHA256 || m.CreatedAt != onDisk.CreatedAt {
		t.Fatalf("manifest %+v", onDisk)
	}
	if _, err := time.Parse(time.RFC3339Nano, onDisk.CreatedAt); err != nil {
		t.Fatal(err)
	}

	// The copy opens without migration, holds the same rows and stays in rollback journal mode.
	ro := must(store.OpenExisting(f.ctx, out))
	defer ro.Close()
	for _, q := range []string{`SELECT count(*) FROM revisions`, `SELECT count(*) FROM artifact_revisions`, `SELECT count(*) FROM principals`} {
		if got, want := count(t, ro, q), count(t, f.db.Read, q); got != want {
			t.Fatalf("%s: %d, want %d", q, got, want)
		}
	}
	var mode string
	if err := ro.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("journal mode %q, %v", mode, err)
	}
}

func TestBackupReadsOneSnapshotWhileCollectionWaits(t *testing.T) {
	f := setup(t)
	defer func(n int32) { stepPages = n }(stepPages)
	stepPages = 1 // many steps, with writes between them
	var busy []error
	var late []core.Object
	steps := 0
	testHookSnapshot = func() {
		late = append(late, must(f.svc.UpdateObject(f.ctx, f.owner, f.project, f.doc.ID, "", f.doc.Revision, core.Draft{Title: "late", Body: "late"})))
	}
	testHookStep = func() {
		steps++
		if steps%3 != 1 {
			return
		}
		_, err := f.bs.Collect(f.ctx, time.Now().Add(48*time.Hour), func(context.Context, string) (bool, error) { return false, nil })
		busy = append(busy, err)
		must(f.svc.CreateObject(f.ctx, f.owner, f.project, "", core.Draft{Type: core.TypeDocument, Title: "late doc", Body: strings.Repeat("x", 5000)}))
		must(f.arts.Create(f.ctx, f.owner, f.project, "", core.ArtifactInput{Filename: "late.txt"}, strings.NewReader("late bytes "+time.Now().String())))
	}
	t.Cleanup(func() { testHookSnapshot, testHookStep = nil, nil })
	out := filepath.Join(t.TempDir(), "backup")
	m, err := f.backup(f.ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if steps < 3 || len(late) != 1 || late[0].Revision != 2 {
		t.Fatalf("steps %d, late %+v", steps, late)
	}
	for _, err := range busy {
		if !errors.Is(err, blobs.ErrBusy) {
			t.Fatalf("collection ran during the backup: %v", err)
		}
	}
	ro := must(store.OpenExisting(f.ctx, out))
	defer ro.Close()
	if n := count(t, ro, `SELECT count(*) FROM objects`); n != 1 {
		t.Fatalf("backup has %d objects, want the snapshot's 1", n)
	}
	if n := count(t, ro, `SELECT current_revision FROM objects`); n != 1 {
		t.Fatalf("backup has revision %d, want 1", n)
	}
	if n := count(t, ro, `SELECT count(*) FROM artifact_revisions`); n != 3 || len(m.Blobs) != 2 {
		t.Fatalf("backup has %d artifact revisions and %d blobs", n, len(m.Blobs))
	}
	if n := count(t, f.db.Read, `SELECT count(*) FROM objects`); n <= 1 {
		t.Fatal("concurrent writes did not commit")
	}
	// The blob lock is released afterwards.
	if _, err := f.bs.Collect(f.ctx, time.Now(), func(context.Context, string) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
}

func TestBackupVerifiesBlobsAndCleansUp(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"altered": func(p string) error {
			if err := os.Chmod(p, 0o600); err != nil {
				return err
			}
			return os.WriteFile(p, []byte("SECOND bytes"), 0o600)
		},
		"oversized": func(p string) error {
			if err := os.Chmod(p, 0o600); err != nil {
				return err
			}
			return os.Truncate(p, 1<<20)
		},
		"truncated": func(p string) error {
			if err := os.Chmod(p, 0o600); err != nil {
				return err
			}
			return os.Truncate(p, 3)
		},
		"missing": os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if err := damage(filepath.Join(f.dir, "blobs", "sha256", digest("second bytes"))); err != nil {
				t.Fatal(err)
			}
			parent := t.TempDir()
			if _, err := f.backup(f.ctx, filepath.Join(parent, "out")); err == nil {
				t.Fatal("damaged blob backed up")
			}
			assertEmpty(t, parent)
		})
	}
}

// rawExec runs statements on the fixture's database through a connection without foreign keys.
func rawExec(t *testing.T, f *fixture, stmts ...string) {
	t.Helper()
	raw := must(sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(f.dir, "cellar.db")}).EscapedPath()))
	defer raw.Close()
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackupRejectsInvalidDatabases(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, f *fixture){
		"foreign key": func(t *testing.T, f *fixture) {
			rawExec(t, f, `PRAGMA foreign_keys = OFF`, `INSERT INTO artifact_revisions VALUES ('missing', 1, 'x', '', '`+digest("first bytes")+`', 11, 'nobody', '')`)
		},
		"conflicting sizes": func(t *testing.T, f *fixture) {
			rawExec(t, f, `UPDATE artifact_revisions SET size = size + 1 WHERE revision = 1 AND filename = 'b.txt'`)
		},
		"corrupt index": func(t *testing.T, f *fixture) {
			// Overwrite the index's root page in the database file so the table and its index disagree.
			raw := must(sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(f.dir, "cellar.db")}).EscapedPath()))
			defer raw.Close()
			var root, size int64
			err := raw.QueryRow(`SELECT rootpage FROM sqlite_schema WHERE name = 'artifact_revisions_digest'`).Scan(&root)
			if err == nil {
				err = raw.QueryRow(`PRAGMA page_size`).Scan(&size)
			}
			if err == nil {
				_, err = raw.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
			}
			if err != nil {
				t.Fatal(err)
			}
			file := must(os.OpenFile(filepath.Join(f.dir, "cellar.db"), os.O_WRONLY, 0))
			defer file.Close()
			if _, err := file.WriteAt([]byte{0x0a, 0, 0, 0, 0, 0, 0, 0}, (root-1)*size); err != nil { // empty leaf index page
				t.Fatal(err)
			}
		},
		"schema version": func(t *testing.T, f *fixture) {
			rawExec(t, f, `PRAGMA user_version = 999`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			damage(t, f)
			// Open the source like the CLI would, minus its schema check, to reach the copy's checks.
			src := must(sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(f.dir, "cellar.db")}).EscapedPath()+"?mode=rw&_pragma=query_only(1)"))
			defer src.Close()
			parent := t.TempDir()
			if _, err := Create(f.ctx, src, f.bs, f.dir, filepath.Join(parent, "out")); err == nil {
				t.Fatal("invalid database backed up")
			} else {
				t.Log(err)
			}
			assertEmpty(t, parent)
		})
	}
}

func TestBackupStopsOnCancellation(t *testing.T) {
	for _, hook := range []string{"snapshot", "step"} {
		t.Run(hook, func(t *testing.T) {
			f := setup(t)
			ctx, cancel := context.WithCancel(f.ctx)
			if hook == "snapshot" {
				testHookSnapshot = cancel
			} else {
				testHookStep = cancel
			}
			t.Cleanup(func() { testHookSnapshot, testHookStep = nil, nil })
			parent := t.TempDir()
			if _, err := f.backup(ctx, filepath.Join(parent, "out")); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			assertEmpty(t, parent)
			// The snapshot and the blob lock are released.
			must(f.svc.CreateObject(f.ctx, f.owner, f.project, "", core.Draft{Type: core.TypeDocument, Title: "after", Body: "after"}))
			if _, err := f.bs.Collect(f.ctx, time.Now(), func(context.Context, string) (bool, error) { return true, nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBackupRefusesUnsafeDestinations(t *testing.T) {
	f := setup(t)
	parent := t.TempDir()
	existing := filepath.Join(parent, "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existing, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{"", existing, link, filepath.Join(parent, "missing", "out"), filepath.Join(f.dir, "inside"), f.dir} {
		if _, err := f.backup(f.ctx, out); err == nil {
			t.Fatalf("backup to %q accepted", out)
		}
	}
	if b, err := os.ReadFile(filepath.Join(existing, "keep")); err != nil || string(b) != "keep" {
		t.Fatal("existing destination changed")
	}
	if entries := must(os.ReadDir(parent)); len(entries) != 2 {
		t.Fatalf("parent has %v", entries)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "inside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("backup wrote inside the data directory")
	}
}
