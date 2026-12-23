package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRanker is a deterministic SemanticRanker that counts its calls.
type fakeRanker struct {
	calls atomic.Int32
	fn    func(ctx context.Context, k int) ([]SemanticHit, error)
}

func (r *fakeRanker) Search(ctx context.Context, actor Principal, projectRef, query string, k int) ([]SemanticHit, error) {
	r.calls.Add(1)
	return r.fn(ctx, k)
}

func ranker(hits ...SemanticHit) *fakeRanker {
	return &fakeRanker{fn: func(context.Context, int) ([]SemanticHit, error) { return hits, nil }}
}

func failing(err error) *fakeRanker {
	return &fakeRanker{fn: func(context.Context, int) ([]SemanticHit, error) { return nil, err }}
}

func semHit(o Object, ordinal int) SemanticHit {
	return SemanticHit{ObjectID: o.ID, Revision: o.Revision, Ordinal: ordinal, Score: 0.9}
}

const sedimentBody = "Survey notes for the east basin.\n\n## Dredging\nSilt builds up near pier four after spring storms."

// hybridFixture has a project "hy" shared with client a: two gauge documents that
// FTS5 finds for "gauge" and one sediment document only a semantic ranker would find.
func hybridFixture(t *testing.T) (*fixture, map[string]Object) {
	f := setup(t)
	f.project(t, "hy")
	objs := map[string]Object{
		"tide":     must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeDocument, Title: "Tide gauge calibration", Body: "Calibrate the gauge monthly."})),
		"maint":    must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeDocument, Title: "Maintenance log", Body: "Replaced the gauge battery."})),
		"sediment": must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeDocument, Title: "Sediment survey", Body: sedimentBody})),
		"note":     must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeNote, Title: "Private gauge PIN", Body: "PIN 4471"})),
	}
	return f, objs
}

func ids(hits []SearchHit) []string {
	out := []string{}
	for _, h := range hits {
		out = append(out, h.ObjectID)
	}
	return out
}

func TestHybridSearchFusesSemanticOnlyAndOverlap(t *testing.T) {
	f, objs := hybridFixture(t)
	plain := must(f.svc.Search(f.ctx, f.a, "hy", "gauge", 0))
	if len(plain.Results) != 2 {
		t.Fatalf("FTS5 baseline = %v", ids(plain.Results))
	}
	first, second := plain.Results[0], plain.Results[1]
	// The ranker's second hit is FTS5's second: present in both lists, it ranks first.
	r := ranker(semHit(objs["sediment"], 1), SemanticHit{ObjectID: second.ObjectID, Revision: second.Revision})
	res := must(f.svc.HybridSearch(f.ctx, f.a, "hy", "gauge", 0, r))
	rest := []string{first.ObjectID, objs["sediment"].ID}
	slices.Sort(rest) // equal fused scores and best ranks: object ID decides
	if want := append([]string{second.ObjectID}, rest...); !slices.Equal(ids(res.Results), want) {
		t.Fatalf("fused = %v, want %v", ids(res.Results), want)
	}
	if !slices.Equal(res.SearchModes, []string{ModeFTS5, ModeSemantic}) {
		t.Fatalf("modes = %v", res.SearchModes)
	}
	for _, h := range res.Results {
		if h.ObjectID == second.ObjectID && h.Snippet != second.Snippet {
			t.Fatalf("overlapping hit lost its FTS5 snippet: %q", h.Snippet)
		}
		if h.ObjectID == objs["sediment"].ID {
			if h.Revision != objs["sediment"].Revision || h.Title != "Sediment survey" || h.Type != TypeDocument || h.Author.ID != f.owner.ID {
				t.Fatalf("semantic-only hit = %+v", h)
			}
			if !strings.Contains(h.Snippet, "Silt builds up") || strings.Contains(h.Snippet, "east basin") {
				t.Fatalf("snippet is not the matched passage: %q", h.Snippet)
			}
		}
	}
	// The final limit holds after fusion.
	res = must(f.svc.HybridSearch(f.ctx, f.a, "hy", "gauge", 1, r))
	if !slices.Equal(ids(res.Results), []string{second.ObjectID}) {
		t.Fatalf("limit 1 = %v", ids(res.Results))
	}
	// A semantic-only match is found even when FTS5 finds nothing.
	res = must(f.svc.HybridSearch(f.ctx, f.a, "hy", "storm silt", 0, ranker(semHit(objs["sediment"], 1))))
	if !slices.Equal(ids(res.Results), []string{objs["sediment"].ID}) || len(res.SearchModes) != 2 {
		t.Fatalf("semantic-only = %+v", res)
	}
}

