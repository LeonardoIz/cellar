package core

import (
	"context"
	"testing"
	"time"
)

func TestDeletedEntries(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessFull))
	doc := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeDocument, Title: "Survey", Body: "# Depth\nsonar"}))
	doc = must(e.svc.UpdateObject(ctx, e.owner, "alpha", doc.ID, "", 1, Draft{Title: "Survey two", Body: "# Depth\nsonar again"}))
	note := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeNote, Title: "Private",
		References: []RefInput{{ObjectID: doc.ID, Revision: 1, Section: "Depth"}}}))
	cite := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeFinding, Title: "Finding",
		References: []RefInput{{ObjectID: doc.ID, Revision: 1, Section: "Depth"}}}))
	other := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeFinding, Title: "Uncited"}))
	global := must(e.svc.CreateGlobal(ctx, e.owner, "", GlobalDraft{Kind: GlobalContext, Title: "Standing"}))

	if n := must(e.svc.GetObject(ctx, e.owner, "alpha", doc.ID, 0)).CitedBy; n != 2 {
		t.Fatalf("cited by %d for the owner", n)
	}
	if n := must(e.svc.GetObject(ctx, e.a, "alpha", doc.ID, 0)).CitedBy; n != 1 {
		t.Fatalf("cited by %d for a client, which must not count private notes", n)
	}
	for _, c := range must(e.svc.ListObjectsPage(ctx, e.a, "alpha", ListOptions{Excerpts: true})) {
		if want := map[string]int{doc.ID: 1}[c.ObjectID]; c.CitedBy != want {
			t.Fatalf("%s listed as cited by %d, want %d", c.Title, c.CitedBy, want)
		}
	}

	// Deleting an edited entry: gone from the lists and the search, whole in the trash.
	_, err := e.svc.DeleteObject(ctx, e.a, "alpha", doc.ID, "", 1)
	wantErr(t, err, ErrConflict)
	_, err = e.svc.DeleteObject(ctx, e.a, "alpha", note.ID, "", 1)
	wantErr(t, err, ErrNotFound)
	gone := must(e.svc.DeleteObject(ctx, e.a, "alpha", doc.ID, "k", 2))
	if !gone.Removed || gone.Revision != 3 || gone.Body != doc.Body {
		t.Fatalf("deleted %+v", gone)
	}
	if again := must(e.svc.DeleteObject(ctx, e.a, "alpha", doc.ID, "k", 2)); again.Revision != 3 {
		t.Fatalf("the retry deleted again: r%d", again.Revision)
	}
	_, err = e.svc.DeleteObject(ctx, e.a, "alpha", doc.ID, "", 3)
	wantErr(t, err, ErrConflict)
	if n := len(must(e.svc.ListObjects(ctx, e.owner, "alpha", TypeDocument, false))); n != 0 {
		t.Fatalf("%d documents listed", n)
	}
	if l := must(e.svc.ListRevisions(ctx, e.owner, "alpha", doc.ID)); l[2].Action != "delete" {
		t.Fatalf("action %q", l[2].Action)
	}
	must(e.svc.DeleteObject(ctx, e.owner, "alpha", note.ID, "", 1))
	must(e.svc.RemoveGlobal(ctx, e.a, global.ID, "", 1))
	kinds := func(p Principal) map[string]int {
		n := map[string]int{}
		for _, x := range must(e.svc.Trash(ctx, p)) {
			n[x.Kind+" "+x.Type]++
		}
		return n
	}
	if n := kinds(e.a); len(n) != 2 || n["object document"] != 1 || n["global context"] != 1 {
		t.Fatalf("a client sees %v in the trash", n)
	}
	if n := kinds(e.owner); len(n) != 3 || n["object note"] != 1 {
		t.Fatalf("the owner sees %v in the trash", n)
	}
	wantErr(t, e.svc.Restore(ctx, e.a, note.ID), ErrNotFound)

	noErr(t, e.svc.Restore(ctx, e.a, doc.ID))
	noErr(t, e.svc.Restore(ctx, e.a, global.ID))
	if x := must(e.svc.GetObject(ctx, e.owner, "alpha", doc.ID, 0)); x.Removed || x.Revision != 4 || x.Body != doc.Body {
		t.Fatalf("restored %+v", x)
	}
	if x := must(e.svc.GetGlobal(ctx, e.owner, global.ID, 0)); x.Removed || x.Revision != 3 {
		t.Fatalf("restored %+v", x)
	}
	if n := kinds(e.a); len(n) != 0 {
		t.Fatalf("left in the trash: %v", n)
	}

	// Undoing a creation lands in the trash too.
	must(e.svc.UndoObject(ctx, e.owner, "alpha", other.ID, "", 1))
	must(e.svc.DeleteObject(ctx, e.owner, "alpha", doc.ID, "", 4))
	must(e.svc.RemoveGlobal(ctx, e.owner, global.ID, "", 3))
	wantErr(t, e.svc.Purge(ctx, e.a, doc.ID), ErrForbidden)
	now := time.Now()
	if n := must(e.svc.PurgeExpired(ctx, now.AddDate(0, 0, TrashDays-1))); n != 0 {
		t.Fatalf("%d deleted early", n)
	}
	if n := must(e.svc.PurgeExpired(ctx, now.AddDate(0, 0, TrashDays+1))); n != 4 {
		t.Fatalf("%d deleted, want 4", n)
	}
	if n := kinds(e.owner); len(n) != 0 {
		t.Fatalf("left in the trash: %v", n)
	}
	for _, id := range []string{doc.ID, note.ID, other.ID} {
		_, err = e.svc.GetObject(ctx, e.owner, "alpha", id, 1)
		wantErr(t, err, ErrNotFound)
	}
	_, err = e.svc.GetGlobal(ctx, e.owner, global.ID, 0)
	wantErr(t, err, ErrNotFound)
	count := func(q string) (n int) {
		t.Helper()
		noErr(t, e.svc.db.Read.QueryRowContext(ctx, q).Scan(&n))
		return n
	}
	if n := count(`SELECT count(*) FROM revisions WHERE body <> ''`); n != 0 {
		t.Fatalf("the text of %d revisions is still there", n)
	}
	if n := count(`SELECT count(*) FROM objects`); n != 2 { // the finding and what it cites
		t.Fatalf("%d objects", n)
	}
	if n := count(`SELECT count(*) FROM revisions WHERE title = 'Survey two'`); n != 0 {
		t.Fatal("titles nobody cites are still there")
	}

	// Whoever cites it keeps the title and can still be saved, but nothing else can cite it.
	r := must(e.svc.GetObject(ctx, e.a, "alpha", cite.ID, 0)).References
	if len(r) != 1 || r[0].Title != "Survey" || !r[0].Purged || !r[0].Removed || r[0].CitedRevision != 1 {
		t.Fatalf("references %+v", r)
	}
	ref := []RefInput{{ObjectID: doc.ID, Revision: 1, Section: "Depth"}}
	must(e.svc.UpdateObject(ctx, e.a, "alpha", cite.ID, "", 1, Draft{Title: "Finding", Body: "More", References: ref}))
	for _, bad := range []RefInput{{ObjectID: doc.ID}, {ObjectID: doc.ID, Revision: 2}} {
		_, err = e.svc.UpdateObject(ctx, e.a, "alpha", cite.ID, "", 2, Draft{Title: "Finding", References: []RefInput{bad}})
		wantErr(t, err, ErrInvalid)
	}
	must(e.svc.DeleteObject(ctx, e.owner, "alpha", cite.ID, "", 2))
	noErr(t, e.svc.Purge(ctx, e.owner, cite.ID))
	if n := count(`SELECT (SELECT count(*) FROM objects) + (SELECT count(*) FROM revisions) + (SELECT count(*) FROM refs)`); n != 0 {
		t.Fatalf("%d rows left once nothing cites it", n)
	}
	if v := count(`SELECT count(*) FROM pragma_foreign_key_check`); v != 0 {
		t.Fatalf("%d broken references", v)
	}
}
