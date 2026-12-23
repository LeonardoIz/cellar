// Package store opens Cellar's SQLite database and applies its schema migrations.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	sqlite "modernc.org/sqlite" // pure Go driver with FTS5
)

// DB holds one serialized writer connection and a pool of read-only connections.
type DB struct {
	Read  *sql.DB
	write *sql.DB
	// UpgradedFrom is the schema version that opening migrated from, 0 if it migrated nothing.
	// The database as it was is in UpgradeCopy.
	UpgradedFrom int
}

// UpgradeCopy names the copy of the database, in its directory, that opening makes before
// it migrates an existing one. Only the last is kept, until RemoveUpgradeCopy.
const UpgradeCopy = "cellar-before-upgrade.db"

// Open creates dir if needed, opens dir/cellar.db and migrates it to the latest schema.
func Open(ctx context.Context, dir string) (*DB, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return openDatabase(ctx, dir, "")
}

// OpenWritable opens a bootstrapped dir/cellar.db for writing and migrates it like Open,
// for offline tools such as import. It never creates the directory or the database.
func OpenWritable(ctx context.Context, dir string) (*DB, error) {
	if err := existing(dir); err != nil {
		return nil, err
	}
	// Check the destination before enabling WAL or applying migrations.
	path := filepath.Join(dir, "cellar.db")
	check, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer check.Close()
	var owner bool
	if err := check.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM principals WHERE kind = 'owner')`).Scan(&owner); err != nil {
		return nil, fmt.Errorf("cannot verify destination owner: %w", err)
	}
	if !owner {
		return nil, fmt.Errorf("the database has no owner; run cellar bootstrap first")
	}
	// mode=rw fails instead of creating a database that disappeared after the check.
	return openDatabase(ctx, dir, "mode=rw&")
}

// RestorePrefix names the staging directory that backup.Restore keeps inside the data
// directory until it finishes; while one exists the installation may be incomplete.
const RestorePrefix = ".cellar-restore-"

// noPendingRestore refuses a data directory that holds a restore staging directory, so an
// interrupted restore is never initialized as a new installation or used half-published.
func noPendingRestore(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), RestorePrefix) {
			return fmt.Errorf("%s holds %s from an unfinished restore; Cellar will not open it. "+
				"If that directory is empty and cellar.db is present, the restore finished and only its cleanup was interrupted: remove the empty directory. "+
				"Otherwise restore again into a fresh empty directory",
				dir, filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

func existing(dir string) error {
	if err := noPendingRestore(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, "cellar.db")
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("no Cellar database in %s: %w", dir, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

func openDatabase(ctx context.Context, dir, mode string) (*DB, error) {
	if err := noPendingRestore(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "cellar.db")
	pragmas := "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	base := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + mode + pragmas

	write, err := sql.Open("sqlite", base+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	write.SetMaxOpenConns(1)
	write.SetConnMaxIdleTime(0)
	db := &DB{write: write}
	if err := db.copyBeforeUpgrade(ctx, dir); err != nil {
		write.Close()
		return nil, fmt.Errorf("copy the database before upgrading it: %w", err)
	}
	if err := db.migrate(ctx, len(migrations)); err != nil {
		write.Close()
		return nil, err
	}
	read, err := sql.Open("sqlite", base+"&_pragma=query_only(1)")
	if err != nil {
		write.Close()
		return nil, err
	}
	db.Read = read
	return db, nil
}

// OpenExisting opens dir/cellar.db for queries only, for offline tools such as export.
// Unlike Open it never creates the directory or the database, and it refuses a database
// whose schema differs from this build instead of migrating it.
func OpenExisting(ctx context.Context, dir string) (*sql.DB, error) {
	return OpenVersion(ctx, dir, len(migrations))
}

// OpenVersion is OpenExisting for a database at an earlier schema version.
func OpenVersion(ctx context.Context, dir string, want int) (*sql.DB, error) {
	if err := existing(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "cellar.db")
	// mode=rw fails instead of creating a database that disappeared after the check.
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+
		"?mode=rw&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		db.Close()
		return nil, err
	}
	if version != want {
		db.Close()
		if want != len(migrations) {
			return nil, fmt.Errorf("database schema version %d differs from the expected %d", version, want)
		}
		return nil, fmt.Errorf("database schema version %d differs from this build (%d); run this build's server once to migrate it", version, want)
	}
	return db, nil
}

// Close closes all connections.
func (db *DB) Close() error {
	err := db.write.Close()
	if db.Read != nil {
		if rerr := db.Read.Close(); err == nil {
			err = rerr
		}
	}
	return err
}

// Write runs fn in an immediate transaction on the single writer connection.
// It commits when fn returns nil and rolls back otherwise. The pool's single
// connection serializes writers, and a queued writer gives up when ctx ends.
func (db *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Ping checks that both the reader and the writer can reach the database.
func (db *DB) Ping(ctx context.Context) error {
	if err := db.Read.PingContext(ctx); err != nil {
		return err
	}
	return db.write.PingContext(ctx)
}

// SchemaVersion is the database schema version this build reads and writes.
func SchemaVersion() int { return len(migrations) }

// migrations are applied in order; the index plus one is stored in PRAGMA user_version.
// Never edit an applied migration: append a new one.
var migrations = []string{
	`CREATE TABLE principals (
		id         TEXT PRIMARY KEY,
		kind       TEXT NOT NULL CHECK (kind IN ('owner', 'client')),
		name       TEXT NOT NULL,
		token_hash BLOB NOT NULL UNIQUE,
		created_at TEXT NOT NULL,
		revoked_at TEXT
	) STRICT;
	CREATE UNIQUE INDEX principals_single_owner ON principals(kind) WHERE kind = 'owner';

	CREATE TABLE projects (
		id         TEXT PRIMARY KEY,
		slug       TEXT NOT NULL UNIQUE,
		name       TEXT NOT NULL,
		created_at TEXT NOT NULL
	) STRICT;

	CREATE TABLE project_access (
		project_id   TEXT NOT NULL REFERENCES projects(id),
		principal_id TEXT NOT NULL REFERENCES principals(id),
		granted_at   TEXT NOT NULL,
		removed_at   TEXT,
		PRIMARY KEY (project_id, principal_id)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX project_access_principal ON project_access(principal_id);`,

	// Versioned objects. Revisions are immutable and double as the activity log, so
	// history is written in the same transaction as every change.
	`CREATE TABLE objects (
		id               TEXT PRIMARY KEY,
		project_id       TEXT NOT NULL REFERENCES projects(id),
		type             TEXT NOT NULL CHECK (type IN ('document', 'note', 'finding', 'decision', 'handoff')),
		current_revision INTEGER NOT NULL CHECK (current_revision > 0),
		created_by       TEXT NOT NULL REFERENCES principals(id),
		created_at       TEXT NOT NULL
	) STRICT;
	CREATE INDEX objects_project ON objects(project_id, type);

	CREATE TABLE revisions (
		object_id  TEXT NOT NULL REFERENCES objects(id),
		revision   INTEGER NOT NULL CHECK (revision > 0),
		action     TEXT NOT NULL CHECK (action IN ('create', 'update', 'undo')),
		undoes     INTEGER,
		removed    INTEGER NOT NULL CHECK (removed IN (0, 1)),
		title      TEXT NOT NULL,
		body       TEXT NOT NULL,
		fields     TEXT NOT NULL,
		author_id  TEXT NOT NULL REFERENCES principals(id),
		created_at TEXT NOT NULL,
		PRIMARY KEY (object_id, revision)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX revisions_created ON revisions(created_at);

	CREATE TABLE refs (
		object_id       TEXT NOT NULL,
		revision        INTEGER NOT NULL,
		position        INTEGER NOT NULL,
		target_id       TEXT NOT NULL,
		target_revision INTEGER NOT NULL,
		section         TEXT NOT NULL,
		PRIMARY KEY (object_id, revision, position),
		FOREIGN KEY (object_id, revision) REFERENCES revisions(object_id, revision),
		FOREIGN KEY (target_id, target_revision) REFERENCES revisions(object_id, revision)
	) STRICT, WITHOUT ROWID;

	CREATE TABLE idempotency (
		principal_id TEXT NOT NULL REFERENCES principals(id),
		key          TEXT NOT NULL,
		request_hash BLOB NOT NULL,
		object_id    TEXT NOT NULL,
		revision     INTEGER NOT NULL,
		created_at   TEXT NOT NULL,
		PRIMARY KEY (principal_id, key),
		FOREIGN KEY (object_id, revision) REFERENCES revisions(object_id, revision)
	) STRICT, WITHOUT ROWID;`,

	// Local full-text search. search_docs gives each object a stable integer key for the
	// FTS5 rowid and tracks recency for bounded context selection. Only the current,
	// unremoved revision of an object is in search_fts. Existing objects are backfilled.
	`CREATE TABLE search_docs (
		id         INTEGER PRIMARY KEY,
		object_id  TEXT NOT NULL UNIQUE REFERENCES objects(id),
		project_id TEXT NOT NULL REFERENCES projects(id),
		type       TEXT NOT NULL,
		live       INTEGER NOT NULL CHECK (live IN (0, 1)),
		updated_at TEXT NOT NULL
	) STRICT;
	CREATE INDEX search_docs_recent ON search_docs(project_id, type, live, updated_at);
	CREATE VIRTUAL TABLE search_fts USING fts5(title, body, tokenize = 'unicode61 remove_diacritics 2');

	INSERT INTO search_docs (object_id, project_id, type, live, updated_at)
		SELECT o.id, o.project_id, o.type, 1 - r.removed, r.created_at
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision ORDER BY o.id;
	INSERT INTO search_fts (rowid, title, body)
		SELECT d.id, r.title, r.body || coalesce(char(10) || (SELECT group_concat(value, char(10)) FROM json_each(r.fields)), '')
		FROM search_docs d JOIN objects o ON o.id = d.object_id
		JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		WHERE d.live = 1;`,

	// Artifacts: project-scoped files whose bytes live in the blob store under their
	// SHA-256 digest. Revisions are immutable. Several revisions, artifacts or projects
	// may reference the same digest; a digest alone never grants access. The digest index
	// lets a future collector find unreferenced blobs. Idempotency keys get their own
	// table because their results reference artifact revisions, not object revisions.
	`CREATE TABLE artifacts (
		id               TEXT PRIMARY KEY,
		project_id       TEXT NOT NULL REFERENCES projects(id),
		current_revision INTEGER NOT NULL CHECK (current_revision > 0),
		created_by       TEXT NOT NULL REFERENCES principals(id),
		created_at       TEXT NOT NULL
	) STRICT;
	CREATE INDEX artifacts_project ON artifacts(project_id);

	CREATE TABLE artifact_revisions (
		artifact_id         TEXT NOT NULL REFERENCES artifacts(id),
		revision            INTEGER NOT NULL CHECK (revision > 0),
		filename            TEXT NOT NULL,
		declared_media_type TEXT NOT NULL,
		digest              TEXT NOT NULL CHECK (length(digest) = 64),
		size                INTEGER NOT NULL CHECK (size >= 0),
		author_id           TEXT NOT NULL REFERENCES principals(id),
		created_at          TEXT NOT NULL,
		PRIMARY KEY (artifact_id, revision)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX artifact_revisions_digest ON artifact_revisions(digest);

	CREATE TABLE artifact_idempotency (
		principal_id TEXT NOT NULL REFERENCES principals(id),
		key          TEXT NOT NULL,
		request_hash BLOB NOT NULL,
		artifact_id  TEXT NOT NULL,
		revision     INTEGER NOT NULL,
		created_at   TEXT NOT NULL,
		PRIMARY KEY (principal_id, key),
		FOREIGN KEY (artifact_id, revision) REFERENCES artifact_revisions(artifact_id, revision)
	) STRICT, WITHOUT ROWID;`,

	// Optional semantic index, rebuildable from revisions. A profile is one project's
	// vector space and holds no credentials. semantic_settings names the active profile,
	// NULL while disabled; generation grows on every switch or disable so that work
	// started earlier can be rejected. Vectors are little-endian float32 blobs cached by
	// text hash within a profile; passages map object revisions to them.
	`CREATE TABLE semantic_profiles (
		id                 INTEGER PRIMARY KEY,
		project_id         TEXT NOT NULL REFERENCES projects(id),
		provider           TEXT NOT NULL,
		endpoint           TEXT NOT NULL,
		model              TEXT NOT NULL,
		dimensions         INTEGER NOT NULL CHECK (dimensions > 0),
		request_dimensions INTEGER NOT NULL CHECK (request_dimensions IN (0, 1)),
		preprocessing      TEXT NOT NULL,
		chunking           TEXT NOT NULL,
		UNIQUE (project_id, provider, endpoint, model, dimensions, request_dimensions, preprocessing, chunking),
		UNIQUE (id, project_id)
	) STRICT;

	CREATE TABLE semantic_settings (
		project_id TEXT PRIMARY KEY REFERENCES projects(id),
		generation INTEGER NOT NULL CHECK (generation > 0),
		profile_id INTEGER,
		updated_at TEXT NOT NULL,
		FOREIGN KEY (profile_id, project_id) REFERENCES semantic_profiles(id, project_id)
	) STRICT;

	CREATE TABLE semantic_vectors (
		id         INTEGER PRIMARY KEY,
		profile_id INTEGER NOT NULL REFERENCES semantic_profiles(id),
		text_hash  BLOB NOT NULL CHECK (length(text_hash) = 32),
		vector     BLOB NOT NULL CHECK (length(vector) > 0 AND length(vector) % 4 = 0),
		UNIQUE (profile_id, text_hash),
		UNIQUE (id, profile_id)
	) STRICT;

	-- Composite keys tie a passage to its profile's project, to an existing revision of
	-- an object in that project, and to a vector of the same profile.
	CREATE UNIQUE INDEX objects_project_id ON objects(id, project_id);
	CREATE TABLE semantic_passages (
		profile_id INTEGER NOT NULL,
		project_id TEXT NOT NULL,
		object_id  TEXT NOT NULL,
		revision   INTEGER NOT NULL CHECK (revision > 0),
		ordinal    INTEGER NOT NULL CHECK (ordinal >= 0),
		vector_id  INTEGER NOT NULL,
		PRIMARY KEY (profile_id, object_id, ordinal),
		FOREIGN KEY (profile_id, project_id) REFERENCES semantic_profiles(id, project_id),
		FOREIGN KEY (object_id, project_id) REFERENCES objects(id, project_id),
		FOREIGN KEY (object_id, revision) REFERENCES revisions(object_id, revision),
		FOREIGN KEY (vector_id, profile_id) REFERENCES semantic_vectors(id, profile_id)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX semantic_passages_vector ON semantic_passages(vector_id);`,

	// Bundle import provenance. import_projects ties a local project to the source project
	// it was imported from. import_principals records each source author and the local
	// principal its revisions are attributed to. import_ids maps source object and artifact
	// IDs to local ones, and import_revisions fingerprints every imported source revision,
	// so a later import can append newer history and must reject divergent history.
	`CREATE TABLE import_projects (
		project_id        TEXT PRIMARY KEY REFERENCES projects(id),
		source_project_id TEXT NOT NULL,
		source_slug       TEXT NOT NULL,
		source_name       TEXT NOT NULL,
		source_created_at TEXT NOT NULL,
		imported_at       TEXT NOT NULL
	) STRICT;

	CREATE TABLE import_principals (
		project_id   TEXT NOT NULL REFERENCES import_projects(project_id),
		source_id    TEXT NOT NULL,
		source_kind  TEXT NOT NULL CHECK (source_kind IN ('owner', 'client')),
		source_name  TEXT NOT NULL,
		principal_id TEXT NOT NULL REFERENCES principals(id),
		PRIMARY KEY (project_id, source_id)
	) STRICT, WITHOUT ROWID;

	CREATE TABLE import_ids (
		project_id TEXT NOT NULL REFERENCES import_projects(project_id),
		kind       TEXT NOT NULL CHECK (kind IN ('object', 'artifact')),
		source_id  TEXT NOT NULL,
		local_id   TEXT NOT NULL,
		PRIMARY KEY (project_id, kind, source_id),
		UNIQUE (kind, local_id)
	) STRICT, WITHOUT ROWID;

	CREATE TABLE import_revisions (
		project_id  TEXT NOT NULL,
		kind        TEXT NOT NULL,
		source_id   TEXT NOT NULL,
		revision    INTEGER NOT NULL CHECK (revision > 0),
		fingerprint BLOB NOT NULL CHECK (length(fingerprint) = 32),
		PRIMARY KEY (project_id, kind, source_id, revision),
		FOREIGN KEY (project_id, kind, source_id) REFERENCES import_ids(project_id, kind, source_id)
	) STRICT, WITHOUT ROWID;`,

	// Global memory: the owner's context, decisions and findings that belong to no project.
	// Its own tables keep it out of projects, search, embeddings and bundles. Revisions are
	// immutable; a removal is a revision. global_access holds the owner's per-client read
	// grants, independent of project_access; a removed grant keeps its row for history.
	`CREATE TABLE global_entries (
		id               TEXT PRIMARY KEY,
		kind             TEXT NOT NULL CHECK (kind IN ('context', 'decision', 'finding')),
		current_revision INTEGER NOT NULL CHECK (current_revision > 0),
		created_by       TEXT NOT NULL REFERENCES principals(id),
		created_at       TEXT NOT NULL
	) STRICT;

	CREATE TABLE global_revisions (
		entry_id   TEXT NOT NULL REFERENCES global_entries(id),
		revision   INTEGER NOT NULL CHECK (revision > 0),
		action     TEXT NOT NULL CHECK (action IN ('create', 'update', 'remove', 'restore')),
		removed    INTEGER NOT NULL CHECK (removed IN (0, 1)),
		title      TEXT NOT NULL,
		body       TEXT NOT NULL,
		author_id  TEXT NOT NULL REFERENCES principals(id),
		created_at TEXT NOT NULL,
		PRIMARY KEY (entry_id, revision)
	) STRICT, WITHOUT ROWID;

	CREATE TABLE global_idempotency (
		principal_id TEXT NOT NULL REFERENCES principals(id),
		key          TEXT NOT NULL,
		request_hash BLOB NOT NULL,
		entry_id     TEXT NOT NULL,
		revision     INTEGER NOT NULL,
		created_at   TEXT NOT NULL,
		PRIMARY KEY (principal_id, key),
		FOREIGN KEY (entry_id, revision) REFERENCES global_revisions(entry_id, revision)
	) STRICT, WITHOUT ROWID;

	CREATE TABLE global_access (
		principal_id TEXT PRIMARY KEY REFERENCES principals(id),
		granted_at   TEXT NOT NULL,
		removed_at   TEXT
	) STRICT, WITHOUT ROWID;`,

	// OAuth sign-ins of MCP clients. A grant ties one approved application to a client
	// principal, whose revocation ends it. Only token hashes are stored. A used refresh token
	// stays until it expires, so that presenting it again reveals a copy.
	`CREATE TABLE oauth_grants (
		id           TEXT PRIMARY KEY,
		principal_id TEXT NOT NULL REFERENCES principals(id),
		app          TEXT NOT NULL,
		created_at   TEXT NOT NULL
	) STRICT;
	CREATE TABLE oauth_tokens (
		hash       BLOB PRIMARY KEY CHECK (length(hash) = 32),
		grant_id   TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
		kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
		expires_at TEXT NOT NULL,
		used_at    TEXT
	) STRICT, WITHOUT ROWID;
	CREATE INDEX oauth_tokens_grant ON oauth_tokens(grant_id);
	CREATE INDEX oauth_tokens_expiry ON oauth_tokens(expires_at);`,

	// A global grant reads; writable adds recording and revising entries. artifact_pages gives
	// every artifact, through the trigger, a lasting address that cannot be guessed: unlisted
	// opens for anyone who has it, public is also listed on the artifact origin's front page.
	`ALTER TABLE global_access ADD COLUMN writable INTEGER NOT NULL DEFAULT 0 CHECK (writable IN (0, 1));
	CREATE TABLE artifact_pages (
		artifact_id TEXT PRIMARY KEY REFERENCES artifacts(id),
		key         TEXT NOT NULL UNIQUE CHECK (length(key) = 12),
		visibility  TEXT NOT NULL CHECK (visibility IN ('private', 'unlisted', 'public')),
		title       TEXT NOT NULL,
		description TEXT NOT NULL
	) STRICT, WITHOUT ROWID;
	INSERT INTO artifact_pages SELECT id, ` + pageKey + `, 'private', '', '' FROM artifacts;
	CREATE TRIGGER artifacts_page AFTER INSERT ON artifacts BEGIN
		INSERT INTO artifact_pages VALUES (NEW.id, ` + pageKey + `, 'private', '', '');
	END;`,

	// One access level per client replaces the grants per project and on global memory: full
	// reads and writes everything, projects does so except for global memory, and read reads
	// everything. Nobody gains writing in global memory, or writing at all, by this change.
	//
	// Semantic search becomes one setting for the whole server. A project's opt-in does not
	// speak for the others, so it starts disabled, and its index is rebuilt once enabled.
	// semantic_settings has one row at most.
	`ALTER TABLE principals ADD COLUMN access TEXT NOT NULL DEFAULT 'read' CHECK (access IN ('full', 'projects', 'read'));
	UPDATE principals SET access = 'projects' WHERE kind = 'client'
		AND EXISTS (SELECT 1 FROM project_access a WHERE a.principal_id = principals.id AND a.removed_at IS NULL);
	UPDATE principals SET access = 'full' WHERE access = 'projects'
		AND EXISTS (SELECT 1 FROM global_access g WHERE g.principal_id = principals.id AND g.removed_at IS NULL AND g.writable = 1);
	DROP TABLE project_access;
	DROP TABLE global_access;

	DROP TABLE semantic_passages;
	DROP TABLE semantic_vectors;
	DROP TABLE semantic_settings;
	DROP TABLE semantic_profiles;
	CREATE TABLE semantic_profiles (
		id                 INTEGER PRIMARY KEY,
		provider           TEXT NOT NULL,
		endpoint           TEXT NOT NULL,
		model              TEXT NOT NULL,
		dimensions         INTEGER NOT NULL CHECK (dimensions > 0),
		request_dimensions INTEGER NOT NULL CHECK (request_dimensions IN (0, 1)),
		preprocessing      TEXT NOT NULL,
		chunking           TEXT NOT NULL,
		UNIQUE (provider, endpoint, model, dimensions, request_dimensions, preprocessing, chunking)
	) STRICT;
	CREATE TABLE semantic_settings (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		generation INTEGER NOT NULL CHECK (generation > 0),
		profile_id INTEGER REFERENCES semantic_profiles(id),
		updated_at TEXT NOT NULL
	) STRICT;
	CREATE TABLE semantic_vectors (
		id         INTEGER PRIMARY KEY,
		profile_id INTEGER NOT NULL REFERENCES semantic_profiles(id),
		text_hash  BLOB NOT NULL CHECK (length(text_hash) = 32),
		vector     BLOB NOT NULL CHECK (length(vector) > 0 AND length(vector) % 4 = 0),
		UNIQUE (profile_id, text_hash),
		UNIQUE (id, profile_id)
	) STRICT;
	CREATE TABLE semantic_passages (
		profile_id INTEGER NOT NULL REFERENCES semantic_profiles(id),
		project_id TEXT NOT NULL,
		object_id  TEXT NOT NULL,
		revision   INTEGER NOT NULL CHECK (revision > 0),
		ordinal    INTEGER NOT NULL CHECK (ordinal >= 0),
		vector_id  INTEGER NOT NULL,
		PRIMARY KEY (profile_id, project_id, object_id, ordinal),
		FOREIGN KEY (object_id, project_id) REFERENCES objects(id, project_id),
		FOREIGN KEY (object_id, revision) REFERENCES revisions(object_id, revision),
		FOREIGN KEY (vector_id, profile_id) REFERENCES semantic_vectors(id, profile_id)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX semantic_passages_vector ON semantic_passages(vector_id);`,

	// trashed_at hides a project or an artifact until it is restored or deleted for good.
	// change_log records the changes that leave no revision. Its rows outlive what they name,
	// so only the author refers to another table; it is absent when the trash expired.
	`ALTER TABLE projects ADD COLUMN trashed_at TEXT;
	ALTER TABLE projects ADD COLUMN trashed_by TEXT REFERENCES principals(id);
	ALTER TABLE artifacts ADD COLUMN trashed_at TEXT;
	ALTER TABLE artifacts ADD COLUMN trashed_by TEXT REFERENCES principals(id);
	CREATE TABLE change_log (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		action      TEXT NOT NULL CHECK (action IN ('rename', 'page', 'delete', 'restore', 'purge')),
		project_id  TEXT NOT NULL,
		artifact_id TEXT NOT NULL,
		title       TEXT NOT NULL,
		before      TEXT NOT NULL CHECK (json_valid(before)),
		after       TEXT NOT NULL CHECK (json_valid(after)),
		author_id   TEXT REFERENCES principals(id),
		created_at  TEXT NOT NULL
	) STRICT;
	CREATE INDEX change_log_project ON change_log(project_id, id);`,

	// The providers the owner can choose for semantic search, with the key each one needs.
	`CREATE TABLE embedding_profiles (
		name            TEXT PRIMARY KEY,
		provider        TEXT NOT NULL,
		endpoint        TEXT NOT NULL,
		model           TEXT NOT NULL,
		dimensions      INTEGER NOT NULL CHECK (dimensions > 0),
		send_dimensions INTEGER NOT NULL CHECK (send_dimensions IN (0, 1)),
		api_key         TEXT NOT NULL,
		updated_at      TEXT NOT NULL
	) STRICT;`,

	// The artifact origin lists nothing any more, so a public page is an unlisted one, in the
	// log too: a logged change can be undone only while the page is as that change left it.
	`UPDATE artifact_pages SET visibility = 'unlisted' WHERE visibility = 'public';
	UPDATE change_log SET before = json_set(before, '$.visibility', 'unlisted') WHERE action = 'page' AND json_extract(before, '$.visibility') = 'public';
	UPDATE change_log SET after = json_set(after, '$.visibility', 'unlisted') WHERE action = 'page' AND json_extract(after, '$.visibility') = 'public';`,

	// Skills: instructions for one kind of task, in Global or in a project, with a description
	// of when to use them. SQLite cannot alter a CHECK, so both tables are filled again under
	// their own name: rows inserted there settle the references that dropping them left open.
	`PRAGMA defer_foreign_keys = ON;
	CREATE INDEX migrating_passages ON semantic_passages(object_id, project_id);
	CREATE TABLE migrating AS SELECT * FROM objects;
	DROP TABLE objects;
	CREATE TABLE objects (
		id               TEXT PRIMARY KEY,
		project_id       TEXT NOT NULL REFERENCES projects(id),
		type             TEXT NOT NULL CHECK (type IN ('document', 'note', 'finding', 'decision', 'handoff', 'skill')),
		current_revision INTEGER NOT NULL CHECK (current_revision > 0),
		created_by       TEXT NOT NULL REFERENCES principals(id),
		created_at       TEXT NOT NULL
	) STRICT;
	CREATE INDEX objects_project ON objects(project_id, type);
	CREATE UNIQUE INDEX objects_project_id ON objects(id, project_id);
	INSERT INTO objects (id, project_id, type, current_revision, created_by, created_at)
		SELECT id, project_id, type, current_revision, created_by, created_at FROM migrating;
	DROP TABLE migrating;
	DROP INDEX migrating_passages;

	CREATE TABLE migrating AS SELECT * FROM global_entries;
	DROP TABLE global_entries;
	CREATE TABLE global_entries (
		id               TEXT PRIMARY KEY,
		kind             TEXT NOT NULL CHECK (kind IN ('context', 'decision', 'finding', 'skill')),
		current_revision INTEGER NOT NULL CHECK (current_revision > 0),
		created_by       TEXT NOT NULL REFERENCES principals(id),
		created_at       TEXT NOT NULL
	) STRICT;
	INSERT INTO global_entries (id, kind, current_revision, created_by, created_at)
		SELECT id, kind, current_revision, created_by, created_at FROM migrating;
	DROP TABLE migrating;
	ALTER TABLE global_revisions ADD COLUMN description TEXT NOT NULL DEFAULT '';`,

	// purged_at marks an entry deleted for good that others still cite: its text is gone, and
	// the row only gives those citations a title. The indexes find who cites a revision and
	// let revisions be deleted without reading whole tables.
	//
	// preferences holds the owner's display choices as JSON, NULL until they make one.
	`ALTER TABLE principals ADD COLUMN preferences TEXT CHECK (preferences IS NULL OR json_valid(preferences));
	ALTER TABLE objects ADD COLUMN purged_at TEXT;
	CREATE INDEX refs_target ON refs(target_id, target_revision);
	CREATE INDEX idempotency_object ON idempotency(object_id, revision);
	CREATE INDEX global_idempotency_entry ON global_idempotency(entry_id, revision);`,

	// purged_at marks a project deleted for good with entries that other projects still cite.
	// Its row only gives those citations a name: it stays trashed and its slug is free again.
	`ALTER TABLE projects ADD COLUMN purged_at TEXT;`,

	// artifact_refs holds the artifacts each revision cites. They are not a foreign key to
	// artifacts, and keep the filename as cited, so that a citation still has its name once
	// the artifact is deleted for good.
	`CREATE TABLE artifact_refs (
		object_id         TEXT NOT NULL,
		revision          INTEGER NOT NULL,
		position          INTEGER NOT NULL,
		artifact_id       TEXT NOT NULL,
		artifact_revision INTEGER NOT NULL,
		filename          TEXT NOT NULL,
		PRIMARY KEY (object_id, revision, position),
		FOREIGN KEY (object_id, revision) REFERENCES revisions(object_id, revision)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX artifact_refs_artifact ON artifact_refs(artifact_id);

	-- global_fts holds the current, unremoved revision of each global memory entry, so that
	-- search can cover Global too. A skill's description is indexed with its body.
	CREATE VIRTUAL TABLE global_fts USING fts5(entry_id UNINDEXED, title, body, tokenize = 'unicode61 remove_diacritics 2');
	INSERT INTO global_fts (entry_id, title, body)
		SELECT e.id, r.title, CASE r.description WHEN '' THEN r.body ELSE r.description || char(10) || r.body END
		FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision
		WHERE r.removed = 0;

	-- last_used_at is when a client's credential was last accepted, give or take a few
	-- minutes. It stays NULL for the owner.
	ALTER TABLE principals ADD COLUMN last_used_at TEXT;`,
}

// pageKey is a SQL expression for 12 random letters and digits, about 71 bits from SQLite's
// generator, which is seeded by the operating system. Part of a migration: do not change it.
var pageKey = strings.TrimSuffix(strings.Repeat(
	`substr('ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789', 1 + abs(random() % 62), 1) || `, 12), " || ")

// CreateVersion creates an empty database at an earlier schema version in dir, to compare
// others with.
func CreateVersion(ctx context.Context, dir string, version int) error {
	if version < 1 || version > len(migrations) {
		return fmt.Errorf("unknown schema version %d", version)
	}
	write, err := sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(dir, "cellar.db")}).EscapedPath()+"?_txlock=immediate")
	if err != nil {
		return err
	}
	defer write.Close()
	return (&DB{write: write}).migrate(ctx, version)
}

// copyBeforeUpgrade copies a database that migrate is about to change to UpgradeCopy.
func (db *DB) copyBeforeUpgrade(ctx context.Context, dir string) error {
	var version int
	if err := db.write.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version == 0 || version >= len(migrations) {
		return nil
	}
	// A crash while copying leaves a partial file.
	partial, _ := filepath.Glob(filepath.Join(dir, UpgradeCopy+".*"))
	for _, p := range partial {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, UpgradeCopy+".*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails once renamed
	defer f.Close()
	if err := Copy(ctx, db.write, f.Name(), 1024, nil, nil); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, UpgradeCopy)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	db.UpgradedFrom = version
	return d.Sync()
}

// RemoveUpgradeCopy deletes the UpgradeCopy in dir if it was made before cutoff, as it still
// holds what has been deleted for good since.
func RemoveUpgradeCopy(dir string, cutoff time.Time) error {
	path := filepath.Join(dir, UpgradeCopy)
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !fi.ModTime().Before(cutoff) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// Copy copies db into the existing, empty file at path from one pinned read snapshot, so
// concurrent commits neither appear in the copy nor restart it. It stops between steps of
// pages once ctx is done. onSnapshot and onStep, if set, run once the snapshot is pinned
// and after each step.
func Copy(ctx context.Context, db *sql.DB, path string, pages int32, onSnapshot, onStep func()) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	// The first read starts the snapshot.
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&n); err != nil {
		return err
	}
	if onSnapshot != nil {
		onSnapshot()
	}
	uri := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=rw"
	return conn.Raw(func(dc any) error {
		src, ok := dc.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("the SQLite driver does not support online backup")
		}
		bk, err := src.NewBackup(uri)
		if err != nil {
			return err
		}
		for more := true; more; {
			if err = ctx.Err(); err != nil {
				break
			}
			if more, err = bk.Step(pages); err != nil {
				break
			}
			if onStep != nil {
				onStep()
			}
		}
		return errors.Join(err, bk.Finish())
	})
}

// migrate applies the migrations up to version target.
func (db *DB) migrate(ctx context.Context, target int) error {
	return db.Write(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if version > len(migrations) {
			return fmt.Errorf("database schema version %d is newer than this build supports (%d)", version, len(migrations))
		}
		for i := version; i < target; i++ {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, target))
		return err
	})
}
