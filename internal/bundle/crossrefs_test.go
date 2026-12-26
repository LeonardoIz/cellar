package bundle

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// A section that only the fences of 0.4.0 left outside code is still a valid citation in a bundle.
func TestCitationsOfOldSectionsSurviveExportAndImport(t *testing.T) {
	f := setup(t)
	doc := must(f.svc.CreateObject(f.ctx, f.a, "alpha", "", core.Draft{Type: core.TypeDocument, Title: "Fenced", Body: "````\n```\n# Old\ntext\n````"}))
	must(f.svc.CreateObject(f.ctx, f.a, "alpha", "", core.Draft{Type: core.TypeDocument, Title: "Citing", References: []core.RefInput{{ObjectID: doc.ID, Section: "Old"}}}))
	out := filepath.Join(t.TempDir(), "bundle")
	must(f.export(t, out, false))
	g := newTarget(t)
	must(g.importDir(t, out, "copy", false))
	if s := must(g.svc.ReadSection(f.ctx, g.owner, "copy", g.localID(t, "object", doc.ID), 1, "Old")); s.Content != "text\n````" {
		t.Fatalf("section %+v", s)
	}
}

// A project travels without the entries of other projects that it cites: their citations keep
// the title and the name of the project.
func TestExportsAProjectThatCitesAnother(t *testing.T) {
	f := setup(t)
	g := fromFixture(f)
	must(g.svc.CreateProject(f.ctx, f.owner, "abroad", "Abroad"))
	doc := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Cited", Body: "# Part\nsecret-of-alpha"}))
	other := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Other"}))
	private := must(g.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeNote, Title: "Private title"}))
	cites := must(g.svc.CreateObject(f.ctx, f.owner, "abroad", "", core.Draft{Type: core.TypeDocument, Title: "Citing", References: []core.RefInput{{ObjectID: doc.ID, Section: "Part"}}}))
	note := must(g.svc.CreateObject(f.ctx, f.owner, "abroad", "", core.Draft{Type: core.TypeNote, Title: "Note", References: []core.RefInput{{ObjectID: private.ID}}}))
	board := must(g.svc.CreateCanvas(f.ctx, f.owner, "abroad", "", core.TypeDocument, "Board", core.Canvas{Version: 1,
		Elements: []core.CanvasElement{{ID: "card", Kind: core.KindCard, Width: 200, Height: 100, ObjectID: doc.ID}}}))
	export := func(notes bool) (string, Summary) {
		t.Helper()
		ro := must(store.OpenExisting(f.ctx, f.dir))
		defer ro.Close()
		out := filepath.Join(t.TempDir(), "x")
		return out, must(Export(f.ctx, ro, f.bs, f.dir, out, Options{Project: "abroad", IncludeNotes: notes}))
	}
	n := newTarget(t)
	ref := func(slug, source string) core.Reference {
		t.Helper()
		o := must(n.svc.GetObject(f.ctx, n.owner, slug, n.localID(t, "object", source), 0))
		if len(o.References) == 0 {
			t.Fatalf("%s lost its reference", o.Title)
		}
		return o.References[0]
	}

	// Without notes, not even the title of a cited note leaves.
	out, sum := export(false)
	b := must(Load(f.ctx, out))
	b.Close()
	if x := b.Manifest.External; sum.External != 1 || b.Summary.External != 1 || b.Manifest.Version != VersionExternal ||
		len(x) != 1 || x[0].ID != doc.ID || x[0].Project != "Alpha" || len(x[0].Revisions) != 1 {
		t.Fatalf("external %+v, summary %+v", x, sum)
	}
	n.importTwice(t, out, "plain")
	if r := ref("plain", cites.ID); r.Title != "Cited" || r.Project != "Alpha" || r.ProjectSlug != "" || r.Section != "Part" || !r.Removed || !r.Purged || r.Outdated {
		t.Fatalf("reference %+v", r)
	}
	card := must(n.svc.GetCanvas(f.ctx, n.owner, "plain", n.localID(t, "object", board.ID), 0)).Canvas.Elements[0]
	if card.ObjectID != n.localID(t, "object", doc.ID) {
		t.Fatalf("card %+v", card)
	}
	if got := must(n.svc.ListProjects(f.ctx, n.owner)); len(got) != 1 {
		t.Fatalf("projects %+v", got)
	}

	// A later bundle adds what was cited since.
	must(g.svc.UpdateObject(f.ctx, f.owner, f.alpha.ID, doc.ID, "", 1, core.Draft{Title: "Cited again"}))
	must(g.svc.UpdateObject(f.ctx, f.owner, "abroad", cites.ID, "", 1, core.Draft{Title: "Citing", References: []core.RefInput{{ObjectID: doc.ID}, {ObjectID: other.ID}}}))
	out, sum = export(true)
	if sum.External != 3 {
		t.Fatalf("summary %+v", sum)
	}
	must(n.importDir(t, out, "plain", true))
	if r := ref("plain", cites.ID); r.Title != "Cited again" || r.CitedRevision != 2 || !r.Purged {
		t.Fatalf("reference %+v", r)
	}
	if r := ref("plain", note.ID); r.Title != "Private title" || r.Type != core.TypeNote {
		t.Fatalf("reference %+v", r)
	}

	// The copy can be exported and imported in turn.
	re := n.export(t, "plain")
	if re.Summary.External != 3 || re.Manifest.External[0].Project != "Alpha" {
		t.Fatalf("external %+v", re.Manifest.External)
	}

	// The cited project is whole on its own, without what only the other one keeps.
	must(g.svc.DeleteObject(f.ctx, f.owner, f.alpha.ID, doc.ID, "", 2))
	if err := g.svc.Purge(f.ctx, f.owner, doc.ID); err != nil {
		t.Fatal(err)
	}
	alpha := filepath.Join(t.TempDir(), "alpha")
	if sum := must(f.export(t, alpha, true)); sum.External != 0 {
		t.Fatalf("summary %+v", sum)
	}
	b = must(Load(f.ctx, alpha))
	b.Close()
	if b.Manifest.Version != Version {
		t.Fatalf("version %d", b.Manifest.Version)
	}
	must(newTarget(t).importDir(t, alpha, "copy", true))

	for name, damage := range map[string]func(*Manifest){
		"old version":    func(m *Manifest) { m.Version = Version },
		"not listed":     func(m *Manifest) { m.External = m.External[1:] },
		"not cited":      func(m *Manifest) { m.External[0].Revisions[0].Revision = 9 },
		"unsorted":       func(m *Manifest) { m.External[0], m.External[1] = m.External[1], m.External[0] },
		"in the bundle":  func(m *Manifest) { m.External[0].ID = m.Objects[0].ID },
		"unknown type":   func(m *Manifest) { m.External[0].Type = "secret" },
		"no revisions":   func(m *Manifest) { m.External[0].Revisions = nil },
		"no title":       func(m *Manifest) { m.External[0].Revisions[0].Title = "" },
		"own project":    func(m *Manifest) { m.External[0].ProjectID = m.Project.ID },
		"two names":      func(m *Manifest) { m.External[0].Project = "Elsewhere" },
		"cited by a doc": func(m *Manifest) { m.External[0].Type = core.TypeNote },
	} {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, out)
			edit(t, dir, manifestPath, damage)
			if b, err := Load(context.Background(), dir); !errors.Is(err, ErrInvalid) {
				if err == nil {
					b.Close()
				}
				t.Fatalf("err = %v", err)
			}
		})
	}
}
