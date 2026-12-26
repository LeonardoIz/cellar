package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Who can open an artifact's page, its lasting address on the artifact origin.
const (
	PagePrivate  = "private"  // the signed-in owner
	PageUnlisted = "unlisted" // anyone with the address, which nothing lists
)

const maxPageDescription = 500 // characters

// ArtifactPage is how an artifact appears on the artifact origin. The page always shows the
// artifact's current revision. An empty Title stands for the filename.
type ArtifactPage struct {
	Key         string `json:"-"` // names the page in its address; random and fixed
	Visibility  string `json:"visibility"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// PageChange is what a write sets on an artifact's page. An omitted field stays as it is.
type PageChange struct {
	Visibility  string  `json:"visibility,omitempty"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (c PageChange) apply(p ArtifactPage) ArtifactPage {
	if c.Visibility != "" {
		p.Visibility = c.Visibility
	}
	if c.Title != nil {
		p.Title = *c.Title
	}
	if c.Description != nil {
		p.Description = *c.Description
	}
	return p
}

// change returns the change that leaves a page as p.
func (p ArtifactPage) change() PageChange {
	return PageChange{Visibility: p.Visibility, Title: &p.Title, Description: &p.Description}
}

// normalize returns c with its values as SetPage would store them.
func (c PageChange) normalize() (PageChange, error) {
	p, err := NormalizePage(c.apply(ArtifactPage{Visibility: PagePrivate}))
	if c.Visibility != "" {
		c.Visibility = p.Visibility
	}
	if c.Title != nil {
		c.Title = &p.Title
	}
	if c.Description != nil {
		c.Description = &p.Description
	}
	return c, err
}

// PageEntry is one artifact at its current revision with its page.
type PageEntry struct {
	Artifact Artifact     `json:"artifact"`
	Page     ArtifactPage `json:"page"`
	Project  string       `json:"project"` // name
}

// Page returns an artifact's page, private and untitled until SetPage. Only a principal that
// may write in the project sees it: the address of an unlisted page is all it takes to open it.
func (a *Artifacts) Page(ctx context.Context, actor Principal, projectRef, artifactID string) (ArtifactPage, error) {
	if _, err := resolveWritable(ctx, a.svc.db.Read, actor, projectRef); err != nil {
		return ArtifactPage{}, err
	}
	x, err := a.Get(ctx, actor, projectRef, artifactID, 0)
	if err != nil {
		return ArtifactPage{}, err
	}
	var p ArtifactPage
	err = a.svc.db.Read.QueryRowContext(ctx, `SELECT key, visibility, title, description FROM artifact_pages WHERE artifact_id = ?`, x.ID).
		Scan(&p.Key, &p.Visibility, &p.Title, &p.Description)
	return p, err
}

// NormalizePage returns p as SetPage stores it, or why SetPage would refuse it.
func NormalizePage(p ArtifactPage) (ArtifactPage, error) {
	switch p.Visibility {
	case PagePrivate, PageUnlisted:
	case "public": // Clients may retry an unlisted page change with this alias.
		p.Visibility = PageUnlisted
	default:
		return ArtifactPage{}, fmt.Errorf("%w: visibility must be private or unlisted", ErrInvalid)
	}
	p.Title, p.Description = strings.TrimSpace(p.Title), strings.TrimSpace(p.Description)
	if p.Title != "" && validName(p.Title) != nil {
		return ArtifactPage{}, fmt.Errorf("%w: title must be at most 200 characters without control characters", ErrInvalid)
	}
	if !utf8.ValidString(p.Description) || utf8.RuneCountInString(p.Description) > maxPageDescription || strings.ContainsFunc(p.Description, unicode.IsControl) {
		return ArtifactPage{}, fmt.Errorf("%w: description must be one line of at most %d characters", ErrInvalid, maxPageDescription)
	}
	return p, nil
}

// SetPage replaces an artifact's page, except its key.
func (a *Artifacts) SetPage(ctx context.Context, actor Principal, projectRef, artifactID string, p ArtifactPage) (ArtifactPage, error) {
	p, err := NormalizePage(p)
	if err != nil {
		return ArtifactPage{}, err
	}
	return a.ChangePage(ctx, actor, projectRef, artifactID, p.change())
}

// ChangePage changes only what c sets on an artifact's page, whatever else changes it
// meanwhile. Whoever may write in the project may also open its artifacts to anyone.
func (a *Artifacts) ChangePage(ctx context.Context, actor Principal, projectRef, artifactID string, c PageChange) (ArtifactPage, error) {
	c, err := c.normalize()
	if err != nil {
		return ArtifactPage{}, err
	}
	x, err := a.Get(ctx, actor, projectRef, artifactID, 0)
	if err != nil {
		return ArtifactPage{}, err
	}
	var p ArtifactPage
	err = a.svc.db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := resolveWritable(ctx, tx, actor, projectRef); err != nil {
			return err
		}
		p, err = a.svc.setPageTx(ctx, tx, actor, x.ProjectID, x.ID, c)
		return err
	})
	if err != nil {
		return ArtifactPage{}, err
	}
	a.svc.publish(Event{Kind: "artifacts", ProjectID: x.ProjectID, ArtifactID: x.ID, Revision: x.CurrentRevision})
	return p, nil
}

