package core

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"
)

// twoProjects has a document in the project atlas and a finding in tides that cites it.
func twoProjects(t *testing.T) (f *fixture, doc, finding Object) {
	t.Helper()
	f = setup(t)
	f.project(t, "atlas")
	f.project(t, "tides")
	doc = must(f.svc.CreateObject(f.ctx, f.owner, "atlas", "", Draft{Type: TypeDocument, Title: "Survey", Body: "# Depth\nsonar"}))
	finding = must(f.svc.CreateObject(f.ctx, f.a, "tides", "", Draft{Type: TypeFinding, Title: "Shallow",
		References: []RefInput{{ObjectID: doc.ID, Section: "Depth"}}}))
	return f, doc, finding
}

func (f *fixture) number(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	noErr(t, f.svc.db.Read.QueryRowContext(f.ctx, query, args...).Scan(&n))
	return n
}

func TestCiteAnotherProject(t *testing.T) {
	f, doc, finding := twoProjects(t)
	ctx := f.ctx
	atlas := must(f.svc.GetProject(ctx, f.owner, "atlas"))
	r := must(f.svc.GetObject(ctx, f.a, "tides", finding.ID, 0)).References[0]
	if r.ProjectID != atlas.ID || r.Project != "Project atlas" || r.ProjectSlug != "atlas" || r.CitedRevision != 1 || r.Removed {
		t.Fatalf("reference %+v", r)
	}
	// Within one project the reference says nothing about it, and grants no other way in.
	local := must(f.svc.CreateObject(ctx, f.a, "tides", "", Draft{Type: TypeDecision, Title: "Dredge", References: []RefInput{{ObjectID: finding.ID}}}))
	if r := local.References[0]; r.ForeignProject != (ForeignProject{}) {
		t.Fatalf("reference %+v", r)
	}
	_, err := f.svc.GetObject(ctx, f.a, "tides", doc.ID, 0)
	wantErr(t, err, ErrNotFound)

	// The context names the document without bringing it.
	b := string(must(f.svc.Context(ctx, f.a, "tides", "", 0)))
	if !strings.Contains(b, `"project_slug":"atlas"`) || strings.Contains(b, "sonar") {
		t.Fatalf("context %s", b)
	}

	// Cards of a canvas cite in the same way.
	board := must(f.svc.CreateCanvas(ctx, f.a, "tides", "", TypeDocument, "Board", Canvas{Version: 1,
		Elements: []CanvasElement{{ID: "c", Kind: KindCard, Width: 1, Height: 1, ObjectID: doc.ID}}}))
	if r := board.References[0]; r.ProjectSlug != "atlas" {
		t.Fatalf("card %+v", r)
	}

	// Private notes: only notes cite them, and a client never learns that they cite something.
	secret := must(f.svc.CreateObject(ctx, f.owner, "atlas", "", Draft{Type: TypeNote, Title: "Secret"}))
	for _, p := range []Principal{f.owner, f.a} {
		_, err := f.svc.CreateObject(ctx, p, "tides", "", Draft{Type: TypeFinding, Title: "X", References: []RefInput{{ObjectID: secret.ID}}})
		wantErr(t, err, ErrInvalid)
	}
	must(f.svc.CreateObject(ctx, f.owner, "tides", "", Draft{Type: TypeNote, Title: "Mine", References: []RefInput{{ObjectID: secret.ID}, {ObjectID: doc.ID}}}))

	titles := func(p Principal, project, id string) (list []string) {
		for _, c := range must(f.svc.Citations(ctx, p, project, id, "", 10)) {
			list = append(list, c.Title)
		}
		if n := must(f.svc.GetObject(ctx, p, project, id, 0)).CitedBy; n != len(list) {
			t.Fatalf("%d citations, cited_by %d", len(list), n)
		}
		return list
	}
	if got := titles(f.owner, "atlas", doc.ID); !slices.Equal(got, []string{"Shallow", "Board", "Mine"}) {
		t.Fatalf("cited by %q", got)
	}
	if got := titles(f.a, "atlas", doc.ID); !slices.Equal(got, []string{"Shallow", "Board"}) {
		t.Fatalf("cited by %q for a client", got)
	}
	_, err = f.svc.Citations(ctx, f.a, "atlas", secret.ID, "", 10)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.Citations(ctx, f.a, "tides", doc.ID, "", 10)
	wantErr(t, err, ErrNotFound)

	must(f.svc.UpdateObject(ctx, f.owner, "atlas", doc.ID, "", 1, Draft{Title: "Survey", Body: "# Depth\nsonar again"}))
	page := must(f.svc.Citations(ctx, f.a, "atlas", doc.ID, finding.ID, 1))
	if len(page) != 1 || page[0].Title != "Board" || page[0].Format != FormatCanvas || !page[0].Outdated || page[0].CitedRevision != 1 || page[0].ProjectSlug != "tides" {
		t.Fatalf("page %+v", page)
	}
	if c := must(f.svc.Citations(ctx, f.a, "tides", finding.ID, "", 10)); len(c) != 1 || c[0].ForeignProject != (ForeignProject{}) {
		t.Fatalf("citations %+v", c)
	}

	// Citations from a project in the trash do not count until it is back.
	noErr(t, f.svc.DeleteProject(ctx, f.owner, "tides"))
	if got := titles(f.owner, "atlas", doc.ID); len(got) != 0 {
		t.Fatalf("cited by %q", got)
	}
}

