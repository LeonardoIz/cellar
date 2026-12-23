package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Global memory works with zero projects and keeps every revision with its author.
func TestGlobalLifecycle(t *testing.T) {
	f := setup(t)
	if ps := must(f.svc.ListProjects(f.ctx, f.owner)); len(ps) != 0 {
		t.Fatalf("projects %v", ps)
	}
	e := must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalContext, Title: " Answer in Spanish ", Body: "Unless asked otherwise."}))
	if e.Revision != 1 || e.CurrentRevision != 1 || e.Title != "Answer in Spanish" || e.Kind != GlobalContext || e.Removed ||
		e.Author.ID != f.owner.ID || e.Author.Kind != KindOwner || e.CreatedAt.IsZero() {
		t.Fatalf("created %+v", e)
	}
	_, err := f.svc.UpdateGlobal(f.ctx, f.owner, e.ID, "", 2, GlobalDraft{Title: "Stale"})
	var stale *ConflictError
	if !errors.As(err, &stale) || stale.CurrentRevision != 1 {
		t.Fatalf("stale update: %v", err)
	}
	_, err = f.svc.UpdateGlobal(f.ctx, f.owner, e.ID, "", 1, GlobalDraft{Kind: GlobalDecision, Title: "Kind change"})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.UpdateGlobal(f.ctx, f.owner, e.ID, "", 0, GlobalDraft{Title: "No revision"})
	wantErr(t, err, ErrInvalid)
	e2 := must(f.svc.UpdateGlobal(f.ctx, f.owner, e.ID, "", 1, GlobalDraft{Title: "Answer in Spanish", Body: "Always."}))

	removed := must(f.svc.RemoveGlobal(f.ctx, f.owner, e.ID, "", 2))
	if !removed.Removed || removed.Revision != 3 || removed.Body != "Always." {
		t.Fatalf("removed %+v", removed)
	}
	_, err = f.svc.RemoveGlobal(f.ctx, f.owner, e.ID, "", 3)
	wantErr(t, err, ErrConflict)
	_, err = f.svc.UpdateGlobal(f.ctx, f.owner, e.ID, "", 3, GlobalDraft{Title: "While removed"})
	wantErr(t, err, ErrConflict)
	if l := must(f.svc.ListGlobal(f.ctx, f.owner, "", false, "", 0)); len(l) != 0 {
		t.Fatalf("listing shows a removed entry: %+v", l)
	}
	if l := must(f.svc.ListGlobal(f.ctx, f.owner, "", true, "", 0)); len(l) != 1 || !l[0].Removed {
		t.Fatalf("include_removed listing %+v", l)
	}
	restored := must(f.svc.RestoreGlobal(f.ctx, f.owner, e.ID, "", 3))
	if restored.Removed || restored.Revision != 4 || restored.Body != "Always." {
		t.Fatalf("restored %+v", restored)
	}
	_, err = f.svc.RestoreGlobal(f.ctx, f.owner, e.ID, "", 4)
	wantErr(t, err, ErrConflict)

	if old := must(f.svc.GetGlobal(f.ctx, f.owner, e.ID, 1)); old.Body != "Unless asked otherwise." || old.CurrentRevision != 4 {
		t.Fatalf("revision 1 %+v", old)
	}
	_, err = f.svc.GetGlobal(f.ctx, f.owner, e.ID, 9)
	wantErr(t, err, ErrNotFound)
	var actions []string
	for _, c := range must(f.svc.GlobalRevisions(f.ctx, f.owner, e.ID)) {
		actions = append(actions, c.Action)
	}
	if strings.Join(actions, ",") != "create,update,remove,restore" || e2.Revision != 2 {
		t.Fatalf("actions %v", actions)
	}
	_, err = f.svc.GlobalRevisions(f.ctx, f.owner, "missing")
	wantErr(t, err, ErrNotFound)
}

