package semantic

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// The Manager owns the semantic lifecycle of the server: which embedding profile is active
// for all projects, the one indexer that embeds their passages and the queries sent to its
// provider. Changes are serialized and drain all provider work of the previous profile
// before the stored setting changes, so a disabled or replaced provider receives no
// further calls. The owner sets the profiles up (profiles.go) and they are stored with their
// keys; the manager never reports a key and never substitutes one profile for another.

// States reported by Status.
const (
	StateDisabled    = "disabled"
	StateActive      = "active"
	StateUnavailable = "unavailable" // the stored profile is not in the catalog, or could not be loaded
)

// TestSample is the fixed, nonsensitive text sent when the owner tests a profile.
const TestSample = "Cellar semantic search connection test."

var (
	// ErrUnavailable means semantic search cannot serve this request now; the caller
	// should fall back to local search. It never carries provider details.
	ErrUnavailable = errors.New("semantic: search unavailable")
	// ErrClosed means the manager has shut down.
	ErrClosed = errors.New("semantic: manager closed")
	// ErrUnknownProfile names no profile in the catalog.
	ErrUnknownProfile = fmt.Errorf("%w: unknown embedding profile", core.ErrNotFound)
	// ErrNotTested means the profile has no successful test since it
	// was last activated or failed.
	ErrNotTested = fmt.Errorf("%w: test the embedding profile before activating it", core.ErrConflict)
	// ErrTestFailed means the provider failed the sample; Status gives the category.
	ErrTestFailed = errors.New("semantic: embedding profile test failed")
	// ErrSuperseded means a disable canceled the test.
	ErrSuperseded = fmt.Errorf("%w: semantic search was disabled during the test", core.ErrConflict)
)

// TestFailure carries the sanitized result of one specific sample request.
// A later test can change Status before the first caller receives its response.
type TestFailure struct{ Category string }

func (e *TestFailure) Error() string { return ErrTestFailed.Error() + ": " + e.Category }
func (e *TestFailure) Unwrap() error { return ErrTestFailed }

// ProfileStatus is the nonsecret description of one catalog profile.
type ProfileStatus struct {
	Name string `json:"name"`
	embeddings.Profile
	HasKey   bool   `json:"has_key"`
	Tested   bool   `json:"tested"`              // a test passed and has not been used by an activation yet
	LastTest string `json:"last_test,omitempty"` // "ok" or an error category
}

// ServerStatus is the nonsecret semantic state, the same for every project.
type ServerStatus struct {
	State      string          `json:"state"`
	Active     string          `json:"active,omitempty"` // profile name while active
	Generation int64           `json:"generation,omitempty"`
	Indexer    *Status         `json:"indexer,omitempty"`
	LastSearch string          `json:"last_search,omitempty"` // error category of the last failed query
	Profiles   []ProfileStatus `json:"profiles"`
}

type entry struct {
	name   string
	prof   embeddings.Profile // captured once; an entry is replaced, never changed
	emb    embeddings.Embedder
	stored core.EmbeddingProfile // zero for a profile given to NewManager
}

// runtime is one active ticket: its indexer and every in-flight query. stop cancels and
// drains them all.
type runtime struct {
	e      *entry
	ticket core.SemanticTicket
	ix     *Indexer
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (rt *runtime) enter() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		return false
	}
	rt.wg.Add(1)
	return true
}

func (rt *runtime) stop() {
	rt.mu.Lock()
	rt.closed = true
	rt.mu.Unlock()
	rt.cancel()
	rt.wg.Wait()
}

// setting is the server's semantic setting. Its fields but lock are guarded by Manager.mu.
type setting struct {
	lock       chan struct{}      // serializes changes; a channel so waiting honors contexts
	epoch      uint64             // bumped by Disable; a test begun in an older epoch grants nothing
	cancelTest context.CancelFunc // cancels the running test, if any
	state      string
	ticket     core.SemanticTicket // when active or unavailable with a stored ticket
	rt         *runtime
	tested     map[string]bool
	lastTest   map[string]string
	lastSearch string
}

// Manager runs semantic search for all projects. Create it with NewManager, call Start
// once, and Close on shutdown. Its methods are safe for concurrent use.
type Manager struct {
	svc *core.Service

	ctx    context.Context // canceled by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup // every public call in progress and background resync

	mu     sync.Mutex
	closed bool
	set    setting
	// catalog is sorted by name. It changes with both the change lock and mu held, and
	// always to a new slice, so either one is enough to read it.
	catalog []*entry

	// configure, when set, adjusts each new indexer before it runs (tests).
	configure func(*Indexer)
	// beforeCheck, when set, runs in Search before the last access check (tests).
	beforeCheck func()
}

