package semantic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// probe is a fake provider that records calls by purpose and the number in flight.
// hook, when set, runs inside each call and may block or fail it.
type probe struct {
	p embeddings.Profile

	mu       sync.Mutex
	calls    map[embeddings.Purpose][]string
	inflight int
	hook     func(ctx context.Context, purpose embeddings.Purpose, texts []string) error
	vector   func(text string) []float32
}

func newProbe(model string) *probe {
	return &probe{p: prof(model, 4).Profile, calls: map[embeddings.Purpose][]string{}}
}

func (e *probe) Profile() embeddings.Profile { return e.p }

func (e *probe) Embed(ctx context.Context, purpose embeddings.Purpose, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls[purpose] = append(e.calls[purpose], texts...)
	e.inflight++
	hook, vector := e.hook, e.vector
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.inflight--; e.mu.Unlock() }()
	if hook != nil {
		if err := hook(ctx, purpose, texts); err != nil {
			return nil, err
		}
	}
	vs := make([][]float32, len(texts))
	for i, s := range texts {
		if vector != nil {
			vs[i] = vector(s)
			continue
		}
		vs[i] = []float32{1, float32(len(s) % 7), 0, 1}
		if strings.Contains(s, "gauge") {
			vs[i] = []float32{0, 0, 1, 0}
		}
	}
	return vs, nil
}

func (e *probe) setHook(h func(context.Context, embeddings.Purpose, []string) error) {
	e.mu.Lock()
	e.hook = h
	e.mu.Unlock()
}

func (e *probe) count(purpose embeddings.Purpose) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls[purpose])
}

func (e *probe) setVector(v func(string) []float32) {
	e.mu.Lock()
	e.vector = v
	e.mu.Unlock()
}

func (e *probe) texts(purpose embeddings.Purpose) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls[purpose])
}

func (e *probe) total() int { return e.count(embeddings.Passage) + e.count(embeddings.Query) }

func (e *probe) busy() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inflight
}