func TestGlobalIdempotencyAndValidation(t *testing.T) {
	f := setup(t)
	d := GlobalDraft{Kind: GlobalFinding, Title: "SQLite FTS5 handles diacritics"}
	first := must(f.svc.CreateGlobal(f.ctx, f.owner, "g-1", d))
	again := must(f.svc.CreateGlobal(f.ctx, f.owner, "g-1", d))
	if again.ID != first.ID || again.Revision != 1 {
		t.Fatalf("replay %+v, want %+v", again, first)
	}
	_, err := f.svc.CreateGlobal(f.ctx, f.owner, "g-1", GlobalDraft{Kind: GlobalFinding, Title: "Other"})
	wantErr(t, err, ErrConflict)
	upd := must(f.svc.UpdateGlobal(f.ctx, f.owner, first.ID, "g-2", 1, GlobalDraft{Title: "Edited"}))
	if replay := must(f.svc.UpdateGlobal(f.ctx, f.owner, first.ID, "g-2", 1, GlobalDraft{Title: "Edited"})); replay.Revision != upd.Revision {
		t.Fatalf("update replay %+v", replay)
	}
	if l := must(f.svc.ListGlobal(f.ctx, f.owner, "", false, "", 0)); len(l) != 1 || l[0].Revision != 2 {
		t.Fatalf("after replays %+v", l)
	}
	// A project object idempotency key does not collide with a global one.
	f.project(t, "alpha")
	if _, err := f.svc.CreateObject(f.ctx, f.owner, "alpha", "g-1", Draft{Type: TypeFinding, Title: "Project"}); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []GlobalDraft{
		{Kind: "note", Title: "x"}, {Kind: "", Title: "x"}, {Kind: GlobalContext, Title: " "},
		{Kind: GlobalContext, Title: strings.Repeat("a", 201)}, {Kind: GlobalContext, Title: "x", Body: strings.Repeat("a", maxObjectBody+1)},
		{Kind: GlobalContext, Title: "x", Body: "\xff"},
	} {
		_, err := f.svc.CreateGlobal(f.ctx, f.owner, "", bad)
		wantErr(t, err, ErrInvalid)
	}
	_, err = f.svc.CreateGlobal(f.ctx, f.owner, "bad key", d)
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.ListGlobal(f.ctx, f.owner, "memo", false, "", 0)
	wantErr(t, err, ErrInvalid)
}

// A client whose access leaves out global memory reads none of it, a read-only one never
// writes, and only the owner sees removed entries and history.
func TestGlobalPrivilegeIsolation(t *testing.T) {
	f := setup(t)
	live := must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalDecision, Title: "Use Gemini embeddings", Body: "Owner preference"}))
	gone := must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalFinding, Title: "Withdrawn"}))
	must(f.svc.RemoveGlobal(f.ctx, f.owner, gone.ID, "", 1))

	denied := func(who Principal) {
		t.Helper()
		_, err := f.svc.ListGlobal(f.ctx, who, "", false, "", 0)
		wantErr(t, err, ErrNoGlobalAccess)
		_, err = f.svc.GetGlobal(f.ctx, who, live.ID, 0)
		wantErr(t, err, ErrNoGlobalAccess)
	}
	denied(f.a)
	denied(f.b)

	noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.b.ID, AccessRead))
	if l := must(f.svc.ListGlobal(f.ctx, f.b, "", true, "", 0)); len(l) != 1 || l[0].EntryID != live.ID {
		t.Fatalf("client listing (include_removed ignored) %+v", l)
	}
	if e := must(f.svc.GetGlobal(f.ctx, f.b, live.ID, 0)); e.Body != "Owner preference" {
		t.Fatalf("client read %+v", e)
	}
	for _, rev := range []int{0, 1, 2} {
		_, err := f.svc.GetGlobal(f.ctx, f.b, gone.ID, rev)
		wantErr(t, err, ErrNotFound)
	}
	// A client can request a specific revision of an active entry. Only the owner can list its history.
	must(f.svc.UpdateGlobal(f.ctx, f.owner, live.ID, "", 1, GlobalDraft{Kind: GlobalDecision, Title: live.Title, Body: "Revised"}))
	if old := must(f.svc.GetGlobal(f.ctx, f.b, live.ID, 1)); old.Body != live.Body || old.CurrentRevision != 2 {
		t.Fatalf("client read of earlier revision %+v", old)
	}
	// Clients never write, remove, restore, or list history.
	_, err := f.svc.CreateGlobal(f.ctx, f.b, "", GlobalDraft{Kind: GlobalContext, Title: "x"})
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.UpdateGlobal(f.ctx, f.b, live.ID, "", 1, GlobalDraft{Title: "x"})
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.RemoveGlobal(f.ctx, f.b, live.ID, "", 1)
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.RestoreGlobal(f.ctx, f.b, gone.ID, "", 2)
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.GlobalRevisions(f.ctx, f.b, live.ID)
	wantErr(t, err, ErrForbidden)

	// Revoking a client ends its global reads.
	noErr(t, f.svc.RevokeClient(f.ctx, f.owner, f.b.ID))
	_, err = f.svc.ListGlobal(f.ctx, f.b, "", false, "", 0)
	wantErr(t, err, ErrForbidden)
}

