package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Object types. Notes are private to the owner; every other type is visible to the
// clients with access to its project.
const (
	TypeDocument = "document"
	TypeNote     = "note"
	TypeFinding  = "finding"
	TypeDecision = "decision"
	TypeHandoff  = "handoff"
	TypeSkill    = "skill"
)

// objectFields lists the extra fields each type accepts. A handoff's title is its objective; a
// skill's title is its name.
var objectFields = map[string][]string{
	TypeDocument: {FieldCanvas, FieldStatus, FieldReplacedBy},
	TypeNote:     {FieldCanvas, FieldStatus, FieldReplacedBy},
	TypeFinding:  {FieldStatus, FieldReplacedBy},
	TypeDecision: {FieldStatus, FieldReplacedBy},
	TypeHandoff:  {"progress", "next_action", FieldStatus},
	TypeSkill:    {FieldDescription},
}

// FieldStatus of a handoff is StatusDone once its work is finished, and of a document, note,
// finding or decision StatusHistorical once it is superseded. It is absent otherwise. Context
// leaves out both. FieldReplacedBy may name the entry that replaces a historical one, which
// one of the revision's references must cite.
const (
	FieldStatus      = "status"
	StatusDone       = "done"
	StatusHistorical = "historical"
	FieldReplacedBy  = "replaced_by"
)

// closedColumn is true for the current state r of a finished handoff o.
const closedColumn = `(o.type = 'handoff' AND coalesce(json_extract(r.fields, '$.status'), '') = 'done')`

// historicalColumn is true for the current state r of a historical entry.
const historicalColumn = `(coalesce(json_extract(r.fields, '$.status'), '') = 'historical')`

const (
	maxObjectBody  = 256 << 10
	maxFieldRunes  = 4000
	maxReferences  = 50
	maxIdemKeySize = 200
)

// Author attributes a revision to the principal that wrote it.
type Author struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// RefInput pins a reference to a revision of another object, of any project of this
// Cellar, optionally to one Markdown section. Revision 0 pins the target's current revision.
type RefInput struct {
	ObjectID string `json:"object_id"`
	Revision int    `json:"revision,omitempty"`
	Section  string `json:"section,omitempty"`
}

// Draft is the content of a new revision.
type Draft struct {
	Type       string             `json:"type,omitempty"`
	Title      string             `json:"title"`
	Body       string             `json:"body"`
	Fields     map[string]string  `json:"fields,omitempty"`
	References []RefInput         `json:"references,omitempty"`
	Artifacts  []ArtifactRefInput `json:"artifacts,omitempty"`
}

// Reference is a stored reference as seen by a reader: the cited revision and the
// target's current one, so a reader can tell when the evidence has changed.
type Reference struct {
	ObjectID        string `json:"object_id"`
	Type            string `json:"type"`
	Title           string `json:"title"`
	Section         string `json:"section,omitempty"`
	CitedRevision   int    `json:"cited_revision"`
	CurrentRevision int    `json:"current_revision"`
	Outdated        bool   `json:"outdated"`
	Removed         bool   `json:"removed"`
	// Purged says that the target was deleted for good, or belongs to a project that did not
	// come along when this one was imported: only its title remains.
	Purged bool `json:"purged,omitempty"`
	ForeignProject
}

// ForeignProject names the project of an entry at the other end of a reference. It is
// empty when both ends belong to the same one.
type ForeignProject struct {
	ProjectID   string `json:"project_id,omitempty"`
	Project     string `json:"project,omitempty"`
	ProjectSlug string `json:"project_slug,omitempty"` // also empty once the project was deleted for good
}

// Citation is an entry whose current revision cites another one.
type Citation struct {
	ObjectID string `json:"object_id"`
	Type     string `json:"type"`
	Format   string `json:"format"`
	Title    string `json:"title"`
	Revision int    `json:"revision"`
	// CitedRevision is the newest revision it cites.
	CitedRevision int  `json:"cited_revision"`
	Outdated      bool `json:"outdated"`
	ForeignProject
}

// OutdatedCitation is one reference of an entry's current revision to a revision that its
// target has since left behind.
type OutdatedCitation struct {
	ObjectID string      `json:"object_id"`
	Type     string      `json:"type"`
	Format   string      `json:"format"`
	Title    string      `json:"title"`
	Revision int         `json:"revision"`
	Target   CitedTarget `json:"target"`
	position int         // of the reference in that revision
}

// Cursor names this reference for the after of OutdatedCitations.
func (c OutdatedCitation) Cursor() string { return fmt.Sprintf("%s_%d", c.ObjectID, c.position) }

// CitedTarget is the other end of an outdated citation. Title is that of its current revision.
type CitedTarget struct {
	ObjectID        string `json:"object_id"`
	Type            string `json:"type"`
	Title           string `json:"title"`
	Section         string `json:"section,omitempty"`
	CitedRevision   int    `json:"cited_revision"`
	CurrentRevision int    `json:"current_revision"`
	// SectionMissing says that the current revision no longer has the cited section.
	SectionMissing bool `json:"section_missing,omitempty"`
	ForeignProject
}

