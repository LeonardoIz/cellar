package core

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/embeddings"
	"github.com/LeonardoIz/cellar/internal/store"
)

func profile(model string, dims int) SemanticProfile {
	return SemanticProfile{Profile: embeddings.Profile{Provider: "openai-compatible", Endpoint: "http://embedder:8080/v1",
		Model: model, Dimensions: dims, Preprocessing: "openai-v1"}, Chunking: "chunk-v1"}
}

func vec(fs ...float32) []float32 { return fs }

func (f *fixture) doc(t *testing.T, project, typ, title string) Object {
	t.Helper()
	return must(f.svc.CreateObject(f.ctx, f.owner, project, "", Draft{Type: typ, Title: title, Body: "body of " + title}))
}

func (f *fixture) activate(t *testing.T, p SemanticProfile) SemanticTicket {
	t.Helper()
	return must(f.svc.ActivateSemantic(f.ctx, f.owner, p))
}

func (f *fixture) store(t *testing.T, tk SemanticTicket, o Object, ps ...SemanticPassage) {
	t.Helper()
	if err := f.svc.StoreObjectPassages(f.ctx, tk, o.ID, o.Revision, ps); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.svc.db.Read.QueryRowContext(f.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func hitObjects(hits []SemanticHit) []string {
	ids := []string{}
	for _, h := range hits {
		ids = append(ids, h.ObjectID)
	}
	return ids
}

func equalIDs(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSemanticDisabledByDefault(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	d := f.doc(t, "alpha", TypeDocument, "Gauge")
	if _, ok, err := f.svc.SemanticState(f.ctx); ok || err != nil {
		t.Fatalf("state ok=%v err=%v", ok, err)
	}
	prof := profile("m1", 4)
	if _, err := f.svc.SemanticSearch(f.ctx, f.owner, "alpha", prof, vec(1, 0, 0, 0), 5); !errors.Is(err, ErrSemanticInactive) {
		t.Fatalf("search while disabled: %v", err)
	}
	fake := SemanticTicket{Generation: 0, Profile: prof}
	err := f.svc.StoreObjectPassages(f.ctx, fake, d.ID, d.Revision, []SemanticPassage{{Text: "a", Vector: vec(1, 0, 0, 0)}})
	if !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("store while disabled: %v", err)
	}
	if f.count(t, "semantic_vectors") != 0 {
		t.Fatal("vectors stored while disabled")
	}
	if err := f.svc.DisableSemantic(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if f.count(t, "semantic_settings") != 0 {
		t.Fatal("disabling again changed settings")
	}
}

func TestSemanticRankingDedupAndCache(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	d1 := f.doc(t, "alpha", TypeDocument, "One")
	d2 := f.doc(t, "alpha", TypeFinding, "Two")
	d3 := f.doc(t, "alpha", TypeDecision, "Three")

	f.store(t, tk, d1, SemanticPassage{"alpha", vec(1, 0, 0, 0)}, SemanticPassage{"beta", vec(0, 1, 0, 0)})
	if got := must(f.svc.UncachedPassages(f.ctx, tk, []string{"beta", "gamma", "alpha"})); !equalInts(got, 1) {
		t.Fatalf("uncached %v", got)
	}
	// d2 reuses the cached "alpha" vector; d3 repeats one text, sharing one vector row.
	f.store(t, tk, d2, SemanticPassage{Text: "alpha"})
	f.store(t, tk, d3, SemanticPassage{"gamma", vec(1, 1, 0, 0)}, SemanticPassage{Text: "gamma"})
	if n := f.count(t, "semantic_vectors"); n != 3 {
		t.Fatalf("%d vectors, want 3 cached by text", n)
	}
	if n := f.count(t, "semantic_passages"); n != 5 {
		t.Fatalf("%d passages, want 5", n)
	}

	hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, vec(2, 0, 0, 0), 10))
	first, second := d1.ID, d2.ID
	if second < first {
		first, second = second, first
	}
	if !equalIDs(hitObjects(hits), first, second, d3.ID) {
		t.Fatalf("ranking %+v", hits)
	}
	if math.Abs(hits[0].Score-1) > 1e-9 || math.Abs(hits[2].Score-1/math.Sqrt2) > 1e-6 || hits[2].Ordinal != 0 {
		t.Fatalf("scores %+v", hits)
	}
	// d1's best passage is "beta" for this query and appears once.
	hits = must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, vec(0, 1, 0, 0), 1))
	if len(hits) != 1 || hits[0].ObjectID != d1.ID || hits[0].Ordinal != 1 {
		t.Fatalf("top-1 %+v", hits)
	}

	for _, k := range []int{0, MaxSemanticResults + 1} {
		if _, err := f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, vec(1, 0, 0, 0), k); !errors.Is(err, ErrInvalid) {
			t.Errorf("k=%d: %v", k, err)
		}
	}
	bad := [][]float32{vec(1, 0, 0), vec(0, 0, 0, 0), vec(float32(math.NaN()), 0, 0, 1), vec(float32(math.Inf(1)), 0, 0, 0)}
	for _, v := range bad {
		if _, err := f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, v, 3); !errors.Is(err, ErrInvalid) {
			t.Errorf("query %v: %v", v, err)
		}
		if err := f.svc.StoreObjectPassages(f.ctx, tk, d1.ID, d1.Revision, []SemanticPassage{{"x", v}}); !errors.Is(err, ErrInvalid) {
			t.Errorf("store %v: %v", v, err)
		}
	}
	if err := f.svc.StoreObjectPassages(f.ctx, tk, d1.ID, d1.Revision, []SemanticPassage{{Text: "never embedded"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("uncached nil vector: %v", err)
	}
	if err := f.svc.StoreObjectPassages(f.ctx, tk, d1.ID, d1.Revision, []SemanticPassage{{" ", vec(1, 0, 0, 0)}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("blank text: %v", err)
	}

	// Replacing d1's passages drops "beta", which nothing else maps, and keeps "alpha".
	f.store(t, tk, d1, SemanticPassage{Text: "gamma"})
	if n := f.count(t, "semantic_vectors"); n != 2 {
		t.Fatalf("%d vectors after replace, want 2", n)
	}
	if got := must(f.svc.UncachedPassages(f.ctx, tk, []string{"alpha", "beta"})); !equalInts(got, 1) {
		t.Fatalf("uncached after replace %v", got)
	}

	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, err := f.svc.SemanticSearch(ctx, f.owner, "alpha", tk.Profile, vec(1, 0, 0, 0), 3); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled search: %v", err)
	}
}

func equalInts(a []int, b ...int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSemanticIsolationAndAccess(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	f.project(t, "beta")
	prof := profile("m1", 4)
	ta := f.activate(t, prof)
	da := f.doc(t, "alpha", TypeDocument, "A")
	db := f.doc(t, "beta", TypeDocument, "B")
	note := f.doc(t, "alpha", TypeNote, "Private")
	f.store(t, ta, da, SemanticPassage{"shared text", vec(1, 0, 0, 0)})
	f.store(t, ta, db, SemanticPassage{"shared text", vec(1, 0, 0, 0)})

	if err := f.svc.StoreObjectPassages(f.ctx, ta, note.ID, note.Revision, []SemanticPassage{{"secret", vec(1, 0, 0, 0)}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("note stored: %v", err)
	}
	// The same text in two projects is embedded once; each search still stays in its project.
	if n := f.count(t, "semantic_vectors"); n != 1 {
		t.Fatalf("%d vectors, want one", n)
	}
	if hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", prof, vec(1, 0, 0, 0), 5)); !equalIDs(hitObjects(hits), da.ID) {
		t.Fatalf("alpha hits %+v", hits)
	}

	if hits := must(f.svc.SemanticSearch(f.ctx, f.a, "alpha", prof, vec(1, 0, 0, 0), 5)); !equalIDs(hitObjects(hits), da.ID) {
		t.Fatalf("client hits %+v", hits)
	}
	if hits := must(f.svc.SemanticSearch(f.ctx, f.a, "beta", prof, vec(1, 0, 0, 0), 5)); !equalIDs(hitObjects(hits), db.ID) {
		t.Fatalf("beta hits %+v", hits)
	}
	if _, err := f.svc.ActivateSemantic(f.ctx, f.a, profile("m2", 4)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client activation: %v", err)
	}
	if err := f.svc.DisableSemantic(f.ctx, f.a); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client disable: %v", err)
	}
	if err := f.svc.RevokeClient(f.ctx, f.owner, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SemanticSearch(f.ctx, f.a, "alpha", prof, vec(1, 0, 0, 0), 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked client: %v", err)
	}
}

func TestSemanticStaleRevisionsAndRemoval(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	d := f.doc(t, "alpha", TypeDocument, "Gauge")
	f.store(t, tk, d, SemanticPassage{"r1", vec(1, 0, 0, 0)})
	search := func() []string {
		return hitObjects(must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, vec(1, 0, 0, 0), 5)))
	}
	if !equalIDs(search(), d.ID) {
		t.Fatal("indexed object missing")
	}

	r2 := must(f.svc.UpdateObject(f.ctx, f.owner, "alpha", d.ID, "", 1, Draft{Title: "Gauge", Body: "changed"}))
	if !equalIDs(search()) {
		t.Fatal("stale revision returned")
	}
	if err := f.svc.StoreObjectPassages(f.ctx, tk, d.ID, 1, []SemanticPassage{{"r1", nil}}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("stale revision stored: %v", err)
	}
	f.store(t, tk, r2, SemanticPassage{"r2", vec(1, 0, 0, 0)})
	if !equalIDs(search(), d.ID) {
		t.Fatal("current revision missing")
	}

	gone := f.doc(t, "alpha", TypeFinding, "Gone")
	f.store(t, tk, gone, SemanticPassage{Text: "r2"})
	if len(search()) != 2 {
		t.Fatal("second object missing")
	}
	removed := must(f.svc.UndoObject(f.ctx, f.owner, "alpha", gone.ID, "", 1))
	if !removed.Removed {
		t.Fatalf("object not removed: %+v", removed)
	}
	if !equalIDs(search(), d.ID) {
		t.Fatal("removed object returned")
	}
	if err := f.svc.StoreObjectPassages(f.ctx, tk, gone.ID, removed.Revision, []SemanticPassage{{"r2", nil}}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("removed object stored: %v", err)
	}
}

