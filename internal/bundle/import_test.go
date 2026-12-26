package bundle

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// target is a bootstrapped store to import into.
type target struct {
	dir   string
	db    *store.DB
	svc   *core.Service
	bs    *blobs.Store
	owner core.Principal
}

func newTarget(t *testing.T) *target {
	t.Helper()
	ctx := context.Background()
	g := &target{dir: t.TempDir()}
	g.db = must(store.Open(ctx, g.dir))
	t.Cleanup(func() { g.db.Close() })
	g.svc = core.New(g.db)
	g.bs = must(blobs.Open(g.dir))
	g.owner = must(g.svc.Authenticate(ctx, must(g.svc.BootstrapOwner(ctx, false))))
	return g
}

// fromFixture imports into the fixture's own store, a same-store copy.
func fromFixture(f *fixture) *target {
	return &target{dir: f.dir, db: f.db, svc: f.svc, bs: f.bs, owner: f.owner}
}

func (g *target) importDir(t *testing.T, dir, slug string, notes bool) (ImportSummary, error) {
	t.Helper()
	b, err := Load(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	return Import(context.Background(), g.db, g.bs, b, ImportOptions{Project: slug, IncludeNotes: notes, MaxBlobBytes: 1 << 20})
}

// counts returns the row count of every table an import may write.
func (g *target) counts(t *testing.T) map[string]int {
	t.Helper()
	c := map[string]int{}
	for _, table := range []string{"principals", "projects", "objects", "revisions", "refs", "artifact_refs", "search_docs", "search_fts",
		"artifacts", "artifact_revisions", "import_projects", "import_principals", "import_ids", "import_revisions", "semantic_settings", "semantic_passages"} {
		var n int
		if err := g.db.Read.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		c[table] = n
	}
	return c
}

// importTwice imports the bundle in dir and checks that a second import adds and removes nothing.
func (g *target) importTwice(t *testing.T, dir, slug string) {
	t.Helper()
	must(g.importDir(t, dir, slug, false))
	before := g.counts(t)
	must(g.importDir(t, dir, slug, false))
	if after := g.counts(t); !maps.Equal(before, after) {
		t.Fatalf("counts %v, then %v", before, after)
	}
}

func (g *target) localID(t *testing.T, kind, sourceID string) string {
	t.Helper()
	var id string
	if err := g.db.Read.QueryRow(`SELECT local_id FROM import_ids WHERE kind = ? AND source_id = ?`, kind, sourceID).Scan(&id); err != nil {
		t.Fatalf("%s %s not mapped: %v", kind, sourceID, err)
	}
	return id
}

func (g *target) export(t *testing.T, slug string) *Bundle {
	t.Helper()
	ro := must(store.OpenExisting(context.Background(), g.dir))
	defer ro.Close()
	out := filepath.Join(t.TempDir(), "re")
	if _, err := Export(context.Background(), ro, g.bs, g.dir, out, Options{Project: slug, IncludeNotes: true}); err != nil {
		t.Fatal(err)
	}
	b := must(Load(context.Background(), out))
	t.Cleanup(func() { b.Close() })
	return b
}

func TestImportRoundTripsIntoSameStore(t *testing.T) {
	f, _, notes := exported(t)
	g := fromFixture(f)
	src := must(Load(f.ctx, notes))
	defer src.Close()
	sum, err := g.importDir(t, notes, "copy", true)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.CreatedProject || sum.Objects != 6 || sum.Revisions != 10 || sum.Artifacts != 2 || sum.ArtifactRevisions != 3 ||
		sum.Blobs != 0 || sum.Principals != 1 {
		t.Fatalf("summary %+v", sum) // blobs are already in this store and only verified
	}
	if sum.Project.ID == f.alpha.ID || sum.Project.Name != "Alpha" {
		t.Fatalf("project %+v", sum.Project)
	}

	// Re-export the copy: a valid bundle whose history matches the source with remapped IDs.
	re := g.export(t, "copy")
	back := map[string]string{}
	for _, o := range src.Objects {
		local := g.localID(t, "object", o.ID)
		if local == o.ID {
			t.Fatalf("object %s kept its source ID", o.ID)
		}
		back[local] = o.ID
	}
	var clientA string
	if err := g.db.Read.QueryRow(`SELECT principal_id FROM import_principals WHERE source_id = ?`, f.a.ID).Scan(&clientA); err != nil {
		t.Fatal(err)
	}
	author := func(a Author) Author {
		switch a.ID {
		case f.owner.ID:
			return Author{ID: f.owner.ID, Name: f.owner.Name, Kind: core.KindOwner}
		case f.a.ID:
			return Author{ID: clientA, Name: f.a.Name, Kind: core.KindClient}
		}
		t.Fatalf("unknown author %+v", a)
		return a
	}
	if len(re.Objects) != len(src.Objects) {
		t.Fatalf("%d objects, want %d", len(re.Objects), len(src.Objects))
	}
	for _, o := range re.Objects {
		want := src.Objects[slices.IndexFunc(src.Objects, func(s Object) bool { return s.ID == back[o.ID] })]
		if o.Type != want.Type || o.CreatedAt != want.CreatedAt || o.CreatedBy != author(want.CreatedBy) || len(o.Revisions) != len(want.Revisions) {
			t.Fatalf("object %+v, want %+v", o, want)
		}
		for i, r := range o.Revisions {
			w := want.Revisions[i]
			refs := []Reference{}
			for _, ref := range r.References {
				refs = append(refs, Reference{ObjectID: back[ref.ObjectID], Revision: ref.Revision, Section: ref.Section})
			}
			if r.Revision != w.Revision || r.Action != w.Action || !equalPtr(r.Undoes, w.Undoes) || r.Removed != w.Removed ||
				r.Title != w.Title || !maps.Equal(r.Fields, w.Fields) || r.Body.SHA256 != w.Body.SHA256 || r.CreatedAt != w.CreatedAt ||
				r.Author != author(w.Author) || !slices.Equal(refs, w.References) {
				t.Fatalf("object %s revision %d: %+v, want %+v", o.ID, r.Revision, r, w)
			}
		}
	}
	// Exact Markdown, byte for byte, including CRLF and no final newline.
	if got := must(re.ReadBody(f.ctx, g.localID(t, "object", f.doc.ID), 1)); got != f.docBodies[0] {
		t.Fatalf("body %q", got)
	}
	for i, a := range re.Artifacts {
		want := src.Artifacts[slices.IndexFunc(src.Artifacts, func(s Artifact) bool { return g.localID(t, "artifact", s.ID) == a.ID })]
		for j, r := range a.Revisions {
			w := want.Revisions[j]
			if r.Blob.SHA256 != w.Blob.SHA256 || r.Filename != w.Filename || r.DeclaredMediaType != w.DeclaredMediaType || r.Author != author(w.Author) {
				t.Fatalf("artifact %d revision %d: %+v, want %+v", i, j+1, r, w)
			}
		}
	}

	// Pinned old citations resolve through the service to the exact old section.
	finding := must(f.svc.GetObject(f.ctx, f.owner, "copy", g.localID(t, "object", f.finding.ID), 0))
	if ref := finding.References[0]; ref.ObjectID != g.localID(t, "object", f.doc.ID) || ref.CitedRevision != 1 || ref.Section != "Results" {
		t.Fatalf("reference %+v", ref)
	}
	sec := must(f.svc.ReadSection(f.ctx, f.owner, "copy", finding.References[0].ObjectID, 1, "Results"))
	if !strings.Contains(sec.Content, "40 rps") {
		t.Fatalf("section %+v", sec)
	}
	// Local search was rebuilt for the copy, without the removed object.
	if hits := must(f.svc.Search(f.ctx, f.owner, "copy", "Throughput", 0)); len(hits.Results) == 0 {
		t.Fatal("search finds nothing in the copy")
	}
	if hits := must(f.svc.Search(f.ctx, f.owner, "copy", "temporary", 0)); len(hits.Results) != 0 {
		t.Fatalf("removed object searchable: %+v", hits)
	}
}

func equalPtr(a, b *int) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func TestImportIsolatesAndAttributes(t *testing.T) {
	f, plain, _ := exported(t)
	g := newTarget(t)
	client, token, err := g.svc.CreateClient(f.ctx, g.owner, "Client A", core.AccessProjects) // same name as the source client
	if err != nil {
		t.Fatal(err)
	}
	sum, err := g.importDir(t, plain, "alpha", false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Blobs != 2 || sum.BlobBytes != int64(len("shared bytes")+len("second bytes")) {
		t.Fatalf("summary %+v", sum)
	}
	// Markdown attachment references pinned to bytes resolve in the new store as written, earlier revisions included.
	arts := must(core.NewArtifacts(g.svc, g.bs, 1<<20))
	for body, id := range map[string]string{"shared bytes": "", "second bytes": f.art1.ID} {
		x, err := arts.Resolve(f.ctx, g.owner, "alpha", "attachments/"+fmt.Sprintf("%x", sha256.Sum256([]byte(body)))+"/report.txt")
		if err != nil || id != "" && x.ID != g.localID(t, "artifact", id) {
			t.Fatalf("resolve %q after import: %+v, %v", body, x, err)
		}
	}
	if _, err := arts.Resolve(f.ctx, g.owner, "alpha", "attachments/report.txt"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("two current report.txt must stay ambiguous: %v", err)
	}
	c := g.counts(t)
	if c["semantic_settings"] != 0 || c["semantic_passages"] != 0 {
		t.Fatalf("grants or embeddings copied: %+v", c)
	}
	// The existing client is untouched and sees the imported project like any other.
	if _, err := g.svc.GetProject(f.ctx, client, "alpha"); err != nil {
		t.Fatal(err)
	}
	clients := must(g.svc.ListClients(f.ctx, g.owner))
	if len(clients) != 2 {
		t.Fatalf("clients %+v", clients)
	}
	var prov core.Principal
	for _, p := range clients {
		if p.ID != client.ID {
			prov = p
		}
	}
	if prov.ID == f.a.ID || prov.Name != "Client A" || prov.RevokedAt == nil {
		t.Fatalf("provenance principal %+v", prov)
	}
	if _, err := g.svc.Authenticate(f.ctx, token); err != nil {
		t.Fatal("existing client lost its token")
	}
	doc := must(g.svc.GetObject(f.ctx, g.owner, "alpha", g.localID(t, "object", f.doc.ID), 1))
	if doc.Author.ID != prov.ID || doc.Author.Name != "Client A" {
		t.Fatalf("author %+v", doc.Author)
	}
	decision := must(g.svc.GetObject(f.ctx, g.owner, "alpha", g.localID(t, "object", f.decision.ID), 1))
	if decision.Author.ID != g.owner.ID {
		t.Fatalf("source owner attributed to %+v", decision.Author)
	}
	var kind, name string
	if err := g.db.Read.QueryRow(`SELECT source_kind, source_name FROM import_principals WHERE source_id = ?`, f.owner.ID).Scan(&kind, &name); err != nil ||
		kind != core.KindOwner || name != f.owner.Name {
		t.Fatalf("owner provenance %q %q %v", kind, name, err)
	}
	// Stored blobs match their digests.
	for _, d := range []string{f.art1.Digest, f.art2.Digest} {
		if ok, err := verifyStored(f.ctx, g.bs, File{SHA256: d, Size: 12}); !ok || err != nil {
			t.Fatalf("blob %s: %v %v", d, ok, err)
		}
	}
}

func TestRepeatImportIsIdempotentAfterLocalChanges(t *testing.T) {
	f, plain, _ := exported(t)
	g := newTarget(t)
	if _, err := g.importDir(t, plain, "alpha", false); err != nil {
		t.Fatal(err)
	}
	// Local edits after the import: an update to an imported object and a new object.
	id := g.localID(t, "object", f.handoff.ID)
	must(g.svc.UpdateObject(f.ctx, g.owner, "alpha", id, "", 1, core.Draft{Title: "Local edit", Body: "mine",
		Fields: map[string]string{"progress": "p", "next_action": "n"}}))
	must(g.svc.CreateObject(f.ctx, g.owner, "alpha", "", core.Draft{Type: core.TypeDocument, Title: "Local only", Body: "x"}))
	before := g.counts(t)
	sum, err := g.importDir(t, plain, "alpha", false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.CreatedProject || sum.Objects+sum.Revisions+sum.Artifacts+sum.ArtifactRevisions+sum.Blobs+sum.Principals != 0 {
		t.Fatalf("repeat wrote %+v", sum)
	}
	if after := g.counts(t); !maps.Equal(before, after) {
		t.Fatalf("repeat changed rows: %v -> %v", before, after)
	}
	if o := must(g.svc.GetObject(f.ctx, g.owner, "alpha", id, 0)); o.Title != "Local edit" {
		t.Fatalf("local edit overwritten: %+v", o)
	}
}

func TestImportAppendsNewerExportAndRejectsConflicts(t *testing.T) {
	f, plain, _ := exported(t)
	g := newTarget(t)
	if _, err := g.importDir(t, plain, "alpha", false); err != nil {
		t.Fatal(err)
	}

	// The source moves on: a new finding revision, a new object and a new artifact revision.
	must(f.svc.UpdateObject(f.ctx, f.a, f.alpha.ID, f.finding.ID, "", 1, core.Draft{Title: "Throughput finding", Body: "Revised.",
		References: []core.RefInput{{ObjectID: f.doc.ID, Revision: 2, Section: "Results"}}}))
	fresh := must(f.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Fresh", Body: "new"}))
	must(f.arts.Update(f.ctx, f.a, f.alpha.ID, f.art2.ID, "", 1, core.ArtifactInput{Filename: "r.txt"}, strings.NewReader("third bytes")))
	newer := filepath.Join(t.TempDir(), "newer")
	if _, err := f.export(t, newer, false); err != nil {
		t.Fatal(err)
	}
	sum, err := g.importDir(t, newer, "alpha", false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Objects != 1 || sum.Revisions != 2 || sum.Artifacts != 0 || sum.ArtifactRevisions != 1 || sum.Blobs != 1 {
		t.Fatalf("summary %+v", sum)
	}
	findingID := g.localID(t, "object", f.finding.ID)
	old := must(g.svc.GetObject(f.ctx, g.owner, "alpha", findingID, 1))
	cur := must(g.svc.GetObject(f.ctx, g.owner, "alpha", findingID, 0))
	if old.References[0].CitedRevision != 1 || cur.Revision != 2 || cur.References[0].CitedRevision != 2 {
		t.Fatalf("pinned citations: %+v / %+v", old.References, cur.References)
	}
	g.localID(t, "object", fresh.ID)
	// An older export after a newer one changes nothing: no deletion by omission.
	before := g.counts(t)
	if _, err := g.importDir(t, plain, "alpha", false); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("older export changed rows")
	}

	// A local edit, then newer source revisions of the same object: nothing is written,
	// not even the unrelated new source object in the same bundle.
	must(g.svc.UpdateObject(f.ctx, g.owner, "alpha", findingID, "", 2, core.Draft{Title: "Local", Body: "local"}))
	must(f.svc.UpdateObject(f.ctx, f.a, f.alpha.ID, f.finding.ID, "", 2, core.Draft{Title: "Source", Body: "source"}))
	must(f.svc.CreateObject(f.ctx, f.owner, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "Fresher", Body: "x"}))
	conflicting := filepath.Join(t.TempDir(), "conflict")
	if _, err := f.export(t, conflicting, false); err != nil {
		t.Fatal(err)
	}
	before = g.counts(t)
	if _, err := g.importDir(t, conflicting, "alpha", false); !errors.Is(err, ErrImportConflict) {
		t.Fatalf("conflicting import: %v", err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("failed import left rows behind")
	}
}

func TestImportRejectsDivergentAndUnrelatedDestinations(t *testing.T) {
	f, plain, _ := exported(t)
	g := newTarget(t)
	if _, err := g.importDir(t, plain, "alpha", false); err != nil {
		t.Fatal(err)
	}

	// Same source, rewritten history: an imported revision's title differs.
	div := clone(t, plain)
	edit(t, div, objectPath(f.handoff.ID), func(o *Object) { o.Revisions[0].Title = "Rewritten" })
	before := g.counts(t)
	if _, err := g.importDir(t, div, "alpha", false); !errors.Is(err, ErrImportConflict) || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("divergent import: %v", err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("divergent import wrote rows")
	}

	// An unrelated existing project and a project imported from another source.
	must(g.svc.CreateProject(f.ctx, g.owner, "mine", "Mine"))
	before = g.counts(t)
	if _, err := g.importDir(t, plain, "mine", false); !errors.Is(err, ErrImportConflict) {
		t.Fatalf("unrelated destination: %v", err)
	}
	beta := filepath.Join(t.TempDir(), "beta")
	ro := must(store.OpenExisting(f.ctx, f.dir))
	defer ro.Close()
	if _, err := Export(f.ctx, ro, f.bs, f.dir, beta, Options{Project: "beta"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.importDir(t, beta, "alpha", false); !errors.Is(err, ErrImportConflict) {
		t.Fatalf("other source: %v", err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("refused imports wrote rows")
	}
}

func TestImportRequiresExplicitNotes(t *testing.T) {
	f, _, notes := exported(t)
	g := newTarget(t)
	before := g.counts(t)
	if _, err := g.importDir(t, notes, "alpha", false); err == nil || !strings.Contains(err.Error(), "-include-notes") {
		t.Fatalf("notes imported implicitly: %v", err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("refused import wrote rows")
	}
	entries := must(os.ReadDir(filepath.Join(g.dir, "blobs", "sha256")))
	if len(entries) != 0 {
		t.Fatalf("refused import stored blobs: %v", entries)
	}
	if _, err := g.importDir(t, notes, "alpha", true); err != nil {
		t.Fatal(err)
	}
	note := must(g.svc.GetObject(f.ctx, g.owner, "alpha", g.localID(t, "object", f.note.ID), 0))
	if note.Type != core.TypeNote || note.Author.ID != g.owner.ID {
		t.Fatalf("note %+v", note)
	}
}

func TestImportVerifiesArtifactBytesAndLimits(t *testing.T) {
	f, plain, _ := exported(t)
	g := newTarget(t)
	b := must(Load(f.ctx, plain))
	defer b.Close()
	if _, err := Import(f.ctx, g.db, g.bs, b, ImportOptions{Project: "alpha", MaxBlobBytes: 5}); !errors.Is(err, core.ErrTooLarge) {
		t.Fatalf("size limit: %v", err)
	}
	// A damaged local copy of a blob is detected, not trusted, and nothing is recorded.
	bad := must(g.bs.Put(f.ctx, strings.NewReader("shared bytes"), 100))
	path := filepath.Join(g.dir, "blobs", "sha256", bad.Digest)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("shared bytez"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := g.counts(t)
	if _, err := Import(f.ctx, g.db, g.bs, b, ImportOptions{Project: "alpha", MaxBlobBytes: 100}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("damaged blob: %v", err)
	}
	if !maps.Equal(before, g.counts(t)) {
		t.Fatal("failed import wrote rows")
	}
}

func TestImportNeedsBootstrappedDatabase(t *testing.T) {
	_, plain, _ := exported(t)
	dir := t.TempDir()
	db := must(store.Open(context.Background(), dir))
	defer db.Close()
	g := &target{dir: dir, db: db, bs: must(blobs.Open(dir))}
	if _, err := g.importDir(t, plain, "alpha", false); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Fatalf("import without owner: %v", err)
	}
}

func TestTrashStaysOutOfBundles(t *testing.T) {
	f, _, notes := exported(t)
	g := fromFixture(f)
	ctx := context.Background()
	if _, err := g.importDir(t, notes, "copy", true); err != nil {
		t.Fatal(err)
	}
	arts := must(core.NewArtifacts(g.svc, g.bs, 1<<20))
	list := must(arts.List(ctx, g.owner, "copy"))
	if err := arts.Delete(ctx, g.owner, "copy", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if n := len(g.export(t, "copy").Artifacts); n != len(list)-1 {
		t.Fatalf("%d artifacts exported, want %d", n, len(list)-1)
	}
	if sum := must(g.importDir(t, notes, "copy", true)); sum.RestoredArtifacts != 1 {
		t.Fatalf("summary %+v", sum)
	}
	if sum := must(g.importDir(t, notes, "copy", true)); sum.RestoredArtifacts != 0 {
		t.Fatalf("summary of a repeat %+v", sum)
	}
	if again := must(arts.List(ctx, g.owner, "copy")); len(again) != len(list) {
		t.Fatalf("%d artifacts after importing again, want %d", len(again), len(list))
	}
	if err := g.svc.DeleteProject(ctx, g.owner, "copy"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.importDir(t, notes, "copy", true); err == nil || !strings.Contains(err.Error(), "in the trash") {
		t.Fatalf("import into a project in the trash: %v", err)
	}
	ro := must(store.OpenExisting(ctx, g.dir))
	defer ro.Close()
	if _, err := Export(ctx, ro, g.bs, g.dir, filepath.Join(t.TempDir(), "x"), Options{Project: "copy"}); err == nil {
		t.Fatal("a project in the trash was exported")
	}
}