// Object is one revision of an object. Author and CreatedAt belong to that revision.
type Object struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"project_id"`
	Type            string            `json:"type"`
	Revision        int               `json:"revision"`
	CurrentRevision int               `json:"current_revision"`
	Removed         bool              `json:"removed"`
	Format          string            `json:"format"` // markdown, or canvas when fields.canvas holds the content
	Title           string            `json:"title"`
	Body            string            `json:"body"`
	Fields          map[string]string `json:"fields"`
	References      []Reference       `json:"references"`
	// Artifacts are the artifacts of its project that the revision cites.
	Artifacts []ArtifactReference `json:"artifacts,omitempty"`
	// CitedBy counts the other entries whose current revision cites any revision of this one.
	CitedBy   int       `json:"cited_by,omitempty"`
	Author    Author    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// Change summarizes one revision for listings and history.
type Change struct {
	ObjectID  string    `json:"object_id"`
	Type      string    `json:"type"`
	Revision  int       `json:"revision"`
	Action    string    `json:"action"`
	Undoes    int       `json:"undoes,omitempty"`
	Removed   bool      `json:"removed"`
	Format    string    `json:"format"`
	Title     string    `json:"title"`
	Author    Author    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
	// Description says when to use a skill; other types have none.
	Description string `json:"description,omitempty"`
	// Closed marks a finished handoff.
	Closed bool `json:"closed,omitempty"`
	// Historical marks a superseded entry.
	Historical bool `json:"historical,omitempty"`
	// Excerpt is a short plain-text line from a current, non-removed entry, set only by
	// ListObjectsWithExcerpts.
	Excerpt string `json:"excerpt,omitempty"`
	// CitedBy is as in Object, set only by ListObjectsWithExcerpts.
	CitedBy int `json:"cited_by,omitempty"`
}

// Section is the content under one Markdown heading of an object revision.
type Section struct {
	ObjectID        string `json:"object_id"`
	Title           string `json:"title"`
	Section         string `json:"section"`
	Revision        int    `json:"revision"`
	CurrentRevision int    `json:"current_revision"`
	Content         string `json:"content"`
}

// ConflictError reports that an object moved past the expected revision.
type ConflictError struct {
	CurrentRevision int
	msg             string
}

func (e *ConflictError) Error() string { return "conflict: " + e.msg }
func (e *ConflictError) Unwrap() error { return ErrConflict }

// RevisionConflict reports a mismatch against a visible object's current revision.
func RevisionConflict(expected, current int, author string) *ConflictError {
	return &ConflictError{current, fmt.Sprintf("expected revision %d but the object is at revision %d by %s", expected, current, author)}
}

// noteFilter hides what was deleted for good, and notes unless ?kind is the owner. It
// expects the objects table as o.
const noteFilter = `(o.purged_at IS NULL AND (o.type <> 'note' OR ? = 'owner'))`

// citedBy counts the entries of any project that cite object o now, leaving out notes unless
// ?kind is the owner, and projects in the trash.
const citedBy = `(SELECT count(DISTINCT c.id) FROM refs cf JOIN objects c ON c.id = cf.object_id AND c.current_revision = cf.revision
	JOIN revisions cv ON cv.object_id = c.id AND cv.revision = c.current_revision
	JOIN projects cp ON cp.id = c.project_id AND cp.trashed_at IS NULL
	WHERE cf.target_id = o.id AND c.id <> o.id AND cv.removed = 0 AND (c.type <> 'note' OR ? = 'owner'))`

// CreateObject stores revision 1 of a new object. With a non-empty idemKey, retrying
// the same request returns the original result instead of creating a second object.
func (s *Service) CreateObject(ctx context.Context, actor Principal, projectRef, idemKey string, d Draft) (Object, error) {
	if d.Type == TypeNote && !actor.IsOwner() {
		return Object{}, ErrForbidden
	}
	if err := prepareCanvas(&d); err != nil {
		return Object{}, err
	}
	if err := settleReplacement(&d, "", replacement{}); err != nil {
		return Object{}, err
	}
	if err := validDraft(d); err != nil {
		return Object{}, err
	}
	return s.mutate(ctx, actor, projectRef, idemKey, []any{"create", d}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		refs, err := resolveDraft(ctx, tx, actor, p.ID, "", &d)
		if err != nil {
			return "", 0, err
		}
		cited, err := resolveArtifactRefs(ctx, tx, p.ID, "", d.Artifacts)
		if err != nil {
			return "", 0, err
		}
		id, err := newID()
		if err != nil {
			return "", 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO objects (id, project_id, type, current_revision, created_by, created_at)
			VALUES (?, ?, ?, 1, ?, ?)`, id, p.ID, d.Type, actor.ID, now); err != nil {
			return "", 0, err
		}
		if err := insertRevision(ctx, tx, id, 1, d, refs, actor.ID, now); err != nil {
			return "", 0, err
		}
		return id, 1, insertArtifactRefs(ctx, tx, id, 1, cited)
	})
}