func TestSemanticProfileSwitches(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	a := profile("m1", 4)
	d := f.doc(t, "alpha", TypeDocument, "Gauge")

	t1 := f.activate(t, a)
	if again := f.activate(t, a); again != t1 || t1.Generation != 1 {
		t.Fatalf("reactivation changed the ticket: %+v %+v", t1, again)
	}
	f.store(t, t1, d, SemanticPassage{"text", vec(1, 0, 0, 0)})

	changes := []SemanticProfile{profile("m2", 4), profile("m1", 3)}
	endpoint := a
	endpoint.Endpoint = "https://other.example/v1"
	chunking := a
	chunking.Chunking = "chunk-v2"
	changes = append(changes, endpoint, chunking)
	var last SemanticTicket
	for _, prof := range changes {
		last = f.activate(t, prof)
		if _, err := f.svc.SemanticSearch(f.ctx, f.owner, "alpha", a, vec(1, 0, 0, 0), 5); !errors.Is(err, ErrSemanticInactive) {
			t.Fatalf("previous profile still queried after switch to %+v: %v", prof, err)
		}
		if hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", prof, make1(prof.Dimensions), 5)); len(hits) != 0 {
			t.Fatalf("vectors leaked into %+v: %+v", prof, hits)
		}
	}
	if n := f.count(t, "semantic_profiles"); n != 5 {
		t.Fatalf("%d profiles, want 5", n)
	}

	// A→…→A: the first ticket stays stale although its profile is active again.
	t3 := f.activate(t, a)
	if t3.Generation <= last.Generation || t3 == t1 {
		t.Fatalf("generation not monotonic: %+v after %+v", t3, last)
	}
	if err := f.svc.StoreObjectPassages(f.ctx, t1, d.ID, d.Revision, []SemanticPassage{{"text", nil}}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("stale ticket accepted: %v", err)
	}
	if _, err := f.svc.UncachedPassages(f.ctx, last, []string{"text"}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("stale ticket read cache: %v", err)
	}
	if hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", a, vec(1, 0, 0, 0), 5)); !equalIDs(hitObjects(hits), d.ID) {
		t.Fatalf("reactivated profile lost its vectors: %+v", hits)
	}

	if err := f.svc.DisableSemantic(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f.svc.SemanticState(f.ctx); ok {
		t.Fatal("disabled search reports a profile")
	}
	if _, err := f.svc.SemanticSearch(f.ctx, f.owner, "alpha", a, vec(1, 0, 0, 0), 5); !errors.Is(err, ErrSemanticInactive) {
		t.Fatalf("disabled search: %v", err)
	}
	if err := f.svc.StoreObjectPassages(f.ctx, t3, d.ID, d.Revision, []SemanticPassage{{"text", nil}}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("store after disable: %v", err)
	}
	t4 := f.activate(t, a)
	if t4.Generation != t3.Generation+2 {
		t.Fatalf("re-enable generation %d after %d", t4.Generation, t3.Generation)
	}

	invalid := []func(*SemanticProfile){
		func(p *SemanticProfile) { p.Endpoint = "https://user:key@host.example/v1" },
		func(p *SemanticProfile) { p.Endpoint = "https://host.example/v1?key=secret" },
		func(p *SemanticProfile) { p.Endpoint = "not a url" },
		func(p *SemanticProfile) { p.Dimensions = 0 },
		func(p *SemanticProfile) { p.Chunking = "" },
		func(p *SemanticProfile) { p.Model = " " },
	}
	for i, mutate := range invalid {
		prof := a
		mutate(&prof)
		if _, err := f.svc.ActivateSemantic(f.ctx, f.owner, prof); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid profile %d accepted: %v", i, err)
		}
	}
}

