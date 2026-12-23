package semantic

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// MaxProfiles bounds the profiles the owner can store.
const MaxProfiles = 32

var profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

var (
	errProfileActive = fmt.Errorf("%w: this profile is active; switch to another one or disable semantic search first", core.ErrConflict)
	errSameSpace     = fmt.Errorf("%w: another profile already has this provider, address, model and dimensions", core.ErrConflict)
	errTooMany       = fmt.Errorf("%w: at most %d embedding profiles are allowed", core.ErrConflict, MaxProfiles)
)

// newEmbedder builds the adapter of p without contacting its provider. Its errors never
// carry the key or the address.
func newEmbedder(p core.EmbeddingProfile) (embeddings.Embedder, error) {
	if p.Dimensions < 0 {
		return nil, errors.New("dimensions must be positive")
	}
	switch p.Provider {
	case "gemini":
		return embeddings.NewGemini(embeddings.GeminiConfig{APIKey: p.APIKey, BaseURL: p.Endpoint, Model: p.Model, Dimensions: p.Dimensions})
	case "openai-compatible":
		return embeddings.NewOpenAI(embeddings.OpenAIConfig{APIKey: p.APIKey, BaseURL: p.Endpoint, Model: p.Model,
			Dimensions: p.Dimensions, SendDimensions: p.SendDimensions})
	}
	return nil, errors.New(`provider must be "gemini" or "openai-compatible"`)
}

// newEntry builds the catalog entry of p, with p's defaults filled in and its address canonical.
func newEntry(p core.EmbeddingProfile) (*entry, error) {
	emb, err := newEmbedder(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", core.ErrInvalid, strings.TrimPrefix(err.Error(), "embeddings: "))
	}
	prof := emb.Profile()
	p.Endpoint, p.Model, p.Dimensions, p.SendDimensions = prof.Endpoint, prof.Model, prof.Dimensions, prof.RequestDimensions
	return &entry{name: p.Name, prof: prof, emb: emb, stored: p}, nil
}

// loadProfiles adds the stored profiles to the catalog. The caller holds the change lock.
// A profile this build does not accept is left out and reported; the others still load.
func (m *Manager) loadProfiles(ctx context.Context) error {
	ps, err := m.svc.EmbeddingProfiles(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range ps {
		e, err := newEntry(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("embedding profile %q: %w", p.Name, err))
			continue
		}
		m.replace(p.Name, e)
	}
	return errors.Join(errs...)
}

// replace swaps the catalog entry called name for e, or removes it when e is nil, and
// forgets its tests. The caller holds the change lock.
func (m *Manager) replace(name string, e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := slices.DeleteFunc(slices.Clone(m.catalog), func(x *entry) bool { return x.name == name })
	if e != nil {
		next = append(next, e)
		slices.SortFunc(next, func(a, b *entry) int { return strings.Compare(a.name, b.name) })
	}
	m.catalog = next
	delete(m.set.tested, name)
	delete(m.set.lastTest, name)
}

// isActive reports whether e is the running profile. The caller holds the change lock.
func (m *Manager) isActive(e *entry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e != nil && m.set.rt != nil && m.set.rt.e == e
}

// SaveProfile creates the profile named p.Name or replaces it, without contacting its
// provider, and withdraws its test approval. An empty key keeps the stored one while the
// provider and address stay the same, so a key never goes to an address it was not entered
// for. The active profile accepts only another key; it then resumes with its stored
// vectors. Owner only.
func (m *Manager) SaveProfile(ctx context.Context, actor core.Principal, p core.EmbeddingProfile) error {
	ctx, release, err := m.begin(ctx, actor, nil)
	if err != nil {
		return err
	}
	defer release()
	if !profileName.MatchString(p.Name) {
		return fmt.Errorf("%w: a profile name has 1 to 64 lowercase letters, digits, dots, hyphens or underscores and starts with a letter or digit", core.ErrInvalid)
	}
	old := m.entry(p.Name)
	if old == nil && len(m.catalog) >= MaxProfiles {
		return errTooMany
	}
	p.APIKey = strings.TrimSpace(p.APIKey)
	kept := p.APIKey == "" && old != nil && old.stored.APIKey != ""
	if kept {
		p.APIKey = old.stored.APIKey
	}
	e, err := newEntry(p)
	if err != nil {
		return err
	}
	if kept && (e.prof.Provider != old.prof.Provider || e.prof.Endpoint != old.prof.Endpoint) {
		return fmt.Errorf("%w: enter the API key again to use it with another provider or address", core.ErrInvalid)
	}
	for _, x := range m.catalog {
		if x.name != p.Name && x.prof == e.prof {
			return errSameSpace
		}
	}
	active := m.isActive(old)
	m.mu.Lock()
	unavailable := m.set.state == StateUnavailable // e may be the profile it misses
	m.mu.Unlock()
	if active && e.prof != old.prof {
		return errProfileActive
	}
	if err := m.svc.SaveEmbeddingProfile(ctx, actor, e.stored); err != nil {
		return err
	}
	if active {
		m.stopLocked()
	}
	m.replace(p.Name, e)
	if active || unavailable {
		return m.load(ctx)
	}
	return nil
}

// DeleteProfile removes a profile and its key, unless it is active. Owner only.
func (m *Manager) DeleteProfile(ctx context.Context, actor core.Principal, name string) error {
	ctx, release, err := m.begin(ctx, actor, nil)
	if err != nil {
		return err
	}
	defer release()
	e := m.entry(name)
	if e == nil {
		return ErrUnknownProfile
	}
	if m.isActive(e) {
		return errProfileActive
	}
	if err := m.svc.DeleteEmbeddingProfile(ctx, actor, name); err != nil {
		return err
	}
	m.replace(name, nil)
	return nil
}
