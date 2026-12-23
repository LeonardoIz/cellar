package bundle

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

// Cited artifacts need version 3, follow their artifact's local ID, and keep their filename
// when the artifact was deleted at the source.
func TestArtifactCitationsSurviveExportAndImport(t *testing.T) {
	f := setup(t)
	cited := []core.ArtifactRefInput{{ArtifactID: f.art1.ID, Revision: 1}, {ArtifactID: f.art2.ID}}
	doc := must(f.svc.CreateObject(f.ctx, f.a, f.alpha.ID, "", core.Draft{Type: core.TypeFinding, Title: "Cites files", Artifacts: cited}))
	export := func() (string, *Bundle) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "x")
		must(f.export(t, out, false))
		b := must(Load(f.ctx, out))
		b.Close()
		return out, b
	}
	check := func(g *target, want ...string) {
		t.Helper()
		o := must(g.svc.GetObject(f.ctx, g.owner, "copy", g.localID(t, "object", doc.ID), 0))
		var got []string
		for _, a := range o.Artifacts {
			state := a.Filename
			if a.Purged {
				state += " unavailable"
			}
			got = append(got, a.ArtifactID+" "+state)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("citations %q, want %q", got, want)
		}
	}
	importTwice := func(g *target, out string) {
		t.Helper()
		must(g.importDir(t, out, "copy", false))
		before := g.counts(t)
		must(g.importDir(t, out, "copy", false))
		if after := g.counts(t); !maps.Equal(before, after) {
			t.Fatalf("counts %v, then %v", before, after)
		}
	}

	early, b := export()
	if b.Manifest.Version != Version040 {
		t.Fatalf("version %d", b.Manifest.Version)
	}
	g := newTarget(t)
	importTwice(g, early)
	local := func(g *target, id string) string { return g.localID(t, "artifact", id) + " report.txt" }
	check(g, local(g, f.art1.ID), local(g, f.art2.ID))

	for name, change := range map[string]func(*ArtifactReference){
		"filename": func(a *ArtifactReference) { a.Filename = "other.txt" },
		"revision": func(a *ArtifactReference) { a.Revision = 9 },
		"zero":     func(a *ArtifactReference) { a.Revision = 0 },
		"ID":       func(a *ArtifactReference) { a.ArtifactID = "x" },
		"twice":    func(a *ArtifactReference) { a.ArtifactID, a.Revision = f.art2.ID, 1 },
	} {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, early)
			edit(t, dir, objectPath(doc.ID), func(o *Object) { change(&o.Revisions[0].Artifacts[0]) })
			if _, err := Load(f.ctx, dir); err == nil {
				t.Fatal("loaded")
			}
		})
	}

	if err := f.arts.Delete(f.ctx, f.owner, f.alpha.ID, f.art1.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Purge(f.ctx, f.owner, f.art1.ID); err != nil {
		t.Fatal(err)
	}
	late, _ := export()
	n := newTarget(t)
	importTwice(n, late)
	check(n, f.art1.ID+" report.txt unavailable", local(n, f.art2.ID))
	n.export(t, "copy")

	// Where an earlier import brought the artifact, the citation keeps showing it.
	h := newTarget(t)
	must(h.importDir(t, early, "copy", false))
	importTwice(h, late)
	check(h, local(h, f.art1.ID), local(h, f.art2.ID))
}