// NewManager validates catalog, the profiles available besides those the owner stores,
// which Start loads: unique nonblank names, valid credential-free profiles and no two names
// for the same profile. Each embedder's Profile must not change afterwards.
func NewManager(svc *core.Service, catalog map[string]embeddings.Embedder) (*Manager, error) {
	m := &Manager{svc: svc, set: setting{lock: make(chan struct{}, 1), state: StateDisabled, tested: map[string]bool{}, lastTest: map[string]string{}}}
	seen := map[embeddings.Profile]string{}
	for name, emb := range catalog {
		if emb == nil || strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return nil, fmt.Errorf("semantic: profile %q needs a trimmed name and an embedder", name)
		}
		p := emb.Profile()
		u, err := url.Parse(p.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			p.BatchCapacity() == 0 || strings.TrimSpace(p.Provider) == "" || strings.TrimSpace(p.Model) == "" || strings.TrimSpace(p.Preprocessing) == "" {
			return nil, fmt.Errorf("semantic: profile %q is invalid", name)
		}
		if other, dup := seen[p]; dup {
			return nil, fmt.Errorf("semantic: profiles %q and %q are the same vector space", min(name, other), max(name, other))
		}
		seen[p] = name
		m.catalog = append(m.catalog, &entry{name: name, prof: p, emb: emb})
	}
	slices.SortFunc(m.catalog, func(a, b *entry) int { return strings.Compare(a.name, b.name) })
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

// Start loads the stored profiles and restores the active ticket when its exact profile is in the catalog. A
// ticket whose profile is missing or changed leaves semantic search unavailable, with no
// worker, until the owner activates a profile or disables it. It returns an error only
// when stored profiles or the ticket cannot be read; local search is unaffected either way.
func (m *Manager) Start(ctx context.Context) error {
	if !m.enter() {
		return ErrClosed
	}
	defer m.wg.Done()
	release, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	m.mu.Lock()
	running := m.set.rt != nil // already loaded by a concurrent change
	m.mu.Unlock()
	if running {
		return nil
	}
	err = m.loadProfiles(ctx)
	return errors.Join(err, m.load(ctx))
}

// Close cancels and drains all indexing, queries and changes, then returns. Later calls
// return ErrClosed or ErrUnavailable. It is idempotent.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	rt := m.set.rt
	m.set.rt = nil
	m.mu.Unlock()
	m.cancel()
	if rt != nil {
		rt.stop()
	}
	m.wg.Wait()
}

func (m *Manager) enter() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.wg.Add(1)
	return true
}

// merged returns a context canceled with ctx or with stop.
func merged(ctx, stop context.Context) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancel(ctx)
	after := context.AfterFunc(stop, cancel)
	return c, func() { after(); cancel() }
}

// lock takes the change lock.
func (m *Manager) lock(ctx context.Context) (func(), error) {
	select {
	case m.set.lock <- struct{}{}:
		return func() { <-m.set.lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.ctx.Done():
		return nil, ErrClosed
	}
}

// begin admits an owner change and returns a context canceled by Close, with the change
// lock held until the returned function runs. pre, when set, runs with Manager.mu held
// before waiting for the lock.
func (m *Manager) begin(ctx context.Context, actor core.Principal, pre func()) (context.Context, func(), error) {
	if !actor.IsOwner() {
		return nil, nil, core.ErrForbidden
	}
	if !m.enter() {
		return nil, nil, ErrClosed
	}
	if pre != nil {
		m.mu.Lock()
		pre()
		m.mu.Unlock()
	}
	ctx, cancel := merged(ctx, m.ctx)
	release, err := m.lock(ctx)
	if err != nil {
		cancel()
		m.wg.Done()
		if m.ctx.Err() != nil {
			err = ErrClosed
		}
		return nil, nil, err
	}
	return ctx, func() { release(); cancel(); m.wg.Done() }, nil
}

// stopLocked drains the runtime. The caller holds the change lock.
func (m *Manager) stopLocked() {
	m.mu.Lock()
	rt := m.set.rt
	m.set.rt = nil
	m.mu.Unlock()
	if rt != nil {
		rt.stop()
	}
}

func (m *Manager) match(t core.SemanticTicket) *entry {
	if t.Profile.Chunking != core.ChunkingVersion {
		return nil
	}
	for _, e := range m.catalog {
		if e.prof == t.Profile.Profile {
			return e
		}
	}
	return nil
}

func (m *Manager) entry(name string) *entry {
	for _, e := range m.catalog {
		if e.name == name {
			return e
		}
	}
	return nil
}

// load reads the stored ticket and starts its runtime when the exact profile
// is in the catalog. The caller holds the change lock and has stopped any runtime.
func (m *Manager) load(ctx context.Context) error {
	// Reread without cancellation so an interrupted change cannot leave the state unknown.
	t, ok, err := m.svc.SemanticState(context.WithoutCancel(ctx))
	m.mu.Lock()
	defer m.mu.Unlock()
	p := &m.set
	p.ticket, p.lastSearch = core.SemanticTicket{}, ""
	switch {
	case err != nil:
		p.state = StateUnavailable
		return err
	case !ok:
		p.state = StateDisabled
		return nil
	}
	p.ticket, p.state = t, StateUnavailable
	e := m.match(t)
	if e == nil || m.closed {
		return nil
	}
	ix, err := New(m.svc, t, e.emb)
	if err != nil {
		return nil // the embedder no longer reports its catalog profile
	}
	if m.configure != nil {
		m.configure(ix)
	}
	rt := &runtime{e: e, ticket: t, ix: ix}
	rt.ctx, rt.cancel = context.WithCancel(m.ctx)
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		if err := ix.Run(rt.ctx); errors.Is(err, core.ErrStaleSemanticWork) {
			m.resync(rt) // changed outside this manager
		}
	}()
	p.rt, p.state = rt, StateActive
	return nil
}

