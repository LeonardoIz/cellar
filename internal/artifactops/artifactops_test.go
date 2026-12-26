package artifactops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// An export cancelled while it is generated stores nothing and stops its generator.
func TestExportCancelled(t *testing.T) {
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
	_, err = export(stagedContext{cctx, cancel, dir}, arts, svc, owner, exportIn{Project: "c", Objects: picks, IdempotencyKey: "k"})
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
