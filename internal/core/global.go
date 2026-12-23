package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Global memory kinds. Context holds standing instructions and background. See skills.go for skills.
const (
	GlobalContext  = "context"
	GlobalDecision = "decision"
	GlobalFinding  = "finding"
	GlobalSkill    = "skill"
)

// ErrNoGlobalAccess is returned to a client whose access leaves out global memory.
var ErrNoGlobalAccess = fmt.Errorf("%w: the owner has given this client no access to global memory", ErrForbidden)

// GlobalDraft is the content of a new global memory revision. Kind is required on
// create and, when given on update, must equal the entry's kind.
type GlobalDraft struct {
	Kind  string `json:"kind,omitempty"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// Description says when to use a skill; other kinds have none.
	Description string `json:"description,omitempty"`
}

// GlobalEntry is one revision of a global memory entry. Author and CreatedAt belong to it.
type GlobalEntry struct {
	ID              string    `json:"id"`
	Kind            string    `json:"kind"`
	Revision        int       `json:"revision"`
	CurrentRevision int       `json:"current_revision"`
	Removed         bool      `json:"removed"`
	Title           string    `json:"title"`
	Description     string    `json:"description,omitempty"`
	Body            string    `json:"body"`
	Author          Author    `json:"author"`
	CreatedAt       time.Time `json:"created_at"`
}

// GlobalChange summarizes one global memory revision for listings and history.
type GlobalChange struct {
	EntryID   string    `json:"entry_id"`
	Kind      string    `json:"kind"`
	Revision  int       `json:"revision"`
	Action    string    `json:"action"`
	Removed   bool      `json:"removed"`
	Title     string    `json:"title"`
	Author    Author    `json:"author"`
	CreatedAt time.Time `json:"created_at"`

	// Description says when to use a skill.
	Description string `json:"description,omitempty"`
	// Excerpt is a short plain-text line from the entry, set only by ExcerptGlobal.
	Excerpt string `json:"excerpt,omitempty"`
}

// canReadGlobal allows the owner and a client whose access includes global memory. It runs
// on q so a write transaction can check the access it commits under.
func canReadGlobal(ctx context.Context, q querier, actor Principal) error {
	if actor.IsOwner() {
		return nil
	}
	access, err := clientAccess(ctx, q, actor)
	if err == nil && access != AccessFull && access != AccessRead {
		err = ErrNoGlobalAccess
	}
	return err
}

// canWriteGlobal allows the owner and a client with full access.
func canWriteGlobal(ctx context.Context, q querier, actor Principal) error {
	if err := canReadGlobal(ctx, q, actor); err != nil {
		return err
	}
	return canWrite(ctx, q, actor)
}

func validGlobal(d GlobalDraft) error {
	switch d.Kind {
	case GlobalContext, GlobalDecision, GlobalFinding:
		if d.Description != "" {
			return fmt.Errorf("%w: only a skill has a description", ErrInvalid)
		}
	case GlobalSkill:
		if err := validDescription(d.Description); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: kind must be context, decision, finding or skill", ErrInvalid)
	}
	if err := validName(strings.TrimSpace(d.Title)); err != nil {
		return fmt.Errorf("%w: title must be 1-200 characters without control characters", ErrInvalid)
	}
	if len(d.Body) > maxObjectBody || !utf8.ValidString(d.Body) {
		return fmt.Errorf("%w: body must be valid UTF-8 of at most %d bytes", ErrInvalid, maxObjectBody)
	}
	return nil
}

// CreateGlobal stores revision 1 of a new global memory entry, for the owner or a client
// with full access. With a non-empty idemKey, retrying the same request returns the original result.
func (s *Service) CreateGlobal(ctx context.Context, actor Principal, idemKey string, d GlobalDraft) (GlobalEntry, error) {
	if err := canWriteGlobal(ctx, s.db.Read, actor); err != nil {
		return GlobalEntry{}, err
	}
	if err := validGlobal(d); err != nil {
		return GlobalEntry{}, err
	}
	return s.mutateGlobal(ctx, actor, idemKey, []any{"create", d}, func(tx *sql.Tx, now string) (string, int, error) {
		id, err := newID()
		if err != nil {
			return "", 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO global_entries (id, kind, current_revision, created_by, created_at)
			VALUES (?, ?, 1, ?, ?)`, id, d.Kind, actor.ID, now); err != nil {
			return "", 0, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, description, author_id, created_at)
			VALUES (?, 1, 'create', 0, ?, ?, ?, ?, ?)`, id, strings.TrimSpace(d.Title), d.Body, d.Description, actor.ID, now)
		if err != nil {
			return "", 0, err
		}
		return id, 1, reindexGlobal(ctx, tx, id)
	})
}

// UpdateGlobal stores a new revision. expected must be the current revision, otherwise
// it fails with a *ConflictError. A removed entry must be restored first,
// which only those who may write can see. For the owner or a client with full access.
func (s *Service) UpdateGlobal(ctx context.Context, actor Principal, entryID, idemKey string, expected int, d GlobalDraft) (GlobalEntry, error) {
	if err := canWriteGlobal(ctx, s.db.Read, actor); err != nil {
		return GlobalEntry{}, err
	}
	if expected < 1 {
		return GlobalEntry{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutateGlobal(ctx, actor, idemKey, []any{"update", entryID, expected, d}, func(tx *sql.Tx, now string) (string, int, error) {
		kind, current, removed, err := globalHead(ctx, tx, entryID, expected)
		if err != nil {
			return "", 0, err
		}
		if d.Kind != "" && d.Kind != kind {
			return "", 0, fmt.Errorf("%w: the kind of an entry cannot change", ErrInvalid)
		}
		d.Kind = kind
		if err := validGlobal(d); err != nil {
			return "", 0, err
		}
		if removed {
			return "", 0, &ConflictError{current, "the entry is removed, restore it first"}
		}
		rev := current + 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, description, author_id, created_at)
			VALUES (?, ?, 'update', 0, ?, ?, ?, ?, ?)`, entryID, rev, strings.TrimSpace(d.Title), d.Body, d.Description, actor.ID, now); err != nil {
			return "", 0, err
		}
		return entryID, rev, setGlobalCurrent(ctx, tx, entryID, rev)
	})
}