// Global entries never enter project listings, history, search or context.
func TestGlobalStaysOutOfProjects(t *testing.T) {
	f := setup(t)
	p := f.project(t, "alpha")
	must(f.svc.CreateObject(f.ctx, f.owner, p.ID, "", Draft{Type: TypeDocument, Title: "Local", Body: "harbor"}))
	g := must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalContext, Title: "Zephyr instructions", Body: "zephyr harbor"}))
	for _, c := range must(f.svc.History(f.ctx, f.owner, p.ID, "", 0)) {
		if c.ObjectID == g.ID {
			t.Fatal("global entry in project history")
		}
	}
	if objs := must(f.svc.ListObjects(f.ctx, f.owner, p.ID, "", true)); len(objs) != 1 {
		t.Fatalf("objects %+v", objs)
	}
	if res := must(f.svc.Search(f.ctx, f.owner, p.ID, "zephyr", 10)); len(res.Results) != 0 {
		t.Fatalf("search found global memory: %+v", res.Results)
	}
	if ctx := string(must(f.svc.Context(f.ctx, f.owner, p.ID, "zephyr", 2000))); strings.Contains(ctx, "Zephyr") {
		t.Fatalf("context includes global memory: %s", ctx)
	}
	_, err := f.svc.GetObject(f.ctx, f.owner, p.ID, g.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.GetGlobal(f.ctx, f.owner, "missing", 0)
	wantErr(t, err, ErrNotFound)
}

func TestGlobalListPagesAndEvents(t *testing.T) {
	f := setup(t)
	var ids []string
	for i := range 5 {
		kind := GlobalContext
		if i%2 == 1 {
			kind = GlobalDecision
		}
		ids = append(ids, must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: kind, Title: "Entry"})).ID)
	}
	slices.Sort(ids) // pages follow entry IDs, which order by creation only across milliseconds
	page := must(f.svc.ListGlobal(f.ctx, f.owner, "", false, "", 2))
	next := must(f.svc.ListGlobal(f.ctx, f.owner, "", false, page[1].EntryID, 10))
	if len(page) != 2 || len(next) != 3 || page[0].EntryID != ids[0] || next[0].EntryID != ids[2] {
		t.Fatalf("pages %+v %+v", page, next)
	}
	if d := must(f.svc.ListGlobal(f.ctx, f.owner, GlobalDecision, false, "", 0)); len(d) != 2 {
		t.Fatalf("decisions %+v", d)
	}
	var events []Event
	f.svc.OnCommit(func(e Event) { events = append(events, e) })
	must(f.svc.CreateGlobal(f.ctx, f.owner, "k", GlobalDraft{Kind: GlobalContext, Title: "Evented"}))
	must(f.svc.CreateGlobal(f.ctx, f.owner, "k", GlobalDraft{Kind: GlobalContext, Title: "Evented"}))
	noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, AccessRead))
	if len(events) != 2 || events[0].Kind != "global" || events[0].ObjectID == "" || events[1].Kind != "clients" {
		t.Fatalf("events %+v", events)
	}
}

