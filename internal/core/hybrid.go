package core

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// Hybrid retrieval combines FTS5 with an optional semantic ranker. The ranker runs
// first under a short child timeout; any failure other than an access error or the
// caller's own cancellation leaves the FTS5 results alone. Afterwards access, FTS5 and
// semantic eligibility are read at one fresh snapshot. Semantic hits are trusted for
// nothing but object, revision and passage: each is kept only while that revision is
// current, live and shared in the project.

// ModeSemantic is reported in search_modes when semantic hits contributed results.
const ModeSemantic = "semantic"

// DefaultSemanticTimeout bounds how long retrieval waits for a semantic ranker before
// answering from FTS5 alone.
const DefaultSemanticTimeout = 1500 * time.Millisecond

// rrfK is the usual reciprocal rank fusion constant: ranks past the first few count
// for little, so neither list dominates by its length.
const rrfK = 60

// SemanticRanker ranks a project's shared objects against query text, best first, at
// most k of them. It returns ErrNotFound or ErrForbidden when actor cannot access the
// project; any other error means semantic search is unavailable for this call.
// semantic.Manager implements it.
type SemanticRanker interface {
	Search(ctx context.Context, actor Principal, projectRef, query string, k int) ([]SemanticHit, error)
}

// HybridSearch is Search with results of r fused in by reciprocal rank. A nil r is
// Search. It reports ModeSemantic only when a semantic hit is among the results.
func (s *Service) HybridSearch(ctx context.Context, actor Principal, projectRef, query string, limit int, r SemanticRanker) (SearchResult, error) {
	return s.search(ctx, actor, projectRef, query, limit, r)
}

// HybridContext is Context with r's results fused into the task ranking. A nil r is
// Context. Blank tasks and budgets below the minimum payload never reach r.
func (s *Service) HybridContext(ctx context.Context, actor Principal, projectRef, task string, maxTokens int, r SemanticRanker) (json.RawMessage, error) {
	return s.context(ctx, actor, projectRef, task, maxTokens, r)
}

func (s *Service) semanticTimeout() time.Duration {
	if s.rankTimeout > 0 {
		return s.rankTimeout
	}
	return DefaultSemanticTimeout
}

// rank waits for r's hits for query, at most k, under the semantic timeout, then at one
// read snapshot rechecks actor's access, runs FTS5 for phrases joined by op and keeps
// the semantic hits still fresh. Local reads come after provider work so neither list
// reflects state older than the other, and no transaction is held while r runs. ok is
// false when r is nil, failed or timed out; the error is an access error, ctx's own
// cancellation or a local failure.
func (s *Service) rank(ctx context.Context, r SemanticRanker, actor Principal, projectID, query string, phrases []string, op string, k int) (fts []SearchHit, sem []rankedHit, ok bool, err error) {
	hits, ok, err := s.askRanker(ctx, r, actor, projectID, query, k)
	if err != nil {
		return nil, nil, false, err
	}
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, false, err
	}
	defer tx.Rollback()
	if _, err := resolveProject(ctx, tx, actor, projectID); err != nil {
		return nil, nil, false, err
	}
	if fts, err = s.match(ctx, tx, actor, projectID, phrases, op, k); err != nil {
		return nil, nil, false, err
	}
	if sem, err = freshSemantic(ctx, tx, projectID, hits); err != nil {
		return nil, nil, false, err
	}
	return fts, sem, ok, nil
}

// askRanker returns r's hits, or ok false when the call failed, timed out or r is nil.
// It returns an error only for an access error or ctx's own cancellation.
func (s *Service) askRanker(ctx context.Context, r SemanticRanker, actor Principal, projectID, query string, k int) ([]SemanticHit, bool, error) {
	if r == nil {
		return nil, false, nil
	}
	type result struct {
		hits []SemanticHit
		err  error
	}
	cctx, cancel := context.WithTimeout(ctx, s.semanticTimeout())
	defer cancel()
	ch := make(chan result, 1)
	go func() {
		hits, err := r.Search(cctx, actor, projectID, query, k)
		ch <- result{hits, err}
	}()
	var res result
	select { // a ranker that ignores its context still cannot hold the answer back
	case res = <-ch:
	case <-cctx.Done():
		res.err = cctx.Err()
	}
	switch {
	case ctx.Err() != nil:
		return nil, false, ctx.Err()
	case errors.Is(res.err, ErrNotFound) || errors.Is(res.err, ErrForbidden):
		return nil, false, res.err
	case res.err != nil:
		return nil, false, nil // missing provider, quota, timeout or failure: FTS5 only
	}
	return res.hits[:min(len(res.hits), k)], true, nil
}

// rankedHit is one fused candidate. Ordinal is the matched passage of a semantic hit at
// Revision; Semantic marks objects the ranker matched at that revision. Semantic hits
// FTS5 did not find carry no snippet until one is loaded for a returned result.
type rankedHit struct {
	SearchHit
	Semantic bool
	Ordinal  int
	fromFTS  bool
}