// resync reloads the setting in the background if rt is still its runtime.
func (m *Manager) resync(rt *runtime) {
	if !m.enter() {
		return
	}
	go func() {
		defer m.wg.Done()
		release, err := m.lock(m.ctx)
		if err != nil {
			return
		}
		defer release()
		m.mu.Lock()
		current := m.set.rt == rt
		m.mu.Unlock()
		if current {
			m.stopLocked()
			m.load(m.ctx)
		}
	}()
}

// Status returns the semantic state and the catalog's profiles. Owner only.
func (m *Manager) Status(_ context.Context, actor core.Principal) (ServerStatus, error) {
	if !actor.IsOwner() {
		return ServerStatus{}, core.ErrForbidden
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := &m.set
	st := ServerStatus{State: p.state, LastSearch: p.lastSearch, Profiles: []ProfileStatus{}}
	if p.state != StateDisabled {
		st.Generation = p.ticket.Generation
	}
	if p.rt != nil {
		ix := p.rt.ix.Status()
		st.Active, st.Indexer = p.rt.e.name, &ix
	}
	for _, e := range m.catalog {
		st.Profiles = append(st.Profiles, ProfileStatus{Name: e.name, Profile: e.prof, HasKey: e.stored.APIKey != "", Tested: p.tested[e.name], LastTest: p.lastTest[e.name]})
	}
	return st, nil
}

// Test sends TestSample to the named profile as a passage and as a query and checks the
// vectors. Starting a test withdraws any earlier approval of the profile; success allows
// one activation of it. A Disable cancels a running or
// queued test, which then returns ErrSuperseded and approves nothing. Owner only.
func (m *Manager) Test(ctx context.Context, actor core.Principal, name string) error {
	p := &m.set
	var epoch uint64
	ctx, release, err := m.begin(ctx, actor, func() {
		epoch = p.epoch
		delete(p.tested, name)
	})
	if err != nil {
		return err
	}
	defer release()
	e := m.entry(name)
	if e == nil {
		return ErrUnknownProfile
	}
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	superseded := p.epoch != epoch
	if !superseded {
		// A previous test of this profile may have succeeded while we waited.
		delete(p.tested, name)
		p.cancelTest = cancel
	}
	m.mu.Unlock()
	if superseded {
		return ErrSuperseded
	}
	result := "ok"
	for _, purpose := range []embeddings.Purpose{embeddings.Passage, embeddings.Query} {
		if _, err := embedOne(tctx, e, purpose, TestSample); err != nil {
			result = errorCategory(err)
			break
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p.cancelTest = nil
	switch {
	case ctx.Err() != nil:
		return m.canceled(ctx)
	case p.epoch != epoch || tctx.Err() != nil:
		return ErrSuperseded
	}
	p.tested[name], p.lastTest[name] = result == "ok", result
	if result != "ok" {
		return &TestFailure{Category: result}
	}
	return nil
}

func (m *Manager) canceled(ctx context.Context) error {
	if m.ctx.Err() != nil {
		return ErrClosed
	}
	return ctx.Err()
}

// Activate makes the named, freshly tested profile the active one for every project. It drains
// the previous profile's indexer and queries first. Activating the active profile again
// is a no-op. Owner only.
func (m *Manager) Activate(ctx context.Context, actor core.Principal, name string) error {
	p := &m.set
	ctx, release, err := m.begin(ctx, actor, nil)
	if err != nil {
		return err
	}
	defer release()
	e := m.entry(name)
	if e == nil {
		return ErrUnknownProfile
	}
	m.mu.Lock()
	active := p.rt != nil && p.rt.e == e
	tested := p.tested[name]
	if !active && tested {
		delete(p.tested, name)
	}
	m.mu.Unlock()
	if active {
		return nil
	}
	if !tested {
		return ErrNotTested
	}
	m.stopLocked()
	_, err = m.svc.ActivateSemantic(ctx, actor, core.SemanticProfile{Profile: e.prof, Chunking: core.ChunkingVersion})
	if lerr := m.load(ctx); err == nil {
		err = lerr
	}
	return err
}

// Disable cancels running and queued tests, stops the indexer and queries, then disables
// semantic search and withdraws unused test approvals. It returns once no provider call is
// in flight. Disabling it again is a no-op. Owner only.
func (m *Manager) Disable(ctx context.Context, actor core.Principal) error {
	p := &m.set
	ctx, release, err := m.begin(ctx, actor, func() {
		p.epoch++
		if p.cancelTest != nil {
			p.cancelTest() // the test holds the change lock until its call drains
		}
	})
	if err != nil {
		return err
	}
	defer release()
	m.stopLocked()
	err = m.svc.DisableSemantic(ctx, actor)
	if err == nil {
		m.mu.Lock()
		clear(p.tested)
		m.mu.Unlock()
	}
	if lerr := m.load(ctx); err == nil {
		err = lerr
	}
	return err
}

var _ core.SemanticRanker = (*Manager)(nil)

// Search ranks the project's shared objects against query with the active profile, for
// hybrid retrieval. Access errors from resolving projectRef and invalid input are
// returned as core errors; every other failure, including no active profile, a
// provider error, a profile switch during the call or shutdown, is ErrUnavailable so the
// caller can fall back to local search. Results are never from a superseded profile.
func (m *Manager) Search(ctx context.Context, actor core.Principal, projectRef, query string, k int) ([]core.SemanticHit, error) {
	if k < 1 || k > core.MaxSemanticResults {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", core.ErrInvalid, core.MaxSemanticResults)
	}
	if strings.TrimSpace(query) == "" || len(query) > embeddings.MaxTextBytes || !utf8.ValidString(query) {
		return nil, fmt.Errorf("%w: query must be non-blank UTF-8 of at most %d bytes", core.ErrInvalid, embeddings.MaxTextBytes)
	}
	if !m.enter() {
		return nil, ErrUnavailable
	}
	defer m.wg.Done()
	proj, err := m.svc.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	p := &m.set
	rt := p.rt
	m.mu.Unlock()
	if rt == nil || !rt.enter() {
		return nil, ErrUnavailable
	}
	defer rt.wg.Done()
	rctx, cancel := merged(ctx, rt.ctx)
	defer cancel()

	unavailable := func(category string) ([]core.SemanticHit, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if category != "" {
			m.mu.Lock()
			if p.rt == rt {
				p.lastSearch = category
			}
			m.mu.Unlock()
		}
		return nil, ErrUnavailable
	}
	// Recheck access and the exact ticket at one snapshot right before sending, so a
	// query never reaches a provider for a revoked actor or a replaced profile.
	if m.beforeCheck != nil {
		m.beforeCheck()
	}
	switch err := m.svc.CheckSemanticTicket(rctx, actor, proj.ID, rt.ticket); {
	case errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrForbidden):
		return nil, core.ErrNotFound
	case errors.Is(err, core.ErrStaleSemanticWork):
		m.resync(rt)
		return unavailable("")
	case err != nil:
		return unavailable("")
	}
	v, err := embedOne(rctx, rt.e, embeddings.Query, query)
	if err != nil {
		if rctx.Err() != nil {
			return unavailable("")
		}
		return unavailable(errorCategory(err))
	}
	// SemanticSearch rechecks the actor's access and the active profile at one snapshot.
	hits, err := m.svc.SemanticSearch(rctx, actor, proj.ID, rt.ticket.Profile, v, k)
	switch {
	case errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrForbidden):
		return nil, core.ErrNotFound
	case err != nil:
		return unavailable("")
	case rt.ctx.Err() != nil: // switched, disabled or closed while ranking
		return unavailable("")
	}
	return hits, nil
}

// embedOne embeds text and validates the single vector against e's profile.
func embedOne(ctx context.Context, e *entry, purpose embeddings.Purpose, text string) ([]float32, error) {
	vs, err := e.emb.Embed(ctx, purpose, []string{text})
	if err != nil {
		var ce *embeddings.Error
		if !errors.As(err, &ce) && !errors.Is(err, embeddings.ErrInvalidInput) {
			err = errEmbedder // unclassified errors may carry anything
		}
		return nil, err
	}
	if len(vs) != 1 || len(vs[0]) != e.prof.Dimensions {
		return nil, errCount
	}
	var norm float64
	for _, f := range vs[0] {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, errCount
		}
		norm += float64(f) * float64(f)
	}
	if norm == 0 {
		return nil, errCount
	}
	return vs[0], nil
}
