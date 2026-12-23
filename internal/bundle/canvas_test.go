package bundle

import (
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

// A canvas names objects and artifacts by ID; import must rewrite them to the local ones.
func TestCanvasSurvivesExportAndImport(t *testing.T) {
	f := setup(t)
	c := core.Canvas{Version: 1, Elements: []core.CanvasElement{
		{ID: "card", Kind: core.KindCard, Width: 200, Height: 100, ObjectID: f.doc.ID, Section: "Results"},
		{ID: "img", Kind: core.KindImage, Width: 200, Height: 100, ArtifactID: f.art1.ID, Revision: 1, Text: "Load chart"},
		{ID: "arrow", Kind: core.KindArrow, From: "card", To: "img"},
	}}
	cv := must(f.svc.CreateCanvas(f.ctx, f.a, f.alpha.ID, "", "", "Load map", c))
	cv = must(f.svc.ApplyCanvas(f.ctx, f.a, f.alpha.ID, cv.ID, "", 1, core.CanvasChange{Delete: []string{"arrow"}}))
	must(f.svc.UndoObject(f.ctx, f.owner, f.alpha.ID, cv.ID, "", 2))

	out := filepath.Join(t.TempDir(), "b")
	if _, err := f.export(t, out, false); err != nil {
		t.Fatal(err)
	}
	g := newTarget(t)
	if _, err := g.importDir(t, out, "copy", false); err != nil {
		t.Fatal(err)
	}
	local := g.localID(t, "object", cv.ID)
	got := must(g.svc.GetCanvas(f.ctx, g.owner, "copy", local, 0))
	if got.Revision != 3 || got.Format != core.FormatCanvas || len(got.Canvas.Elements) != 3 {
		t.Fatalf("imported canvas %+v", got)
	}
	card, img := got.Canvas.Elements[0], got.Canvas.Elements[1]
	if card.ObjectID != g.localID(t, "object", f.doc.ID) || card.Revision != f.doc.CurrentRevision ||
		img.ArtifactID != g.localID(t, "artifact", f.art1.ID) || img.Revision != 1 {
		t.Fatalf("IDs not remapped: %+v %+v", card, img)
	}
	if len(got.References) != 1 || got.References[0].ObjectID != card.ObjectID || got.Body != "Load chart" {
		t.Fatalf("references or body: %+v %q", got.References, got.Body)
	}
	// Repeating the import writes nothing, and the imported canvas is editable.
	if sum, err := g.importDir(t, out, "copy", false); err != nil || sum.Revisions != 0 || sum.Artifacts != 0 {
		t.Fatalf("re-import: %+v %v", sum, err)
	}
	must(g.svc.ApplyCanvas(f.ctx, g.owner, "copy", local, "", 3, core.CanvasChange{Title: "Renamed"}))
}
