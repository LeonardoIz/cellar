package semantic

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
	"github.com/LeonardoIz/cellar/internal/store"
)

type fixture struct {
	ctx   context.Context
	db    *store.DB
	dir   string
	svc   *core.Service
	owner core.Principal
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), dir: t.TempDir()}
	f.open(t)
	token := must(f.svc.BootstrapOwner(f.ctx, false))
	f.owner = must(f.svc.Authenticate(f.ctx, token))
	must(f.svc.CreateProject(f.ctx, f.owner, "alpha", "Alpha"))
	return f
}

// open (re)opens the database, as a restarted server would.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	if f.db != nil {
		f.db.Close()
	}
	f.db = must(store.Open(f.ctx, f.dir))
	db := f.db
	t.Cleanup(func() { db.Close() })
	f.svc = core.New(f.db)
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func prof(model string, dims int) core.SemanticProfile {
	return core.SemanticProfile{Profile: embeddings.Profile{Provider: "openai-compatible", Endpoint: "http://embedder:8080/v1",
		Model: model, Dimensions: dims, Preprocessing: "openai-v1"}, Chunking: core.ChunkingVersion}
}

func (f *fixture) doc(typ, title, body string) core.Object {
	return must(f.svc.CreateObject(f.ctx, f.owner, "alpha", "", core.Draft{Type: typ, Title: title, Body: body}))
}

func (f *fixture) activate(p core.SemanticProfile) core.SemanticTicket {
	return must(f.svc.ActivateSemantic(f.ctx, f.owner, p))
}

func (f *fixture) pending(tk core.SemanticTicket) int {
	work, _, done, err := f.svc.PendingSemantic(f.ctx, tk, core.SemanticCursor{}, core.MaxSemanticScan)
	if err != nil || !done {
		panic(fmt.Sprint(err, done))
	}
	return len(work)
}

// fake is a deterministic embedder. hook, when set, runs before each call and may
// return an error instead of vectors.
type fake struct {
	p     embeddings.Profile
	mu    sync.Mutex
	calls [][]string
	hook  func(ctx context.Context, call int, texts []string) error
}

func (e *fake) Profile() embeddings.Profile { return e.p }

func (e *fake) Embed(ctx context.Context, _ embeddings.Purpose, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls = append(e.calls, slices.Clone(texts))
	n := len(e.calls)
	e.mu.Unlock()
	if len(texts) > e.p.BatchCapacity() {
		return nil, embeddings.ErrInvalidInput
	}
	if e.hook != nil {
		if err := e.hook(ctx, n, texts); err != nil {
			return nil, err
		}
	}
	vs := make([][]float32, len(texts))
	for i, s := range texts {
		h := sha256.Sum256([]byte(s))
		v := make([]float32, e.p.Dimensions)
		v[0], v[1] = 1, float32(h[0])
		vs[i] = v
	}
	return vs, nil
}

func (e *fake) texts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var all []string
	for _, c := range e.calls {
		all = append(all, c...)
	}
	return all
}

func (e *fake) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

// indexer returns an indexer whose sleeps are recorded and return at once, except
// the idle sleep after the first pass, which cancels the run. So Run performs exactly
// one pass and returns context.Canceled.
func (f *fixture) indexer(t *testing.T, tk core.SemanticTicket, e embeddings.Embedder) (*Indexer, *[]time.Duration) {
	t.Helper()
	ix := must(New(f.svc, tk, e))
	ix.Idle = time.Hour
	var slept []time.Duration
	ix.sleep = func(ctx context.Context, d time.Duration) error {
		if d == ix.Idle {
			return context.Canceled
		}
		if d > 0 {
			slept = append(slept, d)
		}
		return ctx.Err()
	}
	return ix, &slept
}

