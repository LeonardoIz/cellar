// Package semantic runs the background indexer that embeds the passages of every
// project's shared objects under the active semantic ticket. A lifecycle manager
// starts one Indexer for the active ticket and cancels it when the ticket changes,
// semantic search is disabled or the server stops. Nothing here reads configuration or keys:
// the manager injects an embeddings.Embedder built for the ticket's profile.
package semantic

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// ErrMismatch means the embedder's profile or this build's chunking version is not
// the ticket's, so its vectors would belong to another space.
var ErrMismatch = errors.New("semantic: embedder profile or chunking version does not match the ticket")

var (
	errCount    = errors.New("semantic: embedder returned the wrong number of vectors")
	errEmbedder = errors.New("semantic: embedder failed") // replaces unclassified errors, which may carry anything
)

// Status is a nonsecret summary of an indexer's progress since it started. LastError
// never holds passage text or credentials.
type Status struct {
	Passes    int    `json:"passes"`  // completed passes over every project
	Stored    int    `json:"stored"`  // objects whose passages were stored
	Skipped   int    `json:"skipped"` // objects edited, removed or replaced while being indexed
	Failed    int    `json:"failed"`  // objects left for a later pass after an error
	Idle      bool   `json:"idle"`
	LastError string `json:"last_error,omitempty"` // error category, never a provider message
}

// Keep status independent of error messages, including wrappers that may quote input.
func errorCategory(err error) string {
	var e *embeddings.Error
	if errors.As(err, &e) {
		switch e.Kind {
		case embeddings.RateLimited, embeddings.Transient, embeddings.Permanent:
			return string(e.Kind)
		}
	}
	switch {
	case errors.Is(err, embeddings.ErrInvalidInput):
		return "invalid_input"
	case errors.Is(err, errCount):
		return "invalid_response"
	case errors.Is(err, errEmbedder):
		return "provider_failed"
	default:
		return "indexing_failed"
	}
}

// Indexer embeds pending passages of every project under one ticket. Set the exported
// fields before Run; New fills defaults. An Indexer runs once at a time.
type Indexer struct {
	Scan       int           // objects scanned per PendingSemantic page
	Idle       time.Duration // pause between passes
	MinBackoff time.Duration // first delay after a failed request
	MaxBackoff time.Duration // cap on the exponential delay; a provider's Retry-After may exceed it
	Attempts   int           // requests per batch for rate limits and transient errors

	svc   *core.Service
	emb   embeddings.Embedder
	t     core.SemanticTicket
	sleep func(context.Context, time.Duration) error

	// delay is waited before the next request of any object, so a struggling provider
	// is not hammered by moving on to the next object; streak counts failed requests
	// since the last success and drives the exponential backoff.
	delay  time.Duration
	streak int

	mu sync.Mutex
	st Status
}

// New returns an indexer for t that embeds with emb. emb's profile and
// core.ChunkingVersion must match t's profile exactly.
func New(svc *core.Service, t core.SemanticTicket, emb embeddings.Embedder) (*Indexer, error) {
	if t.Profile.BatchCapacity() == 0 || emb.Profile() != t.Profile.Profile || t.Profile.Chunking != core.ChunkingVersion {
		return nil, ErrMismatch
	}
	return &Indexer{Scan: 100, Idle: time.Minute, MinBackoff: time.Second, MaxBackoff: 5 * time.Minute, Attempts: 3,
		svc: svc, emb: emb, t: t, sleep: sleepCtx}, nil
}

// Status returns a snapshot of the indexer's progress. It is safe to call while Run runs.
func (ix *Indexer) Status() Status {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.st
}

func (ix *Indexer) update(f func(*Status)) {
	ix.mu.Lock()
	f(&ix.st)
	ix.mu.Unlock()
}

// Run indexes every project in passes until ctx is canceled, returning ctx's error, or
// until the ticket is superseded, returning core.ErrStaleSemanticWork. A pass resumes
// from whatever passages are already stored, so a restarted indexer repeats no work.
func (ix *Indexer) Run(ctx context.Context) error {
	for {
		err := ix.pass(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, core.ErrStaleSemanticWork) {
			return err
		}
		ix.update(func(s *Status) {
			s.Passes++
			s.Idle = true
			if err != nil {
				s.LastError = errorCategory(err)
			}
		})
		if err := ix.sleep(ctx, ix.Idle); err != nil {
			return err
		}
		ix.delay = max(0, ix.delay-ix.Idle)
		ix.update(func(s *Status) { s.Idle = false })
	}
}