// UpdateObject stores a new revision. expected must be the current revision, otherwise
// the update fails with a *ConflictError naming the revision that intervened.
func (s *Service) UpdateObject(ctx context.Context, actor Principal, projectRef, objectID, idemKey string, expected int, d Draft) (Object, error) {
	if expected < 1 {
		return Object{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutate(ctx, actor, projectRef, idemKey, []any{"update", objectID, expected, d}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		h, err := loadHead(ctx, tx, actor, p.ID, objectID, expected)
		if err != nil {
			return "", 0, err
		}
		if d.Type != "" && d.Type != h.typ {
			return "", 0, fmt.Errorf("%w: the type of an object cannot change", ErrInvalid)
		}
		d.Type = h.typ
		// A canvas stays a canvas and Markdown stays Markdown, so a stale editor cannot convert one.
		if _, canvas := d.Fields[FieldCanvas]; canvas != h.canvas {
			return "", 0, fmt.Errorf("%w: the format of an object cannot change; a canvas is edited through fields.canvas", ErrInvalid)
		}
		if err := prepareCanvas(&d); err != nil {
			return "", 0, err
		}
		prev, err := loadReplacement(ctx, tx, objectID, h.current)
		if err != nil {
			return "", 0, err
		}
		if err := settleReplacement(&d, objectID, prev); err != nil {
			return "", 0, err
		}
		if err := validDraft(d); err != nil {
			return "", 0, err
		}
		if h.removed {
			return "", 0, &ConflictError{h.current, "the object is in the trash, restore it first"}
		}
		refs, err := resolveDraft(ctx, tx, actor, p.ID, objectID, &d)
		if err != nil {
			return "", 0, err
		}
		cited, err := resolveArtifactRefs(ctx, tx, p.ID, objectID, d.Artifacts)
		if err != nil {
			return "", 0, err
		}
		rev := h.current + 1
		if err := insertRevision(ctx, tx, objectID, rev, d, refs, actor.ID, now); err != nil {
			return "", 0, err
		}
		if err := insertArtifactRefs(ctx, tx, objectID, rev, cited); err != nil {
			return "", 0, err
		}
		return objectID, rev, setCurrent(ctx, tx, objectID, rev)
	})
}

// UndoObject reverts the current revision by adding a new one. Undoing revision 1
// removes the object from current reads; undoing that removal restores it.
// History keeps every revision. For the owner or a client with full access.
func (s *Service) UndoObject(ctx context.Context, actor Principal, projectRef, objectID, idemKey string, expected int) (Object, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return Object{}, err
	}
	if expected < 1 {
		return Object{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutate(ctx, actor, projectRef, idemKey, []any{"undo", objectID, expected}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		if err := canManage(ctx, tx, actor); err != nil {
			return "", 0, err
		}
		h, err := loadHead(ctx, tx, actor, p.ID, objectID, expected)
		if err != nil {
			return "", 0, err
		}
		rev, err := undoTx(ctx, tx, actor, objectID, h.current, now)
		return objectID, rev, err
	})
}

// undoTx adds a revision that copies the one before current, or removes the object if there is none.
func undoTx(ctx context.Context, tx *sql.Tx, actor Principal, objectID string, current int, now string) (int, error) {
	if current == 1 {
		return copyRevision(ctx, tx, actor, objectID, current, 1, "undo", 1, true, now)
	}
	var removed bool
	if err := tx.QueryRowContext(ctx, `SELECT removed FROM revisions WHERE object_id = ? AND revision = ?`, objectID, current-1).Scan(&removed); err != nil {
		return 0, err
	}
	return copyRevision(ctx, tx, actor, objectID, current, current-1, "undo", current, removed, now)
}

// RestoreRevision adds a revision with the title, body, fields, references and artifacts of an
// earlier one, recorded as an update. They are copied as they were, without being resolved again, so
// what has become of their targets since does not matter. Permissions, conflicts and
// idempotency are those of UpdateObject.
func (s *Service) RestoreRevision(ctx context.Context, actor Principal, projectRef, objectID, idemKey string, expected, revision int) (Object, error) {
	if expected < 1 {
		return Object{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutate(ctx, actor, projectRef, idemKey, []any{"restore_revision", objectID, expected, revision}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		h, err := loadHead(ctx, tx, actor, p.ID, objectID, expected)
		if err != nil {
			return "", 0, err
		}
		if h.removed {
			return "", 0, &ConflictError{h.current, "the object is in the trash, restore it first"}
		}
		var removed bool
		err = tx.QueryRowContext(ctx, `SELECT removed FROM revisions WHERE object_id = ? AND revision = ?`, objectID, revision).Scan(&removed)
		if err := restorable(err, revision, h.current, removed); err != nil {
			return "", 0, err
		}
		rev, err := copyRevision(ctx, tx, actor, objectID, h.current, revision, "update", nil, false, now)
		return objectID, rev, err
	})
}

// restorable says why revision cannot be restored over current, given the error and the
// removed flag of reading it.
func restorable(err error, revision, current int, removed bool) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: revision %d does not exist", ErrInvalid, revision)
	case err != nil:
		return err
	case removed:
		return fmt.Errorf("%w: revision %d is a removal, there is nothing in it to restore", ErrInvalid, revision)
	case revision == current:
		return fmt.Errorf("%w: revision %d is the current one, there is nothing to restore", ErrInvalid, revision)
	}
	return nil
}