func onePass(t *testing.T, ix *Indexer) Status {
	t.Helper()
	if err := ix.Run(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	return ix.Status()
}

func TestNewRequiresExactProfile(t *testing.T) {
	f := setup(t)
	tk := f.activate(prof("m1", 4))
	if _, err := New(f.svc, tk, &fake{p: prof("m2", 4).Profile}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("model mismatch accepted: %v", err)
	}
	other := prof("m1", 4)
	other.Chunking = "markdown-v0"
	tk2 := f.activate(other)
	if _, err := New(f.svc, tk2, &fake{p: other.Profile}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("chunking mismatch accepted: %v", err)
	}
}

func TestIndexesSharedObjectsOnlyAndKeepsLocalSearch(t *testing.T) {
	f := setup(t)
	var docs []core.Object
	for i := range 5 {
		docs = append(docs, f.doc(core.TypeDocument, fmt.Sprintf("Gauge %d", i), fmt.Sprintf("calibration notes %d", i)))
	}
	f.doc(core.TypeNote, "Private", "secretword never leaves")
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	ix, _ := f.indexer(t, tk, e)
	ix.Scan = 2 // several pages
	st := onePass(t, ix)
	if st.Stored != 5 || st.Failed != 0 || st.Skipped != 0 || st.Passes != 1 {
		t.Fatalf("status %+v", st)
	}
	for _, s := range e.texts() {
		if strings.Contains(s, "secretword") || strings.Contains(s, "Private") {
			t.Fatal("note text sent to the provider")
		}
	}
	if f.pending(tk) != 0 {
		t.Fatal("work left after a pass")
	}
	hits := must(f.svc.SemanticSearch(f.ctx, f.owner, "alpha", tk.Profile, must(e.Embed(f.ctx, embeddings.Query, []string{"q"}))[0], 10))
	if len(hits) != 5 {
		t.Fatalf("semantic hits %d", len(hits))
	}
	res := must(f.svc.Search(f.ctx, f.owner, "alpha", "calibration", 0))
	if len(res.Results) != 5 {
		t.Fatalf("local search hits %d", len(res.Results))
	}
}

func TestCacheReuseDedupAndEdits(t *testing.T) {
	f := setup(t)
	body := "## Part\nsame text\n\n## Part\nsame text\n\n## Other\nunique"
	a := f.doc(core.TypeDocument, "Twin", body)
	f.doc(core.TypeDocument, "Twin", body) // identical passages: served from a's cache
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	ix, _ := f.indexer(t, tk, e)
	if st := onePass(t, ix); st.Stored != 2 {
		t.Fatalf("status %+v", st)
	}
	first := e.texts()
	if len(first) != len(slices.Compact(slices.Sorted(slices.Values(first)))) {
		t.Fatalf("duplicate texts embedded: %q", first)
	}
	if e.count() != 1 {
		t.Fatalf("calls %d, want 1 (second object fully cached)", e.count())
	}

	// Editing one section re-embeds only that passage.
	must(f.svc.UpdateObject(f.ctx, f.owner, "alpha", a.ID, "", 1, core.Draft{Title: "Twin", Body: strings.Replace(body, "unique", "edited", 1)}))
	ix, _ = f.indexer(t, tk, e)
	if st := onePass(t, ix); st.Stored != 1 {
		t.Fatalf("status %+v", st)
	}
	if got := e.texts()[len(first):]; len(got) != 1 || !strings.Contains(got[0], "edited") {
		t.Fatalf("re-embedded %q", got)
	}
}

func TestBatchCapacityAndStalenessBeforeEachBatch(t *testing.T) {
	f := setup(t)
	p := prof("big", 1<<16) // BatchCapacity 8
	var sb strings.Builder
	for i := range 10 {
		fmt.Fprintf(&sb, "## S%d\ntext %d\n\n", i, i)
	}
	d := f.doc(core.TypeDocument, "Many", sb.String())
	tk := f.activate(p)
	e := &fake{p: p.Profile}
	e.hook = func(ctx context.Context, call int, texts []string) error {
		if call == 1 { // the object is edited while its first batch is in flight
			must(f.svc.UpdateObject(f.ctx, f.owner, "alpha", d.ID, "", 1, core.Draft{Title: "Many", Body: "short"}))
		}
		return nil
	}
	ix, _ := f.indexer(t, tk, e)
	st := onePass(t, ix)
	if e.count() != 1 || st.Skipped != 1 || st.Stored != 0 {
		t.Fatalf("calls %d, status %+v: later batches of a stale revision were sent", e.count(), st)
	}

	// Next pass indexes the new revision; a fresh object uses full batches.
	e.hook = nil
	f.doc(core.TypeDocument, "Many2", sb.String())
	ix, _ = f.indexer(t, tk, e)
	if st := onePass(t, ix); st.Stored != 2 {
		t.Fatalf("status %+v", st)
	}
	if e.count() != 4 { // the edited revision in one batch, then 10+ passages in two
		t.Fatalf("calls %d, want 4", e.count())
	}
	for _, c := range e.calls {
		if len(c) > p.BatchCapacity() {
			t.Fatalf("batch of %d exceeds capacity", len(c))
		}
	}
	if f.pending(tk) != 0 {
		t.Fatal("work left")
	}
}

func TestRetryAfterAndBackoff(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "One", "first")
	f.doc(core.TypeDocument, "Two", "second")
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(_ context.Context, call int, _ []string) error {
		switch call {
		case 1:
			return &embeddings.Error{Kind: embeddings.RateLimited, Status: 429, RetryAfter: 7 * time.Second}
		case 2:
			return &embeddings.Error{Kind: embeddings.Transient, Status: 503}
		}
		return nil
	}
	ix, slept := f.indexer(t, tk, e)
	st := onePass(t, ix)
	if st.Stored != 2 || e.count() != 4 {
		t.Fatalf("calls %d, status %+v", e.count(), st)
	}
	// Retry-After wins over the first backoff; the second failure doubles it.
	if want := []time.Duration{7 * time.Second, 2 * time.Second}; !slices.Equal(*slept, want) {
		t.Fatalf("slept %v, want %v", *slept, want)
	}
}

