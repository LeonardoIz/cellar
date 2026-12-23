package bundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

type fixture struct {
	ctx      context.Context
	dir      string
	db       *store.DB
	svc      *core.Service
	arts     *core.Artifacts
	bs       *blobs.Store
	owner, a core.Principal
	alpha    core.Project

	doc, finding, decision, handoff, removed, note core.Object
	docBodies                                      []string
	art1, art2                                     core.Artifact
}

// must panics on err, which fails the calling test with its stack.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// setup builds a project with edits, undos, a removal, pinned references, a private
// note and deduplicated artifacts, plus a second project that must never be exported.
func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), dir: t.TempDir()}
	f.db = must(store.Open(f.ctx, f.dir))
	t.Cleanup(func() { f.db.Close() })
	f.svc = core.New(f.db)
	f.bs = must(blobs.Open(f.dir))
	f.arts = must(core.NewArtifacts(f.svc, f.bs, 1<<20))
	token := must(f.svc.BootstrapOwner(f.ctx, false))
	f.owner = must(f.svc.Authenticate(f.ctx, token))
	a, _, err := f.svc.CreateClient(f.ctx, f.owner, "Client A", core.AccessProjects)
	f.a = must(a, err)
	f.alpha = must(f.svc.CreateProject(f.ctx, f.owner, "alpha", "Alpha"))
	beta := must(f.svc.CreateProject(f.ctx, f.owner, "beta", "Beta"))
	create := func(actor core.Principal, project string, d core.Draft) core.Object {
		return must(f.svc.CreateObject(f.ctx, actor, project, "", d))
	}
	update := func(actor core.Principal, o core.Object, d core.Draft) core.Object {
		return must(f.svc.UpdateObject(f.ctx, actor, f.alpha.ID, o.ID, "", o.Revision, d))
	}
	undo := func(o core.Object) core.Object {
		return must(f.svc.UndoObject(f.ctx, f.owner, f.alpha.ID, o.ID, "", o.Revision))
	}

	// Exact bytes: CRLF, trailing spaces, no final newline and non-ASCII text.
	f.docBodies = []string{
		"# Report\r\n\r\n## Results\r\nThroughput 40 rps.  \r\n\tIndented ünïcode",
		"# Report\n\n## Results\nThroughput 55 rps.\n",
		"# Report\n\n## Results\nThroughput 70 rps, mistaken.\n",
	}
	f.doc = create(f.a, f.alpha.ID, core.Draft{Type: core.TypeDocument, Title: "Load report", Body: f.docBodies[0]})
	f.doc = update(f.a, f.doc, core.Draft{Title: "Load report", Body: f.docBodies[1]})
	f.doc = update(f.a, f.doc, core.Draft{Title: "Load report v3", Body: f.docBodies[2]})
	f.doc = undo(f.doc) // revision 4 restores revision 2

	f.finding = create(f.a, f.alpha.ID, core.Draft{Type: core.TypeFinding, Title: "Throughput finding", Body: "40 rps at baseline.",
		References: []core.RefInput{{ObjectID: f.doc.ID, Revision: 1, Section: "Results"}}})
	f.decision = create(f.owner, f.alpha.ID, core.Draft{Type: core.TypeDecision, Title: "Keep the cache", Body: "Decided.",
		References: []core.RefInput{
			{ObjectID: f.finding.ID, Revision: 1},
			{ObjectID: f.doc.ID, Revision: 2, Section: "Results"},
			{ObjectID: f.doc.ID, Revision: 1},
		}})
	f.handoff = create(f.a, f.alpha.ID, core.Draft{Type: core.TypeHandoff, Title: "Tune the cache", Body: "Summary.",
		Fields: map[string]string{"progress": "Half done", "next_action": "Measure again"}})
	f.removed = create(f.a, f.alpha.ID, core.Draft{Type: core.TypeDocument, Title: "Scratch", Body: "temporary"})
	f.removed = undo(f.removed) // tombstone
	f.note = create(f.owner, f.alpha.ID, core.Draft{Type: core.TypeNote, Title: "Private marker-note-title",
		Body: "secret-note-body", References: []core.RefInput{{ObjectID: f.doc.ID, Revision: 4}}})

	f.art1 = must(f.arts.Create(f.ctx, f.a, f.alpha.ID, "", core.ArtifactInput{Filename: "report.txt", MediaType: "text/plain"}, strings.NewReader("shared bytes")))
	f.art1 = must(f.arts.Update(f.ctx, f.a, f.alpha.ID, f.art1.ID, "", 1, core.ArtifactInput{Filename: "report.txt"}, strings.NewReader("second bytes")))
	f.art2 = must(f.arts.Create(f.ctx, f.owner, f.alpha.ID, "", core.ArtifactInput{Filename: "report.txt"}, strings.NewReader("shared bytes")))

	create(f.a, beta.ID, core.Draft{Type: core.TypeDocument, Title: "beta-only-title", Body: "beta-only-body"})
	must(f.arts.Create(f.ctx, f.a, beta.ID, "", core.ArtifactInput{Filename: "b.txt"}, strings.NewReader("beta-only-bytes")))
	return f
}

