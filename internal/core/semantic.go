package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// The semantic index stores passage vectors of shared objects, one vector space per
// profile, for all projects alike. Nothing here calls a provider: a background worker embeds text
// and hands the vectors over, and the index is disabled until the owner activates it.
// Notes are never indexed, so their text never reaches a provider.

// SemanticProfile identifies one vector space: every nonsecret provider setting plus
// the chunking version. A change to any field is a new space.
type SemanticProfile struct {
	embeddings.Profile
	Chunking string
}

// SemanticTicket is the server's active profile at one generation. A worker captures it
// before embedding and presents it when storing, so work started before a switch or
// disable is rejected.
type SemanticTicket struct {
	Generation int64
	Profile    SemanticProfile
}

// SemanticPassage is one chunk of an object's current revision, in order. A nil
// Vector reuses the vector cached for the same Text in the same profile.
type SemanticPassage struct {
	Text   string
	Vector []float32
}

// SemanticHit is the best matching passage of one object.
type SemanticHit struct {
	ObjectID string  `json:"object_id"`
	Revision int     `json:"revision"`
	Ordinal  int     `json:"ordinal"`
	Score    float64 `json:"score"`
}

const (
	MaxSemanticResults = 50
	MaxObjectPassages  = 1024
)

var (
	// ErrSemanticInactive means there is no active profile, or another one.
	ErrSemanticInactive = fmt.Errorf("%w: semantic search is not active with this profile", ErrConflict)
	// ErrStaleSemanticWork means the ticket or the object revision is no longer current.
	ErrStaleSemanticWork = fmt.Errorf("%w: semantic work is stale", ErrConflict)
)

