package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func makeBackup(t *testing.T, f *fixture) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "backup")
	if _, err := f.backup(f.ctx, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// fingerprint records the type, mode and content digest of every entry under root.
func fingerprint(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		v := fi.Mode().String()
		if fi.Mode().IsRegular() {
			h := sha256.Sum256(must(os.ReadFile(p)))
			v += " " + hex.EncodeToString(h[:])
		}
		out[rel] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// readOnly makes the tree under root unwritable, as on a read-only mount, until the test ends.
func readOnly(t *testing.T, root string) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return os.Chmod(p, 0o500)
		}
		return os.Chmod(p, 0o400)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			os.Chmod(d, 0o700)
		}
	})
}

func editManifest(t *testing.T, dir string, edit func(*Manifest)) {
	t.Helper()
	var m Manifest
	if err := json.Unmarshal(must(os.ReadFile(filepath.Join(dir, "manifest.json"))), &m); err != nil {
		t.Fatal(err)
	}
	edit(&m)
	b := must(json.MarshalIndent(m, "", "  "))
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hashOf(t *testing.T, path string) (string, int64) {
	t.Helper()
	b := must(os.ReadFile(path))
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), int64(len(b))
}

// editDatabase changes the backup's database without foreign keys and records its new digest,
// so only the database checks can catch the change.
func editDatabase(t *testing.T, dir string, stmts ...string) {
	t.Helper()
	path := filepath.Join(dir, "cellar.db")
	raw := must(sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()))
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	rehashDatabase(t, dir)
}

func rehashDatabase(t *testing.T, dir string) {
	t.Helper()
	sum, size := hashOf(t, filepath.Join(dir, "cellar.db"))
	editManifest(t, dir, func(m *Manifest) { m.Database.SHA256, m.Database.Size = sum, size })
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	for _, e := range must(os.ReadDir(dir)) {
		names = append(names, e.Name())
	}
	return names
}

