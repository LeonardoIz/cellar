package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const maxArtifactRefs = 50

// ArtifactRefInput pins a citation of an artifact of the same project. Revision 0 pins the
// artifact's current revision.
type ArtifactRefInput struct {
	ArtifactID string `json:"artifact_id"`
	Revision   int    `json:"revision,omitempty"`
}

// ArtifactReference is a cited artifact as seen by a reader, named like Reference. Filename
// is the one of the cited revision.
type ArtifactReference struct {
	ArtifactID      string `json:"artifact_id"`
	Filename        string `json:"filename"`
	MediaType       string `json:"media_type"` // declared; empty once purged
	CitedRevision   int    `json:"cited_revision"`
	CurrentRevision int    `json:"current_revision"`
	Outdated        bool   `json:"outdated"`
	Removed         bool   `json:"removed"`
	// Purged says that the artifact was deleted for good, or did not come along when its
	// project was imported: only its filename remains.
	Purged bool `json:"purged,omitempty"`
}

// pinnedArtifact is a checked citation, ready to store.
type pinnedArtifact struct {
	ArtifactRefInput
	filename string
}

// validArtifactRefs checks the shape of d's artifacts.
func validArtifactRefs(d Draft) error {
	if _, canvas := d.Fields[FieldCanvas]; canvas && len(d.Artifacts) > 0 {
		return fmt.Errorf("%w: a canvas cites artifacts as image elements, not in artifacts", ErrInvalid)
	}
	if len(d.Artifacts) > maxArtifactRefs {
		return fmt.Errorf("%w: at most %d artifacts", ErrInvalid, maxArtifactRefs)
	}
	seen := map[ArtifactRefInput]bool{}
	for i, a := range d.Artifacts {
		if a.ArtifactID == "" || len(a.ArtifactID) > 64 || a.Revision < 0 {
			return fmt.Errorf("%w: artifact %d needs an artifact_id and a revision that is not negative", ErrInvalid, i+1)
		}
		if seen[a] {
			return fmt.Errorf("%w: artifact %d is listed twice", ErrInvalid, i+1)
		}
		seen[a] = true
	}
	return nil
}

// resolveArtifactRefs checks that every citation names a revision of an artifact of the
// project that is not in the trash, and pins revision 0 to the current one. What is in the
// trash or deleted for good can still be cited exactly as a revision of objectID, empty for a
// new object, already does, so that saving an entry that cites it keeps working.
func resolveArtifactRefs(ctx context.Context, tx *sql.Tx, projectID, objectID string, in []ArtifactRefInput) ([]pinnedArtifact, error) {
	out := make([]pinnedArtifact, len(in))
	seen := map[ArtifactRefInput]bool{}
	for i, r := range in {
		invalid := func(msg string) error { return fmt.Errorf("%w: artifact %d: %s", ErrInvalid, i+1, msg) }
		var current int
		err := tx.QueryRowContext(ctx, `SELECT current_revision FROM artifacts WHERE id = ? AND project_id = ? AND trashed_at IS NULL`,
			r.ArtifactID, projectID).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if r.Revision == 0 {
			r.Revision = current // still 0 if there is none
		}
		query, args := `SELECT filename FROM artifact_revisions WHERE artifact_id = ? AND revision = ?`, []any{r.ArtifactID, r.Revision}
		if r.Revision < 1 || r.Revision > current {
			query, args = `SELECT filename FROM artifact_refs WHERE object_id = ? AND artifact_id = ? AND artifact_revision = ? LIMIT 1`,
				[]any{objectID, r.ArtifactID, r.Revision}
		}
		var filename string
		err = tx.QueryRowContext(ctx, query, args...).Scan(&filename)
		switch {
		case errors.Is(err, sql.ErrNoRows) && current == 0:
			return nil, invalid("artifact not found in this project")
		case errors.Is(err, sql.ErrNoRows):
			return nil, invalid(fmt.Sprintf("revision %d does not exist", r.Revision))
		case err != nil:
			return nil, err
		}
		if seen[r] {
			return nil, invalid("listed twice")
		}
		seen[r] = true
		out[i] = pinnedArtifact{r, filename}
	}
	return out, nil
}