func (f *fixture) manager(t *testing.T, catalog map[string]embeddings.Embedder) *Manager {
	t.Helper()
	m := must(NewManager(f.svc, catalog))
	m.configure = func(ix *Indexer) { ix.Idle = 5 * time.Millisecond; ix.MinBackoff = time.Millisecond }
	t.Cleanup(m.Close)
	if err := m.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fixture) enable(t *testing.T, m *Manager, name string) {
	t.Helper()
	if err := m.Test(f.ctx, f.owner, name); err != nil {
		t.Fatalf("test %s: %v", name, err)
	}
	if err := m.Activate(f.ctx, f.owner, name); err != nil {
		t.Fatalf("activate %s: %v", name, err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (f *fixture) status(t *testing.T, m *Manager) ServerStatus {
	t.Helper()
	return must(m.Status(f.ctx, f.owner))
}

// indexed waits until the indexer finished a pass with nothing left.
func (f *fixture) indexed(t *testing.T, m *Manager) {
	t.Helper()
	eventually(t, "indexing", func() bool {
		st := f.status(t, m)
		if st.State != StateActive || st.Indexer.Passes == 0 {
			return false
		}
		tk, _, _ := f.svc.SemanticState(f.ctx)
		work, _, _, err := f.svc.PendingSemantic(f.ctx, tk, core.SemanticCursor{}, core.MaxSemanticScan)
		return err == nil && len(work) == 0
	})
}

// quiet asserts e receives no calls for a while.
func quiet(t *testing.T, e *probe) {
	t.Helper()
	n := e.total()
	time.Sleep(30 * time.Millisecond)
	if e.total() != n || e.busy() != 0 {
		t.Fatalf("provider still called: %d -> %d, %d in flight", n, e.total(), e.busy())
	}
}

func TestManagerCatalogValidation(t *testing.T) {
	f := setup(t)
	a, b := newProbe("m1"), newProbe("m1")
	for name, catalog := range map[string]map[string]embeddings.Embedder{
		"duplicate profile": {"a": a, "b": b},
		"blank name":        {" ": a},
		"untrimmed name":    {"a ": a},
		"nil embedder":      {"a": nil},
		"credentials":       {"a": &probe{p: embeddings.Profile{Provider: "x", Endpoint: "https://k:s@h/v1", Model: "m", Dimensions: 4, Preprocessing: "p"}}},
		"query":             {"a": &probe{p: embeddings.Profile{Provider: "x", Endpoint: "https://h/v1?key=s", Model: "m", Dimensions: 4, Preprocessing: "p"}}},
		"dimensions":        {"a": &probe{p: embeddings.Profile{Provider: "x", Endpoint: "https://h/v1", Model: "m", Preprocessing: "p"}}},
	} {
		if _, err := NewManager(f.svc, catalog); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "k:s") || strings.Contains(err.Error(), "key=s") {
			t.Errorf("%s error leaks the endpoint: %v", name, err)
		}
	}
}

func TestManagerOfflineByDefault(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	m := f.manager(t, nil)
	st := f.status(t, m)
	if st.State != StateDisabled || len(st.Profiles) != 0 || st.Indexer != nil {
		t.Fatalf("status %+v", st)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("search: %v", err)
	}
	if err := m.Test(f.ctx, f.owner, "any"); !errors.Is(err, ErrUnknownProfile) {
		t.Fatalf("test: %v", err)
	}
	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if res, err := f.svc.Search(f.ctx, f.owner, "alpha", "gauge", 0); err != nil || len(res.Results) != 1 {
		t.Fatalf("local search: %+v %v", res, err)
	}
}

func TestManagerSampleGating(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	f.doc(core.TypeDocument, "Valve", "check valve")
	e := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": e})

	if err := m.Activate(f.ctx, f.owner, "main"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("untested activation: %v", err)
	}
	// A failed test reports only a category and blocks activation.
	e.setHook(func(context.Context, embeddings.Purpose, []string) error {
		return errors.New("upstream said secret-key-123 is wrong")
	})
	var failure *TestFailure
	if err := m.Test(f.ctx, f.owner, "main"); !errors.Is(err, ErrTestFailed) || !errors.As(err, &failure) || failure.Category != "provider_failed" {
		t.Fatalf("failing test: %v", err)
	}
	st := f.status(t, m)
	raw := string(must(json.Marshal(st)))
	if strings.Contains(raw, "secret") || st.Profiles[0].Tested || st.Profiles[0].LastTest != "provider_failed" {
		t.Fatalf("status after failed test: %s", raw)
	}
	if err := m.Activate(f.ctx, f.owner, "main"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activation after failed test: %v", err)
	}
	// A wrong-sized vector fails too.
	e.setHook(nil)
	e.setVector(func(string) []float32 { return []float32{1, 2, 3} })
	if err := m.Test(f.ctx, f.owner, "main"); !errors.Is(err, ErrTestFailed) {
		t.Fatalf("short vector: %v", err)
	}
	if failure.Category != "provider_failed" {
		t.Fatal("later test changed the first failure")
	}
	if got := f.status(t, m).Profiles[0].LastTest; got != "invalid_response" {
		t.Fatalf("last test %q", got)
	}
	e.setVector(func(string) []float32 { return make([]float32, 4) })
	if err := m.Test(f.ctx, f.owner, "main"); !errors.Is(err, ErrTestFailed) {
		t.Fatalf("zero vector: %v", err)
	}
	e.setVector(nil)
	if e.count(embeddings.Passage) != 3 || slices.ContainsFunc(e.texts(embeddings.Passage), func(s string) bool { return s != TestSample }) {
		t.Fatalf("tests sent %v", e.texts(embeddings.Passage))
	}

	f.enable(t, m, "main")
	if e.count(embeddings.Query) != 1 || e.texts(embeddings.Query)[0] != TestSample {
		t.Fatalf("test queries %v", e.texts(embeddings.Query))
	}
	f.indexed(t, m)
	st = f.status(t, m)
	if st.State != StateActive || st.Active != "main" || st.Profiles[0].Tested || st.Profiles[0].LastTest != "ok" {
		t.Fatalf("status %+v", st)
	}
	// Activating the active profile again is a no-op and needs no new test.
	gen := st.Generation
	if err := m.Activate(f.ctx, f.owner, "main"); err != nil || f.status(t, m).Generation != gen {
		t.Fatalf("repeat activation: %v", err)
	}
	hits, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5)
	if err != nil || len(hits) != 2 || hits[0].ObjectID != f.objectID("Gauge") {
		t.Fatalf("search %+v %v", hits, err)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", " ", 5); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("blank query: %v", err)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 0); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("zero limit: %v", err)
	}
	// After a disable, activation needs a fresh test.
	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(f.ctx, f.owner, "main"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activation reused a consumed test: %v", err)
	}
}

func (f *fixture) objectID(title string) string {
	res := must(f.svc.Search(f.ctx, f.owner, "alpha", title, 0))
	return res.Results[0].ObjectID
}

func TestManagerSearchFailuresAreSafe(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	e := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": e})
	f.enable(t, m, "main")
	f.indexed(t, m)
	e.setHook(func(_ context.Context, p embeddings.Purpose, _ []string) error {
		return errors.New("dial https://key@provider: secret")
	})
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("provider failure: %v", err)
	}
	if st := f.status(t, m); st.LastSearch != "provider_failed" {
		t.Fatalf("status %+v", st)
	}
	e.setHook(nil)
	e.setVector(func(string) []float32 { return []float32{1, 2} })
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("short query vector: %v", err)
	}
	// A canceled caller gets its own error, not a fallback signal.
	e.setVector(nil)
	ctx, cancel := context.WithCancel(f.ctx)
	e.setHook(func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	if _, err := m.Search(ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled search: %v", err)
	}
}