func TestRestoreRoundTrip(t *testing.T) {
	f := setup(t)
	report := must(f.svc.CreateObject(f.ctx, f.owner, f.project, "", core.Draft{Type: core.TypeFinding, Title: "Report", Body: "cites the doc",
		References: []core.RefInput{{ObjectID: f.doc.ID, Revision: 1}}}))
	must(f.svc.UpdateObject(f.ctx, f.owner, f.project, f.doc.ID, "", 1, core.Draft{Title: "Doc", Body: "body v2"}))
	global := must(f.svc.CreateGlobal(f.ctx, f.owner, "", core.GlobalDraft{Kind: core.GlobalDecision, Title: "Use Gemini", Body: "v1"}))
	must(f.svc.UpdateGlobal(f.ctx, f.owner, global.ID, "", 1, core.GlobalDraft{Title: "Use Gemini", Body: "v2"}))
	reader, readerToken := must2(f.svc.CreateClient(f.ctx, f.owner, "Reader", core.AccessProjects))
	if err := f.svc.SetClientAccess(f.ctx, f.owner, reader.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	in := makeBackup(t, f)
	readOnly(t, in)
	before := fingerprint(t, in)

	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := Restore(f.ctx, in, data)
	if err != nil {
		t.Fatal(err)
	}
	if after := fingerprint(t, in); !maps.Equal(before, after) {
		t.Fatalf("restore changed the backup: %v, want %v", after, before)
	}
	if got := entries(t, data); !slices.Equal(got, []string{"blobs", "cellar.db", "lost+found"}) {
		t.Fatalf("data directory holds %v", got)
	}

	// Exact files and permissions: owner-only directories and database, read-only blobs.
	first, second := digest("first bytes"), digest("second bytes")
	var blobNames []string
	err = filepath.WalkDir(data, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == filepath.Join(data, "lost+found") {
			return err
		}
		fi := must(d.Info())
		rel, _ := filepath.Rel(data, p)
		want := map[bool]fs.FileMode{true: 0o700, false: 0o400}[d.IsDir()]
		if rel == "cellar.db" {
			want = 0o600
		}
		if p == data {
			want = 0o700
		}
		if fi.Mode().Perm() != want || !d.IsDir() && !fi.Mode().IsRegular() {
			t.Errorf("%s has mode %v, want %v", rel, fi.Mode(), want)
		}
		if p != data && strings.HasPrefix(rel, "blobs/sha256/") {
			blobNames = append(blobNames, d.Name())
			if sum, _ := hashOf(t, p); sum != d.Name() {
				t.Errorf("blob %s holds other bytes", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{min(first, second), max(first, second)}; !slices.Equal(blobNames, want) {
		t.Fatalf("blobs %v, want %v", blobNames, want)
	}
	if sum, size := hashOf(t, filepath.Join(in, "cellar.db")); m.Database.SHA256 != sum || m.Database.Size != size {
		t.Fatalf("manifest database %+v", m.Database)
	}

	// The service reopens the restored directory with the same owner, history, citations and bytes, and keeps working.
	db := must(store.Open(f.ctx, data))
	defer db.Close()
	svc := core.New(db)
	owner, err := svc.Authenticate(f.ctx, f.token)
	if err != nil {
		t.Fatal(err)
	}
	if revs := must(svc.ListRevisions(f.ctx, owner, f.project, f.doc.ID)); len(revs) != 2 {
		t.Fatalf("doc revisions %+v", revs)
	}
	if o := must(svc.GetObject(f.ctx, owner, f.project, f.doc.ID, 1)); o.Body != "body" {
		t.Fatalf("doc revision 1 body %q", o.Body)
	}
	got := must(svc.GetObject(f.ctx, owner, f.project, report.ID, 0))
	if len(got.References) != 1 || got.References[0].CitedRevision != 1 || got.References[0].CurrentRevision != 2 {
		t.Fatalf("report references %+v", got.References)
	}
	arts := must(core.NewArtifacts(svc, must(blobs.Open(data)), 1<<20))
	for rev, want := range map[int]string{1: "first bytes", 2: "second bytes"} {
		_, r, err := arts.Open(f.ctx, owner, f.project, f.art.ID, rev)
		if err != nil {
			t.Fatal(err)
		}
		b := must(io.ReadAll(r))
		r.Close()
		if string(b) != want {
			t.Fatalf("artifact revision %d: %q", rev, b)
		}
	}
	// Global memory keeps its history, and the client's global grant still applies.
	restoredReader := must(svc.Authenticate(f.ctx, readerToken))
	if g := must(svc.GetGlobal(f.ctx, restoredReader, global.ID, 0)); g.Revision != 2 || g.Body != "v2" {
		t.Fatalf("restored global entry %+v", g)
	}
	if g := must(svc.GetGlobal(f.ctx, owner, global.ID, 1)); g.Body != "v1" {
		t.Fatalf("restored global revision 1 %+v", g)
	}
	must(svc.CreateGlobal(f.ctx, owner, "", core.GlobalDraft{Kind: core.GlobalFinding, Title: "after"}))
	must(svc.CreateObject(f.ctx, owner, f.project, "", core.Draft{Type: core.TypeDocument, Title: "after", Body: "after"}))
	must(arts.Create(f.ctx, owner, f.project, "", core.ArtifactInput{Filename: "c.txt"}, strings.NewReader("new bytes")))
}

func TestRestoreRejectsDamagedBackups(t *testing.T) {
	f := setup(t)
	pristine := makeBackup(t, f)
	second := filepath.Join("blobs", "sha256", digest("second bytes"))
	write := func(rel, content string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			p := filepath.Join(dir, rel)
			os.Chmod(p, 0o600)
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range map[string]func(t *testing.T, dir string){
		"altered blob":   write(second, "SECOND bytes"),
		"truncated blob": write(second, "sec"),
		"longer blob":    write(second, "second bytes!"),
		"missing blob":   func(t *testing.T, dir string) { os.Remove(filepath.Join(dir, second)) },
		"extra file":     write("blobs/sha256/extra", "x"),
		"stray journal":  write("cellar.db-journal", ""),
		"symlinked blob": func(t *testing.T, dir string) {
			os.Rename(filepath.Join(dir, second), filepath.Join(dir, "..", "moved"))
			if err := os.Symlink(filepath.Join(dir, "..", "moved"), filepath.Join(dir, second)); err != nil {
				t.Fatal(err)
			}
		},
		"fifo blob": func(t *testing.T, dir string) {
			os.Remove(filepath.Join(dir, second))
			if err := syscall.Mkfifo(filepath.Join(dir, second), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked blobs directory": func(t *testing.T, dir string) {
			os.Rename(filepath.Join(dir, "blobs"), filepath.Join(dir, "..", "blobs"))
			if err := os.Symlink(filepath.Join(dir, "..", "blobs"), filepath.Join(dir, "blobs")); err != nil {
				t.Fatal(err)
			}
		},
		"missing manifest": func(t *testing.T, dir string) { os.Remove(filepath.Join(dir, "manifest.json")) },
		"non-canonical manifest": func(t *testing.T, dir string) {
			write("manifest.json", string(must(os.ReadFile(filepath.Join(dir, "manifest.json"))))+" ")(t, dir)
		},
		"unknown manifest key": func(t *testing.T, dir string) {
			write("manifest.json", strings.Replace(string(must(os.ReadFile(filepath.Join(dir, "manifest.json")))), "{", "{\n  \"extra\": 1,", 1))(t, dir)
		},
		"other format":         func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.Format = "cellar-bundle" }) },
		"other version":        func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.Version = 2 }) },
		"other schema version": func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.SchemaVersion-- }) },
		"newer schema version": func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.SchemaVersion++ }) },
		"bad creation time":    func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.CreatedAt = "yesterday" }) },
		"escaping database path": func(t *testing.T, dir string) {
			editManifest(t, dir, func(m *Manifest) { m.Database.Path = "../cellar.db" })
		},
		"database digest": func(t *testing.T, dir string) {
			editManifest(t, dir, func(m *Manifest) { m.Database.SHA256 = digest("other") })
		},
		"database size":  func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.Database.Size-- }) },
		"null blob list": func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.Blobs = nil }) },
		"unsorted blobs": func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { slices.Reverse(m.Blobs) }) },
		"blob path": func(t *testing.T, dir string) {
			editManifest(t, dir, func(m *Manifest) { m.Blobs[0].Path = "blobs/" + m.Blobs[0].SHA256 })
		},
		"blob size in manifest": func(t *testing.T, dir string) { editManifest(t, dir, func(m *Manifest) { m.Blobs[0].Size++ }) },
		"blob not in the database": func(t *testing.T, dir string) {
			write("blobs/sha256/"+digest("orphan"), "orphan")(t, dir)
			editManifest(t, dir, func(m *Manifest) {
				m.Blobs = append(m.Blobs, bundle.File{Path: "blobs/sha256/" + digest("orphan"), SHA256: digest("orphan"), Size: 6})
				slices.SortFunc(m.Blobs, func(a, b bundle.File) int { return strings.Compare(a.SHA256, b.SHA256) })
			})
		},
		"database blob not in the backup": func(t *testing.T, dir string) {
			os.Remove(filepath.Join(dir, second))
			editManifest(t, dir, func(m *Manifest) {
				m.Blobs = slices.DeleteFunc(m.Blobs, func(b bundle.File) bool { return b.SHA256 == digest("second bytes") })
			})
		},
		"not a database": func(t *testing.T, dir string) {
			write("cellar.db", "not a database at all")(t, dir)
			rehashDatabase(t, dir)
		},
		"WAL database":          func(t *testing.T, dir string) { editDatabase(t, dir, `PRAGMA journal_mode = WAL`) },
		"database user version": func(t *testing.T, dir string) { editDatabase(t, dir, `PRAGMA user_version = 999`) },
		"extra table":           func(t *testing.T, dir string) { editDatabase(t, dir, `CREATE TABLE extra (x)`) },
		"dropped index":         func(t *testing.T, dir string) { editDatabase(t, dir, `DROP INDEX artifact_revisions_digest`) },
		"conflicting blob sizes": func(t *testing.T, dir string) {
			editDatabase(t, dir, `UPDATE artifact_revisions SET size = size + 1 WHERE revision = 1 AND filename = 'b.txt'`)
		},
		"foreign key": func(t *testing.T, dir string) {
			editDatabase(t, dir, `PRAGMA foreign_keys = OFF`,
				`INSERT INTO artifact_revisions VALUES ('missing', 1, 'x', '', '`+digest("first bytes")+`', 11, 'nobody', '')`)
		},
		"corrupt index": func(t *testing.T, dir string) {
			path := filepath.Join(dir, "cellar.db")
			raw := must(sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro"))
			var root, size int64
			err := raw.QueryRow(`SELECT rootpage FROM sqlite_schema WHERE name = 'artifact_revisions_digest'`).Scan(&root)
			if err == nil {
				err = raw.QueryRow(`PRAGMA page_size`).Scan(&size)
			}
			raw.Close()
			if err != nil {
				t.Fatal(err)
			}
			file := must(os.OpenFile(path, os.O_WRONLY, 0))
			_, err = file.WriteAt([]byte{0x0a, 0, 0, 0, 0, 0, 0, 0}, (root-1)*size) // empty leaf index page
			file.Close()
			if err != nil {
				t.Fatal(err)
			}
			rehashDatabase(t, dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := filepath.Join(t.TempDir(), "backup")
			if err := os.CopyFS(in, os.DirFS(pristine)); err != nil {
				t.Fatal(err)
			}
			damage(t, in)
			before := fingerprint(t, in)
			data := t.TempDir()
			_, err := Restore(f.ctx, in, data)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			t.Log(err)
			assertEmpty(t, data)
			if after := fingerprint(t, in); !maps.Equal(before, after) {
				t.Fatal("restore changed the backup")
			}
		})
	}
}