func insertArtifactRefs(ctx context.Context, tx *sql.Tx, objectID string, rev int, list []pinnedArtifact) error {
	for i, a := range list {
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_refs (object_id, revision, position, artifact_id, artifact_revision, filename)
			VALUES (?, ?, ?, ?, ?, ?)`, objectID, rev, i, a.ArtifactID, a.Revision, a.filename); err != nil {
			return err
		}
	}
	return nil
}

// citedArtifacts reads the artifacts that a revision of an object cites, nil if none. The
// caller has checked access to the object.
func (s *Service) citedArtifacts(ctx context.Context, objectID string, rev int) ([]ArtifactReference, error) {
	rows, err := s.db.Read.QueryContext(ctx, `SELECT f.artifact_id, f.filename, coalesce(v.declared_media_type, ''), f.artifact_revision,
			coalesce(x.current_revision, 0), v.artifact_id IS NULL OR x.trashed_at IS NOT NULL, v.artifact_id IS NULL
		FROM artifact_refs f JOIN objects o ON o.id = f.object_id
		LEFT JOIN artifacts x ON x.id = f.artifact_id AND x.project_id = o.project_id
		LEFT JOIN artifact_revisions v ON v.artifact_id = x.id AND v.revision = f.artifact_revision
		WHERE f.object_id = ? AND f.revision = ? ORDER BY f.position`, objectID, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []ArtifactReference
	for rows.Next() {
		var a ArtifactReference
		if err := rows.Scan(&a.ArtifactID, &a.Filename, &a.MediaType, &a.CitedRevision, &a.CurrentRevision, &a.Removed, &a.Purged); err != nil {
			return nil, err
		}
		a.Outdated = a.CitedRevision < a.CurrentRevision
		list = append(list, a)
	}
	return list, rows.Err()
}

// ArtifactCitations is Citations for an artifact: the entries of its project whose current
// revision cites any revision of it, or is a canvas that shows it as an image.
func (s *Service) ArtifactCitations(ctx context.Context, actor Principal, projectRef, artifactID, after string, limit int) ([]Citation, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	var current int
	err = s.db.Read.QueryRowContext(ctx, `SELECT current_revision FROM artifacts WHERE id = ? AND project_id = ? AND trashed_at IS NULL`,
		artifactID, p.ID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Read.QueryContext(ctx, `WITH cite (id, revision) AS (
			SELECT f.object_id, f.artifact_revision FROM artifact_refs f
			JOIN objects o ON o.id = f.object_id AND o.current_revision = f.revision
			WHERE f.artifact_id = ?2
			UNION ALL
			SELECT o.id, json_extract(e.value, '$.revision')
			FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision,
				json_each(json_extract(r.fields, '$.canvas'), '$.elements') e
			WHERE o.project_id = ?1 AND json_type(r.fields, '$.canvas') IS NOT NULL AND json_extract(e.value, '$.artifact_id') = ?2)
		SELECT o.id, o.type, `+formatColumn+`, r.title, r.revision, max(c.revision)
		FROM cite c JOIN objects o ON o.id = c.id
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		WHERE o.project_id = ?1 AND o.id > ?3 AND r.removed = 0 AND (o.type <> 'note' OR ?4 = 'owner')
		GROUP BY o.id ORDER BY o.id LIMIT ?5`, p.ID, artifactID, after, actor.Kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Citation{}
	for rows.Next() {
		var c Citation
		if err := rows.Scan(&c.ObjectID, &c.Type, &c.Format, &c.Title, &c.Revision, &c.CitedRevision); err != nil {
			return nil, err
		}
		c.Outdated = c.CitedRevision < current
		list = append(list, c)
	}
	return list, rows.Err()
}