func make1(dims int) []float32 {
	v := make([]float32, dims)
	v[0] = 1
	return v
}

func TestSemanticSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := must(store.Open(ctx, dir))
	svc := New(db)
	owner := must(svc.Authenticate(ctx, must(svc.BootstrapOwner(ctx, false))))
	must(svc.CreateProject(ctx, owner, "alpha", "Alpha"))
	d := must(svc.CreateObject(ctx, owner, "alpha", "", Draft{Type: TypeDocument, Title: "Gauge", Body: "b"}))
	tk := must(svc.ActivateSemantic(ctx, owner, profile("m1", 4)))
	if err := svc.StoreObjectPassages(ctx, tk, d.ID, d.Revision, []SemanticPassage{{"text", vec(0, 0, 1, 0)}}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = must(store.Open(ctx, dir))
	defer db.Close()
	svc = New(db)
	got, ok, err := svc.SemanticState(ctx)
	if err != nil || !ok || got != tk {
		t.Fatalf("state after restart %+v ok=%v err=%v", got, ok, err)
	}
	hits := must(svc.SemanticSearch(ctx, owner, "alpha", tk.Profile, vec(0, 0, 1, 0), 5))
	if !equalIDs(hitObjects(hits), d.ID) {
		t.Fatalf("hits after restart %+v", hits)
	}
	if err := svc.StoreObjectPassages(ctx, tk, d.ID, d.Revision, []SemanticPassage{{Text: "text"}}); err != nil {
		t.Fatalf("ticket rejected after restart: %v", err)
	}
	if err := svc.DisableSemantic(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := svc.StoreObjectPassages(ctx, tk, d.ID, d.Revision, []SemanticPassage{{Text: "text"}}); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("pre-restart ticket accepted after disable: %v", err)
	}
}