func TestRestoreRequiresTheExactTree(t *testing.T) {
	f := setup(t)
	pristine := makeBackup(t, f)
	blob := "blobs/sha256/" + digest("second bytes")
	mkdir := func(p string) error { return os.Mkdir(p, 0o700) }
	file := func(p string) error { return os.WriteFile(p, nil, 0o600) }
	fifo := func(p string) error { return syscall.Mkfifo(p, 0o600) }
	link := func(p string) error { return os.Symlink(filepath.Join(pristine, blob), p) }
	for name, c := range map[string]struct {
		rel  string
		put  func(string) error // what takes the place of rel
		want string
	}{
		"extra file":           {"blobs/extra", file, "unexpected entry blobs/extra"},
		"extra directory":      {"extra", mkdir, "unexpected entry extra"},
		"extra link":           {"extra", link, "unexpected entry extra"},
		"extra fifo":           {"blobs/sha256/extra", fifo, "unexpected entry blobs/sha256/extra"},
		"missing file":         {blob, nil, "1 listed files or directories are missing"},
		"missing directory":    {"blobs", nil, "4 listed files or directories are missing"},
		"link for a file":      {blob, link, "unexpected entry " + blob},
		"directory for a file": {blob, mkdir, "unexpected entry " + blob},
		"fifo for a file":      {"cellar.db", fifo, "unexpected entry cellar.db"},
		"file for a directory": {"blobs", file, "unexpected entry blobs"},
		"link for a directory": {"blobs", link, "unexpected entry blobs"},
		"linked manifest":      {"manifest.json", link, "open manifest.json: "},
		"manifest directory":   {"manifest.json", mkdir, "manifest.json is not a regular file"},
		"manifest fifo":        {"manifest.json", fifo, "manifest.json is not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			in := filepath.Join(t.TempDir(), "backup")
			if err := os.CopyFS(in, os.DirFS(pristine)); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(in, c.rel)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			if c.put != nil {
				if err := c.put(p); err != nil {
					t.Fatal(err)
				}
			}
			data := t.TempDir()
			if _, err := Restore(f.ctx, in, data); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want ErrInvalid with %q", err, c.want)
			}
			assertEmpty(t, data)
		})
	}
}

