package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ModeFTS5 is local text search, always used. See ModeSemantic.
const ModeFTS5 = "fts5"

const (
	maxQueryBytes      = 1000
	maxQueryTerms      = 32
	defaultSearchLimit = 10
	maxSearchLimit     = 50
	snippetRunes       = 240
	excerptRunes       = 160

	DefaultContextTokens = 2000
	MaxContextTokens     = 32000
)

// reindex makes the search index match the current revision of an object, in the
// transaction that wrote that revision. Removed objects stay out of search_fts.
func reindex(ctx context.Context, tx *sql.Tx, objectID string) error {
	var docID int64
	var live bool
	err := tx.QueryRowContext(ctx, `INSERT INTO search_docs (object_id, project_id, type, live, updated_at)
		SELECT o.id, o.project_id, o.type, 1 - r.removed, r.created_at
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision WHERE o.id = ?
		ON CONFLICT (object_id) DO UPDATE SET live = excluded.live, updated_at = excluded.updated_at
		RETURNING id, live`, objectID).Scan(&docID, &live)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM search_fts WHERE rowid = ?`, docID); err != nil || !live {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO search_fts (rowid, title, body)
		SELECT ?, r.title, r.body || coalesce(char(10) || (SELECT group_concat(value, char(10)) FROM json_each(r.fields) WHERE key NOT IN ('canvas', 'status', 'replaced_by')), '')
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision WHERE o.id = ?`, docID, objectID)
	return err
}

// queryPhrases splits free text into phrases for FTS5. Each whitespace-separated word
// becomes the lowercase letter and digit runs it contains, so "G-7" becomes "g 7" and
// matches the adjacent tokens g and 7. Quotes and FTS5 operators are never kept.
func queryPhrases(text string) []string {
	var phrases []string
	for _, w := range strings.Fields(text) {
		parts := strings.FieldsFunc(strings.ToLower(w), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Mn, r)
		})
		if len(parts) > 0 {
			phrases = append(phrases, strings.Join(parts, " "))
		}
		if len(phrases) == maxQueryTerms {
			break
		}
	}
	return phrases
}

// ftsQuery joins phrases into an FTS5 expression with op (AND or OR).
func ftsQuery(phrases []string, op string) string {
	quoted := make([]string, len(phrases))
	for i, p := range phrases {
		quoted[i] = `"` + p + `"`
	}
	return strings.Join(quoted, " "+op+" ")
}

// excerpt returns about n runes of body around the first occurrence of a phrase,
// ignoring case and punctuation, or the start of body when none occurs. It runs in Go
// because FTS5 snippets cost quadratic time on long bodies with many matches.
func excerpt(body string, phrases []string, n int) string {
	norm := make([]byte, 0, len(body))
	for _, r := range body {
		size := utf8.RuneLen(r)
		switch l := unicode.ToLower(r); {
		case !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Mn, r):
			norm = append(norm, strings.Repeat(" ", max(size, 1))...)
		case utf8.RuneLen(l) == size:
			norm = utf8.AppendRune(norm, l)
		default:
			norm = utf8.AppendRune(norm, r)
		}
	}
	at := -1
	for _, p := range phrases {
		if i := strings.Index(string(norm), p); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}
	if len(norm) != len(body) || at <= 0 {
		s, _ := clip(body, n)
		return s
	}
	start := at
	for k := 0; k < n/4 && start > 0; k++ {
		_, size := utf8.DecodeLastRuneInString(body[:start])
		start -= size
	}
	if j := strings.IndexFunc(body[start:at], unicode.IsSpace); start > 0 && j >= 0 {
		start += j
	}
	s, _ := clip(body[start:], n)
	if start > 0 {
		s = "…" + s
	}
	return s
}

