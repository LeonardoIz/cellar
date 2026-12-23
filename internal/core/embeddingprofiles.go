package core

import (
	"context"
	"database/sql"
	"errors"

	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// EmbeddingProfile is one provider the owner set up for semantic search, with its key. The
// semantic manager validates it before saving. The key never leaves the server except to
// the provider: no API returns it, so do not add JSON tags or log this type.
type EmbeddingProfile struct {
	Name           string
	Provider       string
	Endpoint       string
	Model          string
	Dimensions     int
	SendDimensions bool
	APIKey         string
}

// EmbeddingProfiles returns every stored profile by name. It is for the semantic manager
// and checks no principal.
func (s *Service) EmbeddingProfiles(ctx context.Context) ([]EmbeddingProfile, error) {
	rows, err := s.db.Read.QueryContext(ctx, `SELECT name, provider, endpoint, model, dimensions, send_dimensions, api_key
		FROM embedding_profiles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmbeddingProfile
	for rows.Next() {
		var p EmbeddingProfile
		if err := rows.Scan(&p.Name, &p.Provider, &p.Endpoint, &p.Model, &p.Dimensions, &p.SendDimensions, &p.APIKey); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveEmbeddingProfile creates or replaces the profile named p.Name. Owner only.
func (s *Service) SaveEmbeddingProfile(ctx context.Context, actor Principal, p EmbeddingProfile) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	// The endpoint rules keep a key from being stored where it would be shown.
	if err := validSemanticProfile(SemanticProfile{Chunking: ChunkingVersion, Profile: embeddings.Profile{
		Provider: p.Provider, Endpoint: p.Endpoint, Model: p.Model, Dimensions: p.Dimensions, Preprocessing: "any"}}); err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO embedding_profiles
			(name, provider, endpoint, model, dimensions, send_dimensions, api_key, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (name) DO UPDATE SET provider = excluded.provider, endpoint = excluded.endpoint, model = excluded.model,
				dimensions = excluded.dimensions, send_dimensions = excluded.send_dimensions, api_key = excluded.api_key, updated_at = excluded.updated_at`,
			p.Name, p.Provider, p.Endpoint, p.Model, p.Dimensions, p.SendDimensions, p.APIKey, s.timestamp())
		return err
	})
}

// DeleteEmbeddingProfile removes a profile and its key. Its cached vectors stay. Owner only.
func (s *Service) DeleteEmbeddingProfile(ctx context.Context, actor Principal, name string) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM embedding_profiles WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrNotFound)
		}
		return nil
	})
}