// ActivateSemantic makes prof the active profile of every project, present and future, and
// returns its ticket. Activating the active profile again keeps its generation; any other
// change starts a new one. Vectors of earlier profiles are kept for reuse but never queried.
func (s *Service) ActivateSemantic(ctx context.Context, actor Principal, prof SemanticProfile) (SemanticTicket, error) {
	if !actor.IsOwner() {
		return SemanticTicket{}, ErrForbidden
	}
	if err := validSemanticProfile(prof); err != nil {
		return SemanticTicket{}, err
	}
	t := SemanticTicket{Profile: prof}
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		args := []any{prof.Provider, prof.Endpoint, prof.Model, prof.Dimensions, prof.RequestDimensions, prof.Preprocessing, prof.Chunking}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO semantic_profiles
			(provider, endpoint, model, dimensions, request_dimensions, preprocessing, chunking)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, args...); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM semantic_profiles WHERE provider = ? AND endpoint = ?
			AND model = ? AND dimensions = ? AND request_dimensions = ? AND preprocessing = ? AND chunking = ?`, args...).Scan(&id)
		if err != nil {
			return err
		}
		t.Generation, err = s.setSemantic(ctx, tx, sql.NullInt64{Int64: id, Valid: true})
		return err
	})
	if err != nil {
		return SemanticTicket{}, err
	}
	return t, nil
}

// DisableSemantic stops semantic search and invalidates pending work. Disabling it again
// is a no-op.
func (s *Service) DisableSemantic(ctx context.Context, actor Principal) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := s.setSemantic(ctx, tx, sql.NullInt64{})
		return err
	})
}

// setSemantic records the active profile, starting a new generation when it changes.
func (s *Service) setSemantic(ctx context.Context, tx *sql.Tx, next sql.NullInt64) (int64, error) {
	var gen int64
	var cur sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT generation, profile_id FROM semantic_settings`).Scan(&gen, &cur)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if cur == next {
		return gen, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO semantic_settings (id, generation, profile_id, updated_at) VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET generation = excluded.generation, profile_id = excluded.profile_id, updated_at = excluded.updated_at`,
		gen+1, next, s.timestamp())
	return gen + 1, err
}

// SemanticState returns the active ticket, or false while disabled. It is for the
// background worker and checks no principal.
func (s *Service) SemanticState(ctx context.Context) (SemanticTicket, bool, error) {
	_, t, err := activeSemantic(ctx, s.db.Read)
	if errors.Is(err, sql.ErrNoRows) {
		return SemanticTicket{}, false, nil
	}
	return t, err == nil, err
}

// CheckSemanticTicket checks at one snapshot that actor can still access the project and
// that t is still the active ticket, so a caller can recheck both right before sending a
// query to a provider. It returns the access error of GetProject, or
// ErrStaleSemanticWork when t is no longer current.
func (s *Service) CheckSemanticTicket(ctx context.Context, actor Principal, projectRef string, t SemanticTicket) error {
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := resolveProject(ctx, tx, actor, projectRef); err != nil {
		return err
	}
	_, err = currentSemantic(ctx, tx, t)
	return err
}

func activeSemantic(ctx context.Context, q querier) (int64, SemanticTicket, error) {
	var id int64
	var t SemanticTicket
	p := &t.Profile
	err := q.QueryRowContext(ctx, `SELECT p.id, s.generation, p.provider, p.endpoint, p.model, p.dimensions, p.request_dimensions, p.preprocessing, p.chunking
		FROM semantic_settings s JOIN semantic_profiles p ON p.id = s.profile_id`).Scan(
		&id, &t.Generation, &p.Provider, &p.Endpoint, &p.Model, &p.Dimensions, &p.RequestDimensions, &p.Preprocessing, &p.Chunking)
	return id, t, err
}

// currentSemantic returns the profile ID for t, or ErrStaleSemanticWork when t is no
// longer the active ticket.
func currentSemantic(ctx context.Context, q querier, t SemanticTicket) (int64, error) {
	id, cur, err := activeSemantic(ctx, q)
	if errors.Is(err, sql.ErrNoRows) || err == nil && cur != t {
		return 0, ErrStaleSemanticWork
	}
	return id, err
}

// UncachedPassages returns the indexes of texts with no cached vector under t, which
// are the only ones a worker needs to embed.
func (s *Service) UncachedPassages(ctx context.Context, t SemanticTicket, texts []string) ([]int, error) {
	if len(texts) > MaxObjectPassages {
		return nil, fmt.Errorf("%w: at most %d passages per object", ErrInvalid, MaxObjectPassages)
	}
	id, err := currentSemantic(ctx, s.db.Read, t)
	if err != nil {
		return nil, err
	}
	missing := []int{}
	for i, text := range texts {
		h := sha256.Sum256([]byte(text))
		var one int
		err := s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM semantic_vectors WHERE profile_id = ? AND text_hash = ?`, id, h[:]).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, i)
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// StoreObjectPassages replaces an object's passages under t with passages, mapped to
// revision. It rejects stale tickets, notes, removed objects and any
// revision but the current one. Vectors no longer mapped by any passage are dropped.
func (s *Service) StoreObjectPassages(ctx context.Context, t SemanticTicket, objectID string, revision int, passages []SemanticPassage) error {
	if len(passages) > MaxObjectPassages {
		return fmt.Errorf("%w: at most %d passages per object", ErrInvalid, MaxObjectPassages)
	}
	// Hash and encode before taking the writer.
	hashes := make([][]byte, len(passages))
	blobs := make([][]byte, len(passages))
	for i, p := range passages {
		if strings.TrimSpace(p.Text) == "" || len(p.Text) > embeddings.MaxTextBytes || !utf8.ValidString(p.Text) {
			return fmt.Errorf("%w: passage %d must be non-blank UTF-8 of at most %d bytes", ErrInvalid, i, embeddings.MaxTextBytes)
		}
		h := sha256.Sum256([]byte(p.Text))
		hashes[i] = h[:]
		if p.Vector != nil {
			b, err := encodeVector(p.Vector, t.Profile.Dimensions)
			if err != nil {
				return fmt.Errorf("passage %d: %w", i, err)
			}
			blobs[i] = b
		}
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		profileID, err := currentSemantic(ctx, tx, t)
		if err != nil {
			return err
		}
		var projectID, typ string
		var current int
		var live bool
		err = tx.QueryRowContext(ctx, `SELECT o.project_id, o.type, o.current_revision, d.live FROM objects o JOIN search_docs d ON d.object_id = o.id
			WHERE o.id = ?`, objectID).Scan(&projectID, &typ, &current, &live)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case typ == TypeNote:
			return fmt.Errorf("%w: notes are never indexed", ErrInvalid)
		case current != revision || !live:
			return ErrStaleSemanticWork
		}
		old, err := vectorIDs(ctx, tx, profileID, projectID, objectID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_passages WHERE profile_id = ? AND project_id = ? AND object_id = ?`, profileID, projectID, objectID); err != nil {
			return err
		}
		for i := range passages {
			if blobs[i] != nil {
				if _, err := tx.ExecContext(ctx, `INSERT INTO semantic_vectors (profile_id, text_hash, vector) VALUES (?, ?, ?)
					ON CONFLICT (profile_id, text_hash) DO NOTHING`, profileID, hashes[i], blobs[i]); err != nil {
					return err
				}
			}
			var vid int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM semantic_vectors WHERE profile_id = ? AND text_hash = ?`, profileID, hashes[i]).Scan(&vid)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: passage %d has no vector and none is cached", ErrInvalid, i)
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO semantic_passages (profile_id, project_id, object_id, revision, ordinal, vector_id)
				VALUES (?, ?, ?, ?, ?, ?)`, profileID, projectID, objectID, revision, i, vid); err != nil {
				return err
			}
		}
		for _, vid := range old {
			if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_vectors WHERE id = ?1
				AND NOT EXISTS (SELECT 1 FROM semantic_passages WHERE vector_id = ?1)`, vid); err != nil {
				return err
			}
		}
		return nil
	})
}