// copyRevision makes a copy of revision src the current one, after current.
func copyRevision(ctx context.Context, tx *sql.Tx, actor Principal, objectID string, current, src int, action string, undoes any, removed bool, now string) (int, error) {
	rev := current + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO revisions
		(object_id, revision, action, undoes, removed, title, body, fields, author_id, created_at)
		SELECT object_id, ?, ?, ?, ?, title, body, fields, ?, ? FROM revisions WHERE object_id = ? AND revision = ?`,
		rev, action, undoes, removed, actor.ID, now, objectID, src); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO refs (object_id, revision, position, target_id, target_revision, section)
		SELECT object_id, ?, position, target_id, target_revision, section FROM refs WHERE object_id = ? AND revision = ?`,
		rev, objectID, src); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_refs (object_id, revision, position, artifact_id, artifact_revision, filename)
		SELECT object_id, ?, position, artifact_id, artifact_revision, filename FROM artifact_refs WHERE object_id = ? AND revision = ?`,
		rev, objectID, src); err != nil {
		return 0, err
	}
	return rev, setCurrent(ctx, tx, objectID, rev)
}

// DeleteObject moves an object to the trash: a new revision with the same content removes it
// from current reads. Restore, or undoing that revision, brings it back, until PurgeExpired
// deletes it for good. For the owner or a client with full access.
func (s *Service) DeleteObject(ctx context.Context, actor Principal, projectRef, objectID, idemKey string, expected int) (Object, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return Object{}, err
	}
	if expected < 1 {
		return Object{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutate(ctx, actor, projectRef, idemKey, []any{"delete", objectID, expected}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		if err := canManage(ctx, tx, actor); err != nil {
			return "", 0, err
		}
		h, err := loadHead(ctx, tx, actor, p.ID, objectID, expected)
		if err != nil {
			return "", 0, err
		}
		if h.removed {
			return "", 0, &ConflictError{h.current, "the object is already in the trash"}
		}
		// An update that removes: the only one, as saving text never does.
		rev, err := copyRevision(ctx, tx, actor, objectID, h.current, h.current, "update", nil, true, now)
		return objectID, rev, err
	})
}

// mutate runs fn in a write transaction after checking project access in that same
// transaction, records idemKey with the result, and returns the written revision.
func (s *Service) mutate(ctx context.Context, actor Principal, projectRef, idemKey string, request any,
	fn func(*sql.Tx, Project, string) (string, int, error)) (Object, error) {
	if err := validIdemKey(idemKey); err != nil {
		return Object{}, err
	}
	var id, projectID string
	var rev int
	replay := false
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		p, err := resolveWritable(ctx, tx, actor, projectRef)
		if err != nil {
			return err
		}
		projectID = p.ID
		var hash []byte
		if idemKey != "" {
			b, err := json.Marshal([]any{p.ID, request})
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			hash = sum[:]
			replay, err = replayed(tx.QueryRowContext(ctx, `SELECT request_hash, object_id, revision FROM idempotency WHERE principal_id = ? AND key = ?`,
				actor.ID, idemKey), &id, &rev, hash)
			if err != nil || replay {
				return err
			}
		}
		now := s.timestamp()
		if id, rev, err = fn(tx, p, now); err != nil {
			return err
		}
		if err := reindex(ctx, tx, id); err != nil || idemKey == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO idempotency (principal_id, key, request_hash, object_id, revision, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, actor.ID, idemKey, hash, id, rev, now)
		return err
	})
	if err != nil {
		return Object{}, err
	}
	if !replay {
		s.publish(Event{Kind: "objects", ProjectID: projectID, ObjectID: id, Revision: rev})
	}
	// The write is committed: a deadline or cancellation must not turn it into a failure.
	return s.GetObject(context.WithoutCancel(ctx), actor, projectRef, id, rev)
}

// replayed reads the result recorded under an idempotency key, if row has one, into id and rev.
// The key must have been recorded with one of hashes.
func replayed(row *sql.Row, id *string, rev *int, hashes ...[]byte) (bool, error) {
	var stored []byte
	err := row.Scan(&stored, id, rev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && !slices.ContainsFunc(hashes, func(h []byte) bool { return bytes.Equal(stored, h) }) {
		err = fmt.Errorf("%w: idempotency key was already used for a different request", ErrConflict)
	}
	return err == nil, err
}

func validIdemKey(key string) error {
	if len(key) > maxIdemKeySize || strings.IndexFunc(key, func(r rune) bool { return r <= 0x20 || r >= 0x7f }) >= 0 {
		return fmt.Errorf("%w: idempotency key must be 1-%d printable ASCII characters", ErrInvalid, maxIdemKeySize)
	}
	return nil
}

type head struct {
	typ     string
	current int
	removed bool
	canvas  bool
}

// loadHead locks in the current state of a visible object and checks expected against it.
func loadHead(ctx context.Context, tx *sql.Tx, actor Principal, projectID, objectID string, expected int) (head, error) {
	var h head
	var author string
	err := tx.QueryRowContext(ctx, `SELECT o.type, o.current_revision, r.removed, a.name, json_type(r.fields, '$.canvas') IS NOT NULL
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		JOIN principals a ON a.id = r.author_id
		WHERE o.id = ? AND o.project_id = ? AND `+noteFilter, objectID, projectID, actor.Kind).Scan(&h.typ, &h.current, &h.removed, &author, &h.canvas)
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	if err == nil && expected != h.current {
		err = RevisionConflict(expected, h.current, author)
	}
	return h, err
}

func setCurrent(ctx context.Context, tx *sql.Tx, objectID string, rev int) error {
	_, err := tx.ExecContext(ctx, `UPDATE objects SET current_revision = ? WHERE id = ?`, rev, objectID)
	return err
}

func insertRevision(ctx context.Context, tx *sql.Tx, objectID string, rev int, d Draft, refs []RefInput, authorID, now string) error {
	action := "update"
	if rev == 1 {
		action = "create"
	}
	fields, err := json.Marshal(d.Fields)
	if err != nil {
		return err
	}
	if d.Fields == nil {
		fields = []byte("{}")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO revisions (object_id, revision, action, removed, title, body, fields, author_id, created_at)
		VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?)`, objectID, rev, action, strings.TrimSpace(d.Title), d.Body, string(fields), authorID, now); err != nil {
		return err
	}
	for i, r := range refs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO refs (object_id, revision, position, target_id, target_revision, section)
			VALUES (?, ?, ?, ?, ?, ?)`, objectID, rev, i, r.ObjectID, r.Revision, r.Section); err != nil {
			return err
		}
	}
	return nil
}

// resolveRefs checks that every reference targets an existing, unremoved revision, and
// section if given, in a project that is not in the trash, and pins revision 0 to the
// current one.
// Only notes may cite notes, so a shared object never points at private content.
func resolveRefs(ctx context.Context, tx *sql.Tx, actor Principal, projectID, srcType string, in []RefInput) ([]RefInput, error) {
	out := make([]RefInput, len(in))
	for i, r := range in {
		invalid := func(msg string) error { return fmt.Errorf("%w: reference %d: %s", ErrInvalid, i+1, msg) }
		var typ, body string
		var current int
		var removed, gone bool
		// What was deleted for good, or is in a project in the trash, can still be cited exactly
		// as an entry of this project already does, so that saving one that cites it keeps working.
		err := tx.QueryRowContext(ctx, `SELECT o.type, o.current_revision, o.purged_at IS NOT NULL OR NOT `+inLiveProject+` AS gone FROM objects o
			WHERE o.id = ?1 AND (o.type <> 'note' OR ?3 = 'owner') AND (NOT gone
				OR EXISTS (SELECT 1 FROM refs f JOIN objects c ON c.id = f.object_id
					WHERE f.target_id = ?1 AND f.target_revision = ?4 AND f.section = ?5 AND c.project_id = ?2))`,
			r.ObjectID, projectID, actor.Kind, r.Revision, r.Section).Scan(&typ, &current, &gone)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalid("object not found")
		}
		if err != nil {
			return nil, err
		}
		if typ == TypeNote && srcType != TypeNote {
			return nil, invalid("private notes can only be cited by notes")
		}
		if gone {
			out[i] = r
			continue
		}
		if r.Revision == 0 {
			r.Revision = current
		}
		if r.Revision < 1 || r.Revision > current {
			return nil, invalid(fmt.Sprintf("revision %d does not exist", r.Revision))
		}
		if err := tx.QueryRowContext(ctx, `SELECT body, removed FROM revisions WHERE object_id = ? AND revision = ?`,
			r.ObjectID, r.Revision).Scan(&body, &removed); err != nil {
			return nil, err
		}
		if removed {
			return nil, invalid(fmt.Sprintf("revision %d is a removal", r.Revision))
		}
		if r.Section != "" {
			if _, ok := section(body, r.Section); !ok {
				return nil, invalid(fmt.Sprintf("section %q not found in revision %d", r.Section, r.Revision))
			}
		}
		out[i] = r
	}
	return out, nil
}

func validDraft(d Draft) error {
	allowed, ok := objectFields[d.Type]
	if !ok {
		return fmt.Errorf("%w: type must be one of document, note, finding, decision, handoff or skill", ErrInvalid)
	}
	if err := validName(strings.TrimSpace(d.Title)); err != nil {
		return fmt.Errorf("%w: title must be 1-200 characters without control characters", ErrInvalid)
	}
	if len(d.Body) > maxObjectBody || !utf8.ValidString(d.Body) {
		return fmt.Errorf("%w: body must be valid UTF-8 of at most %d bytes", ErrInvalid, maxObjectBody)
	}
	for k, v := range d.Fields {
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("%w: field %q is not accepted for a %s", ErrInvalid, k, d.Type)
		}
		if k == FieldCanvas {
			if err := validCanvasDraft(d); err != nil {
				return err
			}
			continue
		}
		if k == FieldStatus {
			want := StatusHistorical
			if d.Type == TypeHandoff {
				want = StatusDone
			}
			if v != want {
				return fmt.Errorf("%w: the status of a %s is %q or absent", ErrInvalid, d.Type, want)
			}
		}
		if k == FieldReplacedBy && (d.Fields[FieldStatus] != StatusHistorical || !cites(d.References, v)) {
			return fmt.Errorf("%w: replaced_by needs status %q and a reference to that entry", ErrInvalid, StatusHistorical)
		}
		if utf8.RuneCountInString(v) > maxFieldRunes || !utf8.ValidString(v) {
			return fmt.Errorf("%w: field %q must be valid UTF-8 of at most %d characters", ErrInvalid, k, maxFieldRunes)
		}
	}
	if d.Type == TypeHandoff && strings.TrimSpace(d.Fields["next_action"]) == "" {
		return fmt.Errorf("%w: a handoff needs a next_action field", ErrInvalid)
	}
	if d.Type == TypeSkill {
		if err := validDescription(d.Fields[FieldDescription]); err != nil {
			return err
		}
	}
	if len(d.References) > maxReferences {
		return fmt.Errorf("%w: at most %d references", ErrInvalid, maxReferences)
	}
	for i, r := range d.References {
		if r.ObjectID == "" || len(r.Section) > 200 {
			return fmt.Errorf("%w: reference %d needs an object_id and a section of at most 200 bytes", ErrInvalid, i+1)
		}
	}
	return validArtifactRefs(d)
}

func cites(refs []RefInput, objectID string) bool {
	return slices.ContainsFunc(refs, func(r RefInput) bool { return r.ObjectID == objectID })
}

// replacement is what a revision says replaces its entry, zero if nothing does.
type replacement struct {
	id   string
	ref  RefInput // the reference to it
	card bool     // a canvas card makes that reference
}

func loadReplacement(ctx context.Context, tx *sql.Tx, objectID string, rev int) (replacement, error) {
	var p replacement
	var canvas string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(fields, '$.replaced_by'), ''), coalesce(json_extract(fields, '$.canvas'), '')
		FROM revisions WHERE object_id = ? AND revision = ?`, objectID, rev).Scan(&p.id, &canvas)
	if err != nil || p.id == "" {
		return p, err
	}
	p.ref.ObjectID = p.id
	if err := tx.QueryRowContext(ctx, `SELECT target_revision, section FROM refs WHERE object_id = ? AND revision = ? AND target_id = ?
		ORDER BY position LIMIT 1`, objectID, rev, p.id).Scan(&p.ref.Revision, &p.ref.Section); err != nil {
		return p, err
	}
	if canvas != "" {
		c, err := ParseCanvas(canvas)
		if err != nil {
			return p, err
		}
		p.card = cites(cardRefs(c), p.id)
	}
	return p, nil
}

