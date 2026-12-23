package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, dir string) *DB {
	t.Helper()
	db, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestOpenConfiguresSQLite(t *testing.T) {
	db := open(t, t.TempDir())
	defer db.Close()
	ctx := context.Background()

	var mode string
	if err := db.Read.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
	var version int
	db.Read.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	if version != len(migrations) {
		t.Fatalf("user_version = %d, want %d", version, len(migrations))
	}

	err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants VALUES ('g', 'missing', 'app', 'now')`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("foreign keys not enforced: %v", err)
	}

	if _, err := db.Read.ExecContext(ctx, `CREATE TABLE x (a)`); err == nil {
		t.Fatal("read pool accepted a write")
	}

	// Search needs FTS5; fail early if the driver loses it.
	err = db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.fts USING fts5(body)`)
		return err
	})
	if err != nil {
		t.Fatalf("fts5 unavailable: %v", err)
	}
}

func TestReopenKeepsDataAndSkipsMigrations(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db := open(t, dir)
	err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO projects (id, slug, name, created_at) VALUES ('p1', 'demo', 'Demo', 'now')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = open(t, dir)
	defer db.Close()
	var name string
	if err := db.Read.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = 'p1'`).Scan(&name); err != nil || name != "Demo" {
		t.Fatalf("after reopen got %q, %v", name, err)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db := open(t, dir)
	db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 999`)
		return err
	})
	db.Close()
	if _, err := Open(ctx, dir); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("want newer-schema error, got %v", err)
	}
}

func TestConcurrentWritesAreSerialized(t *testing.T) {
	db := open(t, t.TempDir())
	defer db.Close()
	ctx := context.Background()
	db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE counter (n INTEGER); INSERT INTO counter VALUES (0)`)
		return err
	})
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := db.Write(ctx, func(tx *sql.Tx) error {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE counter SET n = ?`, n+1)
				return err
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var n int
	db.Read.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n)
	if n != 50 {
		t.Fatalf("counter = %d, want 50", n)
	}
}