func TestManagerClientRestrictionsAndRevocation(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "beta", "Beta"))
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	e := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": e})
	f.enable(t, m, "main")
	f.indexed(t, m)
	client, _ := must2(f.svc.CreateClient(f.ctx, f.owner, "agent", core.AccessProjects))
	other, _ := must2(f.svc.CreateClient(f.ctx, f.owner, "other", core.AccessProjects))

	for name, call := range map[string]func() error{
		"status":   func() error { _, err := m.Status(f.ctx, client); return err },
		"test":     func() error { return m.Test(f.ctx, client, "main") },
		"activate": func() error { return m.Activate(f.ctx, client, "main") },
		"disable":  func() error { return m.Disable(f.ctx, client) },
	} {
		if err := call(); !errors.Is(err, core.ErrForbidden) {
			t.Errorf("client %s: %v", name, err)
		}
	}
	queries := e.count(embeddings.Query)
	if hits, err := m.Search(f.ctx, client, "alpha", "gauge", 5); err != nil || len(hits) != 1 {
		t.Fatalf("client search: %v %v", hits, err)
	}
	if _, err := m.Search(f.ctx, client, "missing", "gauge", 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("search in no project: %v", err)
	}
	if e.count(embeddings.Query) != queries+1 {
		t.Fatal("a query without access reached the provider")
	}

	// Access removed while the query is at the provider: no results are served.
	e.setHook(func(_ context.Context, p embeddings.Purpose, _ []string) error {
		if p == embeddings.Query {
			return f.svc.RevokeClient(f.ctx, f.owner, other.ID)
		}
		return nil
	})
	if hits, err := m.Search(f.ctx, other, "alpha", "gauge", 5); !errors.Is(err, core.ErrNotFound) || hits != nil {
		t.Fatalf("search revoked during call: %v %v", hits, err)
	}
	e.setHook(nil)
	if err := f.svc.RevokeClient(f.ctx, f.owner, client.ID); err != nil {
		t.Fatal(err)
	}
	queries = e.count(embeddings.Query)
	if _, err := m.Search(f.ctx, client, "alpha", "gauge", 5); !errors.Is(err, core.ErrNotFound) || e.count(embeddings.Query) != queries {
		t.Fatalf("revoked client search: %v", err)
	}
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

// One activation covers every project, also one created later, and each search stays in its own.
func TestManagerCoversEveryProject(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "alpha gauge")
	a := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a})
	f.enable(t, m, "a")
	f.indexed(t, m)
	must(f.svc.CreateProject(f.ctx, f.owner, "beta", "Beta"))
	b := must(f.svc.CreateObject(f.ctx, f.owner, "beta", "", core.Draft{Type: core.TypeDocument, Title: "Beta", Body: "beta gauge"}))
	must(f.svc.CreateObject(f.ctx, f.owner, "beta", "", core.Draft{Type: core.TypeNote, Title: "Note", Body: "private words"}))
	f.indexed(t, m)
	hits, err := m.Search(f.ctx, f.owner, "beta", "gauge", 5)
	if err != nil || len(hits) != 1 || hits[0].ObjectID != b.ID {
		t.Fatalf("beta search: %+v %v", hits, err)
	}
	if hits, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); err != nil || len(hits) != 1 || hits[0].ObjectID == b.ID {
		t.Fatalf("alpha search: %+v %v", hits, err)
	}
	if slices.ContainsFunc(a.texts(embeddings.Passage), func(s string) bool { return strings.Contains(s, "private") }) {
		t.Fatal("a private note reached the provider")
	}
}

