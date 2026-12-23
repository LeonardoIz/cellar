package core

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func TestTrashHidesAndRestores(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessFull))
	doc := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeDocument, Title: "Survey", Body: "sonar"}))
	x := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "a.txt"}, strings.NewReader("bytes")))
	page := must(e.art.SetPage(ctx, e.owner, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted, Title: "A"}))
	shown := func() (n int) {
		t.Helper()
		for _, err := range []error{
			second(e.svc.GetProject(ctx, e.owner, "alpha")),
			second(e.svc.GetObject(ctx, e.owner, "alpha", doc.ID, 0)),
			second(e.art.Get(ctx, e.owner, "alpha", x.ID, 1)),
			second(e.art.Page(ctx, e.owner, "alpha", x.ID)),
		} {
			if err == nil {
				n++
			}
		}
		if _, rc, err := e.art.OpenPage(ctx, Principal{}, page.Key); err == nil {
			rc.Close()
			n++
		}
		n += len(must(e.art.Pages(ctx, e.owner)))
		n += len(must(e.svc.Overview(ctx, e.owner, "", 0)).Nodes)
		return n
	}
	all := shown()
	if all != 8 {
		t.Fatalf("%d things shown before", all)
	}

	// An artifact alone, deleted by an agent: it can restore it but not empty the trash.
	noErr(t, e.art.Delete(ctx, e.a, "alpha", x.ID))
	if n := shown(); n != 3 {
		t.Fatalf("%d things shown without the artifact", n)
	}
	_, err := e.art.Update(ctx, e.owner, "alpha", x.ID, "", 1, ArtifactInput{Filename: "a.txt"}, strings.NewReader("v2"))
	wantErr(t, err, ErrNotFound)
	_, err = e.art.SetPage(ctx, e.owner, "alpha", x.ID, ArtifactPage{Visibility: PagePrivate})
	wantErr(t, err, ErrNotFound)
	items := must(e.svc.Trash(ctx, e.a))
	if len(items) != 1 || items[0].ID != x.ID || items[0].Kind != "artifact" || items[0].DeletedBy.ID != e.a.ID ||
		!items[0].ExpiresAt.Equal(items[0].DeletedAt.AddDate(0, 0, TrashDays)) {
		t.Fatalf("trash %+v", items)
	}
	wantErr(t, e.svc.Purge(ctx, e.a, x.ID), ErrForbidden)

	// With its project: it goes with it, and comes back on its own afterwards.
	noErr(t, e.svc.DeleteProject(ctx, e.a, "alpha"))
	if n := shown(); n != 0 {
		t.Fatalf("%d things shown of a deleted project", n)
	}
	if items := must(e.svc.Trash(ctx, e.owner)); len(items) != 1 || items[0].Kind != "project" || items[0].Slug != "alpha" {
		t.Fatalf("trash %+v", items)
	}
	wantErr(t, e.svc.Restore(ctx, e.a, x.ID), ErrConflict)
	_, err = e.svc.CreateProject(ctx, e.owner, "alpha", "Another")
	wantErr(t, err, ErrConflict)
	if !strings.Contains(err.Error(), "in the trash") {
		t.Fatalf("slug conflict does not name the trash: %v", err)
	}
	noErr(t, e.svc.Restore(ctx, e.a, e.p.ID))
	noErr(t, e.svc.Restore(ctx, e.a, x.ID))
	if n := shown(); n != all {
		t.Fatalf("%d of %d things shown after restoring", n, all)
	}
	wantErr(t, e.svc.Restore(ctx, e.a, x.ID), ErrNotFound)

	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessProjects))
	_, err = e.svc.Trash(ctx, e.a)
	wantErr(t, err, ErrNeedsFull)
	wantErr(t, e.svc.Restore(ctx, e.a, x.ID), ErrNeedsFull)
	_, err = e.svc.Log(ctx, e.a, "", 0, 10)
	wantErr(t, err, ErrNeedsFull)
	wantErr(t, e.svc.Revert(ctx, e.a, 1), ErrNeedsFull)
}

func second[T any](_ T, err error) error { return err }