// settleReplacement keeps fields.replaced_by of a new revision of objectID, empty for a new
// object, in step with its references. A new replacement gains a reference if none cites it.
// The one of the previous revision is dropped, without failing the edit, when the entry is
// no longer historical or its reference is gone. A canvas's references are those of its
// cards, so it keeps the reference to its replacement beside them.
func settleReplacement(d *Draft, objectID string, prev replacement) error {
	id := d.Fields[FieldReplacedBy]
	if id == "" {
		return nil
	}
	if id == objectID {
		return fmt.Errorf("%w: an entry cannot replace itself", ErrInvalid)
	}
	raw, canvas := d.Fields[FieldCanvas]
	if canvas {
		c, err := ParseCanvas(raw)
		if err != nil {
			return err
		}
		d.References = cardRefs(c)
	}
	marked, cited := d.Fields[FieldStatus] == StatusHistorical, cites(d.References, id)
	switch {
	case id == prev.id && (!marked || !cited && (!canvas || prev.card || len(d.References) >= maxReferences)):
		d.Fields = maps.Clone(d.Fields)
		delete(d.Fields, FieldReplacedBy)
	case id == prev.id && !cited:
		d.References = append(slices.Clip(d.References), prev.ref)
	case marked && !cited:
		d.References = append(slices.Clip(d.References), RefInput{ObjectID: id})
	}
	return nil
}