func TestRetriesAreBoundedAndThrottleAcrossObjects(t *testing.T) {
	f := setup(t)
	for i := range 3 {
		f.doc(core.TypeDocument, fmt.Sprint("D", i), "body")
	}
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(context.Context, int, []string) error { return &embeddings.Error{Kind: embeddings.Transient} }
	ix, slept := f.indexer(t, tk, e)
	ix.MaxBackoff = 8 * time.Second
	st := onePass(t, ix)
	if st.Failed != 3 || e.count() != 9 {
		t.Fatalf("calls %d, status %+v", e.count(), st)
	}
	// Exponential and capped, carried from one object to the next.
	want := []time.Duration{1, 2, 4, 8, 8, 8, 8, 8}
	for i := range want {
		want[i] *= time.Second
	}
	if !slices.Equal(*slept, want) {
		t.Fatalf("slept %v, want %v", *slept, want)
	}
}

func TestPermanentErrorsDoNotBlockOthers(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Bad", "poison")
	f.doc(core.TypeDocument, "Good", "fine")
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(_ context.Context, _ int, texts []string) error {
		if strings.Contains(strings.Join(texts, ""), "poison") {
			return fmt.Errorf("upstream said poison: %w", &embeddings.Error{Kind: embeddings.Permanent, Status: 400})
		}
		return nil
	}
	ix, _ := f.indexer(t, tk, e)
	st := onePass(t, ix)
	if st.Stored != 1 || st.Failed != 1 || e.count() != 2 {
		t.Fatalf("calls %d, status %+v", e.count(), st)
	}
	if st.LastError != "permanent" {
		t.Fatalf("wrapped provider error was not sanitized: %q", st.LastError)
	}
	if f.pending(tk) != 1 {
		t.Fatal("failed object not left pending")
	}

	// An unclassified error is reported generically, never verbatim.
	e.hook = func(context.Context, int, []string) error { return errors.New("poison text leaked") }
	ix, _ = f.indexer(t, tk, e)
	ix.Attempts = 1
	if st := onePass(t, ix); strings.Contains(st.LastError, "poison") || st.LastError == "" {
		t.Fatalf("last error %q", st.LastError)
	}
}