// Writing needs full access, checked again inside the transaction, and leaves the history,
// removal and restoring to the owner.
func TestGlobalWriteAccess(t *testing.T) {
	f := setup(t)
	draft := GlobalDraft{Kind: GlobalContext, Title: "Answer in Spanish"}
	seed := must(f.svc.CreateGlobal(f.ctx, f.owner, "", draft))
	grant := func(write bool) {
		t.Helper()
		access := AccessRead
		if write {
			access = AccessFull
		}
		noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, access))
	}
	_, err := f.svc.CreateGlobal(f.ctx, f.a, "", draft)
	wantErr(t, err, ErrNoGlobalAccess)
	grant(false)
	_, err = f.svc.CreateGlobal(f.ctx, f.a, "", draft)
	wantErr(t, err, ErrReadOnly)
	_, err = f.svc.UpdateGlobal(f.ctx, f.a, seed.ID, "", 1, draft)
	wantErr(t, err, ErrReadOnly)

	grant(true)
	e := must(f.svc.UpdateGlobal(f.ctx, f.a, seed.ID, "", 1, GlobalDraft{Title: "Answer in English"}))
	if e.Revision != 2 || e.Author.ID != f.a.ID {
		t.Fatalf("client revision %+v", e)
	}
	if n := must(f.svc.CreateGlobal(f.ctx, f.a, "k", draft)); n.Author.ID != f.a.ID {
		t.Fatalf("client entry %+v", n)
	}
	if r := must(f.svc.RemoveGlobal(f.ctx, f.a, seed.ID, "", 2)); !r.Removed || r.Author.ID != f.a.ID {
		t.Fatalf("client removal %+v", r)
	}
	_, err = f.svc.UpdateGlobal(f.ctx, f.a, seed.ID, "", 3, draft)
	wantErr(t, err, ErrConflict)
	if l := must(f.svc.ListGlobal(f.ctx, f.a, "", true, "", 0)); len(l) != 2 || !l[0].Removed {
		t.Fatalf("listing with removed entries %+v", l)
	}
	must(f.svc.RestoreGlobal(f.ctx, f.a, seed.ID, "", 3))
	if l := must(f.svc.GlobalRevisions(f.ctx, f.a, seed.ID)); len(l) != 4 || l[3].Action != "restore" {
		t.Fatalf("revisions %+v", l)
	}
	must(f.svc.RemoveGlobal(f.ctx, f.a, seed.ID, "", 4))

	grant(false) // narrowing applies at once, also to a retry of an earlier write
	_, err = f.svc.RestoreGlobal(f.ctx, f.a, seed.ID, "", 5)
	wantErr(t, err, ErrReadOnly)
	_, err = f.svc.GetGlobal(f.ctx, f.a, seed.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.CreateGlobal(f.ctx, f.a, "k", draft)
	wantErr(t, err, ErrReadOnly)
	noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, AccessProjects))
	_, err = f.svc.CreateGlobal(f.ctx, f.a, "", draft)
	wantErr(t, err, ErrNoGlobalAccess)
}

// Full access is the owner's control over projects, artifacts and undo, and nothing else.
func TestFullAccessManages(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	doc := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeDocument, Title: "Survey", Body: "one"}))
	note := must(e.svc.CreateObject(ctx, e.owner, "alpha", "", Draft{Type: TypeNote, Title: "Private"}))
	x := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "a.txt"}, strings.NewReader("bytes")))
	manage := func(want error) {
		t.Helper()
		_, err := e.svc.CreateProject(ctx, e.a, "made", "Made")
		wantErr(t, err, want)
		_, err = e.svc.UpdateProject(ctx, e.a, "alpha", "alpha", "Renamed")
		wantErr(t, err, want)
		_, err = e.svc.UndoObject(ctx, e.a, "alpha", doc.ID, "", 1)
		wantErr(t, err, want)
		wantErr(t, e.art.Delete(ctx, e.a, "alpha", x.ID), want)
		wantErr(t, e.svc.DeleteProject(ctx, e.a, "alpha"), want)
	}
	for _, access := range []string{AccessRead, AccessProjects} {
		noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, access))
		manage(ErrNeedsFull)
	}
	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessFull))
	_, err := e.svc.UndoObject(ctx, e.a, "alpha", note.ID, "", 1)
	wantErr(t, err, ErrNotFound)
	_, _, err = e.svc.CreateClient(ctx, e.a, "Another", AccessFull)
	wantErr(t, err, ErrForbidden)
	wantErr(t, e.svc.SetClientAccess(ctx, e.a, e.b.ID, AccessFull), ErrForbidden)
	wantErr(t, e.svc.RevokeClient(ctx, e.a, e.b.ID), ErrForbidden)
	manage(nil)
	_, err = e.svc.GetProject(ctx, e.owner, "alpha")
	wantErr(t, err, ErrNotFound)

	noErr(t, e.svc.RevokeClient(ctx, e.owner, e.a.ID))
	wantErr(t, e.svc.DeleteProject(ctx, e.a, "made"), ErrForbidden)
	must(e.svc.GetProject(ctx, e.owner, "made"))
}

