package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Deleting a project, an artifact, an entry of a project (an object) or one of Global moves it
// to the trash: it disappears from every list, search and context, its pages and links stop
// working, and Restore brings it back as it was. PurgeExpired deletes it for good after
// TrashDays. A project or an artifact is marked as deleted; an entry gets a revision that
// removes it, so what removed it is in its history and not in the change log. The change log records what has no revisions of its
// own: renames, page changes, deletions and restorations.

// TrashDays is how long the trash keeps anything.
const TrashDays = 30

const (
	LogRename  = "rename"  // a project's slug or name
	LogPage    = "page"    // an artifact page's visibility, title or description
	LogDelete  = "delete"  // moved to the trash
	LogRestore = "restore" // brought back from the trash
	LogPurge   = "purge"   // deleted for good

	MaxLogLimit = 200
)

// inLiveProject is false while the project of object o is in the trash.
const inLiveProject = `EXISTS (SELECT 1 FROM projects live WHERE live.id = o.project_id AND live.trashed_at IS NULL)`

// What the trash holds.
const (
	trashProject  = "project"
	trashArtifact = "artifact"
	trashObject   = "object"
	trashGlobal   = "global"
)

// TrashItem is something in the trash.
type TrashItem struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`             // project, artifact, object or global
	Type      string    `json:"type,omitempty"`   // of an object, or the kind of a global entry
	Format    string    `json:"format,omitempty"` // of an object
	Title     string    `json:"title"`
	ProjectID string    `json:"project_id"` // empty for a global entry, like the two below
	Project   string    `json:"project"`    // name; the same as Title for a project
	Slug      string    `json:"slug"`       // of the project
	DeletedAt time.Time `json:"deleted_at"`
	DeletedBy Author    `json:"deleted_by"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LogEntry is one change in the log. ArtifactID is empty for a change to a project.
type LogEntry struct {
	ID         int64             `json:"id"`
	Action     string            `json:"action"`
	ProjectID  string            `json:"project_id"`
	ArtifactID string            `json:"artifact_id,omitempty"`
	Title      string            `json:"title"` // the project's name or the filename at the time
	Before     map[string]string `json:"before,omitempty"`
	After      map[string]string `json:"after,omitempty"`
	Author     *Author           `json:"author,omitempty"` // absent when the trash expired
	CreatedAt  time.Time         `json:"created_at"`
	Revertible bool              `json:"revertible"` // Revert would work now
}

type logChange struct {
	action, projectID, artifactID, title string
	before, after                        map[string]string
}