// exhaustiveSemantic ranks every object's best passage the slow way: score, then lowest
// ordinal within an object; objects by score, then ID.
func exhaustiveSemantic(query []float32, objects map[string][][]float32, rev map[string]int, k int) []SemanticHit {
	var qn float64
	for _, q := range query {
		qn += float64(q) * float64(q)
	}
	qn = math.Sqrt(qn)
	var all []SemanticHit
	for id, ps := range objects {
		var best SemanticHit
		for ord, v := range ps {
			var dot, vn float64
			for i, q := range query {
				dot += float64(q) * float64(v[i])
				vn += float64(v[i]) * float64(v[i])
			}
			s := dot / (qn * math.Sqrt(vn))
			if ord == 0 || s > best.Score {
				best = SemanticHit{ObjectID: id, Revision: rev[id], Ordinal: ord, Score: s}
			}
		}
		all = append(all, best)
	}
	slices.SortFunc(all, func(a, b SemanticHit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return cmp.Compare(a.ObjectID, b.ObjectID)
	})
	return all[:min(k, len(all))]
}

// Streaming top-k must equal an exhaustive ranking on many objects with many ties and
// multiple passages, and never see another project's vectors.
func TestSemanticSearchMatchesExhaustive(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	f.project(t, "beta")
	prof := profile("m1", 3)
	tk := f.activate(t, prof)
	rng := rand.New(rand.NewPCG(1, 2))
	// Components from a tiny set make equal scores common, across and within objects.
	randVec := func() []float32 {
		for {
			v := []float32{float32(rng.IntN(4) - 1), float32(rng.IntN(4) - 1), float32(rng.IntN(3))}
			if v[0] != 0 || v[1] != 0 || v[2] != 0 {
				return v
			}
		}
	}
	passages := func(vs [][]float32) []SemanticPassage {
		ps := make([]SemanticPassage, len(vs))
		for i, v := range vs {
			ps[i] = SemanticPassage{Text: fmt.Sprint(v), Vector: v}
		}
		return ps
	}
	objects := map[string][][]float32{}
	rev := map[string]int{}
	for i := range 90 {
		o := f.doc(t, "alpha", TypeFinding, fmt.Sprint("finding ", i))
		vs := make([][]float32, 1+rng.IntN(4))
		for j := range vs {
			vs[j] = randVec()
		}
		if i%10 == 0 { // the same vector twice: the lower ordinal wins
			vs = append(vs, vs[0])
		}
		objects[o.ID], rev[o.ID] = vs, o.Revision
		f.store(t, tk, o, passages(vs)...)
	}
	for range 20 {
		f.store(t, tk, f.doc(t, "beta", TypeDocument, "elsewhere"), passages([][]float32{{1, 1, 1}, {-1, 0, 2}})...)
	}

	for q := range 15 {
		query := randVec()
		for _, k := range []int{1, 2, 3, 7, 50} {
			want := exhaustiveSemantic(query, objects, rev, k)
			got := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", prof, query, k))
			if !slices.Equal(got, want) {
				t.Fatalf("query %d %v k=%d\n got %+v\nwant %+v", q, query, k, got, want)
			}
		}
	}

	// The passages' primary key drives the scan even after ANALYZE; nothing is sorted.
	if err := f.svc.db.Write(f.ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(f.ctx, `ANALYZE`); return err }); err != nil {
		t.Fatal(err)
	}
	rows, err := f.svc.db.Read.QueryContext(f.ctx, `EXPLAIN QUERY PLAN `+semanticSearchSQL, 1, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) == 0 || !strings.HasPrefix(plan[0], "SEARCH sp USING PRIMARY KEY") || strings.Contains(strings.Join(plan, "\n"), "TEMP B-TREE") {
		t.Fatalf("query plan:\n%s", strings.Join(plan, "\n"))
	}
}

