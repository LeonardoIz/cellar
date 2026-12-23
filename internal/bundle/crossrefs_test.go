package bundle

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func TestProjectThatCitesAnotherIsNotExported(t *testing.T) {
	f := setup(t)
	g := fromFixture(f)
	must(g.svc.CreateProject(f.ctx, f.owner, "abroad", "Abroad"))
	doc := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Cited"}))
	cites := must(g.svc.CreateObject(f.ctx, f.owner, "abroad", "", core.Draft{Type: core.TypeNote, Title: "Citing", References: []core.RefInput{{ObjectID: doc.ID}}}))
	must(g.svc.UpdateObject(f.ctx, f.owner, "abroad", cites.ID, "", 1, core.Draft{Title: "Citing"}))
	export := func(notes bool) error {
		ro := must(store.OpenExisting(f.ctx, f.dir))
		defer ro.Close()
		_, err := Export(f.ctx, ro, f.bs, f.dir, filepath.Join(t.TempDir(), "x"), Options{Project: "abroad", IncludeNotes: notes})
		return err
	}
	err := export(true)
	if err == nil || !strings.Contains(err.Error(), `cites "Cited" in the project`) {
		t.Fatalf("err = %v", err)
	}
	// Without the note there is nothing in the way.
	if err := export(false); err != nil {
		t.Fatal(err)
	}

	// The cited project is whole on its own, without what only the other one keeps.
	must(g.svc.DeleteObject(f.ctx, f.owner, f.alpha.ID, doc.ID, "", 1))
	if err := g.svc.Purge(f.ctx, f.owner, doc.ID); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "alpha")
	must(f.export(t, out, true))
	n := newTarget(t)
	must(n.importDir(t, out, "copy", true))
}