// freshSemantic returns the hits whose revision is current, live and shared in the
// project at q's snapshot, in order and without duplicates, with metadata but no text.
func freshSemantic(ctx context.Context, q querier, projectID string, hits []SemanticHit) ([]rankedHit, error) {
	out := []rankedHit{}
	seen := map[string]bool{}
	for _, h := range hits {
		if seen[h.ObjectID] {
			continue
		}
		seen[h.ObjectID] = true
		rh := rankedHit{Semantic: true, Ordinal: h.Ordinal}
		rh.ObjectID, rh.Revision = h.ObjectID, h.Revision
		var created string
		err := q.QueryRowContext(ctx, `SELECT o.type, r.title, r.created_at, a.id, a.name, a.kind, `+historicalColumn+`
			FROM objects o JOIN search_docs d ON d.object_id = o.id
			JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
			JOIN principals a ON a.id = r.author_id
			WHERE o.id = ? AND o.project_id = ? AND o.current_revision = ? AND d.live = 1 AND o.type <> 'note'`,
			h.ObjectID, projectID, h.Revision).Scan(&rh.Type, &rh.Title, &created,
			&rh.Author.ID, &rh.Author.Name, &rh.Author.Kind, &rh.Historical)
		if errors.Is(err, sql.ErrNoRows) {
			continue // stale revision, removed, a note or another project's object
		}
		if err != nil {
			return nil, err
		}
		if rh.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, rh)
	}
	return out, nil
}

// fuse merges FTS5 and semantic rankings by reciprocal rank, best first, ties by best
// single rank and then object ID. An object in both keeps its FTS5 hit; the semantic
// rank counts only when it refers to the same revision.
func fuse(fts []SearchHit, sem []rankedHit) []rankedHit {
	score := map[string]float64{}
	best := map[string]int{}
	byID := map[string]*rankedHit{}
	var order []*rankedHit
	for i, h := range fts {
		if byID[h.ObjectID] != nil {
			continue
		}
		rh := &rankedHit{SearchHit: h, fromFTS: true}
		byID[h.ObjectID], best[h.ObjectID] = rh, i
		score[h.ObjectID] = 1.0 / float64(rrfK+i+1)
		order = append(order, rh)
	}
	for i, h := range sem {
		rh := byID[h.ObjectID]
		switch {
		case rh == nil:
			rh = &h
			byID[h.ObjectID], best[h.ObjectID] = rh, i
			order = append(order, rh)
		case rh.Revision != h.Revision || rh.Semantic:
			continue
		default:
			rh.Semantic, rh.Ordinal = true, h.Ordinal
			best[h.ObjectID] = min(best[h.ObjectID], i)
		}
		score[h.ObjectID] += 1.0 / float64(rrfK+i+1)
	}
	slices.SortStableFunc(order, func(a, b *rankedHit) int {
		if c := cmp.Compare(score[b.ObjectID], score[a.ObjectID]); c != 0 {
			return c
		}
		if c := cmp.Compare(best[a.ObjectID], best[b.ObjectID]); c != 0 {
			return c
		}
		return cmp.Compare(a.ObjectID, b.ObjectID)
	})
	out := make([]rankedHit, len(order))
	for i, rh := range order {
		out[i] = *rh
	}
	return out
}

// passage returns the content of chunk ordinal of an object revision, or false when the
// revision cannot be chunked or has no such chunk. Chunking is deterministic per
// revision and ChunkingVersion, so this is the passage the ranker matched.
func passage(typ, title, body string, fields map[string]string, ordinal int) (string, bool) {
	chunks, err := ObjectChunks(typ, title, body, fields)
	if err != nil || ordinal < 0 || ordinal >= len(chunks) || chunks[ordinal].Content == "" {
		return "", false
	}
	return chunks[ordinal].Content, true
}

// semanticSnippet is the snippet of a semantic hit FTS5 did not find: its matched
// passage, or the start of its body when the passage cannot be rebuilt. Revisions are
// immutable, so this read needs no snapshot shared with the eligibility check.
func (s *Service) semanticSnippet(ctx context.Context, h rankedHit) (string, error) {
	var body, fields string
	if err := s.db.Read.QueryRowContext(ctx, `SELECT body, fields FROM revisions WHERE object_id = ? AND revision = ?`,
		h.ObjectID, h.Revision).Scan(&body, &fields); err != nil {
		return "", err
	}
	var f map[string]string
	if json.Unmarshal([]byte(fields), &f) == nil {
		if p, ok := passage(h.Type, h.Title, body, f, h.Ordinal); ok {
			snip, _ := clip(p, snippetRunes)
			return snip, nil
		}
	}
	snip, _ := clip(body, snippetRunes)
	return snip, nil
}