func TestCitedProjectIsDeleted(t *testing.T) {
	f, doc, finding := twoProjects(t)
	ctx := f.ctx
	atlas := must(f.svc.GetProject(ctx, f.owner, "atlas"))
	must(f.svc.CreateObject(ctx, f.owner, "atlas", "", Draft{Type: TypeDocument, Title: "Uncited", Body: "unseen"}))
	old := []RefInput{{ObjectID: doc.ID, Revision: 1, Section: "Depth"}}
	reference := func() Reference { return must(f.svc.GetObject(ctx, f.a, "tides", finding.ID, 0)).References[0] }
	edit := func(rev int) { // an entry that cites what is gone can still be saved, but not cite more of it
		t.Helper()
		must(f.svc.UpdateObject(ctx, f.a, "tides", finding.ID, "", rev, Draft{Title: "Shallow", Body: "edited", References: old}))
		_, err := f.svc.UpdateObject(ctx, f.a, "tides", finding.ID, "", rev+1, Draft{Title: "Shallow", References: []RefInput{{ObjectID: doc.ID, Revision: 1}}})
		wantErr(t, err, ErrInvalid)
	}

	noErr(t, f.svc.DeleteProject(ctx, f.owner, "atlas"))
	if r := reference(); !r.Removed || r.Purged || r.Title != "Survey" || r.Project != "Project atlas" {
		t.Fatalf("in the trash %+v", r)
	}
	edit(1)
	noErr(t, f.svc.Restore(ctx, f.owner, atlas.ID))
	if r := reference(); r.Removed {
		t.Fatalf("restored %+v", r)
	}

	noErr(t, f.svc.DeleteProject(ctx, f.owner, "atlas"))
	noErr(t, f.svc.Purge(ctx, f.owner, atlas.ID))
	if r := reference(); !r.Removed || !r.Purged || r.Title != "Survey" || r.Project != "Project atlas" || r.ProjectSlug != "" || r.ProjectID != atlas.ID {
		t.Fatalf("deleted for good %+v", r)
	}
	edit(2)
	if n := f.number(t, `SELECT count(*) FROM objects WHERE project_id = ?`, atlas.ID); n != 1 {
		t.Fatalf("%d objects stay", n)
	}
	if n := f.number(t, `SELECT count(*) FROM revisions WHERE object_id = ? AND (body <> '' OR fields <> '{}')`, doc.ID); n != 0 {
		t.Fatal("the text of a deleted entry stays")
	}
	if n := len(must(f.svc.Trash(ctx, f.owner))); n != 0 {
		t.Fatalf("%d things in the trash", n)
	}
	wantErr(t, f.svc.Restore(ctx, f.owner, atlas.ID), ErrNotFound)
	wantErr(t, f.svc.Purge(ctx, f.owner, atlas.ID), ErrNotFound)
	_, err := f.svc.GetProject(ctx, f.owner, atlas.ID)
	wantErr(t, err, ErrNotFound)
	for _, e := range must(f.svc.Log(ctx, f.owner, "", 0, 50)) {
		if e.ProjectID == atlas.ID && e.Revertible {
			t.Fatalf("log %+v", e)
		}
	}
	if n := must(f.svc.PurgeExpired(ctx, time.Now().AddDate(1, 0, 0))); n != 0 {
		t.Fatalf("%d purged again", n)
	}
	f.project(t, "atlas") // the slug is free

	// The last citation takes the remains along.
	must(f.svc.DeleteObject(ctx, f.owner, "tides", finding.ID, "", 3))
	noErr(t, f.svc.Purge(ctx, f.owner, finding.ID))
	if n := f.number(t, `SELECT (SELECT count(*) FROM objects) + (SELECT count(*) FROM revisions) + (SELECT count(*) FROM refs)`); n != 0 {
		t.Fatalf("%d rows stay", n)
	}
	if n := f.number(t, `SELECT count(*) FROM projects`); n != 2 {
		t.Fatalf("%d projects", n)
	}
}

// Two projects that cite each other can both be deleted for good, in any order.
func TestDeleteProjectsThatCiteEachOther(t *testing.T) {
	f, doc, finding := twoProjects(t)
	must(f.svc.UpdateObject(f.ctx, f.owner, "atlas", doc.ID, "", 1, Draft{Title: "Survey", References: []RefInput{{ObjectID: finding.ID}}}))
	for _, slug := range []string{"atlas", "tides"} {
		p := must(f.svc.GetProject(f.ctx, f.owner, slug))
		noErr(t, f.svc.DeleteProject(f.ctx, f.owner, slug))
		noErr(t, f.svc.Purge(f.ctx, f.owner, p.ID))
	}
	if n := f.number(t, `SELECT (SELECT count(*) FROM objects) + (SELECT count(*) FROM projects)`); n != 0 {
		t.Fatalf("%d rows stay", n)
	}
	noErr(t, f.svc.db.Write(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			t.Error("dangling rows")
		}
		return rows.Err()
	}))
}
