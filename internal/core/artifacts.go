package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/blobs"
)

// ErrTooLarge means uploaded content exceeded the configured size limit.
var ErrTooLarge = errors.New("content too large")

const (
	maxFilenameBytes  = 255
	maxMediaTypeBytes = 255
	defaultMediaType  = "application/octet-stream"
)

// Artifact is one immutable revision of a project-scoped file. Every principal with
// access to the project can read it; there are no owner-private artifacts.
// DeclaredMediaType is the uploader's claim, normalized but unverified: adapters must not
// trust it to decide how content is rendered.
type Artifact struct {
	ID                string    `json:"id"`
	ProjectID         string    `json:"project_id"`
	Revision          int       `json:"revision"`
	CurrentRevision   int       `json:"current_revision"`
	Filename          string    `json:"filename"`
	DeclaredMediaType string    `json:"declared_media_type"`
	Digest            string    `json:"digest"` // SHA-256, lowercase hex; never an access key
	Size              int64     `json:"size"`
	Author            Author    `json:"author"`
	CreatedAt         time.Time `json:"created_at"`
}

// ArtifactInput is the metadata of a new artifact revision. An empty MediaType is
// stored as application/octet-stream. Page changes the artifact's page along with it.
type ArtifactInput struct {
	Filename  string     `json:"filename"`
	MediaType string     `json:"media_type,omitempty"`
	Page      PageChange `json:"-"`
}

// Artifacts stores artifact metadata in SQLite and bytes in a blob store.
// It shares the database, clock and access policy of the Service it was built from.
type Artifacts struct {
	svc      *Service
	blobs    *blobs.Store
	maxBytes int64
}

// NewArtifacts returns the artifact service. maxBytes bounds each upload and must be positive.
func NewArtifacts(svc *Service, b *blobs.Store, maxBytes int64) (*Artifacts, error) {
	if svc == nil || b == nil {
		return nil, errors.New("core: artifacts need a service and a blob store")
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("core: artifact size limit must be positive, got %d", maxBytes)
	}
	return &Artifacts{svc: svc, blobs: b, maxBytes: maxBytes}, nil
}

// CollectBlobs removes stored bytes that no revision of any artifact references and
// abandoned uploads, both once older than blobs.Grace at now. It returns blobs.ErrBusy
// without waiting while an upload or backup holds the store, and stops without removing
// anything further on the first database or file system error.
func (a *Artifacts) CollectBlobs(ctx context.Context, now time.Time) (blobs.Stats, error) {
	st, err := a.blobs.Collect(ctx, now, func(ctx context.Context, digest string) (bool, error) {
		var one int
		err := a.svc.db.Read.QueryRowContext(ctx, `SELECT 1 FROM artifact_revisions WHERE digest = ? LIMIT 1`, digest).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	})
	return st, hidePath(err)
}

// MaxBytes returns the per-revision size limit.
func (a *Artifacts) MaxBytes() int64 { return a.maxBytes }

// Create stores r as revision 1 of a new artifact in a project. With a non-empty
// idemKey, retrying the same request with the same bytes returns the original result;
// reusing the key for different metadata, page change, bytes or target fails with ErrConflict.
func (a *Artifacts) Create(ctx context.Context, actor Principal, projectRef, idemKey string, in ArtifactInput, r io.Reader) (Artifact, error) {
	return a.write(ctx, actor, projectRef, "", idemKey, 0, in, r)
}