func TestFuseIsDeterministic(t *testing.T) {
	fts := []SearchHit{{ObjectID: "c", Revision: 1}, {ObjectID: "a", Revision: 1}, {ObjectID: "c", Revision: 1}}
	sem := []rankedHit{{SearchHit: SearchHit{ObjectID: "b", Revision: 1}, Semantic: true},
		{SearchHit: SearchHit{ObjectID: "a", Revision: 2}, Semantic: true, Ordinal: 3}, // another revision: ignored
		{SearchHit: SearchHit{ObjectID: "c", Revision: 1}, Semantic: true, Ordinal: 2}}
	for range 20 {
		got := fuse(fts, sem)
		var order []string
		for _, h := range got {
			order = append(order, h.ObjectID)
		}
		if !slices.Equal(order, []string{"c", "b", "a"}) {
			t.Fatalf("order = %v", order)
		}
		if !got[0].Semantic || got[0].Ordinal != 2 || !got[0].fromFTS || got[2].Semantic {
			t.Fatalf("fused = %+v", got)
		}
	}
}

func TestHybridSearchDropsUntrustedHits(t *testing.T) {
	f, objs := hybridFixture(t)
	other := f.project(t, "other")
	foreign := must(f.svc.CreateObject(f.ctx, f.owner, other.Slug, "", Draft{Type: TypeDocument, Title: "Foreign gauge"}))
	removed := must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeDocument, Title: "Old basin plan"}))
	removed = must(f.svc.UndoObject(f.ctx, f.owner, "hy", removed.ID, "", 1))
	removed.Revision = 1 // the ranker still cites the live revision
	old := objs["sediment"]
	must(f.svc.UpdateObject(f.ctx, f.owner, "hy", old.ID, "", old.Revision, Draft{Title: old.Title, Body: "Rewritten."}))

	r := ranker(semHit(old, 1), semHit(objs["note"], 0), semHit(foreign, 0), semHit(removed, 0),
		SemanticHit{ObjectID: "missing", Revision: 1})
	for _, actor := range []Principal{f.owner, f.a} {
		res := must(f.svc.HybridSearch(f.ctx, actor, "hy", "basin", 0, r))
		if len(res.Results) != 0 || !slices.Equal(res.SearchModes, []string{ModeFTS5}) {
			t.Fatalf("%s got %+v", actor.Name, res)
		}
	}
	// The owner still finds the note by local text search, and only that way.
	res := must(f.svc.HybridSearch(f.ctx, f.owner, "hy", "PIN", 0, r))
	if !slices.Equal(ids(res.Results), []string{objs["note"].ID}) || len(res.SearchModes) != 1 {
		t.Fatalf("owner note search = %+v", res)
	}
	if got := must(f.svc.HybridSearch(f.ctx, f.a, "hy", "PIN", 0, ranker(semHit(objs["note"], 0)))); len(got.Results) != 0 {
		t.Fatalf("client sees the note: %+v", got)
	}
}