// A writer queued behind an open transaction returns as soon as its context ends,
// without running its callback, and the store keeps serving writes afterwards.
func TestQueuedWriterHonorsContext(t *testing.T) {
	cases := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{"cancel", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, context.Canceled},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}, context.DeadlineExceeded},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := open(t, t.TempDir())
			ctx := context.Background()
			if err := db.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `CREATE TABLE log (who TEXT)`)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			held, release := make(chan struct{}), make(chan struct{})
			first, done := make(chan error, 1), make(chan struct{})
			go func() {
				defer close(done)
				first <- db.Write(ctx, func(tx *sql.Tx) error {
					close(held)
					<-release
					_, err := tx.ExecContext(ctx, `INSERT INTO log VALUES ('first')`)
					return err
				})
			}()
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(func() {
				unblock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("first writer did not finish")
				}
				db.Close()
			})
			select {
			case <-held:
			case err := <-first:
				t.Fatalf("first writer exited before acquiring transaction: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("first writer did not acquire transaction")
			}

			qctx, cancel := c.ctx()
			defer cancel()
			ran := false
			second := make(chan error, 1)
			waits := db.write.Stats().WaitCount
			go func() {
				second <- db.Write(qctx, func(tx *sql.Tx) error {
					ran = true
					_, err := tx.ExecContext(qctx, `INSERT INTO log VALUES ('second')`)
					return err
				})
			}()
			if c.want == context.Canceled {
				for start := time.Now(); db.write.Stats().WaitCount == waits; time.Sleep(time.Millisecond) {
					if time.Since(start) > 5*time.Second {
						t.Fatal("second writer never queued")
					}
				}
				cancel()
			}
			select {
			case err := <-second:
				if !errors.Is(err, c.want) {
					t.Fatalf("queued writer: %v, want %v", err, c.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("queued writer did not return while the first held its transaction")
			}
			if ran {
				t.Fatal("queued writer ran its callback")
			}

			unblock()
			select {
			case err := <-first:
				if err != nil {
					t.Fatalf("first writer: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("first writer did not commit")
			}
			if err := db.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO log VALUES ('third')`)
				return err
			}); err != nil {
				t.Fatalf("later write: %v", err)
			}
			var got string
			err := db.Read.QueryRowContext(ctx, `SELECT group_concat(who, ',') FROM (SELECT who FROM log ORDER BY rowid)`).Scan(&got)
			if err != nil || got != "first,third" {
				t.Fatalf("log = %q, %v; want first,third", got, err)
			}
		})
	}
}

// A database created by the first release upgrades in place and keeps its rows.
func TestMigratesV1Database(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	v1, err := sql.Open("sqlite", "file:"+dir+"/cellar.db")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{migrations[0], `PRAGMA user_version = 1`,
		`INSERT INTO principals VALUES ('o', 'owner', 'Owner', x'00', 'now', NULL)`,
		`INSERT INTO projects VALUES ('p1', 'demo', 'Demo', 'now')`} {
		if _, err := v1.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	v1.Close()

	db := open(t, dir)
	defer db.Close()
	var version int
	db.Read.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	if version != len(migrations) {
		t.Fatalf("user_version = %d", version)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO objects VALUES ('d1', 'p1', 'document', 1, 'o', 'now', NULL)`)
		return err
	})
	if err != nil {
		t.Fatalf("new tables unusable on upgraded data: %v", err)
	}
}

// Opening an older database keeps a copy of it as it was, which the old version can open.
func TestUpgradeKeepsCopy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, UpgradeCopy)
	open(t, dir).Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a new installation has a copy: %v", err)
	}

	dir = t.TempDir()
	path = filepath.Join(dir, UpgradeCopy)
	old := len(migrations) - 1
	if err := CreateVersion(ctx, dir, old); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(dir, "cellar.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO projects (id, slug, name, created_at) VALUES ('p1', 'demo', 'Demo', 'now')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if err := os.WriteFile(path+".123", []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := open(t, dir)
	if db.UpgradedFrom != old {
		t.Fatalf("upgraded from %d, want %d", db.UpgradedFrom, old)
	}
	db.Close()
	if files, _ := filepath.Glob(path + "*"); len(files) != 1 {
		t.Fatalf("copies %v", files)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy %v, %v", fi, err)
	}
	back := t.TempDir()
	if err := os.Rename(path, filepath.Join(back, "cellar.db")); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenVersion(ctx, back, old)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var name string
	if err := ro.QueryRow(`SELECT name FROM projects`).Scan(&name); err != nil || name != "Demo" {
		t.Fatalf("copy holds %q, %v", name, err)
	}

	// Nothing to upgrade: no copy, so the last one is not replaced.
	db = open(t, dir)
	defer db.Close()
	if _, err := os.Stat(path); db.UpgradedFrom != 0 || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copied without an upgrade: %d, %v", db.UpgradedFrom, err)
	}
}

func TestUpgradeStopsWithoutCopy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	old := len(migrations) - 1
	if err := CreateVersion(ctx, dir, old); err != nil {
		t.Fatal(err)
	}
	// A directory in the way makes the copy fail.
	if err := os.MkdirAll(filepath.Join(dir, UpgradeCopy, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(ctx, dir); err == nil {
		db.Close()
		t.Fatal("upgraded without a copy")
	}
	ro, err := OpenVersion(ctx, dir, old)
	if err != nil {
		t.Fatalf("the database changed: %v", err)
	}
	ro.Close()
}

func TestRemoveUpgradeCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, UpgradeCopy)
	now := time.Now()
	if err := RemoveUpgradeCopy(dir, now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveUpgradeCopy(dir, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("recent copy: %v", err)
	}
	if err := RemoveUpgradeCopy(dir, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old copy: %v", err)
	}
}