// RestoreGlobalRevision adds a revision with the title, body and description of an earlier
// one, recorded as an update. Permissions, conflicts and idempotency are those of UpdateGlobal.
func (s *Service) RestoreGlobalRevision(ctx context.Context, actor Principal, entryID, idemKey string, expected, revision int) (GlobalEntry, error) {
	if err := canWriteGlobal(ctx, s.db.Read, actor); err != nil {
		return GlobalEntry{}, err
	}
	if expected < 1 {
		return GlobalEntry{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	return s.mutateGlobal(ctx, actor, idemKey, []any{"restore_revision", entryID, expected, revision}, func(tx *sql.Tx, now string) (string, int, error) {
		_, current, removed, err := globalHead(ctx, tx, entryID, expected)
		if err != nil {
			return "", 0, err
		}
		if removed {
			return "", 0, &ConflictError{current, "the entry is removed, restore it first"}
		}
		var removal bool
		err = tx.QueryRowContext(ctx, `SELECT removed FROM global_revisions WHERE entry_id = ? AND revision = ?`, entryID, revision).Scan(&removal)
		if err := restorable(err, revision, current, removal); err != nil {
			return "", 0, err
		}
		rev := current + 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, description, author_id, created_at)
			SELECT entry_id, ?, 'update', 0, title, body, description, ?, ? FROM global_revisions WHERE entry_id = ? AND revision = ?`,
			rev, actor.ID, now, entryID, revision); err != nil {
			return "", 0, err
		}
		return entryID, rev, setGlobalCurrent(ctx, tx, entryID, rev)
	})
}

// RemoveGlobal moves an entry to the trash by adding a removal revision that keeps the
// content; clients without full access stop seeing it and RestoreGlobal or Restore brings it
// back, until PurgeExpired deletes it for good. For the owner or a client with full access.
func (s *Service) RemoveGlobal(ctx context.Context, actor Principal, entryID, idemKey string, expected int) (GlobalEntry, error) {
	return s.setGlobalRemoved(ctx, actor, entryID, idemKey, expected, true)
}

// RestoreGlobal reverses a removal with a new revision. For the owner or a client
// with full access.
func (s *Service) RestoreGlobal(ctx context.Context, actor Principal, entryID, idemKey string, expected int) (GlobalEntry, error) {
	return s.setGlobalRemoved(ctx, actor, entryID, idemKey, expected, false)
}

func (s *Service) setGlobalRemoved(ctx context.Context, actor Principal, entryID, idemKey string, expected int, remove bool) (GlobalEntry, error) {
	if err := canWriteGlobal(ctx, s.db.Read, actor); err != nil {
		return GlobalEntry{}, err
	}
	if expected < 1 {
		return GlobalEntry{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	action := map[bool]string{true: "remove", false: "restore"}[remove]
	return s.mutateGlobal(ctx, actor, idemKey, []any{action, entryID, expected}, func(tx *sql.Tx, now string) (string, int, error) {
		_, current, removed, err := globalHead(ctx, tx, entryID, expected)
		if err != nil {
			return "", 0, err
		}
		if removed == remove {
			return "", 0, &ConflictError{current, "the entry is already " + map[bool]string{true: "removed", false: "present"}[remove]}
		}
		return entryID, current + 1, setGlobalRemovedTx(ctx, tx, actor, entryID, current, remove, now)
	})
}

func setGlobalRemovedTx(ctx context.Context, tx *sql.Tx, actor Principal, entryID string, current int, remove bool, now string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO global_revisions (entry_id, revision, action, removed, title, body, description, author_id, created_at)
		SELECT entry_id, revision + 1, CASE WHEN ?1 THEN 'remove' ELSE 'restore' END, ?1, title, body, description, ?2, ?3 FROM global_revisions WHERE entry_id = ?4 AND revision = ?5`,
		remove, actor.ID, now, entryID, current); err != nil {
		return err
	}
	return setGlobalCurrent(ctx, tx, entryID, current+1)
}

// mutateGlobal runs fn in a write transaction, records idemKey with the result and
// returns the written revision, like mutate does for project objects.
func (s *Service) mutateGlobal(ctx context.Context, actor Principal, idemKey string, request any,
	fn func(*sql.Tx, string) (string, int, error)) (GlobalEntry, error) {
	if err := validIdemKey(idemKey); err != nil {
		return GlobalEntry{}, err
	}
	var id string
	var rev int
	replay := false
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		// The grant may have changed since the caller checked it.
		if err := canWriteGlobal(ctx, tx, actor); err != nil {
			return err
		}
		var hash []byte
		if idemKey != "" {
			b, err := json.Marshal([]any{"global", request})
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			hash = sum[:]
			var stored []byte
			err = tx.QueryRowContext(ctx, `SELECT request_hash, entry_id, revision FROM global_idempotency WHERE principal_id = ? AND key = ?`,
				actor.ID, idemKey).Scan(&stored, &id, &rev)
			if err == nil {
				if !bytes.Equal(stored, hash) {
					return fmt.Errorf("%w: idempotency key was already used for a different request", ErrConflict)
				}
				replay = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		now := s.timestamp()
		var err error
		if id, rev, err = fn(tx, now); err != nil || idemKey == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO global_idempotency (principal_id, key, request_hash, entry_id, revision, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, actor.ID, idemKey, hash, id, rev, now)
		return err
	})
	if err != nil {
		return GlobalEntry{}, err
	}
	if !replay {
		s.publish(Event{Kind: "global", ObjectID: id, Revision: rev})
	}
	// The write is committed: a deadline or cancellation must not turn it into a failure.
	return s.GetGlobal(context.WithoutCancel(ctx), actor, id, rev)
}

// globalHead reads an entry's current state and checks expected against it. The caller has
// checked that actor may write, so a removed entry is reported.
func globalHead(ctx context.Context, tx *sql.Tx, entryID string, expected int) (kind string, current int, removed bool, err error) {
	var author string
	err = tx.QueryRowContext(ctx, `SELECT e.kind, e.current_revision, r.removed, a.name
		FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision
		JOIN principals a ON a.id = r.author_id WHERE e.id = ?`, entryID).Scan(&kind, &current, &removed, &author)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, ErrNotFound
	}
	if err == nil && expected != current {
		err = RevisionConflict(expected, current, author)
	}
	return kind, current, removed, err
}

func setGlobalCurrent(ctx context.Context, tx *sql.Tx, entryID string, rev int) error {
	if _, err := tx.ExecContext(ctx, `UPDATE global_entries SET current_revision = ? WHERE id = ?`, rev, entryID); err != nil {
		return err
	}
	return reindexGlobal(ctx, tx, entryID)
}

// reindexGlobal makes global_fts match the current revision of an entry, in the transaction
// that wrote it. Removed entries stay out. A skill's description is indexed with its body.
// shortcut: deleting by entry_id reads the whole index; give entries an integer key, as
// search_docs does, if Global grows large enough to slow its writes.
func reindexGlobal(ctx context.Context, tx *sql.Tx, entryID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM global_fts WHERE entry_id = ?`, entryID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO global_fts (entry_id, title, body)
		SELECT e.id, r.title, CASE r.description WHEN '' THEN r.body ELSE r.description || char(10) || r.body END
		FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision
		WHERE e.id = ? AND r.removed = 0`, entryID)
	return err
}