// pass walks every object once in bounded pages. It returns ErrStaleSemanticWork only
// for a superseded ticket.
func (ix *Indexer) pass(ctx context.Context) error {
	var cur core.SemanticCursor
	for {
		work, next, done, err := ix.svc.PendingSemantic(ctx, ix.t, cur, ix.Scan)
		if err != nil {
			return err
		}
		for _, w := range work {
			if err := ix.object(ctx, w); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
		cur = next
	}
}

// object indexes w and records the outcome. It returns only ctx's error or
// ErrStaleSemanticWork for a superseded ticket; any other failure leaves w for a
// later pass.
func (ix *Indexer) object(ctx context.Context, w core.SemanticWork) error {
	err := ix.index(ctx, w)
	switch {
	case err == nil:
		ix.update(func(s *Status) { s.Stored++ })
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, core.ErrStaleSemanticWork) || errors.Is(err, core.ErrNotFound):
		// Core reports a superseded ticket and a stale object alike; tell them apart.
		t, ok, serr := ix.svc.SemanticState(ctx)
		if serr == nil && (!ok || t != ix.t) {
			return core.ErrStaleSemanticWork
		}
		ix.update(func(s *Status) { s.Skipped++ })
	default:
		ix.update(func(s *Status) { s.Failed++; s.LastError = errorCategory(err) })
	}
	return nil
}

// index prepares, embeds and stores one object. Only one object's texts and vectors
// are held at a time, and both are bounded by core.MaxObjectPassages.
func (ix *Indexer) index(ctx context.Context, w core.SemanticWork) error {
	chunks, err := ix.svc.PrepareSemanticWork(ctx, ix.t, w)
	if err != nil {
		return err
	}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	missing, err := ix.svc.UncachedPassages(ctx, ix.t, texts)
	if err != nil {
		return err
	}
	vectors := map[string][]float32{}
	var todo []string // distinct uncached texts, in order
	for _, i := range missing {
		if _, ok := vectors[texts[i]]; !ok {
			vectors[texts[i]] = nil
			todo = append(todo, texts[i])
		}
	}
	for n := ix.t.Profile.BatchCapacity(); len(todo) > 0; {
		batch := todo[:min(n, len(todo))]
		todo = todo[len(batch):]
		vs, err := ix.embed(ctx, w, batch)
		if err != nil {
			return err
		}
		for i, v := range vs {
			vectors[batch[i]] = v
		}
	}
	// Store everything in one transaction, or nothing: a cached text gets a nil vector.
	ps := make([]core.SemanticPassage, len(texts))
	for i, s := range texts {
		ps[i] = core.SemanticPassage{Text: s, Vector: vectors[s]}
	}
	return ix.svc.StoreObjectPassages(ctx, ix.t, w.ObjectID, w.Revision, ps)
}

// embed sends one batch for w, retrying rate limits and transient failures up to
// Attempts times. Before every request it waits out the pending delay and rechecks
// the ticket and w's revision, so nothing stale or superseded is ever sent.
func (ix *Indexer) embed(ctx context.Context, w core.SemanticWork, batch []string) ([][]float32, error) {
	for attempt := 1; ; attempt++ {
		if err := ix.sleep(ctx, ix.delay); err != nil {
			return nil, err
		}
		ix.delay = 0
		stale, err := ix.svc.StaleSemanticWork(ctx, ix.t, []core.SemanticWork{w})
		if err != nil {
			return nil, err
		}
		if len(stale) > 0 {
			return nil, core.ErrStaleSemanticWork
		}
		vs, err := ix.emb.Embed(ctx, embeddings.Passage, batch)
		if err == nil && len(vs) != len(batch) {
			err = errCount
		}
		if err == nil {
			ix.streak = 0
			return vs, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var e *embeddings.Error
		classified := errors.As(err, &e)
		permanent := errors.Is(err, errCount) || errors.Is(err, embeddings.ErrInvalidInput) || classified && e.Kind == embeddings.Permanent
		if !classified && !permanent {
			err = errEmbedder
		}
		// Every failure, permanent ones included, slows the next request, so a revoked
		// key or a broken endpoint costs one request per object at a falling rate.
		ix.streak++
		ix.delay = ix.backoff()
		if classified {
			ix.delay = max(ix.delay, e.RetryAfter)
		}
		if permanent || attempt >= ix.Attempts {
			return nil, err
		}
		ix.update(func(s *Status) { s.LastError = errorCategory(err) })
	}
}

// backoff doubles MinBackoff for each consecutive failure, up to MaxBackoff.
func (ix *Indexer) backoff() time.Duration {
	d := ix.MinBackoff << min(ix.streak-1, 30)
	if d <= 0 || d > ix.MaxBackoff {
		return ix.MaxBackoff
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
