package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Pending semantic work, for a background indexer. Selection, preparation and
// revalidation are short reads: none holds a transaction while a provider is called,
// and StoreObjectPassages checks everything again when the vectors come back.

// SemanticWork is an object revision that needs passages under a ticket.
type SemanticWork struct {
	ObjectID string
	Revision int
}

// SemanticCursor is a position in one pass over every project's objects. The zero value
// starts a pass. It is a keyset on the objects' rowid, so each page reads at most its own
// rows, in order, and never a body. A pass ends when a page scans fewer objects than
// requested; the next pass starts again from the zero value, which is also how a restarted
// indexer resumes.
type SemanticCursor struct{ row int64 }

// MaxSemanticScan bounds the objects scanned by one PendingSemantic page and the work
// revalidated by one StaleSemanticWork call.
const MaxSemanticScan = 1000

// PendingSemantic scans up to scan objects of all projects after cur and returns those
// that need passages under t: shared, live and with no passages mapped to their current
// revision in t's profile. Private notes are never returned. It returns the cursor of the
// next page and whether the pass is done. The cursor advances past every scanned object,
// so a worker moves on after an individual failure and retries it in a later pass.
func (s *Service) PendingSemantic(ctx context.Context, t SemanticTicket, cur SemanticCursor, scan int) ([]SemanticWork, SemanticCursor, bool, error) {
	if scan < 1 || scan > MaxSemanticScan {
		return nil, cur, false, fmt.Errorf("%w: scan must be 1-%d", ErrInvalid, MaxSemanticScan)
	}
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, cur, false, err
	}
	defer tx.Rollback()
	profileID, err := currentSemantic(ctx, tx, t)
	if err != nil {
		return nil, cur, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.rowid, o.id, o.current_revision,
			o.type <> 'note' AND d.live = 1 AND `+inLiveProject+` AND NOT EXISTS (SELECT 1 FROM semantic_passages sp
				WHERE sp.profile_id = ?1 AND sp.project_id = o.project_id AND sp.object_id = o.id AND sp.ordinal = 0 AND sp.revision = o.current_revision)
		FROM objects o JOIN search_docs d ON d.object_id = o.id
		WHERE o.rowid > ?2 ORDER BY o.rowid LIMIT ?3`, profileID, cur.row, scan)
	if err != nil {
		return nil, cur, false, err
	}
	defer rows.Close()
	work := []SemanticWork{}
	n := 0
	for rows.Next() {
		var w SemanticWork
		var pending bool
		if err := rows.Scan(&cur.row, &w.ObjectID, &w.Revision, &pending); err != nil {
			return nil, cur, false, err
		}
		n++
		if pending {
			work = append(work, w)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, cur, false, err
	}
	return work, cur, n < scan, nil
}

// PrepareSemanticWork returns the chunks of w's revision when w is still eligible
// under t: t is the active ticket, and the object is shared,
// live and at revision w.Revision. Otherwise it returns ErrStaleSemanticWork, or
// ErrNotFound for an unknown object. It loads one revision.
func (s *Service) PrepareSemanticWork(ctx context.Context, t SemanticTicket, w SemanticWork) ([]Chunk, error) {
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := currentSemantic(ctx, tx, t); err != nil {
		return nil, err
	}
	var typ, title, body, fields string
	var live bool
	var current int
	err = tx.QueryRowContext(ctx, `SELECT o.type, o.current_revision, d.live AND `+inLiveProject+`, r.title, r.body, r.fields
		FROM objects o JOIN search_docs d ON d.object_id = o.id
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		WHERE o.id = ?`, w.ObjectID).Scan(&typ, &current, &live, &title, &body, &fields)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, err
	case typ == TypeNote:
		return nil, ErrNotFound // notes never leave the server, nor reveal they exist
	case !live || current != w.Revision:
		return nil, ErrStaleSemanticWork
	}
	// Release the snapshot before tokenizing a potentially large revision.
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var f map[string]string
	if err := json.Unmarshal([]byte(fields), &f); err != nil {
		return nil, err
	}
	return ObjectChunks(typ, title, body, f)
}

// StaleSemanticWork rechecks work immediately before its texts are sent to a provider.
// It fails with ErrStaleSemanticWork when t is no longer the active ticket,
// so nothing of the batch may be sent, and otherwise returns the indexes of items that
// are no longer eligible (removed, edited, a note or in a project in the trash), in order.
func (s *Service) StaleSemanticWork(ctx context.Context, t SemanticTicket, work []SemanticWork) ([]int, error) {
	if len(work) > MaxSemanticScan {
		return nil, fmt.Errorf("%w: at most %d items", ErrInvalid, MaxSemanticScan)
	}
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := currentSemantic(ctx, tx, t); err != nil {
		return nil, err
	}
	stale := []int{}
	for i, w := range work {
		var ok bool
		err := tx.QueryRowContext(ctx, `SELECT o.type <> 'note' AND d.live = 1 AND `+inLiveProject+` AND o.current_revision = ?
			FROM objects o JOIN search_docs d ON d.object_id = o.id WHERE o.id = ?`,
			w.Revision, w.ObjectID).Scan(&ok)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if !ok {
			stale = append(stale, i)
		}
	}
	return stale, nil
}