func vectorIDs(ctx context.Context, tx *sql.Tx, profileID int64, projectID, objectID string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT vector_id FROM semantic_passages WHERE profile_id = ? AND project_id = ? AND object_id = ?`, profileID, projectID, objectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SemanticSearch ranks the project's live shared objects by cosine similarity between
// query, embedded with prof, and their current passages. It returns at most k objects,
// each with its best passage (highest score, then lowest ordinal), by score and then
// object ID. prof must be the active profile, so a query vector from another
// space is never compared. A stored vector that cannot be scored fails the whole search
// with ErrSemanticCorrupt, so a caller can fall back to text search.
func (s *Service) SemanticSearch(ctx context.Context, actor Principal, projectRef string, prof SemanticProfile, query []float32, k int) ([]SemanticHit, error) {
	if k < 1 || k > MaxSemanticResults {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalid, MaxSemanticResults)
	}
	if _, err := encodeVector(query, prof.Dimensions); err != nil {
		return nil, err
	}
	var qn float64
	for _, f := range query {
		qn += float64(f) * float64(f)
	}
	qn = math.Sqrt(qn)

	// One read transaction sees access, the active profile and passages at one snapshot.
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := resolveProject(ctx, tx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	profileID, cur, err := activeSemantic(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) || err == nil && cur.Profile != prof {
		return nil, ErrSemanticInactive
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, semanticSearchSQL, profileID, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	top := make([]SemanticHit, 0, k+1)
	var best SemanticHit // best passage of the object being read; ObjectID is "" before the first row
	var id, blob sql.RawBytes
	var h SemanticHit
	for n := 0; rows.Next(); n++ {
		if n%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if err := rows.Scan(&id, &h.Revision, &h.Ordinal, &blob); err != nil {
			return nil, err
		}
		if h.Score, err = cosine(query, qn, blob); err != nil {
			return nil, err
		}
		if string(id) != best.ObjectID { // rows arrive grouped by object, ordinals ascending
			top = offerHit(top, best, k)
			best = SemanticHit{ObjectID: string(id), Revision: h.Revision, Ordinal: h.Ordinal, Score: h.Score}
		} else if h.Score > best.Score {
			best.Ordinal, best.Score = h.Ordinal, h.Score
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return offerHit(top, best, k), nil
}

// semanticSearchSQL streams the current passages of a profile in primary key order, so
// rows come grouped by object without a temporary sort. CROSS JOIN pins semantic_passages
// as the outer loop. Notes are excluded for every actor: they are never indexed, and
// this keeps it so.
const semanticSearchSQL = `SELECT sp.object_id, sp.revision, sp.ordinal, v.vector
	FROM semantic_passages sp
	CROSS JOIN semantic_vectors v ON v.id = sp.vector_id AND v.profile_id = sp.profile_id
	CROSS JOIN objects o ON o.id = sp.object_id AND o.project_id = sp.project_id AND o.current_revision = sp.revision
	CROSS JOIN search_docs d ON d.object_id = o.id AND d.live = 1
	WHERE sp.profile_id = ? AND sp.project_id = ? AND o.type <> 'note'
	ORDER BY sp.object_id, sp.ordinal`

// ErrSemanticCorrupt means a stored vector has the wrong length, a non-finite value or
// a zero norm. The message carries no stored data.
var ErrSemanticCorrupt = errors.New("semantic index is corrupt")

// cosine scores a stored little-endian float32 vector against query, whose norm is qn.
func cosine(query []float32, qn float64, blob []byte) (float64, error) {
	if len(blob) != 4*len(query) {
		return 0, ErrSemanticCorrupt
	}
	var dot, vn float64
	for i, q := range query {
		f := float64(math.Float32frombits(binary.LittleEndian.Uint32(blob[4*i:])))
		dot += float64(q) * f
		vn += f * f
	}
	// A NaN or infinity in the vector makes vn non-finite.
	if vn == 0 || math.IsNaN(vn) || math.IsInf(vn, 0) {
		return 0, ErrSemanticCorrupt
	}
	return dot / (qn * math.Sqrt(vn)), nil
}

// offerHit inserts h into top, which is sorted by score descending and then object ID
// and holds at most k hits. A hit without an object is ignored.
func offerHit(top []SemanticHit, h SemanticHit, k int) []SemanticHit {
	if h.ObjectID == "" {
		return top
	}
	i, _ := slices.BinarySearchFunc(top, h, func(a, b SemanticHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ObjectID, b.ObjectID)
	})
	if i == k {
		return top
	}
	top = slices.Insert(top, i, h)
	return top[:min(len(top), k)]
}

// encodeVector checks a vector's length, finiteness and nonzero norm and returns it as
// little-endian float32.
func encodeVector(v []float32, dims int) ([]byte, error) {
	if dims <= 0 || len(v) != dims {
		return nil, fmt.Errorf("%w: vector has %d dimensions, want %d", ErrInvalid, len(v), dims)
	}
	b := make([]byte, 4*len(v))
	nonzero := false
	for i, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, fmt.Errorf("%w: vector has a non-finite value", ErrInvalid)
		}
		nonzero = nonzero || f != 0
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	if !nonzero {
		return nil, fmt.Errorf("%w: vector is all zeros", ErrInvalid)
	}
	return b, nil
}

// validSemanticProfile requires every identity field and an endpoint without
// credentials, query or fragment, so no secret can be stored with a profile.
func validSemanticProfile(p SemanticProfile) error {
	u, err := url.Parse(p.Endpoint)
	if strings.TrimSpace(p.Provider) == "" || strings.TrimSpace(p.Model) == "" || strings.TrimSpace(p.Preprocessing) == "" ||
		strings.TrimSpace(p.Chunking) == "" || p.BatchCapacity() == 0 ||
		err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("%w: a semantic profile needs a provider, a credential-free endpoint, model, valid dimensions, preprocessing and chunking", ErrInvalid)
	}
	return nil
}