// GetGlobal returns revision rev of an entry, or its current revision when rev is 0.
// A client needs access, and full access to see a removed entry, at any revision.
func (s *Service) GetGlobal(ctx context.Context, actor Principal, entryID string, rev int) (GlobalEntry, error) {
	if err := canReadGlobal(ctx, s.db.Read, actor); err != nil {
		return GlobalEntry{}, err
	}
	var e GlobalEntry
	var created string
	err := s.db.Read.QueryRowContext(ctx, `SELECT e.id, e.kind, e.current_revision, r.revision, r.removed, r.title, r.description, r.body,
			r.created_at, a.id, a.name, a.kind
		FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = CASE WHEN ?1 = 0 THEN e.current_revision ELSE ?1 END
		JOIN global_revisions cr ON cr.entry_id = e.id AND cr.revision = e.current_revision
		JOIN principals a ON a.id = r.author_id
		WHERE e.id = ?2 AND (?3 OR cr.removed = 0)`, rev, entryID, canWriteGlobal(ctx, s.db.Read, actor) == nil).Scan(
		&e.ID, &e.Kind, &e.CurrentRevision, &e.Revision, &e.Removed, &e.Title, &e.Description, &e.Body,
		&created, &e.Author.ID, &e.Author.Name, &e.Author.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return GlobalEntry{}, ErrNotFound
	}
	if err != nil {
		return GlobalEntry{}, err
	}
	e.CreatedAt, err = parseTime(created)
	return e, err
}