// block makes e hold every call of purpose until its context ends, signaling entry.
func block(e *probe, purpose embeddings.Purpose) <-chan struct{} {
	entered := make(chan struct{}, 100)
	e.setHook(func(ctx context.Context, p embeddings.Purpose, _ []string) error {
		if p != purpose {
			return nil
		}
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	return entered
}

func TestManagerSwitchAndDisableDrainActiveCalls(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a, b := newProbe("m1"), newProbe("m2")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a, "b": b})
	f.enable(t, m, "a")
	f.indexed(t, m)

	// A query is blocked at provider a while the owner switches to b.
	queried := block(a, embeddings.Query)
	result := make(chan error, 1)
	go func() {
		hits, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5)
		if hits != nil {
			err = fmt.Errorf("served %v", hits)
		}
		result <- err
	}()
	<-queried
	f.doc(core.TypeDocument, "Valve", "check valve") // pending work for the new profile
	if err := m.Test(f.ctx, f.owner, "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(f.ctx, f.owner, "b"); err != nil {
		t.Fatal(err)
	}
	if a.busy() != 0 {
		t.Fatal("activation returned before draining provider a")
	}
	if err := <-result; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("query during switch: %v", err)
	}
	f.indexed(t, m)
	quiet(t, a)

	// Indexing and a query are both in flight at b when the owner disables.
	indexing := make(chan struct{}, 10)
	b.setHook(func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		indexing <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	f.doc(core.TypeDocument, "Pump", "water pump")
	<-indexing
	go func() { _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); result <- err }()
	<-indexing
	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if b.busy() != 0 {
		t.Fatal("disable returned before draining provider b")
	}
	if err := <-result; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("query during disable: %v", err)
	}
	if st := f.status(t, m); st.State != StateDisabled || st.Indexer != nil {
		t.Fatalf("status %+v", st)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("search while disabled: %v", err)
	}
	quiet(t, a)
	quiet(t, b)
}

func TestManagerConcurrentChanges(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "beta", "Beta"))
	for i := range 5 {
		f.doc(core.TypeDocument, fmt.Sprint("Doc", i), fmt.Sprint("gauge body ", i))
	}
	a, b := newProbe("m1"), newProbe("m2")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a, "b": b})
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			switch i % 4 {
			case 0, 1:
				name := []string{"a", "b"}[i/4%2]
				if m.Test(f.ctx, f.owner, name) == nil {
					if err := m.Activate(f.ctx, f.owner, name); err != nil && !errors.Is(err, ErrNotTested) {
						t.Errorf("activate: %v", err)
					}
				}
			case 2:
				if err := m.Disable(f.ctx, f.owner); err != nil {
					t.Errorf("disable: %v", err)
				}
			case 3:
				if _, err := m.Search(f.ctx, f.owner, []string{"alpha", "beta"}[i/4%2], "gauge", 5); err != nil && !errors.Is(err, ErrUnavailable) {
					t.Errorf("search: %v", err)
				}
			}
		})
	}
	wg.Wait()
	// The final setting is whatever the last change made it; status agrees with the
	// store, and a provider that is not active is idle.
	st := f.status(t, m)
	tk, ok, err := f.svc.SemanticState(f.ctx)
	if err != nil || ok != (st.State == StateActive) || ok && tk.Generation != st.Generation {
		t.Fatalf("status %+v vs store %+v %v %v", st, tk, ok, err)
	}
	for name, e := range map[string]*probe{"a": a, "b": b} {
		if st.Active != name {
			quiet(t, e)
		}
	}
}