// GetObject returns revision rev of an object, or its current revision when rev is 0.
func (s *Service) GetObject(ctx context.Context, actor Principal, projectRef, objectID string, rev int) (Object, error) {
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return Object{}, err
	}
	o := Object{ProjectID: p.ID, References: []Reference{}}
	var fields, created string
	err = s.db.Read.QueryRowContext(ctx, `SELECT o.id, o.type, o.current_revision, r.revision, r.removed, r.title, r.body, r.fields,
			r.created_at, a.id, a.name, a.kind, `+citedBy+`
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = CASE WHEN ? = 0 THEN o.current_revision ELSE ? END
		JOIN principals a ON a.id = r.author_id
		WHERE o.id = ? AND o.project_id = ? AND `+noteFilter, actor.Kind, rev, rev, objectID, p.ID, actor.Kind).Scan(
		&o.ID, &o.Type, &o.CurrentRevision, &o.Revision, &o.Removed, &o.Title, &o.Body, &fields,
		&created, &o.Author.ID, &o.Author.Name, &o.Author.Kind, &o.CitedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	if o.CreatedAt, err = parseTime(created); err != nil {
		return Object{}, err
	}
	if err := json.Unmarshal([]byte(fields), &o.Fields); err != nil {
		return Object{}, err
	}
	o.Format = formatOf(o.Fields)
	rows, err := s.db.Read.QueryContext(ctx, `SELECT f.target_id, t.type, tr.title, f.section, f.target_revision, t.current_revision,
			cr.removed OR p.trashed_at IS NOT NULL, t.purged_at IS NOT NULL, `+foreignProject+`
		FROM refs f JOIN objects t ON t.id = f.target_id JOIN projects p ON p.id = t.project_id
		JOIN revisions tr ON tr.object_id = f.target_id AND tr.revision = f.target_revision
		JOIN revisions cr ON cr.object_id = t.id AND cr.revision = t.current_revision
		WHERE f.object_id = ?2 AND f.revision = ?3 AND (t.type <> 'note' OR ?4 = 'owner')
		ORDER BY f.position`, p.ID, o.ID, o.Revision, actor.Kind)
	if err != nil {
		return Object{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Reference
		if err := rows.Scan(&r.ObjectID, &r.Type, &r.Title, &r.Section, &r.CitedRevision, &r.CurrentRevision, &r.Removed, &r.Purged,
			&r.ProjectID, &r.Project, &r.ProjectSlug); err != nil {
			return Object{}, err
		}
		r.Outdated = r.CitedRevision < r.CurrentRevision
		o.References = append(o.References, r)
	}
	if err := rows.Err(); err != nil {
		return Object{}, err
	}
	o.Artifacts, err = s.citedArtifacts(ctx, o.ID, o.Revision)
	return o, err
}

// foreignProject reads a ForeignProject from project p, seen from project ?1.
const foreignProject = `CASE WHEN p.id = ?1 THEN '' ELSE p.id END, CASE WHEN p.id = ?1 THEN '' ELSE p.name END,
	CASE WHEN p.id = ?1 OR p.purged_at IS NOT NULL THEN '' ELSE p.slug END`

// Citations returns the entries whose current revision cites any revision of an object, from
// every project that is not in the trash, in ID order: at most limit with a higher ID than
// after. Only the owner sees notes among them.
func (s *Service) Citations(ctx context.Context, actor Principal, projectRef, objectID, after string, limit int) ([]Citation, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	var current int
	err = s.db.Read.QueryRowContext(ctx, `SELECT o.current_revision FROM objects o WHERE o.id = ? AND o.project_id = ? AND `+noteFilter,
		objectID, p.ID, actor.Kind).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Read.QueryContext(ctx, `SELECT o.id, o.type, `+formatColumn+`, r.title, r.revision, max(f.target_revision), `+foreignProject+`
		FROM refs f JOIN objects o ON o.id = f.object_id AND o.current_revision = f.revision
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		JOIN projects p ON p.id = o.project_id AND p.trashed_at IS NULL
		WHERE f.target_id = ?2 AND o.id <> ?2 AND o.id > ?3 AND r.removed = 0 AND (o.type <> 'note' OR ?4 = 'owner')
		GROUP BY o.id ORDER BY o.id LIMIT ?5`, p.ID, objectID, after, actor.Kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Citation{}
	for rows.Next() {
		var c Citation
		if err := rows.Scan(&c.ObjectID, &c.Type, &c.Format, &c.Title, &c.Revision, &c.CitedRevision, &c.ProjectID, &c.Project, &c.ProjectSlug); err != nil {
			return nil, err
		}
		c.Outdated = c.CitedRevision < current
		list = append(list, c)
	}
	return list, rows.Err()
}

// OutdatedCitations returns the references of a project's current entries to anything that
// has a newer revision, ordered by entry and position: at most limit after the Cursor after.
// Historical entries and finished handoffs are records, so theirs are left out, as are targets
// in the trash. Clients see nothing that involves a note.
func (s *Service) OutdatedCitations(ctx context.Context, actor Principal, projectRef, after string, limit int) ([]OutdatedCitation, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	id, position := "", -1
	if after != "" {
		object, n, ok := strings.Cut(after, "_")
		var err error
		if position, err = strconv.Atoi(n); !ok || err != nil {
			return nil, fmt.Errorf("%w: after must come from a previous page", ErrInvalid)
		}
		id = object
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	// The same reference made twice is listed once. The body is read only to look for a section.
	rows, err := s.db.Read.QueryContext(ctx, `SELECT o.id, o.type, `+formatColumn+`, r.title, r.revision, f.position,
			t.id, t.type, tr.title, f.section, f.target_revision, t.current_revision, CASE WHEN f.section = '' THEN '' ELSE tr.body END, `+foreignProject+`
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		JOIN refs f ON f.object_id = o.id AND f.revision = o.current_revision
		JOIN objects t ON t.id = f.target_id
		JOIN revisions tr ON tr.object_id = t.id AND tr.revision = t.current_revision
		JOIN projects p ON p.id = t.project_id AND p.trashed_at IS NULL
		WHERE o.project_id = ?1 AND (o.id, f.position) > (?2, ?3) AND o.purged_at IS NULL AND r.removed = 0
			AND NOT `+historicalColumn+` AND NOT `+closedColumn+`
			AND t.id <> o.id AND t.current_revision > f.target_revision AND t.purged_at IS NULL AND tr.removed = 0
			AND (?4 = 'owner' OR o.type <> 'note' AND t.type <> 'note')
			AND NOT EXISTS (SELECT 1 FROM refs d WHERE d.object_id = f.object_id AND d.revision = f.revision AND d.position < f.position
				AND d.target_id = f.target_id AND d.target_revision = f.target_revision AND d.section = f.section)
		ORDER BY o.id, f.position LIMIT ?5`, p.ID, id, position, actor.Kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []OutdatedCitation{}
	for rows.Next() {
		var c OutdatedCitation
		var body string
		t := &c.Target
		if err := rows.Scan(&c.ObjectID, &c.Type, &c.Format, &c.Title, &c.Revision, &c.position,
			&t.ObjectID, &t.Type, &t.Title, &t.Section, &t.CitedRevision, &t.CurrentRevision, &body,
			&t.ProjectID, &t.Project, &t.ProjectSlug); err != nil {
			return nil, err
		}
		if t.Section != "" {
			_, found := section(body, t.Section)
			t.SectionMissing = !found
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

// ReadSection returns the content under heading name in revision rev of an object,
// or in its current revision when rev is 0.
func (s *Service) ReadSection(ctx context.Context, actor Principal, projectRef, objectID string, rev int, name string) (Section, error) {
	o, err := s.GetObject(ctx, actor, projectRef, objectID, rev)
	if err != nil {
		return Section{}, err
	}
	content, ok := section(o.Body, name)
	if !ok {
		return Section{}, fmt.Errorf("%w: section %q in revision %d", ErrNotFound, name, o.Revision)
	}
	return Section{ObjectID: o.ID, Title: o.Title, Section: name, Revision: o.Revision, CurrentRevision: o.CurrentRevision, Content: content}, nil
}

const (
	changeColumns = `SELECT o.id, o.type, r.revision, CASE WHEN r.action = 'update' AND r.removed THEN 'delete' ELSE r.action END, coalesce(r.undoes, 0), r.removed, ` + formatColumn + `, r.title, r.created_at, a.id, a.name, a.kind,
		CASE WHEN o.type = 'skill' THEN coalesce(json_extract(r.fields, '$.description'), '') ELSE '' END, ` + closedColumn + `, ` + historicalColumn
	changeFrom = `
	FROM objects o JOIN revisions r ON r.object_id = o.id JOIN principals a ON a.id = r.author_id `
	changeSelect = changeColumns + changeFrom
	// excerptColumns read a bounded prefix of the body and a handoff's next action, both
	// empty for a removed revision, so a listing never loads whole bodies.
	excerptColumns = `, CASE WHEN r.removed THEN '' ELSE substr(r.body, 1, 4000) END,
		CASE WHEN r.removed OR o.type <> 'handoff' THEN '' ELSE substr(coalesce(json_extract(r.fields, '$.next_action'), ''), 1, 4000) END, ` + citedBy + ` `
)

// ListObjects returns the current revision of each object in a project, optionally of
// one type. Removed objects are left out unless includeRemoved is set.
func (s *Service) ListObjects(ctx context.Context, actor Principal, projectRef, typ string, includeRemoved bool) ([]Change, error) {
	return s.ListObjectsPage(ctx, actor, projectRef, ListOptions{Type: typ, IncludeRemoved: includeRemoved})
}

// ListObjectsWithExcerpts is ListObjects with a short plain-text Excerpt on each entry
// that is not removed, read in the same single query.
func (s *Service) ListObjectsWithExcerpts(ctx context.Context, actor Principal, projectRef, typ string, includeRemoved bool) ([]Change, error) {
	return s.ListObjectsPage(ctx, actor, projectRef, ListOptions{Type: typ, IncludeRemoved: includeRemoved, Excerpts: true})
}

// ListOptions narrows ListObjectsPage. The zero value lists every current object.
type ListOptions struct {
	Type           string // one type; empty lists all
	Format         string // FormatMarkdown or FormatCanvas; empty lists both
	IncludeRemoved bool
	Excerpts       bool
	After          string // only objects with a higher ID, which is the order of the list
	Limit          int    // 0 lists all
}

// ListObjectsPage is ListObjects with every option.
func (s *Service) ListObjectsPage(ctx context.Context, actor Principal, projectRef string, opt ListOptions) ([]Change, error) {
	if _, ok := objectFields[opt.Type]; opt.Type != "" && !ok {
		return nil, fmt.Errorf("%w: unknown type %q", ErrInvalid, opt.Type)
	}
	if opt.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must not be negative", ErrInvalid)
	}
	if opt.Limit == 0 {
		opt.Limit = -1 // no limit in SQLite
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	cols, args := changeColumns, []any{p.ID, actor.Kind, opt.Type, opt.Type, opt.Format, opt.Format, opt.IncludeRemoved, opt.After, opt.Limit}
	if opt.Excerpts {
		cols, args = cols+excerptColumns, append([]any{actor.Kind}, args...)
	}
	return s.scanChanges(ctx, opt.Excerpts, cols+changeFrom+`WHERE r.revision = o.current_revision AND o.project_id = ? AND `+noteFilter+`
		AND (? = '' OR o.type = ?) AND (? = '' OR `+formatColumn+` = ?) AND (? OR r.removed = 0) AND o.id > ? ORDER BY o.id LIMIT ?`, args...)
}

// ListRevisions returns every revision of an object, oldest first.
func (s *Service) ListRevisions(ctx context.Context, actor Principal, projectRef, objectID string) ([]Change, error) {
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	list, err := s.changes(ctx, changeSelect+`WHERE o.id = ? AND o.project_id = ? AND `+noteFilter+` ORDER BY r.revision`,
		objectID, p.ID, actor.Kind)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	return list, err
}

// RevisionsBefore returns at most limit revisions of an object numbered below before
// (any revision when before is 0), newest first. Unlike ListRevisions, an empty page
// of a visible object is not an error.
func (s *Service) RevisionsBefore(ctx context.Context, actor Principal, projectRef, objectID string, before, limit int) ([]Change, error) {
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	var latest int
	err = s.db.Read.QueryRowContext(ctx, `SELECT o.current_revision FROM objects o WHERE o.id = ? AND o.project_id = ? AND `+noteFilter,
		objectID, p.ID, actor.Kind).Scan(&latest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// Keep the revision bound indexable even on deep pages.
	if before > 0 {
		latest = min(latest, before-1)
	}
	return s.changes(ctx, changeSelect+`WHERE o.id = ? AND o.project_id = ? AND `+noteFilter+` AND r.revision <= ?
		ORDER BY r.revision DESC LIMIT ?`, objectID, p.ID, actor.Kind, latest, limit)
}

// HistoryCursor names a place in History, or in Artifacts.History, for its before.
func HistoryCursor(at time.Time, id string, revision int) string {
	return fmt.Sprintf("%s_%s_%d", formatTime(at), id, revision)
}

// historyBounds returns the arguments of historyPage for a cursor, empty for the start, and
// a limit, 0 for none.
func historyBounds(before string, limit int) ([]any, error) {
	if limit < 0 {
		return nil, fmt.Errorf("%w: limit must not be negative", ErrInvalid)
	}
	if limit == 0 {
		limit = -1 // no limit in SQLite
	}
	if before == "" {
		return []any{true, "", "", 0, limit}, nil
	}
	parts := strings.Split(before, "_")
	if len(parts) == 3 {
		_, terr := parseTime(parts[0])
		rev, rerr := strconv.Atoi(parts[2])
		if terr == nil && rerr == nil {
			return []any{false, parts[0], parts[1], rev, limit}, nil
		}
	}
	return nil, fmt.Errorf("%w: before must come from a previous page", ErrInvalid)
}

// historyPage ends a query over revisions r of the entries with this ID column.
func historyPage(id string) string {
	return ` AND (? OR (r.created_at, ` + id + `, r.revision) < (?, ?, ?)) ORDER BY r.created_at DESC, ` + id + ` DESC, r.revision DESC LIMIT ?`
}

// History returns the revisions in a project, newest first, at most limit (0 for all) and
// only those after the place that before names, if set. Owner only.
func (s *Service) History(ctx context.Context, actor Principal, projectRef, before string, limit int) ([]Change, error) {
	if !actor.IsOwner() {
		return nil, ErrForbidden
	}
	p, err := s.GetProject(ctx, actor, projectRef)
	if err != nil {
		return nil, err
	}
	bounds, err := historyBounds(before, limit)
	if err != nil {
		return nil, err
	}
	return s.changes(ctx, changeSelect+`WHERE o.project_id = ? AND o.purged_at IS NULL`+historyPage("o.id"), append([]any{p.ID}, bounds...)...)
}

func (s *Service) changes(ctx context.Context, query string, args ...any) ([]Change, error) {
	return s.scanChanges(ctx, false, query, args...)
}

// scanChanges reads rows of changeColumns, followed by excerptColumns when excerpts is set.
func (s *Service) scanChanges(ctx context.Context, excerpts bool, query string, args ...any) ([]Change, error) {
	rows, err := s.db.Read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Change{}
	for rows.Next() {
		var c Change
		var created, body, next string
		dest := []any{&c.ObjectID, &c.Type, &c.Revision, &c.Action, &c.Undoes, &c.Removed, &c.Format, &c.Title, &created,
			&c.Author.ID, &c.Author.Name, &c.Author.Kind, &c.Description, &c.Closed, &c.Historical}
		if excerpts {
			dest = append(dest, &body, &next, &c.CitedBy)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if excerpts {
			c.Excerpt = plainExcerpt(body, excerptRunes)
			if c.Description != "" && !c.Removed {
				c.Excerpt = plainExcerpt(c.Description, excerptRunes)
			}
			if c.Excerpt == "" && next != "" {
				c.Excerpt, _ = clip(strings.Join(strings.Fields(next), " "), excerptRunes)
			}
		}
		if c.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

// section returns the content under the first ATX heading whose text is name, up to
// the next heading of the same or a higher level. Lines inside code fences are content.
// Up to 0.4.0 fences were read as passageFence does. A section only found that way still
// counts, so that what cites it can be read, saved and imported.
func section(body, name string) (string, bool) {
	out, ok := sectionUnder(body, name, new(fence).heading)
	if !ok {
		out, ok = sectionUnder(body, name, new(passageFence).heading)
	}
	return out, ok
}

func sectionUnder(body, name string, heading func(line string) (int, string)) (string, bool) {
	var out []string
	level := 0
	for _, line := range strings.Split(body, "\n") {
		if l, text := heading(line); l > 0 {
			if level > 0 && l <= level {
				return strings.TrimSpace(strings.Join(out, "\n")), true
			}
			if level == 0 && text == name {
				level = l
				continue
			}
		}
		if level > 0 {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n")), level > 0
}

// fence follows the fenced code blocks of a Markdown text line by line, as CommonMark
// delimits them. It holds the opening fence of the block it is in, or nothing.
type fence string

// in reports whether line belongs to a block, whose fences do too.
func (f *fence) in(line string) bool {
	t := strings.TrimSpace(line)
	var run string
	if t != "" && (t[0] == '`' || t[0] == '~') && !indented(line) {
		run = t[:len(t)-len(strings.TrimLeft(t, t[:1]))]
	}
	info := t[len(run):]
	if *f != "" {
		if info == "" && strings.HasPrefix(run, string(*f)) {
			*f = ""
		}
		return true
	}
	if len(run) < 3 || run[0] == '`' && strings.Contains(info, "`") {
		return false
	}
	*f = fence(run)
	return true
}

// heading is heading for a line that may be code.
func (f *fence) heading(line string) (int, string) {
	if f.in(line) || indented(line) {
		return 0, ""
	}
	return heading(strings.TrimSpace(line))
}

// indented reports whether line starts with four columns of space, too many for a fence or heading.
func indented(line string) bool {
	rest := strings.TrimLeft(line, " ")
	return len(line)-len(rest) > 3 || strings.HasPrefix(rest, "\t")
}

// heading returns the level and text of an ATX heading line, or 0.
func heading(t string) (int, string) {
	l := 0
	for l < len(t) && t[l] == '#' {
		l++
	}
	if l == 0 || l > 6 || l < len(t) && t[l] != ' ' && t[l] != '\t' {
		return 0, ""
	}
	text := strings.TrimSpace(t[l:])
	if closed := strings.TrimRight(text, "#"); closed == "" || strings.HasSuffix(closed, " ") || strings.HasSuffix(closed, "\t") {
		text = strings.TrimSpace(closed)
	}
	return l, text
}
