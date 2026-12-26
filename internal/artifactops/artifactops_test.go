package artifactops

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// stagedContext is cancelled once an upload has written over 1 KiB under dir: for an export, in the middle of an object.
type stagedContext struct {
	context.Context
	cancel context.CancelFunc
	dir    string
}

func (c stagedContext) Err() error {
	files, _ := filepath.Glob(filepath.Join(c.dir, "blobs", "staging", "put-*"))
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Size() > 1<<10 {
			c.cancel()
		}
	}
	return c.Context.Err()
}

type fixture struct {
	db    *store.DB
	svc   *core.Service
	arts  *core.Artifacts
	dir   string // of the blobs
	owner core.Principal
}

// setup opens a store with an owner and the project c.
func setup(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	bs, err := blobs.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	arts, err := core.NewArtifacts(svc, bs, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := svc.BootstrapOwner(ctx, false)
	owner, _ := svc.Authenticate(ctx, token)
	if _, err := svc.CreateProject(ctx, owner, "c", "C"); err != nil {
		t.Fatal(err)
	}
	return fixture{db, svc, arts, dir, owner}
}

// An export cancelled while it is generated stores nothing and stops its generator.
func TestExportCancelled(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	svc, arts, owner := f.svc, f.arts, f.owner
	var picks []Pick
	for range 20 {
		d, err := svc.CreateObject(ctx, owner, "c", "", core.Draft{Type: core.TypeDocument, Title: "Doc", Body: strings.Repeat("y", 200<<10)})
		if err != nil {
			t.Fatal(err)
		}
		picks = append(picks, Pick{d.ID, 1})
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := export(stagedContext{cctx, cancel, f.dir}, arts, svc, owner, exportIn{Project: "c", Objects: picks, IdempotencyKey: "k"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if list, err := arts.List(ctx, owner, "c"); err != nil || len(list) != 0 {
		t.Fatalf("a cancelled export stored %+v %v", list, err)
	}
	// The key was not consumed: the same request succeeds afterwards.
	ref, err := export(ctx, arts, svc, owner, exportIn{Project: "c", Objects: picks, IdempotencyKey: "k"})
	if err != nil || ref.Size < 20*200<<10 {
		t.Fatalf("export after cancellation: %+v %v", ref, err)
	}
}

// A new title for a page that is made private meanwhile leaves it private.
func TestPageChangeKeepsConcurrentPrivacy(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	x, err := f.arts.Create(ctx, f.owner, "c", "", core.ArtifactInput{Filename: "a.txt", Page: core.PageChange{Visibility: core.PageUnlisted}}, strings.NewReader("a"))
	if err != nil {
		t.Fatal(err)
	}
	u := NewUploads(f.arts, nil, "")
	title := "New"
	done := make(chan error, 1)
	writer := (*sql.DB)(reflect.ValueOf(f.db).Elem().FieldByName("write").UnsafePointer())
	waits := writer.Stats().WaitCount
	if err := f.db.Write(ctx, func(tx *sql.Tx) error {
		go func() {
			_, err := u.setPage(ctx, f.owner, "c", x.ID, pageChange{Title: &title})
			done <- err
		}()
		// Once it waits for the writer it has read all it reads before its own transaction.
		for start := time.Now(); writer.Stats().WaitCount == waits; time.Sleep(time.Millisecond) {
			if time.Since(start) > 10*time.Second {
				return errors.New("the title change never wrote")
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE artifact_pages SET visibility = 'private' WHERE artifact_id = ?`, x.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p, err := f.arts.Page(ctx, f.owner, "c", x.ID); err != nil || p.Visibility != core.PagePrivate || p.Title != "New" {
		t.Fatalf("page %+v %v", p, err)
	}
}