// A version 2 database gets a search index holding the current revision of every
// unremoved object, including handoff fields, and nothing from older revisions.
func TestMigrationBackfillsSearchIndex(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	v2, err := sql.Open("sqlite", "file:"+dir+"/cellar.db")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{migrations[0], migrations[1], `PRAGMA user_version = 2`,
		`INSERT INTO principals VALUES ('o', 'owner', 'Owner', x'00', 'now', NULL)`,
		`INSERT INTO projects VALUES ('p1', 'demo', 'Demo', 'now')`,
		`INSERT INTO objects VALUES ('d1', 'p1', 'document', 2, 'o', 't1'), ('h1', 'p1', 'handoff', 1, 'o', 't1'), ('x1', 'p1', 'decision', 2, 'o', 't1')`,
		`INSERT INTO revisions VALUES
			('d1', 1, 'create', NULL, 0, 'Report', 'Gauge drifts 4 mm', '{}', 'o', 't1'),
			('d1', 2, 'update', NULL, 0, 'Report', 'Gauge drifts 9 mm', '{}', 'o', 't2'),
			('h1', 1, 'create', NULL, 0, 'Decide replacement', '', '{"next_action":"Call Brightwater","progress":"Started"}', 'o', 't1'),
			('x1', 1, 'create', NULL, 0, 'Retired plan', '', '{}', 'o', 't1'),
			('x1', 2, 'undo', 1, 1, 'Retired plan', '', '{}', 'o', 't3')`} {
		if _, err := v2.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	v2.Close()

	db := open(t, dir)
	defer db.Close()
	match := func(q string) []string {
		rows, err := db.Read.QueryContext(ctx, `SELECT d.object_id FROM search_fts JOIN search_docs d ON d.id = search_fts.rowid
			WHERE search_fts MATCH ? ORDER BY d.object_id`, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		ids := []string{}
		for rows.Next() {
			var id string
			rows.Scan(&id)
			ids = append(ids, id)
		}
		return ids
	}
	for q, want := range map[string]string{`"9"`: "d1", `"4"`: "", "brightwater": "h1", "started": "h1", "retired": "", "report": "d1"} {
		if got := strings.Join(match(q), ","); got != want {
			t.Errorf("match %s = %q, want %q", q, got, want)
		}
	}
	var docs, live int
	db.Read.QueryRowContext(ctx, `SELECT count(*), sum(live) FROM search_docs`).Scan(&docs, &live)
	if docs != 3 || live != 2 {
		t.Fatalf("search_docs: %d rows, %d live", docs, live)
	}
}

// A version 3 database keeps its rows and gains usable artifact tables.
func TestMigratesV3DatabaseToArtifacts(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	v3, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{migrations[0], migrations[1], migrations[2], `PRAGMA user_version = 3`,
		`INSERT INTO principals VALUES ('o', 'owner', 'Owner', x'00', 'now', NULL)`,
		`INSERT INTO projects VALUES ('p1', 'demo', 'Demo', 'now')`,
		`INSERT INTO objects VALUES ('d1', 'p1', 'document', 1, 'o', 't1')`,
		`INSERT INTO revisions VALUES ('d1', 1, 'create', NULL, 0, 'Report', 'Gauge drifts', '{}', 'o', 't1')`} {
		if _, err := v3.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	v3.Close()

	db := open(t, dir)
	defer db.Close()
	var version, objects int
	db.Read.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	db.Read.QueryRowContext(ctx, `SELECT count(*) FROM revisions`).Scan(&objects)
	if version != len(migrations) || version < 4 || objects != 1 {
		t.Fatalf("user_version = %d, revisions = %d", version, objects)
	}
	digest := strings.Repeat("ab", 32)
	err = db.Write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO artifacts (id, project_id, current_revision, created_by, created_at) VALUES ('a1', 'p1', 1, 'o', 't2')`,
			`INSERT INTO artifact_revisions VALUES ('a1', 1, 'r.csv', 'text/csv', '` + digest + `', 3, 'o', 't2')`,
			`INSERT INTO artifact_idempotency VALUES ('o', 'k', x'00', 'a1', 1, 't2')`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("artifact tables unusable on upgraded data: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO artifacts (id, project_id, current_revision, created_by, created_at) VALUES ('a2', 'missing', 1, 'o', 't2')`,
		`INSERT INTO artifact_revisions VALUES ('a1', 2, 'r.csv', 'text/csv', 'short', 3, 'o', 't2')`,
		`INSERT INTO artifact_idempotency VALUES ('o', 'k2', x'00', 'a1', 9, 't2')`,
	} {
		err := db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err })
		if err == nil {
			t.Errorf("constraint not enforced: %s", q)
		}
	}
}

