package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/store"
)

// fakeVector derives a nonzero 4-dimensional vector from text, standing in for a provider.
func fakeVector(text string) []float32 {
	h := sha256.Sum256([]byte(text))
	return vec(float32(h[0])+1, float32(h[1]), float32(h[2]), float32(h[3]))
}

// pass runs a whole pending pass in pages of scan and returns the work in order.
func pass(t *testing.T, s *Service, tk SemanticTicket, scan int) ([]SemanticWork, int) {
	t.Helper()
	var all []SemanticWork
	var cur SemanticCursor
	for pages := 1; ; pages++ {
		work, next, done, err := s.PendingSemantic(context.Background(), tk, cur, scan)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, work...)
		if done {
			return all, pages
		}
		if next == cur {
			t.Fatal("cursor did not advance")
		}
		cur = next
	}
}

func workIDs(ws []SemanticWork) []string {
	ids := []string{}
	for _, w := range ws {
		ids = append(ids, w.ObjectID)
	}
	slices.Sort(ids)
	return ids
}

func sortedIDs(os ...Object) []string {
	ids := []string{}
	for _, o := range os {
		ids = append(ids, o.ID)
	}
	slices.Sort(ids)
	return ids
}

// index embeds and stores w the way a worker would.
func (f *fixture) index(t *testing.T, tk SemanticTicket, w SemanticWork) []Chunk {
	t.Helper()
	cs := must(f.svc.PrepareSemanticWork(f.ctx, tk, w))
	ps := make([]SemanticPassage, len(cs))
	for i, c := range cs {
		ps[i] = SemanticPassage{Text: c.Text, Vector: fakeVector(c.Text)}
	}
	if err := f.svc.StoreObjectPassages(f.ctx, tk, w.ObjectID, w.Revision, ps); err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestPendingSemanticPaging(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	f.project(t, "beta")
	tk := f.activate(t, profile("m1", 4))
	var shared []Object
	for i, typ := range []string{TypeDocument, TypeFinding, TypeDecision, TypeDocument, TypeFinding, TypeDocument, TypeDecision} {
		shared = append(shared, f.doc(t, "alpha", typ, "Doc "+string(rune('A'+i))))
	}
	f.doc(t, "alpha", TypeNote, "Private")
	gone := f.doc(t, "alpha", TypeDocument, "Gone")
	must(f.svc.UndoObject(f.ctx, f.owner, "alpha", gone.ID, "", 1))
	shared = append(shared, f.doc(t, "beta", TypeDocument, "Other project"))

	for _, scan := range []int{1, 3, 10, MaxSemanticScan} {
		work, pages := pass(t, f.svc, tk, scan)
		if !slices.Equal(workIDs(work), sortedIDs(shared...)) {
			t.Fatalf("scan %d: pending %v", scan, workIDs(work))
		}
		// The note and the removed document are scanned but not pending.
		if want := 10/scan + 1; pages != want {
			t.Fatalf("scan %d: %d pages, want %d", scan, pages, want)
		}
	}
	for _, scan := range []int{0, MaxSemanticScan + 1} {
		if _, _, _, err := f.svc.PendingSemantic(f.ctx, tk, SemanticCursor{}, scan); !errors.Is(err, ErrInvalid) {
			t.Fatalf("scan %d: %v", scan, err)
		}
	}
}

func TestPendingSemanticEditsUndoAndFailures(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	a := f.doc(t, "alpha", TypeDocument, "A")
	b := f.doc(t, "alpha", TypeDocument, "B")
	c := f.doc(t, "alpha", TypeDocument, "C")

	// The worker fails on b and moves on; b stays pending for the next pass.
	work, _ := pass(t, f.svc, tk, 1)
	for _, w := range work {
		if w.ObjectID != b.ID {
			f.index(t, tk, w)
		}
	}
	if work, _ = pass(t, f.svc, tk, 2); !slices.Equal(workIDs(work), []string{b.ID}) {
		t.Fatalf("after failure %v", workIDs(work))
	}
	f.index(t, tk, work[0])
	if work, _ = pass(t, f.svc, tk, 10); len(work) != 0 {
		t.Fatalf("pending after indexing %v", work)
	}

	// An edit makes the new revision pending; undoing it adds another revision.
	a2 := must(f.svc.UpdateObject(f.ctx, f.owner, "alpha", a.ID, "", 1, Draft{Title: "A", Body: "edited"}))
	if work, _ = pass(t, f.svc, tk, 10); len(work) != 1 || work[0] != (SemanticWork{a.ID, a2.Revision}) {
		t.Fatalf("after edit %v", work)
	}
	a3 := must(f.svc.UndoObject(f.ctx, f.owner, "alpha", a.ID, "", a2.Revision))
	if work, _ = pass(t, f.svc, tk, 10); len(work) != 1 || work[0] != (SemanticWork{a.ID, a3.Revision}) {
		t.Fatalf("after undo %v", work)
	}
	f.index(t, tk, work[0])

	// Removing c takes it out; undoing the removal makes it pending again.
	c2 := must(f.svc.UndoObject(f.ctx, f.owner, "alpha", c.ID, "", 1))
	if work, _ = pass(t, f.svc, tk, 10); len(work) != 0 {
		t.Fatalf("removed object pending %v", work)
	}
	if _, err := f.svc.PrepareSemanticWork(f.ctx, tk, SemanticWork{c.ID, c2.Revision}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("prepare removed: %v", err)
	}
	c3 := must(f.svc.UndoObject(f.ctx, f.owner, "alpha", c.ID, "", c2.Revision))
	if work, _ = pass(t, f.svc, tk, 10); len(work) != 1 || work[0] != (SemanticWork{c.ID, c3.Revision}) {
		t.Fatalf("after restore %v", work)
	}
}

func TestPrepareAndRevalidateSemanticWork(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	f.project(t, "beta")
	tk := f.activate(t, profile("m1", 4))
	body := "# Gauges\n\n" + para("needle", 120) + "\n\n" + para("dial", 120) + "\n\n# Valves\nBrass valve notes."
	d := must(f.svc.CreateObject(f.ctx, f.owner, "alpha", "", Draft{Type: TypeDocument, Title: "Meters", Body: body}))
	note := f.doc(t, "alpha", TypeNote, "Private")
	other := f.doc(t, "beta", TypeDocument, "Other")
	w := SemanticWork{d.ID, d.Revision}

	cs := f.index(t, tk, w)
	if len(cs) != 3 {
		t.Fatalf("%d chunks", len(cs))
	}
	// A hit's ordinal maps back to the snippet by chunking the same revision again.
	hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, fakeVector(cs[2].Text), 1))
	if len(hits) != 1 || hits[0].Revision != d.Revision {
		t.Fatalf("hits %+v", hits)
	}
	again := must(ObjectChunks(d.Type, d.Title, d.Body, d.Fields))
	if snip := again[hits[0].Ordinal].Content; !strings.Contains(snip, "Brass valve") {
		t.Fatalf("ordinal %d maps to %q", hits[0].Ordinal, snip)
	}

	// Editing one paragraph leaves only its passage to embed.
	d2 := must(f.svc.UpdateObject(f.ctx, f.owner, "alpha", d.ID, "", 1, Draft{Title: "Meters", Body: strings.Replace(body, "dial7 ", "knob ", 1)}))
	w2 := SemanticWork{d.ID, d2.Revision}
	cs2 := must(f.svc.PrepareSemanticWork(f.ctx, tk, w2))
	txts := make([]string, len(cs2))
	for i, c := range cs2 {
		txts[i] = c.Text
	}
	if missing := must(f.svc.UncachedPassages(f.ctx, tk, txts)); !slices.Equal(missing, []int{1}) {
		t.Fatalf("uncached %v", missing)
	}

	// Revalidation before a batch drops stale and ineligible items.
	batch := []SemanticWork{w2, w, {note.ID, note.Revision}, {other.ID, other.Revision}, {"missing", 1}}
	if stale := must(f.svc.StaleSemanticWork(f.ctx, tk, batch)); !slices.Equal(stale, []int{1, 2, 4}) {
		t.Fatalf("stale %v", stale)
	}
	if _, err := f.svc.PrepareSemanticWork(f.ctx, tk, w); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("prepare old revision: %v", err)
	}
	for _, x := range []SemanticWork{{note.ID, 1}, {"missing", 1}} {
		if _, err := f.svc.PrepareSemanticWork(f.ctx, tk, x); !errors.Is(err, ErrNotFound) {
			t.Fatalf("prepare %v: %v", x, err)
		}
	}
	if _, err := f.svc.StaleSemanticWork(f.ctx, tk, make([]SemanticWork, MaxSemanticScan+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized batch: %v", err)
	}

	// A profile switch or disable makes every call with the old ticket stale, and the new
	// profile starts with everything pending.
	tk2 := f.activate(t, profile("m2", 4))
	if _, _, _, err := f.svc.PendingSemantic(f.ctx, tk, SemanticCursor{}, 10); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("pending with old ticket: %v", err)
	}
	if _, err := f.svc.PrepareSemanticWork(f.ctx, tk, w2); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("prepare with old ticket: %v", err)
	}
	if _, err := f.svc.StaleSemanticWork(f.ctx, tk, []SemanticWork{w2}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("revalidate with old ticket: %v", err)
	}
	if work, _ := pass(t, f.svc, tk2, 10); !slices.Equal(workIDs(work), []string{d.ID, other.ID}) {
		t.Fatalf("new profile pending %v", work)
	}
	if err := f.svc.DisableSemantic(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StaleSemanticWork(f.ctx, tk2, []SemanticWork{w2}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("revalidate after disable: %v", err)
	}
}

func TestPendingSemanticAfterRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := must(store.Open(ctx, dir))
	f := &fixture{svc: New(db), ctx: ctx}
	f.owner = must(f.svc.Authenticate(ctx, must(f.svc.BootstrapOwner(ctx, false))))
	f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	a := f.doc(t, "alpha", TypeDocument, "A")
	b := f.doc(t, "alpha", TypeFinding, "B")
	f.index(t, tk, SemanticWork{a.ID, a.Revision})
	// The indexer stops mid-pass, holding b and a cursor that is lost.
	if _, _, _, err := f.svc.PendingSemantic(ctx, tk, SemanticCursor{}, 1); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = must(store.Open(ctx, dir))
	defer db.Close()
	s := New(db)
	tk2, ok, err := s.SemanticState(ctx)
	if err != nil || !ok || tk2 != tk {
		t.Fatalf("state after restart %+v %v %v", tk2, ok, err)
	}
	if work, _ := pass(t, s, tk2, 1); len(work) != 1 || work[0] != (SemanticWork{b.ID, b.Revision}) {
		t.Fatalf("pending after restart %v", work)
	}
}