func TestPurgeExpired(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	x := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "a.txt"}, strings.NewReader("bytes")))
	must(e.art.SetPage(ctx, e.owner, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted, Title: "Secret title"}))
	must(e.svc.CreateProject(ctx, e.owner, "later", "Later"))
	noErr(t, e.art.Delete(ctx, e.owner, "alpha", x.ID))
	deleted := must(e.svc.Trash(ctx, e.owner))[0].DeletedAt
	noErr(t, e.svc.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE projects SET trashed_at = ?, trashed_by = ? WHERE slug = 'later'`, formatTime(deleted.Add(time.Hour)), e.owner.ID)
		return err
	}))
	expiry := deleted.AddDate(0, 0, TrashDays)
	for _, at := range []struct {
		now  time.Time
		want int
	}{{expiry.Add(-time.Second), 0}, {expiry, 1}, {expiry, 0}, {expiry.Add(time.Hour), 1}} {
		if n := must(e.svc.PurgeExpired(ctx, at.now)); n != at.want {
			t.Fatalf("at %s: %d deleted, want %d", at.now, n, at.want)
		}
	}
	log := must(e.svc.Log(ctx, e.owner, "", 0, 10))
	if len(log) != 2 || log[0].Action != LogPurge || log[0].Author != nil || log[1].Title != "a.txt" || log[1].After != nil {
		t.Fatalf("only the deletions stay in the log: %+v", log)
	}
	must(e.svc.CreateProject(ctx, e.owner, "later", "Its slug is free again"))
}

func TestLogAndRevert(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessFull))
	x := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "a.txt"}, strings.NewReader("bytes")))
	newest := func() LogEntry {
		t.Helper()
		return must(e.svc.Log(ctx, e.owner, e.p.ID, 0, 1))[0]
	}

	old := must(e.svc.GetProject(ctx, e.owner, "alpha"))
	must(e.svc.UpdateProject(ctx, e.a, "alpha", "renamed", "Renamed"))
	must(e.svc.UpdateProject(ctx, e.a, "renamed", "renamed", "Renamed")) // changes nothing, so it is not logged
	rename := newest()
	if rename.Action != LogRename || rename.Author.ID != e.a.ID || rename.Before["slug"] != "alpha" || rename.After["name"] != "Renamed" || !rename.Revertible {
		t.Fatalf("rename %+v", rename)
	}
	noErr(t, e.svc.Revert(ctx, e.owner, rename.ID))
	if p := must(e.svc.GetProject(ctx, e.owner, "alpha")); p != old {
		t.Fatalf("reverted to %+v, want %+v", p, old)
	}
	wantErr(t, e.svc.Revert(ctx, e.owner, rename.ID), ErrConflict)

	// Reverting would overwrite the later change.
	must(e.art.SetPage(ctx, e.a, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted}))
	public := newest()
	must(e.art.SetPage(ctx, e.owner, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted, Title: "Mine"}))
	wantErr(t, e.svc.Revert(ctx, e.owner, public.ID), ErrConflict)
	noErr(t, e.svc.Revert(ctx, e.owner, newest().ID))
	noErr(t, e.svc.Revert(ctx, e.owner, public.ID))
	if p := must(e.art.Page(ctx, e.owner, "alpha", x.ID)); p.Visibility != PagePrivate || p.Title != "" {
		t.Fatalf("page %+v", p)
	}

	// Only the last of two deletions can be reverted, and a restoration cannot.
	noErr(t, e.art.Delete(ctx, e.a, "alpha", x.ID))
	first := newest()
	noErr(t, e.svc.Revert(ctx, e.a, first.ID))
	wantErr(t, e.svc.Revert(ctx, e.a, newest().ID), ErrInvalid)
	time.Sleep(time.Millisecond)
	noErr(t, e.art.Delete(ctx, e.a, "alpha", x.ID))
	wantErr(t, e.svc.Revert(ctx, e.a, first.ID), ErrConflict)
	noErr(t, e.svc.Revert(ctx, e.a, newest().ID))
	must(e.art.Get(ctx, e.owner, "alpha", x.ID, 0))
}

// Nothing in the trash is sent to an embeddings provider, even work already picked up.
func TestTrashLeavesSemanticWork(t *testing.T) {
	f := setup(t)
	p := f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	d := f.doc(t, "alpha", TypeDocument, "Doc")
	work, _ := pass(t, f.svc, tk, 10)
	if len(work) != 1 {
		t.Fatalf("pending %v", work)
	}
	noErr(t, f.svc.DeleteProject(f.ctx, f.owner, "alpha"))
	if again, _ := pass(t, f.svc, tk, 10); len(again) != 0 {
		t.Fatalf("pending in the trash %v", again)
	}
	if stale := must(f.svc.StaleSemanticWork(f.ctx, tk, work)); len(stale) != 1 {
		t.Fatalf("work picked up before the deletion is still sent: %v", stale)
	}
	_, err := f.svc.PrepareSemanticWork(f.ctx, tk, work[0])
	wantErr(t, err, ErrStaleSemanticWork)
	noErr(t, f.svc.Restore(f.ctx, f.owner, p.ID))
	if again, _ := pass(t, f.svc, tk, 10); len(again) != 1 || again[0].ObjectID != d.ID {
		t.Fatalf("pending after restoring %v", again)
	}
}