var (
	mdListMarker = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+(?:\[[ xX]\]\s+)?`)
	mdLink       = regexp.MustCompile(`!?\[([^\]]*)\](?:\([^)]*\)|\[[^\]]*\])`)
	mdTag        = regexp.MustCompile(`<[!/]?[A-Za-z-][^>]*>`)
	mdWiki       = regexp.MustCompile(`\[\[(?:[^\]|]*\|)?([^\]|#]*)(?:#[^\]|]*)?\]\]`) // the label, else the title
	mdAlert      = regexp.MustCompile(`^\[![A-Za-z]+\]`)
	mdItalic     = regexp.MustCompile(`\b_([^_]+)_\b`)
	mdMarks      = strings.NewReplacer("**", "", "__", "", "~~", "", "`", "", "*", "", "|", " ")
)

// plainExcerpt returns about n runes of a Markdown body as one line of plain text. It
// drops front matter, code blocks, rules, a leading heading (usually the title again) and inline
// markers, keeping the text of links and later headings. It reads only as many lines
// as it needs.
func plainExcerpt(body string, n int) string {
	var words []string
	var code fence
	runes, leading := 0, true
	if rest, ok := strings.CutPrefix(body, "---\n"); ok {
		if _, after, closed := strings.Cut("\n"+rest, "\n---\n"); closed {
			body = after
		}
	}
	for line := range strings.Lines(body) {
		t := strings.TrimSpace(line)
		if code.in(t) { // without its indentation, to drop the code in lists too
			leading = false
			continue
		}
		if t == "" {
			continue
		}
		for strings.HasPrefix(t, ">") {
			t = strings.TrimSpace(t[1:])
		}
		if l, text := heading(t); l > 0 {
			if leading {
				leading = false
				continue
			}
			t = text
		}
		leading = false
		if strings.Trim(t, "-*_=|: \t") == "" {
			continue // a rule or a table separator
		}
		t = mdAlert.ReplaceAllString(mdListMarker.ReplaceAllString(t, ""), "")
		t = mdItalic.ReplaceAllString(mdWiki.ReplaceAllString(t, "$1"), "$1")
		t = mdMarks.Replace(mdTag.ReplaceAllString(mdLink.ReplaceAllString(t, "$1"), ""))
		for _, w := range strings.Fields(t) {
			words = append(words, w)
			runes += utf8.RuneCountInString(w) + 1
		}
		if runes > n {
			break
		}
	}
	s, _ := clip(strings.Join(words, " "), n)
	return s
}

// SearchHit is one object whose current revision matches a search.
type SearchHit struct {
	ObjectID  string    `json:"object_id"`
	Type      string    `json:"type"`
	Title     string    `json:"title"`
	Revision  int       `json:"revision"`
	Snippet   string    `json:"snippet"`
	Author    Author    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
	// Historical marks a superseded entry.
	Historical bool `json:"historical,omitempty"`
	// ForeignProject and Global are set only by SearchAll: the project of a hit, or
	// that it is a Global entry, whose Type is its kind.
	ForeignProject
	Global bool `json:"global,omitempty"`
}

// SearchResult lists hits best first and the search modes that produced them.
type SearchResult struct {
	Results     []SearchHit `json:"results"`
	SearchModes []string    `json:"search_modes"`
	// Partial is set when nothing contains every word: the results contain some of them.
	Partial bool `json:"partial,omitempty"`
}

// Search finds objects in a project whose current revision contains every word of
// query, or some of them if none contains all, ranked by BM25 with titles weighted above bodies. Clients never see notes.
// limit 0 means the default.
func (s *Service) Search(ctx context.Context, actor Principal, projectRef, query string, limit int) (SearchResult, error) {
	return s.HybridSearch(ctx, actor, projectRef, query, limit, nil)
}

// searchArgs checks a search's query and limit, where 0 means the default.
func searchArgs(query string, limit int) ([]string, int, error) {
	if limit == 0 {
		limit = defaultSearchLimit
	}
	if limit < 1 || limit > maxSearchLimit {
		return nil, 0, fmt.Errorf("%w: limit must be 1-%d", ErrInvalid, maxSearchLimit)
	}
	if len(query) > maxQueryBytes || !utf8.ValidString(query) {
		return nil, 0, fmt.Errorf("%w: query must be valid UTF-8 of at most %d bytes", ErrInvalid, maxQueryBytes)
	}
	phrases := queryPhrases(query)
	if len(phrases) == 0 {
		return nil, 0, fmt.Errorf("%w: query needs at least one letter or digit", ErrInvalid)
	}
	return phrases, limit, nil
}

// The two halves of SearchAll, each driven by its full-text index. CROSS JOIN keeps SQLite
// from reading every entry first and matching them one by one.
const (
	searchProjectsSQL = `SELECT m.object_id, m.type, o.current_revision, r.title, r.body, r.created_at, a.id, a.name, a.kind, ` + historicalColumn + `,
			m.project_id, m.name, m.slug
		FROM (SELECT d.object_id, d.type, p.id AS project_id, p.name, p.slug, d.id, bm25(search_fts, 4.0, 1.0) AS score
			FROM search_fts CROSS JOIN search_docs d ON d.id = search_fts.rowid CROSS JOIN projects p ON p.id = d.project_id
			WHERE search_fts MATCH ?3 AND ` + canSee + ` AND (d.type <> 'note' OR ?1 = 'owner')
			ORDER BY score, d.id LIMIT ?4) m
		JOIN objects o ON o.id = m.object_id
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		JOIN principals a ON a.id = r.author_id
		ORDER BY m.score, m.id`
	searchGlobalSQL = `SELECT e.id, e.kind, e.current_revision, r.title, m.body, r.created_at, a.id, a.name, a.kind, 0, '', '', ''
		FROM (SELECT entry_id, body, bm25(global_fts, 0.0, 4.0, 1.0) AS score
			FROM global_fts WHERE global_fts MATCH ?1 ORDER BY score, entry_id LIMIT ?2) m
		JOIN global_entries e ON e.id = m.entry_id
		JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision
		JOIN principals a ON a.id = r.author_id
		ORDER BY m.score, e.id`
)

// SearchAll is Search across every project actor can read and, if its access includes
// global memory, the current Global entries. It never asks an embedding provider.
func (s *Service) SearchAll(ctx context.Context, actor Principal, query string, limit int) (SearchResult, error) {
	phrases, limit, err := searchArgs(query, limit)
	if err != nil {
		return SearchResult{}, err
	}
	global := true
	if err := canReadGlobal(ctx, s.db.Read, actor); errors.Is(err, ErrForbidden) {
		global = false
	} else if err != nil {
		return SearchResult{}, err
	}
	res := SearchResult{SearchModes: []string{ModeFTS5}}
	res.Results, err = s.matchAll(ctx, actor, global, phrases, "AND", limit)
	if err != nil || len(res.Results) > 0 || len(phrases) == 1 {
		return res, err
	}
	res.Results, err = s.matchAll(ctx, actor, global, phrases, "OR", limit)
	res.Partial = len(res.Results) > 0
	return res, err
}

// matchAll matches phrases joined by op in every project and, if global is set, in Global.
func (s *Service) matchAll(ctx context.Context, actor Principal, global bool, phrases []string, op string, limit int) ([]SearchHit, error) {
	q := ftsQuery(phrases, op)
	hits, err := s.hits(ctx, s.db.Read, phrases, searchProjectsSQL, actor.Kind, actor.ID, q, limit)
	if err != nil || !global {
		return hits, err
	}
	others, err := s.hits(ctx, s.db.Read, phrases, searchGlobalSQL, q, limit)
	if err != nil {
		return nil, err
	}
	// BM25 scores of two indexes do not compare: reciprocal rank fusion (see rrfK) of two disjoint lists alternates them by rank, projects first on a tie.
	merged := []SearchHit{}
	for i := 0; i < max(len(hits), len(others)) && len(merged) < limit; i++ {
		if i < len(hits) {
			merged = append(merged, hits[i])
		}
		if i < len(others) && len(merged) < limit {
			others[i].Global = true
			merged = append(merged, others[i])
		}
	}
	return merged, nil
}

// hits reads the rows of a search statement and cuts their snippets.
func (s *Service) hits(ctx context.Context, q querier, phrases []string, query string, args ...any) ([]SearchHit, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := []SearchHit{}
	for rows.Next() {
		var h SearchHit
		var body, created string
		if err := rows.Scan(&h.ObjectID, &h.Type, &h.Revision, &h.Title, &body, &created, &h.Author.ID, &h.Author.Name, &h.Author.Kind, &h.Historical,
			&h.ProjectID, &h.Project, &h.ProjectSlug); err != nil {
			return nil, err
		}
		if h.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		h.Snippet = excerpt(body, phrases, snippetRunes)
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// HybridSearch is Search with results of r fused in by reciprocal rank. A nil r is
// Search. It reports ModeSemantic only when a semantic hit is among the results.
func (s *Service) HybridSearch(ctx context.Context, actor Principal, projectRef, query string, limit int, r SemanticRanker) (SearchResult, error) {
	phrases, limit, err := searchArgs(query, limit)
	if err != nil {
		return SearchResult{}, err
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return SearchResult{}, err
	}
	if r == nil {
		res := SearchResult{SearchModes: []string{ModeFTS5}}
		res.Results, res.Partial, err = s.matchAny(ctx, actor, p.ID, phrases, limit)
		return res, err
	}
	// Both lists offer more candidates than the limit, so fusion can reorder them.
	cand := min(max(2*limit, 20), maxSearchLimit)
	fts, fresh, err := s.rank(ctx, r, actor, p.ID, query, phrases, "AND", cand)
	if err != nil {
		return SearchResult{}, err
	}
	res := SearchResult{Results: []SearchHit{}, SearchModes: []string{ModeFTS5}}
	if len(fts) == 0 && len(fresh) == 0 {
		res.Results, res.Partial, err = s.matchAny(ctx, actor, p.ID, phrases, limit)
		return res, err
	}
	used := false
	for _, h := range fuse(fts, fresh) {
		if len(res.Results) == limit {
			break
		}
		if !h.fromFTS { // chunked only for semantic-only hits returned
			if err := ctx.Err(); err != nil {
				return SearchResult{}, err
			}
			if h.Snippet, err = s.semanticSnippet(ctx, h); err != nil {
				return SearchResult{}, err
			}
		}
		used = used || h.Semantic
		res.Results = append(res.Results, h.SearchHit)
	}
	if used {
		res.SearchModes = append(res.SearchModes, ModeSemantic)
	}
	return res, nil
}

// matchAny finds objects matching every phrase or, if none does, some of them, and reports
// which.
func (s *Service) matchAny(ctx context.Context, actor Principal, projectID string, phrases []string, limit int) ([]SearchHit, bool, error) {
	hits, err := s.match(ctx, s.db.Read, actor, projectID, phrases, "AND", limit)
	if err != nil || len(hits) > 0 || len(phrases) == 1 {
		return hits, false, err
	}
	hits, err = s.match(ctx, s.db.Read, actor, projectID, phrases, "OR", limit)
	return hits, len(hits) > 0, err
}

// match finds objects matching phrases joined by op within one project, best first.
// shortcut: FTS5 matches across all projects before the project filter; partition the
// index per project if one project's queries slow down because of the others.
func (s *Service) match(ctx context.Context, q querier, actor Principal, projectID string, phrases []string, op string, limit int) ([]SearchHit, error) {
	return s.hits(ctx, q, phrases, `SELECT m.object_id, m.type, o.current_revision, r.title, r.body, r.created_at, a.id, a.name, a.kind, `+historicalColumn+`, '', '', ''
		FROM (SELECT d.object_id, d.type, bm25(search_fts, 4.0, 1.0) AS score
			FROM search_fts JOIN search_docs d ON d.id = search_fts.rowid
			WHERE search_fts MATCH ? AND d.project_id = ? AND (d.type <> 'note' OR ? = 'owner')
			ORDER BY score LIMIT ?) m
		JOIN objects o ON o.id = m.object_id
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		JOIN principals a ON a.id = r.author_id
		ORDER BY m.score`, ftsQuery(phrases, op), projectID, actor.Kind, limit)
}

// ContextResult is the payload returned by Context. Groups hold the current revision
// of objects in priority order. Tokens is the cl100k_base size of the whole payload.
type ContextResult struct {
	Project     ContextProject   `json:"project"`
	SearchModes []string         `json:"search_modes"`
	MaxTokens   int              `json:"max_tokens"`
	Tokens      int              `json:"tokens"`
	Truncated   bool             `json:"truncated"`
	Omitted     int              `json:"omitted"`
	Skills      []ContextSkill   `json:"skills,omitempty"`
	Handoffs    []ContextItem    `json:"handoffs"`
	Decisions   []ContextItem    `json:"decisions"`
	Findings    []ContextItem    `json:"findings"`
	Documents   []ContextItem    `json:"documents"`
	More        []ContextPointer `json:"more,omitempty"`
}

// ContextSkill names one of the project's skills and when to use it, to be read by name.
type ContextSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type ContextProject struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ContextItem is one object at its current revision. A handoff's title is its
// objective and its fields hold progress and next_action. Text is the body, or for
// documents the passage matching the task or the cited section.
type ContextItem struct {
	ID            string            `json:"id"`
	Revision      int               `json:"revision"`
	Title         string            `json:"title"`
	Section       string            `json:"section,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
	Text          string            `json:"text,omitempty"`
	TextTruncated bool              `json:"text_truncated,omitempty"`
	Author        string            `json:"author"`
	CreatedAt     time.Time         `json:"created_at"`
	References    []Reference       `json:"references,omitempty"`
	// Artifacts are the artifacts the revision cites.
	Artifacts []ArtifactReference `json:"artifacts,omitempty"`
}

// ContextPointer names an object left out for lack of budget, for a follow-up read.
type ContextPointer struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

// Context groups in priority order, with how many recent objects of each are considered.
var contextGroups = []struct {
	typ string
	max int
}{{TypeHandoff, 20}, {TypeDecision, 30}, {TypeFinding, 30}, {TypeDocument, 20}}

// openDocs selects a project's current objects of one type, without finished handoffs and
// historical entries, the ones with a status.
const openDocs = `search_docs d JOIN objects o ON o.id = d.object_id
	JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
	WHERE d.project_id = ? AND d.type = ? AND d.live = 1 AND json_extract(r.fields, '$.status') IS NULL`

// textCaps are the excerpt lengths in runes tried, longest first, until an item fits.
var textCaps = []int{800, 240, 60, 0}

// Context returns a compact JSON summary of a project for resuming work, at most
// maxTokens cl100k_base tokens including all metadata (0 means DefaultContextTokens).
// The project's skills are named first. Open handoffs follow, then decisions, findings and documents. Within each group,
// matches for task come first, documents cited by earlier items next, then the most
// recently changed. Private notes are never included. Whatever does not fit is
// counted in omitted, listed in more while space remains, and sets truncated.
func (s *Service) Context(ctx context.Context, actor Principal, projectRef, task string, maxTokens int) (json.RawMessage, error) {
	return s.HybridContext(ctx, actor, projectRef, task, maxTokens, nil)
}

// HybridContext is Context with r's results fused into the task ranking. A nil r is
// Context. Blank tasks and budgets below the minimum payload never reach r.
func (s *Service) HybridContext(ctx context.Context, actor Principal, projectRef, task string, maxTokens int, r SemanticRanker) (json.RawMessage, error) {
	if maxTokens == 0 {
		maxTokens = DefaultContextTokens
	}
	if maxTokens < 1 || maxTokens > MaxContextTokens {
		return nil, fmt.Errorf("%w: max_tokens must be 1-%d", ErrInvalid, MaxContextTokens)
	}
	if len(task) > maxQueryBytes || !utf8.ValidString(task) {
		return nil, fmt.Errorf("%w: task must be valid UTF-8 of at most %d bytes", ErrInvalid, maxQueryBytes)
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	res := ContextResult{
		Project:     ContextProject{p.ID, p.Slug, p.Name},
		SearchModes: []string{ModeFTS5},
		MaxTokens:   maxTokens,
		Handoffs:    []ContextItem{}, Decisions: []ContextItem{}, Findings: []ContextItem{}, Documents: []ContextItem{},
	}
	groups := map[string]*[]ContextItem{TypeHandoff: &res.Handoffs, TypeDecision: &res.Decisions,
		TypeFinding: &res.Findings, TypeDocument: &res.Documents}

	phrases := queryPhrases(task)
	if len(phrases) == 0 {
		r = nil // no remote work for a blank task
	}
	base, err := payloadTokens(res)
	if err != nil {
		return nil, err
	}
	if base > maxTokens {
		return nil, fmt.Errorf("%w: max_tokens %d is below the %d tokens this project's context needs at minimum", ErrInvalid, maxTokens, base)
	}
	var ranked []rankedHit
	if len(phrases) > 0 {
		fts, fresh, err := s.rank(ctx, r, actor, p.ID, task, phrases, "OR", maxSearchLimit)
		if err != nil {
			return nil, err
		}
		// Semantic hits shape the ranking of every group, so they count as used once
		// any is fresh. Without them the payload is exactly the offline one.
		if len(fresh) > 0 {
			res.SearchModes = []string{ModeFTS5, ModeSemantic}
			withSemantic, err := payloadTokens(res)
			if err != nil {
				return nil, err
			}
			if withSemantic <= maxTokens {
				base = withSemantic
			} else { // not even the mode label fits
				res.SearchModes, fresh = []string{ModeFTS5}, nil
			}
		}
		ranked = fuse(fts, fresh)
	}
	// Count after provider work to include changes made while waiting for the ranker.
	total := 0
	for _, g := range contextGroups {
		var n int
		if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM `+openDocs,
			p.ID, g.typ).Scan(&n); err != nil {
			return nil, err
		}
		total += n
	}
	byID := map[string]*rankedHit{}
	for i := range ranked {
		byID[ranked[i].ObjectID] = &ranked[i]
	}
	// Estimates per item drive selection; finish recounts the real payload.
	remaining := maxTokens - base
	seen := map[string]bool{}
	cited := map[string]string{} // document ID -> first cited section
	var citedOrder []string
	var left []ContextPointer
	included := 0
	// The project's skills take at most a quarter of the budget; the rest are named in more.
	skills, err := s.ListObjects(ctx, actor, p.ID, TypeSkill, false)
	if err != nil {
		return nil, err
	}
	for budget := maxTokens / 4; len(skills) > 0; skills = skills[1:] {
		item := ContextSkill{Name: skills[0].Title}
		item.Description, _ = clip(skills[0].Description, snippetRunes)
		if cost := itemTokens(item); cost <= min(budget, remaining) {
			budget, remaining = budget-cost, remaining-cost
			res.Skills = append(res.Skills, item)
			continue
		}
		res.Truncated = true
		left = append(left, ContextPointer{skills[0].ObjectID, TypeSkill, skills[0].Title})
	}
	for _, g := range contextGroups {
		var ids []string
		for _, h := range ranked {
			if h.Type == g.typ {
				ids = append(ids, h.ObjectID)
			}
		}
		if g.typ == TypeDocument {
			ids = append(ids, citedOrder...)
		}
		recent, err := s.recent(ctx, p.ID, g.typ, g.max)
		if err != nil {
			return nil, err
		}
		for _, id := range append(ids, recent...) {
			if seen[id] || remaining < 20 {
				continue
			}
			seen[id] = true
			o, err := s.GetObject(ctx, actor, p.ID, id, 0)
			if err != nil {
				return nil, err
			}
			if o.Removed || o.Type != g.typ || o.Fields[FieldStatus] != "" {
				continue
			}
			item := ContextItem{ID: o.ID, Revision: o.Revision, Title: o.Title,
				Author: o.Author.Name, CreatedAt: o.CreatedAt, References: o.References, Artifacts: o.Artifacts}
			text := o.Body
			h := byID[id]
			if h != nil && g.typ == TypeDocument {
				// The excerpt must come from the revision the item cites.
				ok := false
				if h.Revision == o.Revision && h.fromFTS {
					text, ok = h.Snippet, true
				} else if h.Revision == o.Revision {
					text, ok = passage(o.Type, o.Title, o.Body, o.Fields, h.Ordinal)
				}
				if !ok {
					text = excerpt(o.Body, phrases, snippetRunes)
				}
			} else if sec, ok := cited[id]; ok && sec != "" {
				if content, ok := section(o.Body, sec); ok {
					text, item.Section = content, sec
				}
			}
			cost := 0
			for _, limit := range textCaps {
				item.Text, item.TextTruncated = clip(text, limit)
				if fields := textFields(o.Fields); len(fields) > 0 {
					item.Fields = map[string]string{}
					for k, v := range fields { // next_action keeps at least a short line
						var cut bool
						item.Fields[k], cut = clip(v, max(limit, 120))
						item.TextTruncated = item.TextTruncated || cut
					}
				}
				if cost = itemTokens(item); cost <= remaining {
					break
				}
			}
			if cost > remaining {
				left = append(left, ContextPointer{o.ID, o.Type, o.Title})
				continue
			}
			remaining -= cost
			included++
			res.Truncated = res.Truncated || item.TextTruncated
			*groups[g.typ] = append(*groups[g.typ], item)
			for _, r := range item.References {
				if _, ok := cited[r.ObjectID]; !ok && r.Type == TypeDocument && !r.Removed && r.ProjectID == "" {
					cited[r.ObjectID] = r.Section
					citedOrder = append(citedOrder, r.ObjectID)
				}
			}
		}
	}
	for _, ptr := range left {
		if cost := itemTokens(ptr); cost <= remaining {
			remaining -= cost
			res.More = append(res.More, ptr)
		}
	}
	res.Omitted = max(total-included, 0) // objects created meanwhile may push included past total
	res.Truncated = res.Truncated || res.Omitted > 0
	return finish(res)
}

// finish encodes res and checks the real token count, dropping pointers and then the
// last items while the payload is over budget. Tokens reports the final count.
// Groups point into this copy of res, so drops shrink what is encoded.
func finish(res ContextResult) (json.RawMessage, error) {
	groups := []*[]ContextItem{&res.Handoffs, &res.Decisions, &res.Findings, &res.Documents}
	for {
		b, n, err := encodeCounted(res)
		if err != nil || n <= res.MaxTokens {
			return b, err
		}
		res.Truncated = true
		if len(res.More) > 0 {
			res.More = res.More[:len(res.More)-1]
			continue
		}
		dropped := false
		for i := len(groups) - 1; i >= 0 && !dropped; i-- {
			if g := groups[i]; len(*g) > 0 {
				*g = (*g)[:len(*g)-1]
				res.Omitted++
				dropped = true
			}
		}
		if n := len(res.Skills); !dropped && n > 0 {
			res.Skills, dropped = res.Skills[:n-1], true
		}
		if !dropped {
			return nil, fmt.Errorf("%w: max_tokens %d is too small for this project's context", ErrInvalid, res.MaxTokens)
		}
	}
}

// encodeCounted marshals res with Tokens set to the token count of the result itself.
// json.Marshal escapes < and >, so special-token strings never reach the payload.
func encodeCounted(res ContextResult) ([]byte, int, error) {
	for range 8 {
		b, err := json.Marshal(res)
		if err != nil {
			return nil, 0, err
		}
		n := CountTokens(string(b))
		if n == res.Tokens {
			return b, n, nil
		}
		res.Tokens = n
	}
	return nil, 0, fmt.Errorf("context token count did not settle")
}

func payloadTokens(res ContextResult) (int, error) {
	_, n, err := encodeCounted(res)
	return n, err
}

// itemTokens estimates what v adds to a list in the payload, with a margin for the
// separator and for token merges at the boundaries.
func itemTokens(v any) int {
	b, _ := json.Marshal(v)
	return CountTokens(string(b)) + 2
}

// recent returns the IDs of up to n live objects of a type, most recently changed first.
func (s *Service) recent(ctx context.Context, projectID, typ string, n int) ([]string, error) {
	rows, err := s.db.Read.QueryContext(ctx, `SELECT d.object_id FROM `+openDocs+` ORDER BY d.updated_at DESC, d.id DESC LIMIT ?`, projectID, typ, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// clip shortens s to at most n runes, preferring a word boundary, and reports whether
// it cut anything.
func clip(s string, n int) (string, bool) {
	s = strings.TrimSpace(s)
	count := 0
	for i := range s {
		if count == n {
			cut := s[:i]
			if j := strings.LastIndexFunc(cut, unicode.IsSpace); j > len(cut)/2 {
				cut = cut[:j]
			}
			if cut = strings.TrimSpace(cut); cut == "" {
				return "", true
			}
			return cut + "…", true
		}
		count++
	}
	return s, false
}