func TestSemanticSearchRejectsCorruptVectors(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	prof := profile("m1", 4)
	tk := f.activate(t, prof)
	f.store(t, tk, f.doc(t, "alpha", TypeDocument, "Gauge"), SemanticPassage{"text", vec(1, 0, 0, 0)})
	blob := func(fs ...float32) []byte {
		var b []byte
		for _, x := range fs {
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(x))
		}
		return b
	}
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for name, b := range map[string][]byte{
		"short": blob(1, 0), "long": blob(1, 0, 0, 0, 1), "zero": blob(0, 0, 0, 0),
		"nan": blob(1, nan, 0, 0), "inf": blob(inf, 0, 0, 0), "negative inf": blob(1, 0, -inf, 0),
	} {
		err := f.svc.db.Write(f.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(f.ctx, `UPDATE semantic_vectors SET vector = ?`, b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.svc.SemanticSearch(f.ctx, f.owner, "alpha", prof, vec(1, 0, 0, 0), 5)
		if !errors.Is(err, ErrSemanticCorrupt) || err.Error() != ErrSemanticCorrupt.Error() {
			t.Errorf("%s vector: %v", name, err)
		}
	}
}

func TestSemanticSearchCancelled(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	prof := profile("m1", 4)
	tk := f.activate(t, prof)
	f.store(t, tk, f.doc(t, "alpha", TypeDocument, "Gauge"), SemanticPassage{"text", vec(1, 0, 0, 0)})
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, err := f.svc.SemanticSearch(ctx, f.owner, "alpha", prof, vec(1, 0, 0, 0), 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search: %v", err)
	}
}

func TestCheckSemanticTicket(t *testing.T) {
	f := setup(t)
	f.project(t, "alpha")
	tk := f.activate(t, profile("m1", 4))
	if err := f.svc.CheckSemanticTicket(f.ctx, f.owner, "alpha", tk); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if err := f.svc.CheckSemanticTicket(f.ctx, f.a, "alpha", tk); err != nil {
		t.Fatalf("client: %v", err)
	}
	// The same profile activated again after a disable is a new ticket.
	if err := f.svc.DisableSemantic(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.CheckSemanticTicket(f.ctx, f.a, "alpha", tk); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("disabled: %v", err)
	}
	next := f.activate(t, profile("m1", 4))
	if err := f.svc.CheckSemanticTicket(f.ctx, f.a, "alpha", tk); !errors.Is(err, ErrStaleSemanticWork) {
		t.Fatalf("superseded: %v", err)
	}
	if err := f.svc.RevokeClient(f.ctx, f.owner, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.CheckSemanticTicket(f.ctx, f.a, "alpha", next); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked client: %v", err)
	}
}
