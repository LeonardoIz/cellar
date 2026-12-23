package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/store"
)

// A backup made by an earlier version restores as it is and is migrated when first opened.
func TestRestoreAcceptsEarlierSchema(t *testing.T) {
	ctx := context.Background()
	old := store.SchemaVersion() - 1
	for name, extra := range map[string]string{"intact": "", "altered": `CREATE TABLE extra (x)`} {
		t.Run(name, func(t *testing.T) {
			in := t.TempDir()
			if err := store.CreateVersion(ctx, in, old); err != nil {
				t.Fatal(err)
			}
			raw := must(sql.Open("sqlite", filepath.Join(in, "cellar.db")))
			must(raw.Exec(`INSERT INTO projects (id, slug, name, created_at) VALUES ('p1', 'demo', 'Demo', 'now');` + extra))
			raw.Close()
			if err := os.MkdirAll(filepath.Join(in, "blobs", "sha256"), 0o700); err != nil {
				t.Fatal(err)
			}
			m := Manifest{Format: Format, Version: Version, SchemaVersion: old, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
				Database: must(hashFile(ctx, filepath.Join(in, "cellar.db"), "cellar.db")), Blobs: []bundle.File{}}
			b := must(json.MarshalIndent(m, "", "  "))
			if err := os.WriteFile(filepath.Join(in, "manifest.json"), append(b, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}

			data := t.TempDir()
			_, err := Restore(ctx, in, data)
			if extra != "" {
				if err == nil {
					t.Fatal("restored a database that no version made")
				}
				assertEmpty(t, data)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			db := must(store.Open(ctx, data))
			defer db.Close()
			if n := count(t, db.Read, `SELECT count(*) FROM projects WHERE name = 'Demo'`); n != 1 || db.UpgradedFrom != old {
				t.Fatalf("%d projects, upgraded from %d", n, db.UpgradedFrom)
			}
		})
	}
}
