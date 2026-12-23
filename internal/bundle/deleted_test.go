package bundle

import (
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

// Deleted entries travel as they are: those in the trash whole, and those deleted for good
// as what still cites them needs them.
func TestDeletedEntriesSurviveExportAndImport(t *testing.T) {
	f := setup(t)
	g := fromFixture(f)
	ref := func(id string) []core.RefInput { return []core.RefInput{{ObjectID: id, Section: "Depth"}} }
	doc := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeHandoff, Title: "Cited", Body: "# Depth\n4 m", Fields: map[string]string{"next_action": "go"}}))
	must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeFinding, Title: "Citing", References: ref(doc.ID)}))
	board := must(g.svc.CreateCanvas(f.ctx, f.owner, f.alpha.ID, "", core.TypeDocument, "Board", core.Canvas{Version: 1,
		Elements: []core.CanvasElement{{ID: "c", Kind: "card", Width: 1, Height: 1, ObjectID: doc.ID, Section: "Depth"}}}))
	old := filepath.Join(t.TempDir(), "old")
	must(f.export(t, old, true))
	must(g.svc.DeleteObject(f.ctx, f.owner, f.alpha.ID, doc.ID, "", 1))
	if err := g.svc.Purge(f.ctx, f.owner, doc.ID); err != nil {
		t.Fatal(err)
	}
	must(g.svc.DeleteObject(f.ctx, f.owner, f.alpha.ID, board.ID, "", 1))
	out := filepath.Join(t.TempDir(), "new")
	must(f.export(t, out, true))

	n := newTarget(t)
	must(n.importDir(t, out, "copy", true))
	id := n.localID(t, "object", board.ID)
	owner := n.owner
	if err := n.svc.Restore(f.ctx, owner, id); err != nil {
		t.Fatal(err)
	}
	got := must(n.svc.GetObject(f.ctx, owner, "copy", id, 0))
	if len(got.References) != 1 || got.References[0].Title != "Cited" || !got.References[0].Purged || got.References[0].Section != "Depth" {
		t.Fatalf("references %+v", got.References)
	}
	if again := must(n.importDir(t, out, "copy", true)); again.Objects != 0 {
		t.Fatalf("imported again: %+v", again)
	}

	// The copy imported before the deletion stays.
	m := newTarget(t)
	must(m.importDir(t, old, "copy", true))
	must(m.importDir(t, out, "copy", true))
	if x := must(m.svc.GetObject(f.ctx, m.owner, "copy", m.localID(t, "object", doc.ID), 0)); x.Removed || x.Body == "" {
		t.Fatalf("copy %+v", x)
	}
}