// A version 4 database keeps its rows and gains semantic tables that start disabled.
func TestMigratesV4DatabaseToSemanticIndex(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	v4, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{}, migrations[:4]...), `PRAGMA user_version = 4`,
		`INSERT INTO principals VALUES ('o', 'owner', 'Owner', x'00', 'now', NULL)`,
		`INSERT INTO projects VALUES ('p1', 'demo', 'Demo', 'now')`,
		`INSERT INTO projects VALUES ('p2', 'other', 'Other', 'now')`,
		`INSERT INTO objects VALUES ('d1', 'p1', 'document', 1, 'o', 't1')`,
		`INSERT INTO revisions VALUES ('d1', 1, 'create', NULL, 0, 'Report', 'Gauge drifts', '{}', 'o', 't1')`,
		`INSERT INTO objects VALUES ('d2', 'p2', 'document', 1, 'o', 't1')`,
		`INSERT INTO revisions VALUES ('d2', 1, 'create', NULL, 0, 'Other', 'Elsewhere', '{}', 'o', 't1')`) {
		if _, err := v4.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	v4.Close()

	db := open(t, dir)
	defer db.Close()
	var version, settings int
	db.Read.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	db.Read.QueryRowContext(ctx, `SELECT count(*) FROM semantic_settings`).Scan(&settings)
	if version != len(migrations) || version < 5 || settings != 0 {
		t.Fatalf("user_version = %d, semantic_settings = %d", version, settings)
	}
	hash := `x'` + strings.Repeat("ab", 32) + `'`
	err = db.Write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO semantic_profiles VALUES (1, 'gemini', 'https://e', 'm', 4, 1, 'v1', 'c1')`,
			`INSERT INTO semantic_profiles VALUES (2, 'gemini', 'https://e', 'm2', 4, 1, 'v1', 'c1')`,
			`INSERT INTO semantic_settings VALUES (1, 1, 1, 'now')`,
			`INSERT INTO semantic_vectors VALUES (1, 1, ` + hash + `, x'0000803f')`,
			`INSERT INTO semantic_vectors VALUES (2, 2, ` + hash + `, x'0000803f')`,
			`INSERT INTO semantic_passages VALUES (1, 'p1', 'd1', 1, 0, 1)`,
			`INSERT INTO semantic_passages VALUES (1, 'p1', 'd1', 1, 1, 1)`,
			`INSERT INTO semantic_passages VALUES (2, 'p2', 'd2', 1, 0, 2)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("semantic tables unusable on upgraded data: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO semantic_profiles VALUES (3, 'gemini', 'https://e', 'm', 4, 1, 'v1', 'c1')`,
		`INSERT INTO semantic_settings VALUES (2, 1, NULL, 'now')`,
		`UPDATE semantic_settings SET generation = 0`,
		`INSERT INTO semantic_vectors VALUES (2, 1, x'00', x'0000803f')`,
		`INSERT INTO semantic_vectors VALUES (3, 1, ` + hash + `, x'00')`,
		`INSERT INTO semantic_passages VALUES (1, 'p1', 'missing', 1, 0, 1)`,
		`INSERT INTO semantic_passages VALUES (1, 'p1', 'd1', 1, 2, 99)`,
		// Scope: a passage stays within its object's project and its vector's profile.
		`UPDATE semantic_settings SET profile_id = 99`,
		`INSERT INTO semantic_passages VALUES (1, 'p1', 'd2', 1, 1, 1)`,
		`INSERT INTO semantic_passages VALUES (2, 'p2', 'd1', 1, 1, 2)`,
		`INSERT INTO semantic_passages VALUES (1, 'p1', 'd1', 1, 2, 2)`,
		`UPDATE semantic_passages SET vector_id = 2 WHERE profile_id = 1`,
		`UPDATE semantic_passages SET project_id = 'p2' WHERE profile_id = 1`,
		// Revisions: a passage must map an existing revision of its object.
		`INSERT INTO semantic_passages VALUES (1, 'p1', 'd1', 2, 2, 1)`,
		`UPDATE semantic_passages SET revision = 7 WHERE profile_id = 1`,
	} {
		err := db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err })
		if err == nil {
			t.Errorf("constraint not enforced: %s", q)
		}
	}
}