// logTx records c by authorID, or by nobody if it is empty.
func (s *Service) logTx(ctx context.Context, tx *sql.Tx, authorID string, c logChange) error {
	before, err := json.Marshal(c.before)
	if err != nil {
		return err
	}
	after, err := json.Marshal(c.after)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO change_log (action, project_id, artifact_id, title, before, after, author_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, nullif(?, ''), ?)`, c.action, c.projectID, c.artifactID, c.title, string(before), string(after), authorID, s.timestamp())
	return err
}

func projectValues(p Project) map[string]string {
	return map[string]string{"slug": p.Slug, "name": p.Name}
}

func pageValues(p ArtifactPage) map[string]string {
	return map[string]string{"visibility": p.Visibility, "title": p.Title, "description": p.Description}
}

func (s *Service) publishTarget(projectID, artifactID string) {
	if artifactID == "" {
		s.publish(Event{Kind: "projects", ProjectID: projectID})
	} else {
		s.publish(Event{Kind: "artifacts", ProjectID: projectID, ArtifactID: artifactID})
	}
}

// slugTaken explains a slug that is in use, perhaps by a project nobody sees.
func slugTaken(ctx context.Context, q querier, slug string) error {
	var trashed bool
	if err := q.QueryRowContext(ctx, `SELECT trashed_at IS NOT NULL FROM projects WHERE slug = ?`, slug).Scan(&trashed); err == nil && trashed {
		return fmt.Errorf("%w: slug %q belongs to a project in the trash; restore it or delete it for good first", ErrConflict, slug)
	}
	return fmt.Errorf("%w: slug %q is already used", ErrConflict, slug)
}

// removedObject and removedGlobal find the entries in the trash, whose current revision r
// removes them; its author and time are those of the deletion.
const (
	removedObject = `objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision AND r.removed = 1 AND o.purged_at IS NULL
		JOIN projects p ON p.id = o.project_id`
	removedGlobal = `global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision AND r.removed = 1`
)

// Trash lists what is in the trash, most recently deleted first. What belongs to a project
// that is there too goes with it and is not listed. A client does not see private notes. For the owner or a client with full access.
func (s *Service) Trash(ctx context.Context, actor Principal) ([]TrashItem, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return nil, err
	}
	rows, err := s.db.Read.QueryContext(ctx, `
		SELECT p.id, 'project', '', '', p.name, p.id, p.name, p.slug, p.trashed_at, u.id, u.name, u.kind
		FROM projects p JOIN principals u ON u.id = p.trashed_by WHERE p.trashed_at IS NOT NULL AND p.purged_at IS NULL
		UNION ALL
		SELECT x.id, 'artifact', '', '', r.filename, p.id, p.name, p.slug, x.trashed_at, u.id, u.name, u.kind
		FROM artifacts x JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision
		JOIN projects p ON p.id = x.project_id JOIN principals u ON u.id = x.trashed_by
		WHERE x.trashed_at IS NOT NULL AND p.trashed_at IS NULL
		UNION ALL
		SELECT o.id, 'object', o.type, `+formatColumn+`, r.title, p.id, p.name, p.slug, r.created_at, u.id, u.name, u.kind
		FROM `+removedObject+` JOIN principals u ON u.id = r.author_id WHERE p.trashed_at IS NULL AND (o.type <> 'note' OR ? = 'owner')
		UNION ALL
		SELECT e.id, 'global', e.kind, '', r.title, '', '', '', r.created_at, u.id, u.name, u.kind
		FROM `+removedGlobal+` JOIN principals u ON u.id = r.author_id
		ORDER BY 9 DESC, 1`, actor.Kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []TrashItem{}
	for rows.Next() {
		var t TrashItem
		var deleted string
		if err := rows.Scan(&t.ID, &t.Kind, &t.Type, &t.Format, &t.Title, &t.ProjectID, &t.Project, &t.Slug, &deleted,
			&t.DeletedBy.ID, &t.DeletedBy.Name, &t.DeletedBy.Kind); err != nil {
			return nil, err
		}
		if t.DeletedAt, err = parseTime(deleted); err != nil {
			return nil, err
		}
		t.ExpiresAt = t.DeletedAt.AddDate(0, 0, TrashDays)
		list = append(list, t)
	}
	return list, rows.Err()
}

// trashed is what the trash holds under one ID.
type trashed struct {
	kind, id, projectID, title, since string
	revision                          int  // the one that removed an entry
	projectGone                       bool // the project it belongs to is in the trash too
}

// artifactID is empty for anything else, as the change log has it.
func (t trashed) artifactID() string {
	if t.kind == trashArtifact {
		return t.id
	}
	return ""
}

func (s *Service) publishTrashed(t trashed) {
	switch t.kind {
	case trashObject:
		s.publish(Event{Kind: "objects", ProjectID: t.projectID, ObjectID: t.id, Revision: t.revision})
	case trashGlobal:
		s.publish(Event{Kind: "global", ObjectID: t.id, Revision: t.revision})
	default:
		s.publishTarget(t.projectID, t.artifactID())
	}
}

// findTrashed looks for id in the trash as actorKind sees it.
func findTrashed(ctx context.Context, tx *sql.Tx, actorKind, id string) (trashed, error) {
	var t trashed
	err := tx.QueryRowContext(ctx, `
		SELECT 'project', id, id, name, trashed_at, 0, 0 FROM projects WHERE id = ?1 AND trashed_at IS NOT NULL AND purged_at IS NULL
		UNION ALL
		SELECT 'artifact', x.id, x.project_id, r.filename, x.trashed_at, 0, p.trashed_at IS NOT NULL
		FROM artifacts x JOIN artifact_revisions r ON r.artifact_id = x.id AND r.revision = x.current_revision
		JOIN projects p ON p.id = x.project_id WHERE x.id = ?1 AND x.trashed_at IS NOT NULL
		UNION ALL
		SELECT 'object', o.id, o.project_id, r.title, r.created_at, r.revision, p.trashed_at IS NOT NULL
		FROM `+removedObject+` WHERE o.id = ?1 AND (o.type <> 'note' OR ?2 = 'owner')
		UNION ALL
		SELECT 'global', e.id, '', r.title, r.created_at, r.revision, 0 FROM `+removedGlobal+` WHERE e.id = ?1`, id, actorKind).
		Scan(&t.kind, &t.id, &t.projectID, &t.title, &t.since, &t.revision, &t.projectGone)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return t, err
}

// Restore brings something back from the trash by its ID, with its history, slug and page
// address. For the owner or a client with full access.
func (s *Service) Restore(ctx context.Context, actor Principal, id string) error {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return err
	}
	var t trashed
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := canManage(ctx, tx, actor); err != nil {
			return err
		}
		var err error
		t, err = s.restoreTx(ctx, tx, actor, id)
		return err
	})
	if err == nil {
		s.publishTrashed(t)
	}
	return err
}

func (s *Service) restoreTx(ctx context.Context, tx *sql.Tx, actor Principal, id string) (trashed, error) {
	t, err := findTrashed(ctx, tx, actor.Kind, id)
	if err != nil {
		return t, err
	}
	if t.projectGone {
		return t, fmt.Errorf("%w: its project is in the trash, restore the project first", ErrConflict)
	}
	table := "projects"
	switch t.kind {
	case trashObject:
		if t.revision, err = undoTx(ctx, tx, actor, id, t.revision, s.timestamp()); err != nil {
			return t, err
		}
		return t, reindex(ctx, tx, id)
	case trashGlobal:
		t.revision++
		return t, setGlobalRemovedTx(ctx, tx, actor, id, t.revision-1, false, s.timestamp())
	case trashArtifact:
		table = "artifacts"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET trashed_at = NULL, trashed_by = NULL WHERE id = ?`, id); err != nil {
		return t, err
	}
	return t, s.logTx(ctx, tx, actor.ID, logChange{action: LogRestore, projectID: t.projectID, artifactID: t.artifactID(), title: t.title})
}