func TestHybridSearchFallsBackToFTS5(t *testing.T) {
	f, _ := hybridFixture(t)
	f.svc.rankTimeout = 30 * time.Millisecond
	plain := must(f.svc.Search(f.ctx, f.a, "hy", "gauge", 0))
	release := make(chan struct{})
	defer close(release)
	cases := map[string]*fakeRanker{
		"unavailable": failing(errors.New("semantic: search unavailable")),
		"quota":       failing(ErrConflict),
		"invalid":     failing(ErrInvalid),
		"timeout": {fn: func(ctx context.Context, _ int) ([]SemanticHit, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		"ignores context": {fn: func(context.Context, int) ([]SemanticHit, error) {
			<-release
			return nil, nil
		}},
		"empty": ranker(),
	}
	for name, r := range cases {
		start := time.Now()
		res, err := f.svc.HybridSearch(f.ctx, f.a, "hy", "gauge", 0, r)
		noErr(t, err)
		if time.Since(start) > time.Second {
			t.Fatalf("%s: fallback took %v", name, time.Since(start))
		}
		if !slices.Equal(ids(res.Results), ids(plain.Results)) || !slices.Equal(res.SearchModes, []string{ModeFTS5}) {
			t.Fatalf("%s: %+v, want %+v", name, res, plain)
		}
	}
}

func TestHybridSearchKeepsAccessErrorsAndCancellation(t *testing.T) {
	f, objs := hybridFixture(t)
	// A revocation while the provider works is noticed afterwards.
	r := &fakeRanker{fn: func(context.Context, int) ([]SemanticHit, error) {
		noErr(t, f.svc.RevokeClient(f.ctx, f.owner, f.a.ID))
		return []SemanticHit{semHit(objs["sediment"], 1)}, nil
	}}
	_, err := f.svc.HybridSearch(f.ctx, f.a, "hy", "gauge", 0, r)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.HybridContext(f.ctx, f.a, "hy", "gauge", 0, ranker())
	wantErr(t, err, ErrNotFound)

	// Access errors from the ranker itself are not masked.
	for _, e := range []error{ErrNotFound, ErrForbidden} {
		_, err = f.svc.HybridSearch(f.ctx, f.b, "hy", "gauge", 0, failing(e))
		wantErr(t, err, e)
		_, err = f.svc.HybridContext(f.ctx, f.b, "hy", "gauge", 0, failing(e))
		wantErr(t, err, e)
	}
	// Nor is the caller's cancellation, even though the ranker sees a child context.
	ctx, cancel := context.WithCancel(f.ctx)
	r = &fakeRanker{fn: func(c context.Context, _ int) ([]SemanticHit, error) {
		cancel()
		<-c.Done()
		return nil, c.Err()
	}}
	_, err = f.svc.HybridSearch(ctx, f.b, "hy", "gauge", 0, r)
	wantErr(t, err, context.Canceled)
}

func TestHybridValidatesBeforeCallingRanker(t *testing.T) {
	f, _ := hybridFixture(t)
	noErr(t, f.svc.RevokeClient(f.ctx, f.owner, f.b.ID))
	r := ranker()
	for _, c := range []struct {
		actor   Principal
		project string
		query   string
		limit   int
	}{
		{f.a, "hy", "", 0}, {f.a, "hy", "!!", 0}, {f.a, "hy", strings.Repeat("x", maxQueryBytes+1), 0},
		{f.a, "hy", "gauge", maxSearchLimit + 1}, {f.b, "hy", "gauge", 0}, {f.a, "missing", "gauge", 0},
	} {
		if _, err := f.svc.HybridSearch(f.ctx, c.actor, c.project, c.query, c.limit, r); err == nil {
			t.Fatalf("%+v accepted", c)
		}
	}
	for _, c := range []struct {
		actor        Principal
		project      string
		task         string
		budget       int
		wantAnyError bool
	}{
		{f.a, "hy", "", 0, false}, {f.a, "hy", "  ...  ", 0, false}, {f.a, "hy", "gauge", 5, true},
		{f.a, "hy", "gauge", MaxContextTokens + 1, true}, {f.b, "hy", "gauge", 0, true},
	} {
		if _, err := f.svc.HybridContext(f.ctx, c.actor, c.project, c.task, c.budget, r); (err != nil) != c.wantAnyError {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if n := r.calls.Load(); n != 0 {
		t.Fatalf("ranker called %d times", n)
	}
}

func hybridContext(t *testing.T, f *fixture, actor Principal, task string, budget int, r SemanticRanker) (ContextResult, []byte) {
	t.Helper()
	b, err := f.svc.HybridContext(f.ctx, actor, "hy", task, budget, r)
	noErr(t, err)
	var res ContextResult
	noErr(t, json.Unmarshal(b, &res))
	if n := CountTokens(string(b)); n != res.Tokens || n > max(budget, 1) && budget > 0 {
		t.Fatalf("payload has %d tokens, reports %d, budget %d", n, res.Tokens, budget)
	}
	return res, b
}

func TestHybridContext(t *testing.T) {
	f, objs := hybridFixture(t)
	handoff := must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeHandoff, Title: "Finish the basin survey",
		Fields: map[string]string{"next_action": "Book the dredger"}}))
	r := ranker(semHit(objs["note"], 0), semHit(objs["sediment"], 1), semHit(handoff, 0))

	res, b := hybridContext(t, f, f.owner, "riverbed deposits", 0, r)
	if !slices.Equal(res.SearchModes, []string{ModeFTS5, ModeSemantic}) || len(res.Handoffs) != 1 || res.Handoffs[0].ID != handoff.ID {
		t.Fatalf("context = %s", b)
	}
	if len(res.Documents) == 0 || res.Documents[0].ID != objs["sediment"].ID || !strings.HasPrefix(res.Documents[0].Text, "## Dredging\nSilt builds up") {
		t.Fatalf("semantic document not first with its passage: %s", b)
	}
	if strings.Contains(string(b), "PIN") || strings.Contains(string(b), objs["note"].ID) {
		t.Fatalf("note leaked into context: %s", b)
	}

	// Fallback is byte-for-byte the offline context.
	offline := must(f.svc.Context(f.ctx, f.owner, "hy", "riverbed deposits", 0))
	if got := must(f.svc.HybridContext(f.ctx, f.owner, "hy", "riverbed deposits", 0, failing(errors.New("quota")))); string(got) != string(offline) {
		t.Fatalf("fallback differs:\n%s\n%s", got, offline)
	}

	// Hard budgets hold, and the handoff keeps its priority whenever anything fits.
	for budget := 60; budget <= 600; budget += 29 {
		b, err := f.svc.HybridContext(f.ctx, f.owner, "hy", "riverbed deposits", budget, r)
		if err != nil {
			wantErr(t, err, ErrInvalid)
			continue
		}
		var res ContextResult
		noErr(t, json.Unmarshal(b, &res))
		if n := CountTokens(string(b)); n > budget || n != res.Tokens {
			t.Fatalf("budget %d: %d tokens, reports %d", budget, n, res.Tokens)
		}
		// Ranking never demotes the handoff: it is left out only when it does not fit. The
		// margin covers the longer search_modes, which can push it out at the very edge.
		if len(res.Handoffs) == 0 && len(res.Documents) > 0 {
			off, _ := f.svc.Context(f.ctx, f.owner, "hy", "riverbed deposits", budget-10)
			if strings.Contains(string(off), `"next_action"`) {
				t.Fatalf("budget %d: handoff dropped for documents: %s", budget, b)
			}
		}
		if !slices.Equal(res.SearchModes, []string{ModeFTS5, ModeSemantic}) {
			t.Fatalf("budget %d: modes %v", budget, res.SearchModes)
		}
		// Fallback matches the offline payload at every budget.
		off, offErr := f.svc.Context(f.ctx, f.owner, "hy", "riverbed deposits", budget)
		fb, fbErr := f.svc.HybridContext(f.ctx, f.owner, "hy", "riverbed deposits", budget, failing(errors.New("quota")))
		if string(off) != string(fb) || (offErr == nil) != (fbErr == nil) {
			t.Fatalf("budget %d: fallback differs:\n%s\n%s", budget, fb, off)
		}
	}

	// A semantic hit on a superseded revision does not supply the text of the new one.
	old := objs["sediment"]
	must(f.svc.UpdateObject(f.ctx, f.owner, "hy", old.ID, "", old.Revision, Draft{Title: old.Title, Body: "Basin cleared in May."}))
	res, b = hybridContext(t, f, f.owner, "riverbed deposits", 0, ranker(semHit(old, 1)))
	if !slices.Equal(res.SearchModes, []string{ModeFTS5}) || strings.Contains(string(b), "Silt builds up") {
		t.Fatalf("stale passage used: %s", b)
	}
}

// TestHybridReadsAfterRanker edits, retires and adds gauge documents while the ranker
// works. FTS5 must reflect the state after that call, whether the ranker fails or
// succeeds, and no snippet may come from a superseded or removed revision.
func TestHybridReadsAfterRanker(t *testing.T) {
	for _, succeed := range []bool{false, true} {
		f, objs := hybridFixture(t)
		var added Object
		r := &fakeRanker{fn: func(context.Context, int) ([]SemanticHit, error) {
			tide := objs["tide"]
			must(f.svc.UpdateObject(f.ctx, f.owner, "hy", tide.ID, "", tide.Revision, Draft{Title: tide.Title, Body: "Calibrate the gauge weekly."}))
			must(f.svc.UndoObject(f.ctx, f.owner, "hy", objs["maint"].ID, "", 1))
			added = must(f.svc.CreateObject(f.ctx, f.owner, "hy", "", Draft{Type: TypeDocument, Title: "Buoy gauge", Body: "Spare gauge on the buoy."}))
			if succeed {
				return []SemanticHit{semHit(objs["sediment"], 1)}, nil
			}
			return nil, errors.New("semantic: search unavailable")
		}}
		stale := func(b []byte) bool {
			s := string(b)
			return strings.Contains(s, "monthly") || strings.Contains(s, "battery") || strings.Contains(s, objs["maint"].ID)
		}

		res := must(f.svc.HybridSearch(f.ctx, f.a, "hy", "gauge", 0, r))
		plain := must(f.svc.Search(f.ctx, f.a, "hy", "gauge", 0))
		b, _ := json.Marshal(res)
		if stale(b) || !slices.Contains(ids(res.Results), added.ID) {
			t.Fatalf("succeed=%v: search after edits = %s", succeed, b)
		}
		for _, h := range res.Results {
			if h.ObjectID == objs["tide"].ID && (h.Revision != 2 || !strings.Contains(h.Snippet, "weekly")) {
				t.Fatalf("succeed=%v: edited hit = %+v", succeed, h)
			}
		}
		want := ids(plain.Results)
		if succeed {
			if !slices.Contains(ids(res.Results), objs["sediment"].ID) || len(res.SearchModes) != 2 {
				t.Fatalf("semantic hit missing: %s", b)
			}
			want = append(want, objs["sediment"].ID)
		} else if !slices.Equal(ids(res.Results), want) || len(res.SearchModes) != 1 {
			t.Fatalf("fallback = %s, want %v", b, want)
		}
		if got := ids(res.Results); len(got) != len(want) {
			t.Fatalf("succeed=%v: results %v, want %v", succeed, got, want)
		}

		// Context, on a new fixture: r captures f and objs, so it edits the new objects.
		f, objs = hybridFixture(t)
		cres, cb := hybridContext(t, f, f.owner, "gauge", 0, r)
		if stale(cb) {
			t.Fatalf("succeed=%v: stale context: %s", succeed, cb)
		}
		var docs []string
		for _, d := range cres.Documents {
			docs = append(docs, d.ID)
			if d.ID == objs["tide"].ID && (d.Revision != 2 || !strings.Contains(d.Text, "weekly")) {
				t.Fatalf("succeed=%v: edited document = %+v", succeed, d)
			}
		}
		if !slices.Contains(docs, added.ID) || !slices.Contains(docs, objs["tide"].ID) {
			t.Fatalf("succeed=%v: context documents %v miss edits: %s", succeed, docs, cb)
		}
		if !succeed {
			if off := must(f.svc.Context(f.ctx, f.owner, "hy", "gauge", 0)); string(off) != string(cb) {
				t.Fatalf("fallback differs from offline after edits:\n%s\n%s", cb, off)
			}
		} else if !slices.Equal(cres.SearchModes, []string{ModeFTS5, ModeSemantic}) {
			t.Fatalf("modes = %v", cres.SearchModes)
		}
	}
}