func TestOpenExistingNeverCreatesOrMigrates(t *testing.T) {
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "nodata")
	if _, err := OpenExisting(ctx, missing); err == nil {
		t.Fatal("opened a missing database")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created the data directory")
	}
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := OpenExisting(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.ExecContext(ctx, `CREATE TABLE x (y)`); err == nil {
		t.Fatal("read-only handle wrote")
	}
	ro.Close()
	if err := db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(`PRAGMA user_version = 1`); return err }); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := OpenExisting(ctx, dir); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("older schema: %v", err)
	}
}

func TestOpenWritableChecksOwnerBeforeMigration(t *testing.T) {
	dir := t.TempDir()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "cellar.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(migrations[0] + "; PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	if db, err := OpenWritable(context.Background(), dir); err == nil {
		db.Close()
		t.Fatal("opened an unbootstrapped target")
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("unbootstrapped target version %d: %v", version, err)
	}
}

// A version 6 database keeps its projects and objects and gains empty global memory
// tables whose keys and checks hold.
func TestMigratesV6DatabaseToGlobalMemory(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	v6, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(append([]string{}, migrations[:6]...), `PRAGMA user_version = 6`,
		`INSERT INTO principals VALUES ('o', 'owner', 'Owner', x'00', 'now', NULL)`,
		`INSERT INTO principals VALUES ('c', 'client', 'Laptop', x'01', 'now', NULL)`,
		`INSERT INTO projects (id, slug, name, created_at) VALUES ('p1', 'global', 'A project named global', 'now')`,
		`INSERT INTO objects VALUES ('d1', 'p1', 'decision', 1, 'o', 't1')`,
		`INSERT INTO revisions VALUES ('d1', 1, 'create', NULL, 0, 'Keep', 'body', '{}', 'o', 't1')`) {
		if _, err := v6.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	v6.Close()

	db := open(t, dir)
	defer db.Close()
	var version, objects, entries int
	db.Read.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	db.Read.QueryRowContext(ctx, `SELECT count(*) FROM revisions`).Scan(&objects)
	db.Read.QueryRowContext(ctx, `SELECT count(*) FROM global_entries`).Scan(&entries)
	if version != len(migrations) || version < 7 || objects != 1 || entries != 0 {
		t.Fatalf("user_version = %d, revisions = %d, global_entries = %d", version, objects, entries)
	}
	exec := func(q string) error {
		return db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err })
	}
	for _, q := range []string{
		`INSERT INTO global_entries VALUES ('g1', 'context', 1, 'o', 't1')`,
		`INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, author_id, created_at) VALUES ('g1', 1, 'create', 0, 'Answer in Spanish', '', 'o', 't1')`,
		`INSERT INTO global_idempotency VALUES ('o', 'k', x'00', 'g1', 1, 't1')`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO global_entries VALUES ('g2', 'note', 1, 'o', 't1')`,
		`INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, author_id, created_at) VALUES ('g1', 2, 'undo', 0, 't', '', 'o', 't1')`,
		`INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, author_id, created_at) VALUES ('missing', 1, 'create', 0, 't', '', 'o', 't1')`,
		`INSERT INTO global_idempotency VALUES ('o', 'k2', x'00', 'g1', 9, 't1')`,
	} {
		if exec(q) == nil {
			t.Errorf("constraint not enforced: %s", q)
		}
	}
}

// Version 9 granted access per project and on global memory. Version 10 keeps one level per
// client, which never gains a kind of writing the client did not have.
func TestUpgradeToAccessLevels(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v9, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"none": "read", "reader": "read", "gone": "read", "writer": "projects", "both": "projects", "full": "full", "gwrite": "read"}
	qs := append(append([]string{}, migrations[:9]...), `PRAGMA user_version = 9`,
		`INSERT INTO projects (id, slug, name, created_at) VALUES ('p1', 'one', 'One', 'now')`,
		`INSERT INTO semantic_profiles VALUES (1, 'p1', 'gemini', 'https://e', 'm', 4, 1, 'v1', 'c1')`,
		`INSERT INTO semantic_settings VALUES ('p1', 1, 1, 'now')`)
	i := 0
	for id := range want {
		i++
		qs = append(qs, fmt.Sprintf(`INSERT INTO principals VALUES ('%s', 'client', '%s', x'%02x', 'now', NULL)`, id, id, i))
	}
	qs = append(qs, `INSERT INTO project_access VALUES ('p1', 'writer', 'now', NULL), ('p1', 'both', 'now', NULL), ('p1', 'full', 'now', NULL), ('p1', 'gone', 'now', 'now')`,
		`INSERT INTO global_access VALUES ('reader', 'now', NULL, 0), ('both', 'now', NULL, 0), ('full', 'now', NULL, 1), ('gwrite', 'now', NULL, 1), ('writer', 'now', 'now', 1)`)
	for _, q := range qs {
		if _, err := v9.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	v9.Close()

	db := open(t, dir)
	defer db.Close()
	for id, access := range want {
		var got string
		if err := db.Read.QueryRowContext(ctx, `SELECT access FROM principals WHERE id = ?`, id).Scan(&got); err != nil || got != access {
			t.Errorf("%s: %q %v, want %q", id, got, err, access)
		}
	}
	var settings int
	if err := db.Read.QueryRowContext(ctx, `SELECT count(*) FROM semantic_settings`).Scan(&settings); err != nil || settings != 0 {
		t.Errorf("semantic search active after the upgrade: %d %v", settings, err)
	}
}

// Public pages become unlisted ones, also in the log that undoes them.
func TestMigratesPublicPages(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	old, err := sql.Open("sqlite", "file:"+dir+"/cellar.db")
	if err != nil {
		t.Fatal(err)
	}
	const n = 12 // before the migration under test
	for _, q := range append(append([]string{}, migrations[:n]...), fmt.Sprintf(`PRAGMA user_version = %d`, n),
		`PRAGMA foreign_keys = OFF`,
		`DROP TRIGGER artifacts_page`,
		`INSERT INTO artifact_pages VALUES ('a', 'aaaaaaaaaaaa', 'public', 'T', ''), ('b', 'bbbbbbbbbbbb', 'private', '', '')`,
		`INSERT INTO change_log VALUES (1, 'page', 'p', 'a', 't', '{"visibility":"private","title":""}', '{"visibility":"public","title":"T"}', NULL, 'now')`) {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	db := open(t, dir)
	defer db.Close()
	var got string
	if err := db.Read.QueryRowContext(ctx, `SELECT (SELECT group_concat(visibility) FROM (SELECT visibility FROM artifact_pages ORDER BY key)) || before || after FROM change_log`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `unlisted,private{"visibility":"private","title":""}{"visibility":"unlisted","title":"T"}`; got != want {
		t.Fatalf("got %s", got)
	}
}

// Skills need two rebuilt tables: everything that refers to them must still find its row.
func TestMigratesToSkills(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	old, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	old.SetMaxOpenConns(1)
	const n = 13 // before the migration under test
	for _, q := range append(append([]string{}, migrations[:n]...), fmt.Sprintf(`PRAGMA user_version = %d`, n),
		`INSERT INTO principals (id, kind, name, token_hash, created_at) VALUES ('o', 'owner', 'Owner', x'01', 'now')`,
		`INSERT INTO projects (id, slug, name, created_at) VALUES ('p', 'one', 'One', 'now')`,
		`INSERT INTO semantic_profiles VALUES (1, 'gemini', 'https://e', 'm', 1, 1, 'v1', 'c1')`,
		`INSERT INTO semantic_vectors VALUES (1, 1, zeroblob(32), zeroblob(4))`,
		`WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i WHERE n < 3000) INSERT INTO objects SELECT 'x' || n, 'p', 'finding', 1, 'o', 'now' FROM i`,
		`INSERT INTO revisions SELECT id, 1, 'create', NULL, 0, 'T', 'B', '{}', 'o', 'now' FROM objects`,
		`INSERT INTO search_docs (object_id, project_id, type, live, updated_at) SELECT id, 'p', type, 1, 'now' FROM objects`,
		`INSERT INTO semantic_passages SELECT 1, 'p', id, 1, o.n, 1 FROM objects, (SELECT 0 AS n UNION SELECT 1 UNION SELECT 2) o`,
		`INSERT INTO global_entries VALUES ('g', 'context', 1, 'o', 'now')`,
		`INSERT INTO global_revisions VALUES ('g', 1, 'create', 0, 'Rules', 'Body', 'o', 'now')`) {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	old.Close()

	start := time.Now()
	db := open(t, dir)
	defer db.Close()
	// Well under a second as built, several with the race detector; without its index, minutes with it.
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("the migration took %v", d)
	}
	var broken, objects, entries, left int
	if err := db.Read.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM pragma_foreign_key_check), (SELECT count(*) FROM objects),
		(SELECT count(*) FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.description = ''),
		(SELECT count(*) FROM sqlite_schema WHERE name LIKE 'migrating%')`).Scan(&broken, &objects, &entries, &left); err != nil {
		t.Fatal(err)
	}
	if broken != 0 || objects != 3000 || entries != 1 || left != 0 {
		t.Fatalf("broken %d, objects %d, entries %d, left %d", broken, objects, entries, left)
	}
	for _, q := range []string{`INSERT INTO objects VALUES ('s', 'p', 'skill', 1, 'o', 'now', NULL)`, `INSERT INTO global_entries VALUES ('s', 'skill', 1, 'o', 'now')`} {
		if err := db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err }); err != nil {
			t.Error(err)
		}
	}
	// The references still hold: a parent in use cannot go.
	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE id = 'x1'`)
		return err
	}); err == nil {
		t.Error("deleted an object with revisions")
	}
}

// Global memory gets its search index with the entries already there, except the removed ones.
func TestMigrationBackfillsGlobalIndex(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	const n = 16 // before the migration under test
	if err := CreateVersion(ctx, dir, n); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", "file:"+dir+"/cellar.db?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO principals (id, kind, name, token_hash, created_at) VALUES ('o', 'owner', 'Owner', x'01', 'now')`,
		`INSERT INTO global_entries VALUES ('g', 'context', 2, 'o', 'now'), ('s', 'skill', 1, 'o', 'now'), ('r', 'finding', 2, 'o', 'now')`,
		`INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, description, author_id, created_at) VALUES
			('g', 1, 'create', 0, 'Rules', 'zephyr', '', 'o', 'now'), ('g', 2, 'update', 0, 'Rules', 'mistral', '', 'o', 'now'),
			('s', 1, 'create', 0, 'deploy', 'Steps', 'When shipping', 'o', 'now'),
			('r', 1, 'create', 0, 'Old', 'mistral', '', 'o', 'now'), ('r', 2, 'remove', 1, 'Old', 'mistral', '', 'o', 'now')`,
	} {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	old.Close()

	db := open(t, dir)
	defer db.Close()
	for query, want := range map[string]string{"mistral": "g", "shipping": "s", "steps": "s", "zephyr": ""} {
		var got string
		if err := db.Read.QueryRowContext(ctx, `SELECT coalesce(group_concat(entry_id), '') FROM global_fts WHERE global_fts MATCH ?`, query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s finds %q, want %q", query, got, want)
		}
	}
}