// Purge deletes something in the trash for good. CollectBlobs later removes the bytes
// nothing else uses. Owner only: whatever an agent deletes can be restored.
func (s *Service) Purge(ctx context.Context, actor Principal, id string) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	return s.purge(ctx, actor.ID, id, "")
}

// PurgeExpired deletes for good what has been in the trash for TrashDays at now, and
// returns how many things that was.
func (s *Service) PurgeExpired(ctx context.Context, now time.Time) (int, error) {
	limit := formatTime(now.AddDate(0, 0, -TrashDays))
	rows, err := s.db.Read.QueryContext(ctx, `SELECT id FROM artifacts WHERE trashed_at <= ?1
		UNION ALL SELECT o.id FROM `+removedObject+` WHERE r.created_at <= ?1
		UNION ALL SELECT e.id FROM `+removedGlobal+` WHERE r.created_at <= ?1
		UNION ALL SELECT id FROM projects WHERE trashed_at <= ?1 AND purged_at IS NULL`, limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		switch err := s.purge(ctx, "", id, limit); {
		case err == nil:
			n++
		case !errors.Is(err, ErrNotFound): // restored meanwhile, or gone with its project
			return n, err
		}
	}
	return n, nil
}

// purge deletes id if it is in the trash, since limit or before when limit is not empty.
func (s *Service) purge(ctx context.Context, authorID, id, limit string) error {
	var t trashed
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var err error
		if t, err = findTrashed(ctx, tx, KindOwner, id); err != nil {
			return err
		}
		if limit != "" && t.since > limit {
			return ErrNotFound
		}
		switch t.kind {
		case trashObject: // unlogged: a client reads the log, and this may be a private note
			return s.purgeObject(ctx, tx, t)
		case trashGlobal:
			return deleteRows(ctx, tx, id, `global_fts WHERE entry_id = ?`, `global_idempotency WHERE entry_id = ?`, `global_revisions WHERE entry_id = ?`, `global_entries WHERE id = ?`)
		case trashArtifact:
			err = deleteArtifactRows(ctx, tx, id)
		default:
			err = s.purgeProject(ctx, tx, id)
		}
		if err != nil {
			return err
		}
		// Only the fact that it existed stays.
		if _, err := tx.ExecContext(ctx, `DELETE FROM change_log WHERE project_id = ? AND (? = '' OR artifact_id = ?)`, t.projectID, t.artifactID(), t.artifactID()); err != nil {
			return err
		}
		return s.logTx(ctx, tx, authorID, logChange{action: LogPurge, projectID: t.projectID, artifactID: t.artifactID(), title: t.title})
	})
	if err == nil {
		s.publishTrashed(t)
	}
	return err
}