func TestUpdateProject(t *testing.T) {
	f := setup(t)
	p := must(f.svc.CreateProject(f.ctx, f.owner, "mascot", "Mascot"))
	must(f.svc.CreateProject(f.ctx, f.owner, "taken", "Taken"))
	_, err := f.svc.UpdateProject(f.ctx, f.a, "mascot", "x", "X")
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.UpdateProject(f.ctx, f.owner, "mascot", "taken", "X")
	wantErr(t, err, ErrConflict)
	_, err = f.svc.UpdateProject(f.ctx, f.owner, "mascot", "Not a slug", "X")
	wantErr(t, err, ErrInvalid)
	if got := must(f.svc.UpdateProject(f.ctx, f.owner, "mascot", "scratch", " Scratch ")); got.ID != p.ID || got.Slug != "scratch" || got.Name != "Scratch" {
		t.Fatalf("renamed %+v", got)
	}
	if got := must(f.svc.GetProject(f.ctx, f.owner, "scratch")); got.ID != p.ID {
		t.Fatalf("by the new slug %+v", got)
	}
	_, err = f.svc.GetProject(f.ctx, f.owner, "mascot")
	wantErr(t, err, ErrNotFound)
}

func TestDeleteProject(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	must(e.svc.CreateProject(ctx, e.owner, "gone", "Gone"))
	fill := func(slug string) Artifact {
		d := must(e.svc.CreateObject(ctx, e.owner, slug, slug+"-doc", Draft{Type: TypeDocument, Title: "Survey", Body: "sonar readings"}))
		must(e.svc.CreateObject(ctx, e.owner, slug, "", Draft{Type: TypeFinding, Title: "Drift", References: []RefInput{{ObjectID: d.ID, Revision: 1}}}))
		must(e.svc.UpdateObject(ctx, e.owner, slug, d.ID, "", 1, Draft{Title: "Survey", Body: "sonar again"}))
		x := must(e.art.Create(ctx, e.owner, slug, slug+"-art", ArtifactInput{Filename: "a.txt"}, strings.NewReader("same bytes")))
		return must(e.art.Update(ctx, e.owner, slug, x.ID, "", 1, ArtifactInput{Filename: "a.txt"}, strings.NewReader(slug)))
	}
	kept := fill("alpha")
	tables := []string{"objects", "revisions", "refs", "idempotency", "search_docs", "search_fts", "artifacts", "artifact_revisions", "artifact_pages", "artifact_idempotency", "projects"}
	count := func(table string) (n int) {
		t.Helper()
		if err := e.svc.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := map[string]int{}
	for _, table := range tables {
		before[table] = count(table)
	}
	x := fill("gone")
	key := must(e.art.Page(ctx, e.owner, "gone", x.ID)).Key

	wantErr(t, e.svc.DeleteProject(ctx, e.a, "gone"), ErrForbidden)
	if err := e.svc.DeleteProject(ctx, e.owner, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.art.OpenPage(ctx, e.owner, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("its page still opens in the trash: %v", err)
	}
	noErr(t, e.svc.Purge(ctx, e.owner, x.ProjectID))
	before["projects"]-- // it existed, empty, before it was filled
	for _, table := range tables {
		if n := count(table); n != before[table] {
			t.Errorf("%s: %d rows, want %d", table, n, before[table])
		}
	}
	wantErr(t, e.svc.DeleteProject(ctx, e.owner, "gone"), ErrNotFound)
	if _, _, err := e.art.OpenPage(ctx, e.owner, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("its page still opens: %v", err)
	}
	_, rc, err := e.art.Open(ctx, e.owner, "alpha", kept.ID, 1)
	if err != nil {
		t.Fatalf("the other project's artifact: %v", err)
	}
	rc.Close()
	must(e.svc.CreateProject(ctx, e.owner, "gone", "Again")) // the slug is free
}