// Update stores r as a new revision. expected must be the current revision, otherwise
// the update fails with a *ConflictError naming the revision that intervened.
func (a *Artifacts) Update(ctx context.Context, actor Principal, projectRef, artifactID, idemKey string, expected int, in ArtifactInput, r io.Reader) (Artifact, error) {
	if artifactID == "" {
		return Artifact{}, fmt.Errorf("%w: artifact ID is required", ErrInvalid)
	}
	if expected < 1 {
		return Artifact{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return a.write(ctx, actor, projectRef, artifactID, idemKey, expected, in, r)
}

// Delete moves an artifact to the trash with every revision and its page.
// For the owner or a client with full access.
func (a *Artifacts) Delete(ctx context.Context, actor Principal, projectRef, artifactID string) error {
	if err := canManage(ctx, a.svc.db.Read, actor); err != nil {
		return err
	}
	var p Project
	err := a.svc.db.Write(ctx, func(tx *sql.Tx) error {
		var err error
		if p, err = resolveManageable(ctx, tx, actor, projectRef); err != nil {
			return err
		}
		var name string
		err = tx.QueryRowContext(ctx, `SELECT r.filename FROM artifacts x JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision
			WHERE x.id = ? AND x.project_id = ? AND x.trashed_at IS NULL`, artifactID, p.ID).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return a.svc.trashTx(ctx, tx, actor, "artifacts", artifactID, logChange{action: LogDelete, projectID: p.ID, artifactID: artifactID, title: name})
	})
	if err == nil {
		a.svc.publishTarget(p.ID, artifactID)
	}
	return err
}

// CheckWrite reports whether actor may now store in as a new artifact, or as a new revision
// of artifactID if it is not empty. It returns the project and in as it would be stored.
func (a *Artifacts) CheckWrite(ctx context.Context, actor Principal, projectRef, artifactID string, in ArtifactInput) (Project, ArtifactInput, error) {
	in, err := normalizeArtifactInput(in)
	if err != nil {
		return Project{}, in, err
	}
	p, err := resolveWritable(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil || artifactID == "" {
		return p, in, err
	}
	var found int
	err = a.svc.db.Read.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE id = ? AND project_id = ? AND trashed_at IS NULL`, artifactID, p.ID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return p, in, err
}

// write checks access, streams r into the blob store outside the writer lock, then
// checks access again and records the revision and its page change in one transaction. Bytes are durable
// before any row references them. A failed or rejected write may leave an unreferenced
// blob behind for CollectBlobs.
func (a *Artifacts) write(ctx context.Context, actor Principal, projectRef, artifactID, idemKey string, expected int, in ArtifactInput, r io.Reader) (Artifact, error) {
	if err := validIdemKey(idemKey); err != nil {
		return Artifact{}, err
	}
	// Refuse before reading a single byte from a principal without write access.
	p, in, err := a.CheckWrite(ctx, actor, projectRef, artifactID, in)
	if err != nil {
		return Artifact{}, err
	}

	// Hold the store from before staging until the revision is committed, so collection
	// cannot remove a blob this write is about to reference, including an old orphan Put reuses.
	release, err := a.blobs.Hold(ctx)
	if err != nil {
		return Artifact{}, hidePath(err)
	}
	defer release()
	b, err := a.blobs.Put(ctx, r, a.maxBytes)
	if errors.Is(err, blobs.ErrTooLarge) {
		return Artifact{}, fmt.Errorf("%w: artifacts are limited to %d bytes", ErrTooLarge, a.maxBytes)
	}
	if err != nil {
		return Artifact{}, hidePath(err)
	}

	label := "create"
	if artifactID != "" {
		label = "update"
	}
	request := []any{p.ID, label, artifactID, expected, in, b.Digest, b.Size}
	req, err := json.Marshal(append(request, in.Page))
	if err != nil {
		return Artifact{}, err
	}
	hash := sha256.Sum256(req)
	// Up to 0.4.0 the hash left the page out, so such a key replays whatever page is asked for.
	if req, err = json.Marshal(request); err != nil {
		return Artifact{}, err
	}
	pageless := sha256.Sum256(req)

	id, rev, replay := artifactID, 0, false
	err = a.svc.db.Write(ctx, func(tx *sql.Tx) error {
		// Access may have been removed while the bytes were streaming.
		p2, err := resolveWritable(ctx, tx, actor, projectRef)
		if err != nil {
			return err
		}
		if p2.ID != p.ID {
			return fmt.Errorf("%w: project %q changed during the upload", ErrConflict, projectRef)
		}
		if idemKey != "" {
			var stored []byte
			err := tx.QueryRowContext(ctx, `SELECT request_hash, artifact_id, revision FROM artifact_idempotency WHERE principal_id = ? AND key = ?`,
				actor.ID, idemKey).Scan(&stored, &id, &rev)
			if err == nil {
				if !bytes.Equal(stored, hash[:]) && !bytes.Equal(stored, pageless[:]) {
					return fmt.Errorf("%w: idempotency key was already used for a different request", ErrConflict)
				}
				replay = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		now := a.svc.timestamp()
		if artifactID == "" {
			if id, err = newID(); err != nil {
				return err
			}
			rev = 1
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifacts (id, project_id, current_revision, created_by, created_at)
				VALUES (?, ?, 1, ?, ?)`, id, p.ID, actor.ID, now); err != nil {
				return err
			}
		} else {
			var current int
			var author string
			err := tx.QueryRowContext(ctx, `SELECT x.current_revision, u.name FROM artifacts x
				JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision
				JOIN principals u ON u.id = r.author_id
				WHERE x.id = ? AND x.project_id = ? AND x.trashed_at IS NULL`, artifactID, p.ID).Scan(&current, &author)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if current != expected {
				return &ConflictError{current, fmt.Sprintf("expected revision %d but the artifact is at revision %d by %s", expected, current, author)}
			}
			rev = current + 1
			if _, err := tx.ExecContext(ctx, `UPDATE artifacts SET current_revision = ? WHERE id = ?`, rev, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_revisions
			(artifact_id, revision, filename, declared_media_type, digest, size, author_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, rev, in.Filename, in.MediaType, b.Digest, b.Size, actor.ID, now); err != nil {
			return err
		}
		if in.Page != (PageChange{}) {
			page, err := readPage(ctx, tx, id)
			if err != nil {
				return err
			}
			if _, err := a.svc.setPageTx(ctx, tx, actor, p.ID, id, in.Page.Apply(page)); err != nil {
				return err
			}
		}
		if idemKey == "" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO artifact_idempotency (principal_id, key, request_hash, artifact_id, revision, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, actor.ID, idemKey, hash[:], id, rev, now)
		return err
	})
	if err != nil {
		return Artifact{}, err
	}
	if !replay {
		a.svc.publish(Event{Kind: "artifacts", ProjectID: p.ID, ArtifactID: id, Revision: rev})
	}
	// The write is committed: a deadline or cancellation must not turn it into a failure.
	return a.Get(context.WithoutCancel(ctx), actor, projectRef, id, rev)
}

// artifactSelect reads one artifact revision per row, with its author, for scanArtifacts. Nothing in the
// trash, or in a project that is, comes out of it.
const artifactSelect = `SELECT x.id, x.project_id, x.current_revision, r.revision, r.filename, r.declared_media_type,
		r.digest, r.size, r.created_at, u.id, u.name, u.kind
	FROM artifacts x JOIN artifact_revisions r ON r.artifact_id = x.id AND x.trashed_at IS NULL
	JOIN projects live ON live.id = x.project_id AND live.trashed_at IS NULL
	JOIN principals u ON u.id = r.author_id `

func (a *Artifacts) scanArtifacts(ctx context.Context, query string, args ...any) ([]Artifact, error) {
	rows, err := a.svc.db.Read.QueryContext(ctx, artifactSelect+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Artifact{}
	for rows.Next() {
		var x Artifact
		var created string
		if err := rows.Scan(&x.ID, &x.ProjectID, &x.CurrentRevision, &x.Revision, &x.Filename, &x.DeclaredMediaType,
			&x.Digest, &x.Size, &created, &x.Author.ID, &x.Author.Name, &x.Author.Kind); err != nil {
			return nil, err
		}
		if x.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		list = append(list, x)
	}
	return list, rows.Err()
}

// Get returns the metadata of revision rev of an artifact, or of its current revision when rev is 0.
func (a *Artifacts) Get(ctx context.Context, actor Principal, projectRef, artifactID string, rev int) (Artifact, error) {
	p, err := resolveProject(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil {
		return Artifact{}, err
	}
	list, err := a.scanArtifacts(ctx, `WHERE x.id = ?2 AND x.project_id = ?3
		AND r.revision = CASE WHEN ?1 = 0 THEN x.current_revision ELSE ?1 END`, rev, artifactID, p.ID)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Artifact{}, err
	}
	return list[0], nil
}

// List returns the current revision of every artifact in a project, most recently changed first.
// shortcut: no pagination, add a cursor once projects hold thousands of artifacts.
func (a *Artifacts) List(ctx context.Context, actor Principal, projectRef string) ([]Artifact, error) {
	p, err := resolveProject(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil {
		return nil, err
	}
	return a.scanArtifacts(ctx, `WHERE x.project_id = ? AND r.revision = x.current_revision
		ORDER BY r.created_at DESC, x.id DESC`, p.ID)
}

// Revisions returns every revision of one artifact, oldest first.
func (a *Artifacts) Revisions(ctx context.Context, actor Principal, projectRef, artifactID string) ([]Artifact, error) {
	p, err := resolveProject(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil {
		return nil, err
	}
	list, err := a.scanArtifacts(ctx, `WHERE x.id = ? AND x.project_id = ? ORDER BY r.revision`, artifactID, p.ID)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	return list, err
}

// History returns every artifact revision in a project, newest first, in the order of
// Service.History so the two can be merged by created_at. Owner only.
// shortcut: no pagination, like Service.History.
func (a *Artifacts) History(ctx context.Context, actor Principal, projectRef, before string, limit int) ([]Artifact, error) {
	if !actor.IsOwner() {
		return nil, ErrForbidden
	}
	p, err := resolveProject(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil {
		return nil, err
	}
	bounds, err := historyBounds(before, limit)
	if err != nil {
		return nil, err
	}
	return a.scanArtifacts(ctx, `WHERE x.project_id = ?`+historyPage("x.id"), append([]any{p.ID}, bounds...)...)
}

// AttachmentPrefix starts every Markdown attachment reference.
const AttachmentPrefix = "attachments/"

// Resolve returns the artifact revision a Markdown attachment reference names in one project:
//
//	attachments/<sha256>/<filename>  the newest revision in the project with exactly these bytes, current or not;
//	                                 pinned and portable, because export and import keep digests. The filename is a label.
//	attachments/<filename>           the current revision of the only artifact whose current filename is exactly this.
//
// Several artifacts with that current filename make a name ambiguous: ErrConflict. Nothing outside the project,
// no other path form and no URL ever resolves.
func (a *Artifacts) Resolve(ctx context.Context, actor Principal, projectRef, ref string) (Artifact, error) {
	rest, ok := strings.CutPrefix(ref, AttachmentPrefix)
	if !ok {
		return Artifact{}, fmt.Errorf("%w: an attachment reference starts with %q", ErrInvalid, AttachmentPrefix)
	}
	digest, name, pinned := strings.Cut(rest, "/")
	if !pinned {
		name = digest
	} else if !blobs.ValidDigest(digest) {
		return Artifact{}, fmt.Errorf("%w: use attachments/<filename> or attachments/<sha256>/<filename> with a lowercase hex SHA-256", ErrInvalid)
	}
	if err := validFilename(name); err != nil {
		return Artifact{}, err
	}
	p, err := resolveProject(ctx, a.svc.db.Read, actor, projectRef)
	if err != nil {
		return Artifact{}, err
	}
	var list []Artifact
	if pinned {
		list, err = a.scanArtifacts(ctx, `WHERE x.project_id = ? AND r.digest = ? ORDER BY r.created_at DESC, x.id DESC, r.revision DESC LIMIT 1`, p.ID, digest)
	} else {
		list, err = a.scanArtifacts(ctx, `WHERE x.project_id = ? AND r.revision = x.current_revision AND r.filename = ? ORDER BY x.id LIMIT 2`, p.ID, name)
	}
	switch {
	case err != nil:
		return Artifact{}, err
	case len(list) == 0:
		return Artifact{}, ErrNotFound
	case len(list) > 1:
		return Artifact{}, fmt.Errorf("%w: several artifacts in this project are named %q; refer to one as attachments/<sha256>/%s", ErrConflict, name, name)
	}
	return list[0], nil
}

// MaxContentBytes bounds the revision bytes Content returns in memory.
const MaxContentBytes = 4 << 20

// Content returns revision rev of an artifact (0 for current) with its bytes, for the
// owner's in-app preview. Owner only; revisions above MaxContentBytes fail with ErrTooLarge.
func (a *Artifacts) Content(ctx context.Context, actor Principal, projectRef, artifactID string, rev int) (Artifact, []byte, error) {
	if !actor.IsOwner() {
		return Artifact{}, nil, ErrForbidden
	}
	x, rc, err := a.Open(ctx, actor, projectRef, artifactID, rev)
	if err != nil {
		return Artifact{}, nil, err
	}
	defer rc.Close()
	if x.Size > MaxContentBytes {
		return Artifact{}, nil, fmt.Errorf("%w: only revisions up to %d bytes can be read inline; use a download grant", ErrTooLarge, MaxContentBytes)
	}
	b, err := io.ReadAll(io.LimitReader(rc, MaxContentBytes+1))
	if err != nil {
		return Artifact{}, nil, err
	}
	if int64(len(b)) != x.Size {
		return Artifact{}, nil, fmt.Errorf("artifact content does not match its recorded size")
	}
	return x, b, nil
}

// Open authorizes actor for revision rev of an artifact (0 for current) and returns its
// metadata with a reader over its immutable bytes. The caller must close the reader.
func (a *Artifacts) Open(ctx context.Context, actor Principal, projectRef, artifactID string, rev int) (Artifact, io.ReadSeekCloser, error) {
	x, err := a.Get(ctx, actor, projectRef, artifactID, rev)
	if err != nil {
		return Artifact{}, nil, err
	}
	f, err := a.blobs.Open(x.Digest)
	if err != nil {
		return Artifact{}, nil, fmt.Errorf("artifact content unavailable: %w", hidePath(err))
	}
	return x, content{f}, nil
}

// content hides the *os.File, and with it the storage path, from callers.
type content struct{ f *os.File }

func (c content) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	return n, hidePath(err)
}

func (c content) Seek(off int64, whence int) (int64, error) {
	pos, err := c.f.Seek(off, whence)
	return pos, hidePath(err)
}

func (c content) Close() error { return hidePath(c.f.Close()) }

// hidePath strips file paths from filesystem errors so they never reach adapters.
func hidePath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err
}

// normalizeArtifactInput validates the filename and canonicalizes the declared media type and page change.
func normalizeArtifactInput(in ArtifactInput) (ArtifactInput, error) {
	if err := validFilename(in.Filename); err != nil {
		return in, err
	}
	var err error
	if in.Page, err = in.Page.normalize(); err != nil {
		return in, err
	}
	if in.MediaType == "" {
		in.MediaType = defaultMediaType
		return in, nil
	}
	if len(in.MediaType) > maxMediaTypeBytes {
		return in, fmt.Errorf("%w: media type must be at most %d bytes", ErrInvalid, maxMediaTypeBytes)
	}
	typ, params, err := mime.ParseMediaType(in.MediaType)
	if err != nil || !strings.Contains(typ, "/") {
		return in, fmt.Errorf("%w: media type must have the form type/subtype", ErrInvalid)
	}
	in.MediaType = mime.FormatMediaType(typ, params)
	if in.MediaType == "" || len(in.MediaType) > maxMediaTypeBytes {
		return in, fmt.Errorf("%w: media type is not representable", ErrInvalid)
	}
	return in, nil
}

// validFilename accepts a single path component of printable UTF-8 that is safe to
// show and to suggest as a download name: no separators, controls or bidi formatting.
func validFilename(name string) error {
	invalid := fmt.Errorf("%w: filename must be 1-%d bytes of printable UTF-8 without path separators or surrounding spaces",
		ErrInvalid, maxFilenameBytes)
	if name == "" || len(name) > maxFilenameBytes || !utf8.ValidString(name) || name == "." || name == ".." ||
		strings.TrimSpace(name) != name {
		return invalid
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return invalid
		}
	}
	return nil
}
