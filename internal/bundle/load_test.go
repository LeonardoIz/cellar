package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// exported builds the fixture once and exports it with and without notes.
func exported(t *testing.T) (f *fixture, plain, notes string) {
	t.Helper()
	f = setup(t)
	base := t.TempDir()
	plain, notes = filepath.Join(base, "plain"), filepath.Join(base, "notes")
	if _, err := f.export(t, plain, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.export(t, notes, true); err != nil {
		t.Fatal(err)
	}
	return f, plain, notes
}

// clone copies a bundle tree into a fresh directory.
func clone(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "b")
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	return dst
}

// edit rewrites a metadata file canonically after fn changes it, so only semantic checks can catch it.
func edit[T any](t *testing.T, dir, rel string, fn func(*T)) {
	t.Helper()
	p := filepath.Join(dir, rel)
	var v T
	if err := json.Unmarshal(must(os.ReadFile(p)), &v); err != nil {
		t.Fatal(err)
	}
	fn(&v)
	b := must(json.MarshalIndent(v, "", "  "))
	if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadVerifiesExportedBundles(t *testing.T) {
	f, plain, notes := exported(t)
	ctx := context.Background()
	for _, dir := range []string{plain, notes} {
		b, err := Load(ctx, dir)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		files := tree(t, dir)
		m := decode[Manifest](t, files, "manifest.json")
		if !reflect.DeepEqual(b.Manifest, m) || len(b.Objects) != len(m.Objects) || len(b.Artifacts) != 2 {
			t.Fatalf("manifest %+v", b.Manifest)
		}
		for i, e := range m.Objects {
			if want := decode[Object](t, files, e.Path); !reflect.DeepEqual(b.Objects[i], want) {
				t.Fatalf("object %s differs", e.ID)
			}
		}
		wantObjects := 5
		if m.IncludeNotes {
			wantObjects = 6
		}
		if s := b.Summary; s.Project != m.Project || s.Objects != wantObjects || s.Artifacts != 2 || s.ArtifactRevisions != 3 ||
			s.Blobs != 2 || s.BlobBytes != int64(len("shared bytes")+len("second bytes")) {
			t.Fatalf("summary %+v", s)
		}
		if body, err := b.ReadBody(ctx, f.doc.ID, 1); err != nil || body != f.docBodies[0] {
			t.Fatalf("body %q, %v", body, err)
		}
		r := must(b.OpenBlob(ctx, digest([]byte("second bytes"))))
		if data, err := io.ReadAll(r); err != nil || string(data) != "second bytes" {
			t.Fatalf("blob %q, %v", data, err)
		}
		r.Close()
		if _, err := b.OpenBody(ctx, f.doc.ID, 9); err == nil {
			t.Fatal("opened a missing revision")
		}
		if _, err := b.OpenBlob(ctx, "../manifest.json"); err == nil {
			t.Fatal("opened an unlisted blob")
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Reads after Load verify the bytes again, so an importer never trusts the preflight alone.
func TestLoadedBundleReverifiesReads(t *testing.T) {
	f, plain, _ := exported(t)
	ctx := context.Background()
	b := must(Load(ctx, plain))
	defer b.Close()
	blob := digest([]byte("second bytes"))
	for name, content := range map[string]string{"altered": "second bytez", "longer": "second bytes!", "shorter": "second"} {
		if err := os.WriteFile(filepath.Join(plain, "blobs", "sha256", blob), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		r := must(b.OpenBlob(ctx, blob))
		data, err := io.ReadAll(r)
		r.Close()
		if !errors.Is(err, ErrInvalid) || len(data) > len("second bytes") {
			t.Fatalf("%s: read %q, %v", name, data, err)
		}
	}
	body := filepath.Join(plain, "objects", f.doc.ID, "2.md")
	if err := os.Remove(body); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(plain, "objects", f.doc.ID, "4.md"), body); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadBody(ctx, f.doc.ID, 2); !errors.Is(err, ErrInvalid) {
		t.Fatalf("read through a link: %v", err)
	}
}

func TestBundleSizeLimits(t *testing.T) {
	_, plain, _ := exported(t)
	ctx := context.Background()
	b := must(Load(ctx, plain))
	defer b.Close()
	oversized := b.Manifest.Blobs[0]
	oversized.Size = math.MaxInt64
	r := must(b.openVerified(ctx, oversized))
	defer r.Close()
	if _, err := io.Copy(io.Discard, r); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized declaration: %v", err)
	}

	w := writer{root: t.TempDir(), metadata: maxMetadataBytes - 2}
	if err := w.writeJSON("last.json", struct{}{}); err == nil {
		t.Fatal("metadata without room for the newline was accepted")
	}
	assertEmpty(t, w.root)
}

func TestLoadRejectsInvalidBundles(t *testing.T) {
	f, plain, notes := exported(t)
	docJSON := objectPath(f.doc.ID)
	blob := filepath.Join("blobs", "sha256", digest([]byte("second bytes")))
	write := func(rel, content string) func(string) {
		return func(dir string) {
			if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	replace := func(rel, old, new string) func(string) {
		return func(dir string) {
			b := string(must(os.ReadFile(filepath.Join(dir, rel))))
			if !strings.Contains(b, old) {
				t.Fatalf("%s lacks %q", rel, old)
			}
			write(rel, strings.Replace(b, old, new, 1))(dir)
		}
	}
	manifest := func(fn func(*Manifest)) func(string) {
		return func(dir string) { edit(t, dir, manifestPath, fn) }
	}
	object := func(rel string, fn func(*Object)) func(string) {
		return func(dir string) { edit(t, dir, rel, fn) }
	}
	artifact := func(fn func(*Artifact)) func(string) {
		return func(dir string) { edit(t, dir, artifactPath(f.art1.ID), fn) }
	}
	cases := map[string]struct {
		src    string
		damage func(dir string)
	}{
		// Format and strict JSON.
		"missing manifest":    {plain, func(d string) { os.Remove(filepath.Join(d, manifestPath)) }},
		"future version":      {plain, manifest(func(m *Manifest) { m.Version = Version040 + 1 })},
		"external version":    {plain, manifest(func(m *Manifest) { m.Version = VersionExternal })},
		"unknown field":       {plain, replace(manifestPath, `"version": 1,`, `"version": 1, "extra": 1,`)},
		"duplicate key":       {plain, replace(manifestPath, `"version": 1,`, `"version": 1, "version": 1,`)},
		"reformatted":         {plain, replace(manifestPath, "\n  ", "\n ")},
		"null lists":          {plain, replace(docJSON, `"fields": {},`, `"fields": null,`)},
		"trailing data":       {plain, replace(manifestPath, "}\n", "}\n{}\n")},
		"bad project slug":    {plain, manifest(func(m *Manifest) { m.Project.Slug = "Alpha!" })},
		"bad project time":    {plain, manifest(func(m *Manifest) { m.Project.CreatedAt = "2026-01-01" })},
		"unsorted objects":    {plain, manifest(func(m *Manifest) { m.Objects[0], m.Objects[1] = m.Objects[1], m.Objects[0] })},
		"duplicate object":    {plain, manifest(func(m *Manifest) { m.Objects[1] = m.Objects[0] })},
		"escaping path":       {plain, manifest(func(m *Manifest) { m.Objects[0].Path = "../" + m.Objects[0].Path })},
		"object type differs": {plain, object(docJSON, func(o *Object) { o.Type = "finding" })},

		// Revisions, authors and actions.
		"revision gap":        {plain, object(docJSON, func(o *Object) { o.Revisions[2].Revision = 4 })},
		"current mismatch":    {plain, object(docJSON, func(o *Object) { o.CurrentRevision = 3 })},
		"creator mismatch":    {plain, object(docJSON, func(o *Object) { o.CreatedAt = o.Revisions[1].CreatedAt })},
		"author kind changed": {plain, object(docJSON, func(o *Object) { o.Revisions[3].Author.Kind = "client" })},
		"author renamed":      {plain, object(docJSON, func(o *Object) { o.Revisions[1].Author.Name = "Other" })},
		"untrimmed title":     {plain, object(docJSON, func(o *Object) { o.Revisions[1].Title += " " })},
		"second create":       {plain, object(docJSON, func(o *Object) { o.Revisions[1].Action = "create" })},
		"undo target":         {plain, object(docJSON, func(o *Object) { *o.Revisions[3].Undoes = 2 })},
		"undo content":        {plain, object(docJSON, func(o *Object) { o.Revisions[3].Title = "Load report v3" })},
		"undo not removal":    {plain, object(objectPath(f.removed.ID), func(o *Object) { o.Revisions[1].Removed = false })},
		"update after removal": {plain, func(d string) {
			write(bodyPath(f.removed.ID, 3), string(must(os.ReadFile(filepath.Join(d, bodyPath(f.removed.ID, 2))))))(d)
			object(objectPath(f.removed.ID), func(o *Object) {
				r := o.Revisions[1]
				r.Revision, r.Action, r.Undoes, r.Removed, r.Body.Path = 3, "update", nil, false, bodyPath(o.ID, 3)
				o.Revisions, o.CurrentRevision = append(o.Revisions, r), 3
			})(d)
		}},
		"unknown field key": {plain, object(docJSON, func(o *Object) { o.Revisions[0].Fields["progress"] = "x" })},

		// References and privacy.
		"reference to removal": {plain, object(objectPath(f.finding.ID), func(o *Object) {
			o.Revisions[0].References[0] = Reference{f.removed.ID, 2, ""}
		})},
		"missing section":  {plain, object(objectPath(f.decision.ID), func(o *Object) { o.Revisions[0].References[1].Section = "Nope" })},
		"missing revision": {plain, object(objectPath(f.decision.ID), func(o *Object) { o.Revisions[0].References[2].Revision = 9 })},
		"missing target": {plain, object(objectPath(f.decision.ID), func(o *Object) {
			o.Revisions[0].References[2].ObjectID = f.note.ID
		})},
		"shared cites note": {notes, object(objectPath(f.decision.ID), func(o *Object) {
			o.Revisions[0].References[2] = Reference{f.note.ID, 1, ""}
		})},
		"hidden note": {notes, manifest(func(m *Manifest) { m.IncludeNotes = false })},
		"unlisted note": {notes, manifest(func(m *Manifest) {
			for i, e := range m.Objects {
				if e.ID == f.note.ID {
					m.IncludeNotes, m.Objects = false, append(m.Objects[:i], m.Objects[i+1:]...)
					return
				}
			}
		})},
		"note by client": {notes, object(objectPath(f.note.ID), func(o *Object) {
			o.CreatedBy = Author{f.a.ID, "Client A", "client"}
			o.Revisions[0].Author = o.CreatedBy
		})},

		// Artifacts.
		"empty media type": {plain, artifact(func(a *Artifact) { a.Revisions[0].DeclaredMediaType = "" })},
		"unsafe filename":  {plain, artifact(func(a *Artifact) { a.Revisions[0].Filename = "../x" })},
		"blob size":        {plain, artifact(func(a *Artifact) { a.Revisions[1].Blob.Size++ })},
		"unlisted blob": {plain, artifact(func(a *Artifact) {
			a.Revisions[1].Blob.SHA256 = digest([]byte("x"))
			a.Revisions[1].Blob.Path = blobPath(a.Revisions[1].Blob.SHA256)
		})},
		"orphan blob": {plain, manifest(func(m *Manifest) {
			m.Blobs = append(m.Blobs, File{blobPath(strings.Repeat("f", 64)), strings.Repeat("f", 64), 0})
		})},

		// Files on disk.
		"modified body":  {plain, write(bodyPath(f.doc.ID, 2), "# Report\n\n## Results\nThroughput 56 rps.\n")},
		"truncated body": {plain, write(bodyPath(f.doc.ID, 2), "# Report")},
		"missing body":   {plain, func(d string) { os.Remove(filepath.Join(d, bodyPath(f.doc.ID, 2))) }},
		"modified blob":  {plain, write(blob, "second bytez")},
		"extended blob":  {plain, write(blob, "second bytes!")},
		"extra file":     {plain, write("objects/notes.txt", "x")},
		"linked body": {plain, func(d string) {
			p := filepath.Join(d, bodyPath(f.doc.ID, 2))
			os.Remove(p)
			if err := os.Symlink(filepath.Join(d, bodyPath(f.doc.ID, 4)), p); err != nil {
				t.Fatal(err)
			}
		}},
		"linked directory": {plain, func(d string) {
			p := filepath.Join(d, "blobs", "sha256")
			os.Rename(p, filepath.Join(d, "..", "elsewhere"))
			if err := os.Symlink(filepath.Join(d, "..", "elsewhere"), p); err != nil {
				t.Fatal(err)
			}
		}},
		"fifo blob": {plain, func(d string) {
			p := filepath.Join(d, blob)
			os.Remove(p)
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	reasons := map[string]string{ // for cases that a later check might reject too
		"future version":       "unsupported format",
		"update after removal": "an update follows an unremoved revision",
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := clone(t, c.src)
			c.damage(dir)
			b, err := Load(context.Background(), dir)
			if err == nil {
				b.Close()
				t.Fatal("loaded")
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), reasons[name]) {
				t.Fatalf("err = %v, want %q", err, reasons[name])
			}
		})
	}

	// The root itself must not be a link.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(plain, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(context.Background(), link); !errors.Is(err, ErrInvalid) {
		t.Fatalf("linked root: %v", err)
	}
}

func TestLoadStopsOnCancellation(t *testing.T) {
	_, plain, _ := exported(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Load(ctx, plain); !errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	b := must(Load(context.Background(), plain))
	defer b.Close()
	r := must(b.OpenBlob(ctx, digest([]byte("shared bytes"))))
	defer r.Close()
	if _, err := io.ReadAll(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("read err = %v", err)
	}
}