const globalChangeSelect = `SELECT e.id, e.kind, r.revision, r.action, r.removed, r.title, r.created_at, a.id, a.name, a.kind, r.description
	FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id JOIN principals a ON a.id = r.author_id `

// ListGlobal returns the current revision of each entry ordered by ID, optionally of one
// kind, after the entry ID after, and at most limit of them when limit is positive.
// Removed entries are left out unless the owner or a client with full access sets includeRemoved.
func (s *Service) ListGlobal(ctx context.Context, actor Principal, kind string, includeRemoved bool, after string, limit int) ([]GlobalChange, error) {
	if kind != "" {
		if !slices.Contains([]string{GlobalContext, GlobalDecision, GlobalFinding, GlobalSkill}, kind) {
			return nil, fmt.Errorf("%w: kind must be context, decision, finding or skill", ErrInvalid)
		}
	}
	if err := canReadGlobal(ctx, s.db.Read, actor); err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = -1 // SQLite: no limit
	}
	return s.globalChanges(ctx, globalChangeSelect+`WHERE r.revision = e.current_revision AND (?1 = '' OR e.kind = ?1)
		AND (r.removed = 0 OR ?2) AND e.id > ?3 ORDER BY e.id LIMIT ?4`,
		kind, includeRemoved && canWriteGlobal(ctx, s.db.Read, actor) == nil, after, limit)
}

// ExcerptGlobal sets the Excerpt of the entries in list, which ListGlobal returned to whoever reads it.
func (s *Service) ExcerptGlobal(ctx context.Context, list []GlobalChange) error {
	for i := range list {
		if list[i].Removed {
			continue
		}
		if list[i].Description != "" {
			list[i].Excerpt = plainExcerpt(list[i].Description, excerptRunes)
			continue
		}
		var body string
		if err := s.db.Read.QueryRowContext(ctx, `SELECT substr(body, 1, 4000) FROM global_revisions WHERE entry_id = ? AND revision = ?`,
			list[i].EntryID, list[i].Revision).Scan(&body); err != nil {
			return err
		}
		list[i].Excerpt = plainExcerpt(body, excerptRunes)
	}
	return nil
}

// GlobalRevisions returns every revision of an entry, oldest first. For the owner or a client
// with full access.
func (s *Service) GlobalRevisions(ctx context.Context, actor Principal, entryID string) ([]GlobalChange, error) {
	if err := canWriteGlobal(ctx, s.db.Read, actor); err != nil {
		return nil, err
	}
	list, err := s.globalChanges(ctx, globalChangeSelect+`WHERE e.id = ? ORDER BY r.revision`, entryID)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	return list, err
}

func (s *Service) globalChanges(ctx context.Context, query string, args ...any) ([]GlobalChange, error) {
	rows, err := s.db.Read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []GlobalChange{}
	for rows.Next() {
		var c GlobalChange
		var created string
		if err := rows.Scan(&c.EntryID, &c.Kind, &c.Revision, &c.Action, &c.Removed, &c.Title, &created,
			&c.Author.ID, &c.Author.Name, &c.Author.Kind, &c.Description); err != nil {
			return nil, err
		}
		if c.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}