func (s *Service) setPageTx(ctx context.Context, tx *sql.Tx, actor Principal, projectID, artifactID string, c PageChange) (ArtifactPage, error) {
	var old ArtifactPage
	var filename string
	err := tx.QueryRowContext(ctx, `SELECT g.key, g.visibility, g.title, g.description, r.filename FROM artifact_pages g
		JOIN artifacts x ON x.id = g.artifact_id JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision WHERE x.id = ? AND x.trashed_at IS NULL`, artifactID).
		Scan(&old.Key, &old.Visibility, &old.Title, &old.Description, &filename)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	p := c.apply(old)
	if err != nil || p == old {
		return p, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE artifact_pages SET visibility = ?, title = ?, description = ? WHERE artifact_id = ?`,
		p.Visibility, p.Title, p.Description, artifactID); err != nil {
		return p, err
	}
	return p, s.logTx(ctx, tx, actor.ID, logChange{action: LogPage, projectID: projectID, artifactID: artifactID, title: filename,
		before: pageValues(old), after: pageValues(p)})
}

// Pages lists the artifacts of every project with their pages, most recently changed first.
// Owner only.
// shortcut: no pagination, like List.
func (a *Artifacts) Pages(ctx context.Context, actor Principal) ([]PageEntry, error) {
	if !actor.IsOwner() {
		return nil, ErrForbidden
	}
	rows, err := a.svc.db.Read.QueryContext(ctx, `SELECT x.id, x.project_id, j.name, x.current_revision, r.filename, r.declared_media_type,
			r.digest, r.size, r.created_at, u.id, u.name, u.kind, g.key, g.visibility, g.title, g.description
		FROM artifacts x JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision
		JOIN projects j ON j.id = x.project_id AND j.trashed_at IS NULL JOIN artifact_pages g ON g.artifact_id = x.id
		JOIN principals u ON u.id = r.author_id
		WHERE x.trashed_at IS NULL ORDER BY r.created_at DESC, x.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []PageEntry{}
	for rows.Next() {
		var e PageEntry
		var created string
		x := &e.Artifact
		if err := rows.Scan(&x.ID, &x.ProjectID, &e.Project, &x.CurrentRevision, &x.Filename, &x.DeclaredMediaType,
			&x.Digest, &x.Size, &created, &x.Author.ID, &x.Author.Name, &x.Author.Kind, &e.Page.Key, &e.Page.Visibility, &e.Page.Title, &e.Page.Description); err != nil {
			return nil, err
		}
		x.Revision = x.CurrentRevision
		if x.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// OpenPage returns the current revision of the artifact whose page is key and its bytes for viewer,
// who may be the zero Principal of a visitor nobody has authenticated.
// To anybody but the owner a private artifact does not exist. The caller must close the reader.
func (a *Artifacts) OpenPage(ctx context.Context, viewer Principal, key string) (PageEntry, io.ReadSeekCloser, error) {
	var id string
	p := ArtifactPage{Key: key}
	err := a.svc.db.Read.QueryRowContext(ctx, `SELECT artifact_id, visibility, title, description FROM artifact_pages WHERE key = ?`, key).
		Scan(&id, &p.Visibility, &p.Title, &p.Description)
	if errors.Is(err, sql.ErrNoRows) || err == nil && p.Visibility == PagePrivate && !viewer.IsOwner() {
		return PageEntry{}, nil, ErrNotFound
	}
	if err != nil {
		return PageEntry{}, nil, err
	}
	list, err := a.scanArtifacts(ctx, `WHERE x.id = ? AND r.revision = x.current_revision`, id)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return PageEntry{}, nil, err
	}
	f, err := a.blobs.Open(list[0].Digest)
	if err != nil {
		return PageEntry{}, nil, fmt.Errorf("artifact content unavailable: %w", hidePath(err))
	}
	return PageEntry{Artifact: list[0], Page: p}, content{f}, nil
}