func TestSupersededTicketStops(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *fixture)
	}{
		{"disable", func(f *fixture) { _ = f.svc.DisableSemantic(f.ctx, f.owner) }},
		{"switch model", func(f *fixture) { f.activate(prof("m2", 4)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.doc(core.TypeDocument, "One", "first")
			f.doc(core.TypeDocument, "Two", "second")
			tk := f.activate(prof("m1", 4))
			e := &fake{p: tk.Profile.Profile}
			ix, _ := f.indexer(t, tk, e)
			// Rate limited, then superseded during the backoff: the retry is never sent.
			e.hook = func(context.Context, int, []string) error {
				return &embeddings.Error{Kind: embeddings.RateLimited, RetryAfter: time.Minute}
			}
			sleep := ix.sleep
			ix.sleep = func(ctx context.Context, d time.Duration) error {
				if d == time.Minute {
					tc.change(f)
				}
				return sleep(ctx, d)
			}
			if err := ix.Run(context.Background()); !errors.Is(err, core.ErrStaleSemanticWork) {
				t.Fatalf("run: %v", err)
			}
			if e.count() != 1 {
				t.Fatalf("calls %d after the ticket was superseded", e.count())
			}
			// A new indexer for the old ticket stops before sending anything.
			ix, _ = f.indexer(t, tk, e)
			if err := ix.Run(context.Background()); !errors.Is(err, core.ErrStaleSemanticWork) || e.count() != 1 {
				t.Fatalf("run: %v, calls %d", err, e.count())
			}
		})
	}
}

func TestSupersededWhileStoring(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "One", "first")
	tk := f.activate(prof("m1", 4))
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(context.Context, int, []string) error {
		f.activate(prof("m2", 4))
		return nil
	}
	ix, _ := f.indexer(t, tk, e)
	if err := ix.Run(context.Background()); !errors.Is(err, core.ErrStaleSemanticWork) {
		t.Fatalf("run: %v", err)
	}
	if ix.Status().Stored != 0 {
		t.Fatal("stored under a superseded ticket")
	}
}

func TestCancelInFlightAndIdle(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "One", "first")
	tk := f.activate(prof("m1", 4))
	started := make(chan struct{})
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(ctx context.Context, _ int, _ []string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	ix := must(New(f.svc, tk, e))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- ix.Run(ctx) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if st := ix.Status(); st.Stored+st.Failed+st.Skipped != 0 {
		t.Fatalf("canceled request counted: %+v", st)
	}

	// A real idle sleep is canceled promptly too.
	e.hook = nil
	ix = must(New(f.svc, tk, e))
	ix.Idle = time.Hour
	ctx, cancel = context.WithCancel(context.Background())
	go func() { done <- ix.Run(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); !ix.Status().Idle; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never went idle")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if st := ix.Status(); st.Stored != 1 || st.Passes != 1 {
		t.Fatalf("status %+v", st)
	}
}

func TestRestartResumes(t *testing.T) {
	f := setup(t)
	for i := range 4 {
		f.doc(core.TypeDocument, fmt.Sprint("D", i), fmt.Sprint("body ", i))
	}
	tk := f.activate(prof("m1", 4))
	ctx, cancel := context.WithCancel(context.Background())
	e := &fake{p: tk.Profile.Profile}
	e.hook = func(_ context.Context, call int, _ []string) error {
		if call == 3 {
			cancel() // interrupted while the third object is in flight
			return ctx.Err()
		}
		return nil
	}
	ix := must(New(f.svc, tk, e))
	if err := ix.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	before := e.texts()

	f.open(t) // restart
	if again, ok, err := f.svc.SemanticState(f.ctx); err != nil || !ok || again != tk {
		t.Fatalf("ticket after restart: %+v %v %v", again, ok, err)
	}
	e2 := &fake{p: tk.Profile.Profile}
	ix, _ = f.indexer(t, tk, e2)
	if st := onePass(t, ix); st.Stored != 2 {
		t.Fatalf("status %+v", st)
	}
	for _, s := range e2.texts() {
		if slices.Contains(before[:2], s) {
			t.Fatalf("stored passage re-embedded: %q", s)
		}
	}
	if f.pending(tk) != 0 {
		t.Fatal("work left")
	}
}