// A directory of the backup is replaced by a link to itself once the database is copied.
func TestRestoreSurvivesSwappedDirectories(t *testing.T) {
	f := setup(t)
	for name, valid := range map[string]bool{".": true, "blobs": false, "blobs/sha256": false} {
		t.Run(name, func(t *testing.T) {
			in := makeBackup(t, f)
			testHookRestore = func(step string) {
				if step != "database" {
					return
				}
				p := filepath.Join(in, name)
				if err := os.Rename(p, p+".moved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(p+".moved", p); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { testHookRestore = nil })
			data := t.TempDir()
			_, err := Restore(f.ctx, in, data)
			if valid { // the root stays the directory that was opened
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			assertEmpty(t, data)
		})
	}
}

func TestRestoreRefusesUnsafeDestinations(t *testing.T) {
	f := setup(t)
	in := makeBackup(t, f)
	parent := t.TempDir()
	mkdir := func(rel string, mode os.FileMode) string {
		p := filepath.Join(parent, rel)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	full := mkdir("full", 0o700)
	if err := os.WriteFile(filepath.Join(full, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	usedLost := mkdir("used-lost/lost+found", 0o700)
	if err := os.WriteFile(filepath.Join(usedLost, "#123"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(mkdir("target", 0o700), link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	inLink := filepath.Join(parent, "backup-link")
	if err := os.Symlink(in, inLink); err != nil {
		t.Fatal(err)
	}
	cases := map[string][2]string{
		"no backup":          {"", mkdir("empty1", 0o700)},
		"no data":            {in, ""},
		"missing data":       {in, filepath.Join(parent, "missing")},
		"data is a file":     {in, file},
		"data is a link":     {in, link},
		"non-empty data":     {in, full},
		"used lost+found":    {in, filepath.Dir(usedLost)},
		"same directory":     {in, in},
		"data inside backup": {in, filepath.Join(in, "blobs")},
		"backup inside data": {filepath.Join(parent, "full"), parent},
		"linked backup":      {inLink, mkdir("empty2", 0o700)},
		"missing backup":     {filepath.Join(parent, "nothing"), mkdir("empty3", 0o700)},
	}
	before := fingerprint(t, parent)
	backupBefore := fingerprint(t, in)
	for name, c := range cases {
		if _, err := Restore(f.ctx, c[0], c[1]); err == nil {
			t.Errorf("%s: restore accepted", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if after := fingerprint(t, parent); !maps.Equal(before, after) {
		t.Fatal("a refused restore changed a destination")
	}
	if after := fingerprint(t, in); !maps.Equal(backupBefore, after) {
		t.Fatal("a refused restore changed the backup")
	}
}

func TestRestoreStopsOnCancellationAndNeverOverwrites(t *testing.T) {
	f := setup(t)
	in := makeBackup(t, f)
	intrude := func(name string) func(data string) {
		return func(data string) {
			if err := os.WriteFile(filepath.Join(data, name), []byte("intruder"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, step := range []string{"before", "database", "blobs", "published blobs"} {
		t.Run("cancel at "+step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(f.ctx)
			if step == "before" {
				cancel()
			}
			testHookRestore = func(s string) {
				if s == step {
					cancel()
				}
			}
			t.Cleanup(func() { testHookRestore = nil })
			data := t.TempDir()
			if _, err := Restore(ctx, in, data); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			assertEmpty(t, data)
		})
	}
	for _, c := range []struct {
		step string
		act  func(data string)
	}{
		{"blobs", intrude("cellar.db")},
		{"blobs", intrude("blobs")},
		{"published blobs", intrude("cellar.db")},
	} {
		t.Run(fmt.Sprintf("intruder at %s", c.step), func(t *testing.T) {
			data := t.TempDir()
			testHookRestore = func(s string) {
				if s == c.step {
					c.act(data)
				}
			}
			t.Cleanup(func() { testHookRestore = nil })
			if _, err := Restore(f.ctx, in, data); err == nil {
				t.Fatal("restore published next to another writer")
			} else {
				t.Log(err)
			}
			names := entries(t, data)
			if len(names) != 1 || string(must(os.ReadFile(filepath.Join(data, names[0])))) != "intruder" {
				t.Fatalf("data directory holds %v", names)
			}
		})
	}
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}