func TestManagerRestart(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": a})
	f.enable(t, m, "main")
	f.indexed(t, m)
	gen := f.status(t, m).Generation
	m.Close()
	quiet(t, a)

	// The profile is missing: semantic search is unavailable, no other profile is used and
	// local search keeps working.
	f.open(t)
	other := newProbe("m2")
	m = f.manager(t, map[string]embeddings.Embedder{"other": other})
	if st := f.status(t, m); st.State != StateUnavailable || st.Generation != gen || st.Active != "" {
		t.Fatalf("missing profile status %+v", st)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("search: %v", err)
	}
	if res, err := f.svc.Search(f.ctx, f.owner, "alpha", "gauge", 0); err != nil || len(res.Results) != 1 {
		t.Fatalf("local search: %v %v", res, err)
	}
	m.Close()

	// The same name now names another model: it is not substituted either.
	f.open(t)
	changed := newProbe("m1-v2")
	m = f.manager(t, map[string]embeddings.Embedder{"main": changed})
	if st := f.status(t, m); st.State != StateUnavailable {
		t.Fatalf("changed profile status %+v", st)
	}
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("search: %v", err)
	}
	quiet(t, other)
	quiet(t, changed)
	m.Close()

	// The exact profile is back: the approved ticket resumes without a new test and
	// without re-embedding stored passages.
	f.open(t)
	back := newProbe("m1")
	m = f.manager(t, map[string]embeddings.Embedder{"main": back, "other": other})
	st := f.status(t, m)
	if st.State != StateActive || st.Active != "main" || st.Generation != gen {
		t.Fatalf("restored status %+v", st)
	}
	if hits, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); err != nil || len(hits) != 1 {
		t.Fatalf("search: %v %v", hits, err)
	}
	if back.count(embeddings.Passage) != 0 {
		t.Fatalf("re-embedded %v", back.texts(embeddings.Passage))
	}
	m.Close()

	// From unavailable, the owner can disable or activate a tested profile.
	f.open(t)
	m = f.manager(t, map[string]embeddings.Embedder{"other": other})
	if err := m.Activate(f.ctx, f.owner, "other"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("untested: %v", err)
	}
	f.enable(t, m, "other")
	f.indexed(t, m)
	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if st := f.status(t, m); st.State != StateDisabled {
		t.Fatalf("status %+v", st)
	}
}

func TestManagerExternalChangeIsNotServed(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": a})
	f.enable(t, m, "main")
	f.indexed(t, m)
	if err := f.svc.DisableSemantic(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	queries := a.count(embeddings.Query)
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) || a.count(embeddings.Query) != queries {
		t.Fatalf("search after external disable: %v", err)
	}
	eventually(t, "resync", func() bool { return f.status(t, m).State == StateDisabled })
	quiet(t, a)
}

func TestManagerCancellationAndShutdown(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a, b := newProbe("m1"), newProbe("m2")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a, "b": b})

	// A canceled test leaves the profile untested.
	ctx, cancel := context.WithCancel(f.ctx)
	entered := block(b, embeddings.Passage)
	go func() { <-entered; cancel() }()
	if err := m.Test(ctx, f.owner, "b"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled test: %v", err)
	}
	if err := m.Activate(f.ctx, f.owner, "b"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activate: %v", err)
	}

	// A change waiting behind a test honors its context.
	release := make(chan struct{})
	held := make(chan struct{}, 10)
	b.setHook(func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		held <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	done := make(chan error, 1)
	go func() { done <- m.Test(f.ctx, f.owner, "b") }()
	<-held
	ctx, cancel = context.WithTimeout(f.ctx, 20*time.Millisecond)
	defer cancel()
	if err := m.Activate(ctx, f.owner, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued activation: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Shutdown drains a test, an indexing call and a query.
	f.enable(t, m, "a")
	f.indexed(t, m)
	calls := make(chan struct{}, 10)
	a.setHook(func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		calls <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	f.doc(core.TypeDocument, "Valve", "check valve")
	searched := make(chan error, 1)
	go func() { _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); searched <- err }()
	<-calls
	<-calls
	b.setHook(func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		calls <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	go func() { done <- m.Test(f.ctx, f.owner, "b") }()
	<-calls
	m.Close()
	if a.busy()+b.busy() != 0 {
		t.Fatal("close returned with calls in flight")
	}
	if err := <-searched; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("query during close: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("test during close: %v", err)
	}
	m.Close() // idempotent
	if _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("search after close: %v", err)
	}
	if err := m.Activate(f.ctx, f.owner, "a"); !errors.Is(err, ErrClosed) {
		t.Fatalf("activate after close: %v", err)
	}
	if err := m.Start(f.ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("start after close: %v", err)
	}
	quiet(t, a)
	quiet(t, b)
	// The approved ticket survives shutdown.
	if _, ok, err := f.svc.SemanticState(f.ctx); !ok || err != nil {
		t.Fatalf("ticket lost: %v %v", ok, err)
	}
}

func TestManagerRetestWithdrawsApproval(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a})

	// A canceled retest withdraws the earlier approval.
	if err := m.Test(f.ctx, f.owner, "a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	entered := block(a, embeddings.Query) // the passage call succeeds, the query call blocks
	go func() { <-entered; cancel() }()
	if err := m.Test(ctx, f.owner, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retest: %v", err)
	}
	if f.status(t, m).Profiles[0].Tested {
		t.Fatal("status still approved")
	}
	if err := m.Activate(f.ctx, f.owner, "a"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activation after canceled retest: %v", err)
	}
	// So does a caller that gives up while the retest waits for the change lock.
	a.setHook(nil)
	if err := m.Test(f.ctx, f.owner, "a"); err != nil {
		t.Fatal(err)
	}
	p := &m.set
	p.lock <- struct{}{}
	// Wait for the retest to withdraw approval. A short deadline can expire before
	// the retest queues.
	ctx, cancel = context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Test(ctx, f.owner, "a") }()
	eventually(t, "queued retest to withdraw approval", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !p.tested["a"]
	})
	cancel()
	err := <-done
	<-p.lock
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("queued retest: %v", err)
	}
	if err := m.Activate(f.ctx, f.owner, "a"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activation after queued retest: %v", err)
	}

	// Disabling withdraws an unused approval.
	if err := m.Test(f.ctx, f.owner, "a"); err != nil {
		t.Fatal(err)
	}
	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(f.ctx, f.owner, "a"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activation after disable: %v", err)
	}
	quiet(t, a)
}