// purgeObject deletes an entry with its history. If others cite it, its rows stay without
// their text, so that those citations keep a title and a revision; the last of them to be
// deleted takes them along.
func (s *Service) purgeObject(ctx context.Context, tx *sql.Tx, t trashed) error {
	const imported = `kind = 'object' AND (project_id, source_id) IN (SELECT project_id, source_id FROM import_ids WHERE kind = 'object' AND local_id = ?)`
	if err := deleteRows(ctx, tx, t.id,
		`semantic_passages WHERE object_id = ?`,
		`search_fts WHERE rowid IN (SELECT id FROM search_docs WHERE object_id = ?)`,
		`search_docs WHERE object_id = ?`,
		`idempotency WHERE object_id = ?`,
		`refs WHERE object_id = ?`,
		`artifact_refs WHERE object_id = ?`,
		`import_revisions WHERE `+imported,
		`import_ids WHERE kind = 'object' AND local_id = ?`,
	); err != nil {
		return err
	}
	if err := deleteOrphanVectors(ctx, tx); err != nil {
		return err
	}
	return s.emptyObjects(ctx, tx, `= ?`, t.id)
}

// emptyObjects removes the text of the entries whose ID matches which, a condition on the
// parameter id, and marks them as deleted for good. Then it deletes every such entry that
// nothing cites, in any project, and the projects deleted for good that this leaves empty.
func (s *Service) emptyObjects(ctx context.Context, tx *sql.Tx, which, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET purged_at = ? WHERE purged_at IS NULL AND id `+which, s.timestamp(), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE revisions SET body = '', fields = '{}', title = CASE WHEN EXISTS
			(SELECT 1 FROM refs f WHERE f.target_id = revisions.object_id AND f.target_revision = revisions.revision) THEN title ELSE 'Deleted' END
		WHERE object_id `+which, id); err != nil {
		return err
	}
	const uncited = `(SELECT o.id FROM objects o WHERE o.purged_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM refs WHERE target_id = o.id))`
	for _, q := range []string{
		`DELETE FROM import_revisions WHERE kind = 'object' AND (project_id, source_id) IN (SELECT project_id, source_id FROM import_ids WHERE kind = 'object' AND local_id IN ` + uncited + `)`,
		`DELETE FROM import_ids WHERE kind = 'object' AND local_id IN ` + uncited,
		`DELETE FROM revisions WHERE object_id IN ` + uncited,
		`DELETE FROM objects WHERE id IN ` + uncited,
		`DELETE FROM projects WHERE purged_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM objects WHERE project_id = projects.id)`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func deleteOrphanVectors(ctx context.Context, tx *sql.Tx) error { // shared between entries by the hash of their text
	_, err := tx.ExecContext(ctx, `DELETE FROM semantic_vectors WHERE NOT EXISTS (SELECT 1 FROM semantic_passages WHERE vector_id = semantic_vectors.id)`)
	return err
}

// deleteRows runs DELETE FROM with each clause, whose only parameter is id.
func deleteRows(ctx context.Context, tx *sql.Tx, id string, clauses ...string) error {
	for _, q := range clauses {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+q, id); err != nil {
			return err
		}
	}
	return nil
}

