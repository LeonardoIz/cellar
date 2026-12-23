package bundle

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// Historical entries need version 3, with or without citations of other projects, and their
// replacement is the local entry after an import.
func TestHistoricalEntriesSurviveExportAndImport(t *testing.T) {
	f := setup(t)
	g := fromFixture(f)
	must(g.svc.CreateProject(f.ctx, f.owner, "home", "Home"))
	mark := func(id string) map[string]string {
		return map[string]string{core.FieldStatus: core.StatusHistorical, core.FieldReplacedBy: id}
	}
	next := must(g.svc.CreateObject(f.ctx, f.owner, "home", "", core.Draft{Type: core.TypeDecision, Title: "Next"}))
	old := must(g.svc.CreateObject(f.ctx, f.owner, "home", "", core.Draft{Type: core.TypeDecision, Title: "Old", Fields: mark(next.ID)}))
	board := must(g.svc.CreateCanvas(f.ctx, f.owner, "home", "", core.TypeDocument, "Board", core.Canvas{Version: 1, Elements: []core.CanvasElement{}}))
	fields := mark(next.ID)
	fields[core.FieldCanvas] = must(g.svc.GetObject(f.ctx, f.owner, "home", board.ID, 0)).Fields[core.FieldCanvas]
	must(g.svc.UpdateObject(f.ctx, f.owner, "home", board.ID, "", 1, core.Draft{Title: "Board", Fields: fields}))

	export := func() (string, *Bundle) {
		t.Helper()
		ro := must(store.OpenExisting(f.ctx, f.dir))
		defer ro.Close()
		out := filepath.Join(t.TempDir(), "x")
		must(Export(f.ctx, ro, f.bs, f.dir, out, Options{Project: "home"}))
		b := must(Load(f.ctx, out))
		b.Close()
		return out, b
	}
	n := newTarget(t)
	check := func(source, replacement string) {
		t.Helper()
		o := must(n.svc.GetObject(f.ctx, n.owner, "copy", n.localID(t, "object", source), 0))
		id := n.localID(t, "object", replacement)
		if o.Fields[core.FieldStatus] != core.StatusHistorical || o.Fields[core.FieldReplacedBy] != id || len(o.References) != 1 || o.References[0].ObjectID != id {
			t.Fatalf("%s: %+v %+v", o.Title, o.Fields, o.References)
		}
	}
	importTwice := func(out string) {
		t.Helper()
		must(n.importDir(t, out, "copy", false))
		before := n.counts(t)
		must(n.importDir(t, out, "copy", false))
		if after := n.counts(t); !maps.Equal(before, after) {
			t.Fatalf("counts %v, then %v", before, after)
		}
	}

	plain, b := export()
	if b.Manifest.Version != VersionHistorical || len(b.Manifest.External) != 0 {
		t.Fatalf("manifest %+v", b.Manifest)
	}
	importTwice(plain)
	check(old.ID, next.ID)
	check(board.ID, next.ID)

	away := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Elsewhere"}))
	must(g.svc.UpdateObject(f.ctx, f.owner, "home", old.ID, "", 1, core.Draft{Title: "Old", Fields: mark(away.ID)}))
	out, b := export()
	if b.Manifest.Version != VersionHistorical || len(b.Manifest.External) != 1 {
		t.Fatalf("manifest %+v", b.Manifest)
	}
	importTwice(out)
	o := must(n.svc.GetObject(f.ctx, n.owner, "copy", n.localID(t, "object", old.ID), 0))
	if id := n.localID(t, "object", away.ID); o.Fields[core.FieldReplacedBy] != id {
		t.Fatalf("replaced by %+v, want %s", o.Fields, id)
	}

	for name, version := range map[string]int{"version 1": Version, "version 2": VersionExternal} {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, plain)
			edit(t, dir, manifestPath, func(m *Manifest) { m.Version = version })
			if _, err := Load(f.ctx, dir); err == nil {
				t.Fatal("loaded")
			}
		})
	}
	for name, id := range map[string]string{"itself": old.ID, "not cited": board.ID} {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, plain)
			edit(t, dir, objectPath(old.ID), func(o *Object) { o.Revisions[0].Fields[core.FieldReplacedBy] = id })
			if _, err := Load(f.ctx, dir); err == nil {
				t.Fatal("loaded")
			}
		})
	}
	// Version 3 is only for bundles that need it.
	_, unmarked, _ := exported(t)
	dir := clone(t, unmarked)
	edit(t, dir, manifestPath, func(m *Manifest) { m.Version = VersionHistorical })
	if _, err := Load(f.ctx, dir); err == nil {
		t.Fatal("loaded")
	}
}
