package artifactops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// A cancelled or expired export stores nothing and stops its generator.
func TestExportCancelled(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	bs, err := blobs.Open(t.TempDir())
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
	cancel()
	_, err = export(cctx, arts, svc, owner, exportIn{Project: "c", Objects: picks, IdempotencyKey: "k"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	// The key was not consumed: the same request succeeds afterwards.
	ref, err := export(ctx, arts, svc, owner, exportIn{Project: "c", Objects: picks, IdempotencyKey: "k"})
	if err != nil || ref.Size < 20*200<<10 {
		t.Fatalf("export after cancellation: %+v %v", ref, err)
	}
}