// purgeProject deletes a project with everything in it. If other projects cite its entries,
// those stay without their text, as in purgeObject, and so does the project with its name.
func (s *Service) purgeProject(ctx context.Context, tx *sql.Tx, id string) error {
	const objects, artifacts = `(SELECT id FROM objects WHERE project_id = ?)`, `(SELECT id FROM artifacts WHERE project_id = ?)`
	if err := deleteRows(ctx, tx, id, // whatever refers to a row goes before it
		`semantic_passages WHERE project_id = ?`,
		`search_fts WHERE rowid IN (SELECT id FROM search_docs WHERE project_id = ?)`,
		`search_docs WHERE project_id = ?`,
		`refs WHERE object_id IN `+objects,
		`artifact_refs WHERE object_id IN `+objects,
		`idempotency WHERE object_id IN `+objects,
		`artifact_pages WHERE artifact_id IN `+artifacts,
		`artifact_idempotency WHERE artifact_id IN `+artifacts,
		`artifact_revisions WHERE artifact_id IN `+artifacts,
		`artifacts WHERE project_id = ?`,
		`import_revisions WHERE project_id = ?`,
		`import_ids WHERE project_id = ?`,
		`import_principals WHERE project_id = ?`,
		`import_projects WHERE project_id = ?`,
	); err != nil {
		return err
	}
	if err := deleteOrphanVectors(ctx, tx); err != nil {
		return err
	}
	// Its slug is free again: the row, if it stays, takes its ID instead, which no other project can use.
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET purged_at = ?, slug = id WHERE id = ?`, s.timestamp(), id); err != nil {
		return err
	}
	return s.emptyObjects(ctx, tx, `IN `+objects, id)
}

func deleteArtifactRows(ctx context.Context, tx *sql.Tx, id string) error {
	const imported = `kind = 'artifact' AND (project_id, source_id) IN (SELECT project_id, source_id FROM import_ids WHERE kind = 'artifact' AND local_id = ?)`
	return deleteRows(ctx, tx, id, // whatever refers to a row goes before it
		`artifact_pages WHERE artifact_id = ?`,
		`artifact_idempotency WHERE artifact_id = ?`,
		`artifact_revisions WHERE artifact_id = ?`,
		`artifacts WHERE id = ?`,
		`import_revisions WHERE `+imported, // so that importing its bundle again brings it back
		`import_ids WHERE kind = 'artifact' AND local_id = ?`,
	)
}

// Log returns the newest limit changes with an ID below before, or the newest of all when it
// is 0, of one project or, with an empty projectRef, of every project, deleted ones included.
// For the owner or a client with full access.
func (s *Service) Log(ctx context.Context, actor Principal, projectRef string, before int64, limit int) ([]LogEntry, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxLogLimit || before < 0 {
		return nil, fmt.Errorf("%w: limit must be 1-%d and before must not be negative", ErrInvalid, MaxLogLimit)
	}
	projectID := ""
	if projectRef != "" {
		p, err := resolveProject(ctx, s.db.Read, actor, projectRef)
		if err != nil {
			return nil, err
		}
		projectID = p.ID
	}
	return logEntries(ctx, s.db.Read, `WHERE (?1 = '' OR l.project_id = ?1) AND (?2 = 0 OR l.id < ?2) ORDER BY l.id DESC LIMIT ?3`, projectID, before, limit)
}

// logEntries reads entries with whether what they changed still is as they left it.
func logEntries(ctx context.Context, q querier, where string, args ...any) ([]LogEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.id, l.action, l.project_id, l.artifact_id, l.title, l.before, l.after, l.created_at,
			u.id, u.name, u.kind, p.slug, p.name, p.trashed_at, x.trashed_at, g.visibility, g.title, g.description
		FROM change_log l LEFT JOIN principals u ON u.id = l.author_id LEFT JOIN projects p ON p.id = l.project_id AND p.purged_at IS NULL
		LEFT JOIN artifacts x ON x.id = l.artifact_id LEFT JOIN artifact_pages g ON g.artifact_id = l.artifact_id `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		var before, after, created string
		var author, name, kind, slug, project, projectTrashed, trashed, visibility, title, description sql.NullString
		if err := rows.Scan(&e.ID, &e.Action, &e.ProjectID, &e.ArtifactID, &e.Title, &before, &after, &created,
			&author, &name, &kind, &slug, &project, &projectTrashed, &trashed, &visibility, &title, &description); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(before), &e.Before), json.Unmarshal([]byte(after), &e.After)); err != nil {
			return nil, err
		}
		if e.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		if author.Valid {
			e.Author = &Author{ID: author.String, Name: name.String, Kind: kind.String}
		}
		live := slug.Valid && !projectTrashed.Valid
		switch e.Action {
		case LogRename:
			e.Revertible = live && e.After["slug"] == slug.String && e.After["name"] == project.String
		case LogPage:
			e.Revertible = live && visibility.Valid && !trashed.Valid && e.After["visibility"] == visibility.String &&
				e.After["title"] == title.String && e.After["description"] == description.String
		case LogDelete: // an earlier deletion of the same thing has another time
			if e.ArtifactID != "" {
				e.Revertible = live && trashed.String == created
			} else {
				e.Revertible = projectTrashed.String == created
			}
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// Revert puts back what one change replaced: a project's slug and name, an artifact's page,
// or what was deleted. It fails with ErrConflict once something else has changed it, and is
// itself a new change in the log. For the owner or a client with full access.
func (s *Service) Revert(ctx context.Context, actor Principal, id int64) error {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return err
	}
	var e LogEntry
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := canManage(ctx, tx, actor); err != nil {
			return err
		}
		list, err := logEntries(ctx, tx, `WHERE l.id = ?`, id)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return ErrNotFound
		}
		e = list[0]
		switch {
		case e.Action != LogRename && e.Action != LogPage && e.Action != LogDelete:
			return fmt.Errorf("%w: only a rename, a page change or a deletion can be reverted", ErrInvalid)
		case !e.Revertible:
			return fmt.Errorf("%w: it has changed since", ErrConflict)
		case e.Action == LogRename:
			p, err := resolveProject(ctx, tx, actor, e.ProjectID)
			if err != nil {
				return err
			}
			_, err = s.renameTx(ctx, tx, actor, p, e.Before["slug"], e.Before["name"])
			return err
		case e.Action == LogPage:
			old := ArtifactPage{Visibility: e.Before["visibility"], Title: e.Before["title"], Description: e.Before["description"]}
			_, err := s.setPageTx(ctx, tx, actor, e.ProjectID, e.ArtifactID, old.change())
			return err
		case e.ArtifactID != "":
			_, err := s.restoreTx(ctx, tx, actor, e.ArtifactID)
			return err
		default:
			_, err := s.restoreTx(ctx, tx, actor, e.ProjectID)
			return err
		}
	})
	if err == nil {
		s.publishTarget(e.ProjectID, e.ArtifactID)
	}
	return err
}
