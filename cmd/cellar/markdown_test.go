package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func TestImportMarkdownCommand(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	dir := t.TempDir()
	var token bytes.Buffer
	if err := bootstrap(ctx, dir, false, &token, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	owner, err := svc.Authenticate(ctx, strings.TrimSpace(token.String()))
	if err != nil {
		t.Fatal(err)
	}
	project, err := svc.CreateProject(ctx, owner, "alpha", "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	client, _, err := svc.CreateClient(ctx, owner, "agent", core.AccessProjects)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		p := filepath.Join(parent, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	imp := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"import-markdown", "-data", dir}, args...), &out, io.Discard)
		return out.String(), err
	}
	idOf := regexp.MustCompile(`as (?:note|document) (\S+) `)
	objectID := func(out string) string {
		m := idOf.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no object ID in %q", out)
		}
		return m[1]
	}

	// Refusals before the database is opened leave a missing data directory absent.
	missing := filepath.Join(parent, "nodata")
	unicode := "---\ntitle: ignored\n---\r\n# Café ☕\r\n\r\nÑandú 🦤 `../../etc/passwd` [x](/etc/shadow)\n"
	file := write("Café ñ.md", unicode)
	for _, args := range [][]string{
		{"-project", "alpha", "-type", "note"},
		{"-in", file, "-type", "note"},
		{"-in", file, "-project", "alpha"},
		{"-in", file, "-project", "alpha", "-type", "note", "extra"},
		{"-in", file, "-project", "alpha", "-type", "finding"},
		{"-in", filepath.Join(parent, "absent.md"), "-project", "alpha", "-type", "note"},
	} {
		if err := run(append([]string{"import-markdown", "-data", missing}, args...), io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	if err := os.Symlink(file, filepath.Join(parent, "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, filepath.Join(parent, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(parent, "fifo.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, "dir.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	invalid := map[string]string{
		"link.md":          "symbolic link",
		"linked/Café ñ.md": "symbolic link",
		"fifo.md":          "not a regular file",
		"dir.md":           "not a regular file",
		"latin1.md":        "UTF-8",
		"large.md":         "larger than",
		".md":              "-title",
		"control.md":       "-title",
	}
	write("latin1.md", "caf\xe9")
	write("large.md", strings.Repeat("a", core.MaxObjectBody+1))
	write(".md", "empty name")
	for name, want := range invalid {
		in := filepath.Join(parent, name)
		args := []string{"import-markdown", "-data", missing, "-in", in, "-project", "alpha", "-type", "document"}
		if name == "control.md" {
			args = append(args, "-title", "bad\x00title")
			in = file
			args[4] = in
		}
		done := make(chan error, 1)
		go func() { done <- run(args, io.Discard, io.Discard) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: got %v, want an error containing %q", name, err, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: import blocked", name)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("a refused import created the data directory")
	}
	if _, err := imp("-in", file, "-project", "beta", "-type", "note"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing project: %v", err)
	}
	// The exact limit is accepted.
	if out, err := imp("-in", write("max.md", strings.Repeat("a", core.MaxObjectBody)), "-project", "alpha", "-type", "document"); err != nil ||
		!strings.Contains(out, "Imported") {
		t.Fatalf("body at the limit: %q %v", out, err)
	}

	// A private note: the title defaults to the file name and the bytes are stored unchanged.
	out, err := imp("-in", file, "-project", "alpha", "-type", "note")
	if err != nil || !strings.HasPrefix(out, "Imported ") || !strings.Contains(out, `note`) || !strings.Contains(out, `"Café ñ" revision 1`) {
		t.Fatalf("first import: %q %v", out, err)
	}
	note := objectID(out)

	// Identical retries from another path, or by project ID, write nothing.
	copied := filepath.Join(t.TempDir(), "elsewhere.markdown")
	if err := os.WriteFile(copied, []byte(unicode), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-in", file, "-project", "alpha", "-type", "note"},
		{"-in", copied, "-project", project.ID, "-type", "note", "-title", "  Café ñ "},
	} {
		out, err := imp(args...)
		if err != nil || !strings.HasPrefix(out, "Unchanged: ") || objectID(out) != note || !strings.Contains(out, "current revision 1; nothing written") {
			t.Fatalf("repeat %v: %q %v", args, out, err)
		}
	}

	// The same bytes under another title or type, or changed bytes, create new objects.
	out, err = imp("-in", file, "-project", "alpha", "-type", "document")
	if err != nil || !strings.HasPrefix(out, "Imported ") {
		t.Fatalf("document: %q %v", out, err)
	}
	doc := objectID(out)
	out, err = imp("-in", copied, "-project", "alpha", "-type", "note")
	if err != nil || !strings.HasPrefix(out, "Imported ") || !strings.Contains(out, `"elsewhere"`) {
		t.Fatalf("other title: %q %v", out, err)
	}
	out, err = imp("-in", write("Café ñ.md", unicode+"more\n"), "-project", "alpha", "-type", "note")
	if err != nil || !strings.HasPrefix(out, "Imported ") || objectID(out) == note {
		t.Fatalf("changed content: %q %v", out, err)
	}
	write("Café ñ.md", unicode)

	db, err = store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc = core.New(db)
	got, err := svc.GetObject(ctx, owner, "alpha", note, 0)
	if err != nil || got.Body != unicode || got.Type != core.TypeNote {
		t.Fatalf("stored note %+v %v", got, err)
	}
	if res, err := svc.Search(ctx, owner, "alpha", "Ñandú", 10); err != nil || len(res.Results) == 0 {
		t.Fatalf("search %+v %v", res, err)
	}
	// Clients with project access see the document but never the note.
	visible, err := svc.ListObjects(ctx, client, "alpha", "", false)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, c := range visible {
		ids[c.ObjectID] = true
	}
	if !ids[doc] || ids[note] {
		t.Fatalf("client sees %v", ids)
	}
	all, err := svc.ListObjects(ctx, owner, "alpha", "", false)
	if err != nil || len(all) != 5 {
		t.Fatalf("owner sees %d objects: %v", len(all), err)
	}

	// A local edit is kept when the original file is imported again, and so is a removal.
	edited, err := svc.UpdateObject(ctx, owner, "alpha", note, "", 1, core.Draft{Title: "Café ñ", Body: "edited"})
	if err != nil {
		t.Fatal(err)
	}
	out, err = imp("-in", file, "-project", "alpha", "-type", "note")
	if err != nil || !strings.Contains(out, "current revision 2; nothing written") {
		t.Fatalf("repeat after edit: %q %v", out, err)
	}
	if _, err := svc.UndoObject(ctx, owner, "alpha", doc, "", 1); err != nil {
		t.Fatal(err)
	}
	out, err = imp("-in", file, "-project", "alpha", "-type", "document")
	if err != nil || !strings.Contains(out, "current revision 2, removed; nothing written") {
		t.Fatalf("repeat after removal: %q %v", out, err)
	}
	if got, err := svc.GetObject(ctx, owner, "alpha", note, 0); err != nil || got.Body != "edited" || got.Revision != edited.Revision {
		t.Fatalf("edit reverted: %+v %v", got, err)
	}
	if all, err := svc.ListObjects(ctx, owner, "alpha", "", true); err != nil || len(all) != 5 {
		t.Fatalf("repeats added objects: %d %v", len(all), err)
	}
}