func TestManagerDisablePreemptsTests(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "beta", "Beta"))
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	a, b, c := newProbe("m1"), newProbe("m2"), newProbe("m3")
	m := f.manager(t, map[string]embeddings.Embedder{"a": a, "b": b, "c": c})
	f.enable(t, m, "a")
	f.indexed(t, m)
	if err := m.Test(f.ctx, f.owner, "c"); err != nil {
		t.Fatal(err)
	}

	// Indexing and a query block at a, a retest of b blocks at its sample and a test of c
	// waits behind it, when the owner disables.
	calls := make(chan struct{}, 10)
	hold := func(ctx context.Context, _ embeddings.Purpose, _ []string) error {
		calls <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	a.setHook(hold)
	b.setHook(hold)
	f.doc(core.TypeDocument, "Valve", "check valve")
	<-calls
	searched := make(chan error, 1)
	go func() { _, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); searched <- err }()
	<-calls
	tested := make(chan error, 2)
	go func() { tested <- m.Test(f.ctx, f.owner, "b") }()
	<-calls
	go func() { tested <- m.Test(f.ctx, f.owner, "c") }()
	eventually(t, "queued test", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.set.tested["c"] == false
	})
	cTests := c.total()

	done := make(chan error, 1)
	go func() { done <- m.Disable(f.ctx, f.owner) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disable waited for the test")
	}
	if b.busy() != 0 || a.busy() != 0 {
		t.Fatal("disable returned with calls in flight")
	}
	for range 2 {
		if err := <-tested; !errors.Is(err, ErrSuperseded) {
			t.Fatalf("test during disable: %v", err)
		}
	}
	if err := <-searched; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("query during disable: %v", err)
	}
	if c.total() != cTests {
		t.Fatal("a test queued before the disable reached its provider")
	}
	for _, name := range []string{"b", "c"} {
		if err := m.Activate(f.ctx, f.owner, name); !errors.Is(err, ErrNotTested) {
			t.Fatalf("activate %s: %v", name, err)
		}
	}
	if st := f.status(t, m); st.State != StateDisabled {
		t.Fatalf("status %+v", st)
	}
	quiet(t, b)
	quiet(t, c)
	a.setHook(nil)
	// An explicit new test and activation work again.
	b.setHook(nil)
	f.enable(t, m, "b")
	f.indexed(t, m)
}

func TestManagerSearchRechecksAccessBeforeQuery(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	e := newProbe("m1")
	m := f.manager(t, map[string]embeddings.Embedder{"main": e})
	f.enable(t, m, "main")
	f.indexed(t, m)
	client, _ := must2(f.svc.CreateClient(f.ctx, f.owner, "agent", core.AccessProjects))
	// The client is revoked after the project was resolved but before the query is sent.
	m.beforeCheck = func() {
		if err := f.svc.RevokeClient(f.ctx, f.owner, client.ID); err != nil {
			t.Error(err)
		}
	}
	queries := e.count(embeddings.Query)
	if hits, err := m.Search(f.ctx, client, "alpha", "gauge", 5); !errors.Is(err, core.ErrNotFound) || hits != nil {
		t.Fatalf("search after revocation: %v %v", hits, err)
	}
	if e.count(embeddings.Query) != queries {
		t.Fatal("a query without access reached the provider")
	}
}
