package bundle

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

// Deleting an artifact leaves the canvases that show it editable, exportable and importable.
func TestCanvasOutlivesItsImages(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(map[bool]string{false: "trash", true: "for good"}[purge], func(t *testing.T) {
			f := setup(t)
			img := func(id string, rev int) core.CanvasElement {
				return core.CanvasElement{ID: id, Kind: core.KindImage, Width: 200, Height: 100, ArtifactID: f.art1.ID, Revision: rev}
			}
			cv := must(f.svc.CreateCanvas(f.ctx, f.a, f.alpha.ID, "", "", "Map", core.Canvas{Version: 1, Elements: []core.CanvasElement{img("i", 1)}}))
			early := filepath.Join(t.TempDir(), "early")
			must(f.export(t, early, false))
			if err := f.arts.Delete(f.ctx, f.owner, f.alpha.ID, f.art1.ID); err != nil {
				t.Fatal(err)
			}
			if purge {
				if err := f.svc.Purge(f.ctx, f.owner, f.art1.ID); err != nil {
					t.Fatal(err)
				}
			}

			apply := func(rev int, ch core.CanvasChange) error {
				_, err := f.svc.ApplyCanvas(f.ctx, f.a, f.alpha.ID, cv.ID, "", rev, ch)
				return err
			}
			moved := img("i", 1)
			moved.X = 40
			for i, ch := range []core.CanvasChange{
				{Title: "Renamed"},
				{Upsert: []core.CanvasElement{moved}},
				{Delete: []string{"i"}},
				{Upsert: []core.CanvasElement{moved}}, // undone in the editor
			} {
				if err := apply(i+1, ch); err != nil {
					t.Fatalf("change %d: %v", i+1, err)
				}
			}
			// Nothing new may show it: not another revision, nor another canvas.
			for _, rev := range []int{0, 2, 99} {
				if err := apply(5, core.CanvasChange{Upsert: []core.CanvasElement{img("n", rev)}}); !errors.Is(err, core.ErrInvalid) {
					t.Errorf("image at revision %d: %v", rev, err)
				}
			}
			if _, err := f.svc.CreateCanvas(f.ctx, f.a, f.alpha.ID, "", "", "New", core.Canvas{Version: 1, Elements: []core.CanvasElement{img("i", 1)}}); !errors.Is(err, core.ErrInvalid) {
				t.Errorf("new canvas: %v", err)
			}

			out := filepath.Join(t.TempDir(), "late")
			must(f.export(t, out, false))
			g := newTarget(t)
			must(g.importDir(t, out, "copy", false))
			local := g.localID(t, "object", cv.ID)
			got := must(g.svc.GetCanvas(f.ctx, g.owner, "copy", local, 0))
			if got.Revision != 5 || len(got.Canvas.Elements) != 1 || got.Canvas.Elements[0].ArtifactID != f.art1.ID || got.Canvas.Elements[0].X != 40 {
				t.Fatalf("imported %+v", got)
			}
			if sum := must(g.importDir(t, out, "copy", false)); sum.Revisions != 0 {
				t.Fatalf("imported again: %+v", sum)
			}
			must(g.svc.ApplyCanvas(f.ctx, g.owner, "copy", local, "", 5, core.CanvasChange{Title: "Edited here"}))
			g.export(t, "copy")

			// Where an earlier import brought the artifact, the canvas keeps showing it.
			h := newTarget(t)
			must(h.importDir(t, early, "copy", false))
			must(h.importDir(t, out, "copy", false))
			got = must(h.svc.GetCanvas(f.ctx, h.owner, "copy", h.localID(t, "object", cv.ID), 0))
			if got.Revision != 5 || got.Canvas.Elements[0].ArtifactID != h.localID(t, "artifact", f.art1.ID) {
				t.Fatalf("imported over an earlier copy %+v", got)
			}
		})
	}
}