func (f *fixture) export(t *testing.T, out string, notes bool) (Summary, error) {
	t.Helper()
	ro := must(store.OpenExisting(f.ctx, f.dir))
	defer ro.Close()
	return Export(f.ctx, ro, f.bs, f.dir, out, Options{Project: "alpha", IncludeNotes: notes})
}

// tree reads every file under root, checking owner-only permissions on the way.
func tree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = fs.ModeDir | 0o700
		}
		if fi.Mode() != want {
			t.Errorf("%s has mode %v, want %v", p, fi.Mode(), want)
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			files[filepath.ToSlash(rel)] = must(os.ReadFile(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func decode[T any](t *testing.T, files map[string][]byte, path string) T {
	t.Helper()
	var v T
	b, ok := files[path]
	if !ok {
		t.Fatalf("%s missing", path)
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestExportWritesCompleteBundleWithoutNotes(t *testing.T) {
	f := setup(t)
	out := filepath.Join(t.TempDir(), "bundle")
	sum, err := f.export(t, out, false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Objects != 5 || sum.Revisions != 4+1+1+1+2 || sum.Artifacts != 2 || sum.ArtifactRevisions != 3 || sum.Blobs != 2 {
		t.Fatalf("summary %+v", sum)
	}
	files := tree(t, out)

	// No content, title or ID of the private note or of another project leaks anywhere.
	for path, b := range files {
		for _, secret := range []string{"marker-note", "secret-note-body", f.note.ID, "beta-only", "token", "grant"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s contains %q", path, secret)
			}
		}
	}

	m := decode[Manifest](t, files, "manifest.json")
	if m.Format != Format || m.Version != 1 || m.IncludeNotes || m.Project.ID != f.alpha.ID || m.Project.Slug != "alpha" || m.Project.Name != "Alpha" {
		t.Fatalf("manifest %+v", m)
	}
	if len(m.Objects) != 5 {
		t.Fatalf("objects %+v", m.Objects)
	}
	for i, e := range m.Objects {
		if i > 0 && e.ID <= m.Objects[i-1].ID {
			t.Fatalf("objects not ordered: %+v", m.Objects)
		}
		if e.Path != "objects/"+e.ID+"/object.json" || e.Type == core.TypeNote {
			t.Fatalf("entry %+v", e)
		}
	}

	// Every revision of the edited document, with exact bytes, digests, actions and the undo.
	doc := decode[Object](t, files, "objects/"+f.doc.ID+"/object.json")
	if doc.Type != core.TypeDocument || doc.CurrentRevision != 4 || doc.CreatedBy.ID != f.a.ID || doc.CreatedBy.Name != "Client A" || len(doc.Revisions) != 4 {
		t.Fatalf("document %+v", doc)
	}
	want := append(f.docBodies, f.docBodies[1])
	for i, r := range doc.Revisions {
		body := files[r.Body.Path]
		if r.Revision != i+1 || r.Body.Path != "objects/"+f.doc.ID+"/"+string(rune('1'+i))+".md" ||
			string(body) != want[i] || r.Body.SHA256 != digest(body) || r.Body.Size != int64(len(body)) {
			t.Fatalf("revision %d: %+v body %q", i+1, r, body)
		}
		if _, err := time.Parse(time.RFC3339Nano, r.CreatedAt); err != nil {
			t.Fatal(err)
		}
	}
	if r := doc.Revisions[3]; r.Action != "undo" || r.Undoes == nil || *r.Undoes != 3 || r.Removed || r.Title != "Load report" || r.Author.ID != f.owner.ID || r.Author.Kind != "owner" {
		t.Fatalf("undo revision %+v", r)
	}
	if r := doc.Revisions[0]; r.Action != "create" || r.Undoes != nil || r.Author.ID != f.a.ID || r.Author.Kind != "client" {
		t.Fatalf("create revision %+v", r)
	}

	// Removal is a tombstone revision; earlier content stays.
	rm := decode[Object](t, files, "objects/"+f.removed.ID+"/object.json")
	if len(rm.Revisions) != 2 || !rm.Revisions[1].Removed || rm.Revisions[1].Action != "undo" || string(files[rm.Revisions[0].Body.Path]) != "temporary" {
		t.Fatalf("removed object %+v", rm)
	}

	// References keep their order, exact target revisions and sections.
	dec := decode[Object](t, files, "objects/"+f.decision.ID+"/object.json")
	wantRefs := []Reference{{f.finding.ID, 1, ""}, {f.doc.ID, 2, "Results"}, {f.doc.ID, 1, ""}}
	if got := dec.Revisions[0].References; len(got) != 3 || got[0] != wantRefs[0] || got[1] != wantRefs[1] || got[2] != wantRefs[2] {
		t.Fatalf("references %+v", got)
	}
	ho := decode[Object](t, files, "objects/"+f.handoff.ID+"/object.json")
	if fl := ho.Revisions[0].Fields; fl["progress"] != "Half done" || fl["next_action"] != "Measure again" || len(fl) != 2 {
		t.Fatalf("fields %+v", fl)
	}

	// Artifacts sharing a filename: metadata per revision, bytes stored once per digest under generated paths.
	a1 := decode[Artifact](t, files, "artifacts/"+f.art1.ID+".json")
	if len(a1.Revisions) != 2 || a1.CurrentRevision != 2 || a1.Revisions[0].Filename != "report.txt" ||
		a1.Revisions[0].DeclaredMediaType != "text/plain" || a1.Revisions[1].Blob.SHA256 != digest([]byte("second bytes")) {
		t.Fatalf("artifact %+v", a1)
	}
	a2 := decode[Artifact](t, files, "artifacts/"+f.art2.ID+".json")
	if a2.Revisions[0].Blob != a1.Revisions[0].Blob || a2.Revisions[0].Author.ID != f.owner.ID {
		t.Fatalf("deduplicated artifact %+v", a2)
	}
	if len(m.Blobs) != 2 || m.Blobs[0].Path >= m.Blobs[1].Path {
		t.Fatalf("blobs %+v", m.Blobs)
	}
	for _, b := range m.Blobs {
		if content := files[b.Path]; b.Path != "blobs/sha256/"+b.SHA256 || digest(content) != b.SHA256 || int64(len(content)) != b.Size {
			t.Fatalf("blob %+v", b)
		}
	}
	for path := range files {
		if strings.Contains(path, "report") || strings.Contains(path, "Load") {
			t.Fatalf("unsafe path %s", path)
		}
	}
	// 1 manifest + 5 object.json + 9 bodies + 2 artifact files + 2 blobs.
	if len(files) != 19 {
		t.Fatalf("%d files", len(files))
	}
}

func TestExportIsDeterministicAndNotesAreOptIn(t *testing.T) {
	f := setup(t)
	base := t.TempDir()
	if _, err := f.export(t, filepath.Join(base, "one"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.export(t, filepath.Join(base, "two"), false); err != nil {
		t.Fatal(err)
	}
	one, two := tree(t, filepath.Join(base, "one")), tree(t, filepath.Join(base, "two"))
	if len(one) != len(two) {
		t.Fatalf("%d and %d files", len(one), len(two))
	}
	for p, b := range one {
		if !bytes.Equal(b, two[p]) {
			t.Fatalf("%s differs between exports", p)
		}
	}

	sum, err := f.export(t, filepath.Join(base, "notes"), true)
	if err != nil {
		t.Fatal(err)
	}
	files := tree(t, filepath.Join(base, "notes"))
	if m := decode[Manifest](t, files, "manifest.json"); !m.IncludeNotes || len(m.Objects) != 6 || sum.Objects != 6 {
		t.Fatalf("manifest %+v", m)
	}
	note := decode[Object](t, files, "objects/"+f.note.ID+"/object.json")
	if note.Type != core.TypeNote || string(files[note.Revisions[0].Body.Path]) != "secret-note-body" ||
		len(note.Revisions[0].References) != 1 || note.Revisions[0].References[0] != (Reference{f.doc.ID, 4, ""}) {
		t.Fatalf("note %+v", note)
	}
}

func TestExportRefusesSharedReferenceToExcludedNote(t *testing.T) {
	f := setup(t)
	// The service never lets shared objects cite notes; a corrupted row must still not leak one.
	err := f.db.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO refs (object_id, revision, position, target_id, target_revision, section) VALUES (?, 1, 9, ?, 1, '')`,
			f.finding.ID, f.note.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if _, err := f.export(t, filepath.Join(parent, "out"), false); err == nil || !strings.Contains(err.Error(), "not exported") {
		t.Fatalf("export err = %v", err)
	}
	assertEmpty(t, parent)
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	if entries := must(os.ReadDir(dir)); len(entries) != 0 {
		t.Fatalf("%s holds %v", dir, entries)
	}
}

func TestExportRefusesUnsafeDestinations(t *testing.T) {
	f := setup(t)
	parent := t.TempDir()
	existing := filepath.Join(parent, "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(f.dir, link); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{
		existing, file, "",
		filepath.Join(parent, "missing", "out"),
		f.dir,
		filepath.Join(f.dir, "export"),
		filepath.Join(f.dir, "..export"),
		filepath.Join(link, "export"), // inside the data directory through a link
	} {
		if _, err := f.export(t, out, false); err == nil {
			t.Errorf("export to %q succeeded", out)
		}
	}
	if b := must(os.ReadFile(file)); string(b) != "keep" {
		t.Fatal("existing file changed")
	}
	assertEmpty(t, existing)
	if entries := must(os.ReadDir(parent)); len(entries) != 3 {
		t.Fatalf("parent holds %v", entries)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "export")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("export written inside the data directory")
	}
	ro := must(store.OpenExisting(f.ctx, f.dir))
	defer ro.Close()
	if _, err := Export(f.ctx, ro, f.bs, f.dir, filepath.Join(parent, "x"), Options{Project: "gamma"}); err == nil {
		t.Fatal("unknown project exported")
	}
	if entries := must(os.ReadDir(parent)); len(entries) != 3 {
		t.Fatalf("failed export left %v", entries)
	}
}

func TestExportRejectsConflictingBlobSizes(t *testing.T) {
	f := setup(t)
	// Corrupt the later reference so the first copy still verifies.
	err := f.db.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE artifact_revisions SET size = size + 1 WHERE artifact_id = ? AND revision = 1", max(f.art1.ID, f.art2.ID))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if _, err := f.export(t, filepath.Join(parent, "out"), false); err == nil {
		t.Fatal("exported inconsistent blob sizes")
	}
	assertEmpty(t, parent)
}

func TestExportVerifiesBlobsAndCleansUp(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"altered": func(p string) error {
			if err := os.Chmod(p, 0o600); err != nil {
				return err
			}
			return os.WriteFile(p, []byte("tampered bytes"), 0o600)
		},
		"truncated": func(p string) error {
			if err := os.Chmod(p, 0o600); err != nil {
				return err
			}
			return os.Truncate(p, 3)
		},
		"missing": os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if err := damage(filepath.Join(f.dir, "blobs", "sha256", digest([]byte("second bytes")))); err != nil {
				t.Fatal(err)
			}
			parent := t.TempDir()
			if _, err := f.export(t, filepath.Join(parent, "out"), false); err == nil {
				t.Fatal("damaged blob exported")
			}
			assertEmpty(t, parent)
		})
	}
}

func TestExportReadsOneSnapshotUnderTheBlobLock(t *testing.T) {
	f := setup(t)
	var busy error
	var late core.Object
	testHookSnapshot = func() {
		// Collection cannot run while the export copies, and later writes stay out of it.
		_, busy = f.bs.Collect(f.ctx, time.Now().Add(48*time.Hour), func(context.Context, string) (bool, error) { return false, nil })
		late = must(f.svc.UpdateObject(f.ctx, f.a, f.alpha.ID, f.handoff.ID, "", 1, core.Draft{Title: "late", Body: "late",
			Fields: map[string]string{"progress": "late", "next_action": "late"}}))
		must(f.svc.CreateObject(f.ctx, f.a, f.alpha.ID, "", core.Draft{Type: core.TypeDocument, Title: "late doc", Body: "late"}))
		must(f.arts.Update(f.ctx, f.a, f.alpha.ID, f.art2.ID, "", 1, core.ArtifactInput{Filename: "late.txt"}, strings.NewReader("late bytes")))
	}
	t.Cleanup(func() { testHookSnapshot = nil })
	out := filepath.Join(t.TempDir(), "out")
	sum, err := f.export(t, out, false)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(busy, blobs.ErrBusy) || late.Revision != 2 {
		t.Fatalf("collect = %v, late revision %d", busy, late.Revision)
	}
	files := tree(t, out)
	ho := decode[Object](t, files, "objects/"+f.handoff.ID+"/object.json")
	if sum.Objects != 5 || sum.ArtifactRevisions != 3 || sum.Blobs != 2 || ho.CurrentRevision != 1 || len(ho.Revisions) != 1 {
		t.Fatalf("snapshot not consistent: %+v %+v", sum, ho)
	}
}

func TestExportStopsOnCancellation(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(f.ctx)
	testHookSnapshot = cancel
	t.Cleanup(func() { testHookSnapshot = nil })
	ro := must(store.OpenExisting(f.ctx, f.dir))
	defer ro.Close()
	parent := t.TempDir()
	if _, err := Export(ctx, ro, f.bs, f.dir, filepath.Join(parent, "out"), Options{Project: "alpha"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	assertEmpty(t, parent)
}
