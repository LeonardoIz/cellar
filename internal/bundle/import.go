package bundle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// ErrImportConflict wraps every reason an import is refused because of what the
// destination already holds: an unrelated project, divergent history or local edits.
var ErrImportConflict = errors.New("import conflict")

// ImportOptions selects where and how Import writes a verified bundle.
type ImportOptions struct {
	Project      string // destination slug: a new project or one earlier imported from the same source
	IncludeNotes bool   // required when the bundle contains private notes
	MaxBlobBytes int64  // per-revision artifact size limit, as configured for the server
}

// ImportSummary counts what Import wrote. Repeating an import only restores
// artifacts from the trash.
type ImportSummary struct {
	Project           Project // the local destination
	CreatedProject    bool
	Principals        int // provenance principals created for source clients
	Objects           int // new objects
	Revisions         int // new object revisions
	Artifacts         int
	ArtifactRevisions int
	RestoredArtifacts int // artifacts brought back from the trash
	Blobs             int // blobs newly stored; already stored ones were verified
	BlobBytes         int64
}

// CheckImport refuses, before anything is written, a bundle with private notes unless
// they are explicitly included, and blobs above the artifact size limit.
func CheckImport(b *Bundle, opt ImportOptions) error {
	if err := core.ValidateProject(opt.Project, b.Manifest.Project.Name); err != nil {
		return fmt.Errorf("destination slug: %w", err)
	}
	if opt.MaxBlobBytes <= 0 {
		return fmt.Errorf("artifact size limit must be positive, got %d", opt.MaxBlobBytes)
	}
	if !opt.IncludeNotes {
		for _, o := range b.Objects {
			if o.Type == core.TypeNote {
				return errors.New("the bundle contains private notes; import them explicitly with -include-notes")
			}
		}
	}
	for _, f := range b.Manifest.Blobs {
		if f.Size > opt.MaxBlobBytes {
			return fmt.Errorf("%w: blob %s has %d bytes; artifacts are limited to %d", core.ErrTooLarge, f.SHA256, f.Size, opt.MaxBlobBytes)
		}
	}
	return nil
}

// Import writes a verified bundle into the project with slug opt.Project, creating it
// when absent with new IDs, no access grants and no embeddings. Revision numbers, undo
// and removal history, exact Markdown, ordered pinned references and artifacts are kept.
//
// Source principals never become local identities: revisions by the source owner are
// attributed to the local owner, and each source client becomes a new revoked client
// without a usable token. Source IDs, names and kinds are kept as provenance.
//
// A destination that exists must have been imported from the same source project.
// Revisions imported before must match the bundle exactly; newer source revisions are
// appended only to objects and artifacts without local revisions since. Nothing is
// deleted when the bundle omits it, so repeating an import only brings
// back its artifacts from the trash.
//
// Entries of other projects that the source cited did not travel. Their citations keep the
// title and the name of the project, as when a cited project is deleted for good.
//
// Blobs are stored and verified under the store's shared lock, held until the single
// database transaction commits. On failure nothing logical is written; stored blobs
// stay unreferenced until blob collection removes them.
func Import(ctx context.Context, db *store.DB, bs *blobs.Store, b *Bundle, opt ImportOptions) (ImportSummary, error) {
	sum := ImportSummary{}
	if err := CheckImport(b, opt); err != nil {
		return sum, err
	}
	var owner string
	if err := db.Read.QueryRowContext(ctx, `SELECT id FROM principals WHERE kind = 'owner'`).Scan(&owner); errors.Is(err, sql.ErrNoRows) {
		return sum, errors.New("the database has no owner; run cellar bootstrap first")
	} else if err != nil {
		return sum, err
	}

	release, err := bs.Hold(ctx)
	if err != nil {
		return sum, err
	}
	defer release()
	for _, f := range b.Manifest.Blobs {
		stored, err := putBlob(ctx, bs, b, f, opt.MaxBlobBytes)
		if err != nil {
			return sum, err
		}
		if stored {
			sum.Blobs++
			sum.BlobBytes += f.Size
		}
	}

	err = db.Write(ctx, func(tx *sql.Tx) error {
		s := sum // a retried or failed transaction must not leave counts behind
		im := &importer{ctx: ctx, tx: tx, b: b, owner: owner, now: core.FormatTimestamp(time.Now()), sum: &s,
			principals: map[string]string{}, objects: map[string]string{}, artifacts: map[string]string{}}
		if err := im.run(opt.Project); err != nil {
			return err
		}
		sum = s
		return nil
	})
	return sum, err
}

// putBlob stores the bundle's bytes for f unless the store has them, in which case it
// verifies the stored bytes instead. It reports whether it stored them.
func putBlob(ctx context.Context, bs *blobs.Store, b *Bundle, f File, max int64) (bool, error) {
	if present, err := verifyStored(ctx, bs, f); present || err != nil {
		return false, err
	}
	r, err := b.OpenBlob(ctx, f.SHA256)
	if err != nil {
		return false, err
	}
	defer r.Close()
	got, err := bs.Put(ctx, r, max)
	if err != nil {
		return false, fmt.Errorf("blob %s: %w", f.SHA256, err)
	}
	if got.Digest != f.SHA256 || got.Size != f.Size {
		return false, fmt.Errorf("blob %s was stored as %s", f.SHA256, got.Digest)
	}
	return true, nil
}

// verifyStored reports whether the store holds f and fails unless those bytes match it.
func verifyStored(ctx context.Context, bs *blobs.Store, f File) (bool, error) {
	sf, err := bs.Open(f.SHA256)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer sf.Close()
	h := sha256.New()
	n, err := io.Copy(h, blobs.ContextReader(ctx, sf))
	if err != nil {
		return true, err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return true, fmt.Errorf("stored blob %s does not match its digest; the local blob store is damaged", f.SHA256)
	}
	return true, nil
}

type importer struct {
	ctx        context.Context
	tx         *sql.Tx
	b          *Bundle
	owner, now string
	projectID  string
	sum        *ImportSummary
	principals map[string]string // source principal ID → local principal ID
	objects    map[string]string // source object ID → local object ID
	artifacts  map[string]string // source artifact ID → local artifact ID
}

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrImportConflict}, args...)...)
}

func (im *importer) run(slug string) error {
	if err := im.project(slug); err != nil {
		return err
	}
	for _, o := range im.b.Objects {
		if err := im.author(o.CreatedBy); err != nil {
			return err
		}
		for _, r := range o.Revisions {
			if err := im.author(r.Author); err != nil {
				return err
			}
		}
	}
	for _, a := range im.b.Artifacts {
		for _, r := range a.Revisions {
			if err := im.author(r.Author); err != nil {
				return err
			}
		}
	}

	// Artifacts come first, so canvases can name their local IDs. One deleted at the source
	// after an earlier import is not in the bundle, but its copy here stays.
	if err := im.importedArtifacts(); err != nil {
		return err
	}
	for i := range im.b.Artifacts {
		if err := im.artifact(&im.b.Artifacts[i]); err != nil {
			return err
		}
	}

	// Map and check every object first, so references to any of them resolve, then
	// insert revisions before references, since references point at revisions.
	type pending struct {
		local string
		o     *Object
		from  int // number of source revisions already imported
	}
	var work []pending
	for i := range im.b.Objects {
		o := &im.b.Objects[i]
		fps := make([][]byte, len(o.Revisions))
		for j := range o.Revisions {
			fps[j] = fingerprint(o.Type, o.Revisions[j])
		}
		if o.Purged {
			// Deleted at the source after an earlier import: the copy here stays.
			var local string
			err := im.tx.QueryRowContext(im.ctx, `SELECT local_id FROM import_ids WHERE project_id = ? AND kind = 'object' AND source_id = ?`, im.projectID, o.ID).Scan(&local)
			if err == nil {
				im.objects[o.ID] = local
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		local, from, err := im.target("object", o.ID, fps, `SELECT current_revision FROM objects WHERE id = ? AND project_id = ?`)
		if err != nil {
			return err
		}
		if local == "" {
			if local, err = core.NewID(); err != nil {
				return err
			}
			var purged any
			if o.Purged {
				purged = o.Revisions[len(o.Revisions)-1].CreatedAt
			}
			if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO objects (id, project_id, type, current_revision, created_by, created_at, purged_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, local, im.projectID, o.Type, o.CurrentRevision, im.principals[o.CreatedBy.ID], o.CreatedAt, purged); err != nil {
				return err
			}
			if err := im.mapID("object", o.ID, local); err != nil {
				return err
			}
			im.sum.Objects++
		}
		im.objects[o.ID] = local
		if from < len(o.Revisions) {
			work = append(work, pending{local, o, from})
		}
	}
	if err := im.externals(); err != nil {
		return err
	}
	for _, w := range work {
		for _, r := range w.o.Revisions[w.from:] {
			body, err := im.b.ReadBody(im.ctx, w.o.ID, r.Revision)
			if err != nil {
				return err
			}
			stored := maps.Clone(r.Fields)
			if id, ok := r.Fields[core.FieldReplacedBy]; ok {
				stored[core.FieldReplacedBy] = im.objects[id] // one of the references, so it has a local ID
			}
			if raw, ok := r.Fields[core.FieldCanvas]; ok {
				// A canvas names objects and artifacts by ID, which are local to each database.
				if raw, err = core.RemapCanvas(raw, im.objects, im.artifacts); err != nil {
					return fmt.Errorf("object %s revision %d: %w", w.o.ID, r.Revision, err)
				}
				stored[core.FieldCanvas] = raw
			}
			fields, err := json.Marshal(stored)
			if err != nil {
				return err
			}
			var undoes any
			if r.Undoes != nil {
				undoes = *r.Undoes
			}
			if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO revisions (object_id, revision, action, undoes, removed, title, body, fields, author_id, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.local, r.Revision, r.Action, undoes, r.Removed, r.Title, body, string(fields),
				im.principals[r.Author.ID], r.CreatedAt); err != nil {
				return err
			}
			if err := im.recordRevision("object", w.o.ID, r.Revision, fingerprint(w.o.Type, r)); err != nil {
				return err
			}
			im.sum.Revisions++
		}
	}
	for _, w := range work {
		for _, r := range w.o.Revisions[w.from:] {
			for pos, ref := range r.References {
				if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO refs (object_id, revision, position, target_id, target_revision, section)
					VALUES (?, ?, ?, ?, ?, ?)`, w.local, r.Revision, pos, im.objects[ref.ObjectID], ref.Revision, ref.Section); err != nil {
					return fmt.Errorf("object %s revision %d reference %d: %w", w.o.ID, r.Revision, pos+1, err)
				}
			}
		}
		for _, r := range w.o.Revisions[w.from:] {
			for pos, ref := range r.Artifacts {
				// An artifact deleted at the source is not in the bundle. A copy from an earlier
				// import stands for it if it has that revision; otherwise the source ID stays.
				if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO artifact_refs (object_id, revision, position, artifact_id, artifact_revision, filename)
					VALUES (?1, ?2, ?3, coalesce((SELECT artifact_id FROM artifact_revisions WHERE artifact_id = ?4 AND revision = ?6 AND filename = ?7), ?5), ?6, ?7)`,
					w.local, r.Revision, pos, im.artifacts[ref.ArtifactID], ref.ArtifactID, ref.Revision, ref.Filename); err != nil {
					return fmt.Errorf("object %s revision %d artifact %d: %w", w.o.ID, r.Revision, pos+1, err)
				}
			}
		}
		if _, err := im.tx.ExecContext(im.ctx, `UPDATE objects SET current_revision = ? WHERE id = ?`, w.o.CurrentRevision, w.local); err != nil {
			return err
		}
		if err := core.Reindex(im.ctx, im.tx, w.local); err != nil {
			return err
		}
	}
	return nil
}

// project resolves the destination, creating it when absent. An existing project must
// have been imported from the same source project.
func (im *importer) project(slug string) error {
	src := im.b.Manifest.Project
	var source sql.NullString
	var trashed bool
	err := im.tx.QueryRowContext(im.ctx, `SELECT p.id, p.name, p.created_at, p.trashed_at IS NOT NULL, i.source_project_id FROM projects p
		LEFT JOIN import_projects i ON i.project_id = p.id WHERE p.slug = ?`, slug).
		Scan(&im.projectID, &im.sum.Project.Name, &im.sum.Project.CreatedAt, &trashed, &source)
	if err == nil {
		switch {
		case trashed:
			return conflict("project %q is in the trash; restore it or delete it for good first", slug)
		case !source.Valid:
			return conflict("project %q already exists and was not imported from a bundle; choose a new slug", slug)
		case source.String != src.ID:
			return conflict("project %q was imported from source project %s, not %s", slug, source.String, src.ID)
		}
		im.sum.Project.ID, im.sum.Project.Slug = im.projectID, slug
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if im.projectID, err = core.NewID(); err != nil {
		return err
	}
	if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO projects (id, slug, name, created_at) VALUES (?, ?, ?, ?)`,
		im.projectID, slug, src.Name, im.now); err != nil {
		return err
	}
	if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO import_projects
		(project_id, source_project_id, source_slug, source_name, source_created_at, imported_at) VALUES (?, ?, ?, ?, ?, ?)`,
		im.projectID, src.ID, src.Slug, src.Name, src.CreatedAt, im.now); err != nil {
		return err
	}
	im.sum.Project = Project{ID: im.projectID, Slug: slug, Name: src.Name, CreatedAt: im.now}
	im.sum.CreatedProject = true
	return nil
}

// author maps a source principal to the local principal its revisions are attributed to:
// the local owner for the source owner, otherwise a new revoked client whose token hash
// is random, so no token can ever authenticate as it.
func (im *importer) author(a Author) error {
	if _, ok := im.principals[a.ID]; ok {
		return nil
	}
	var local, kind, name string
	err := im.tx.QueryRowContext(im.ctx, `SELECT principal_id, source_kind, source_name FROM import_principals
		WHERE project_id = ? AND source_id = ?`, im.projectID, a.ID).Scan(&local, &kind, &name)
	if err == nil {
		if kind != a.Kind || name != a.Name {
			return conflict("source principal %s was imported as %s %q, not %s %q", a.ID, kind, name, a.Kind, a.Name)
		}
		im.principals[a.ID] = local
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	local = im.owner
	if a.Kind != core.KindOwner {
		if local, err = core.NewID(); err != nil {
			return err
		}
		hash := make([]byte, sha256.Size)
		if _, err := rand.Read(hash); err != nil {
			return err
		}
		if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO principals (id, kind, name, token_hash, created_at, revoked_at)
			VALUES (?, 'client', ?, ?, ?, ?)`, local, a.Name, hash, im.now, im.now); err != nil {
			return err
		}
		im.sum.Principals++
	}
	if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO import_principals (project_id, source_id, source_kind, source_name, principal_id)
		VALUES (?, ?, ?, ?, ?)`, im.projectID, a.ID, a.Kind, a.Name, local); err != nil {
		return err
	}
	im.principals[a.ID] = local
	return nil
}

// target returns the local ID of an earlier imported object or artifact, or "" when
// it is new, and how many of its source revisions to skip. Imported revisions must
// match fps exactly. Newer ones may follow only while the local current revision is
// still the last imported one. currentQuery selects the local current revision by ID and project.
func (im *importer) target(kind, sourceID string, fps [][]byte, currentQuery string) (string, int, error) {
	var local string
	err := im.tx.QueryRowContext(im.ctx, `SELECT local_id FROM import_ids WHERE project_id = ? AND kind = ? AND source_id = ?`,
		im.projectID, kind, sourceID).Scan(&local)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	rows, err := im.tx.QueryContext(im.ctx, `SELECT revision, fingerprint FROM import_revisions
		WHERE project_id = ? AND kind = ? AND source_id = ? ORDER BY revision`, im.projectID, kind, sourceID)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	imported := 0
	for rows.Next() {
		var rev int
		var fp []byte
		if err := rows.Scan(&rev, &fp); err != nil {
			return "", 0, err
		}
		if imported++; rev != imported {
			return "", 0, fmt.Errorf("%s %s: imported revisions are not consecutive", kind, sourceID)
		}
		if rev <= len(fps) && string(fp) != string(fps[rev-1]) {
			return "", 0, conflict("%s %s revision %d differs from the revision imported before; the source history diverged", kind, sourceID, rev)
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if len(fps) <= imported {
		return local, len(fps), nil // nothing newer; an older export changes nothing
	}
	var current int
	if err := im.tx.QueryRowContext(im.ctx, currentQuery, local, im.projectID).Scan(&current); err != nil {
		return "", 0, fmt.Errorf("%s %s: local %s %s: %w", kind, sourceID, kind, local, err)
	}
	if current != imported {
		return "", 0, conflict("%s %s has local revisions after the import (at %d, imported %d); newer source revisions cannot be appended",
			kind, sourceID, current, imported)
	}
	return local, imported, nil
}

// externals gives the cited entries of other projects a row without text, in a project that
// only has a name: what core leaves of a project deleted for good. Those of an earlier import
// are used again, and gain the revisions cited since.
func (im *importer) externals() error {
	projects := map[string]string{} // source project ID → the local one
	for _, x := range im.b.Manifest.External {
		last := x.Revisions[len(x.Revisions)-1].Revision
		var local string
		var ours bool
		err := im.tx.QueryRowContext(im.ctx, `SELECT i.local_id, o.purged_at IS NOT NULL AND p.purged_at IS NOT NULL
			FROM import_ids i JOIN objects o ON o.id = i.local_id JOIN projects p ON p.id = o.project_id
			WHERE i.project_id = ? AND i.kind = 'object' AND i.source_id = ?`, im.projectID, x.ID).Scan(&local, &ours)
		switch {
		case err == nil && !ours:
			return conflict("object %s was imported before as part of this project", x.ID)
		case err == nil:
			if _, err := im.tx.ExecContext(im.ctx, `UPDATE objects SET current_revision = max(current_revision, ?) WHERE id = ?`, last, local); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		default:
			project := projects[x.ProjectID]
			if project == "" {
				if project, err = core.NewID(); err != nil {
					return err
				}
				if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO projects (id, slug, name, created_at, trashed_at, trashed_by, purged_at)
					VALUES (?1, ?1, ?2, ?3, ?3, ?4, ?3)`, project, x.Project, im.now, im.owner); err != nil {
					return err
				}
				projects[x.ProjectID] = project
			}
			if local, err = core.NewID(); err != nil {
				return err
			}
			if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO objects (id, project_id, type, current_revision, created_by, created_at, purged_at)
				VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?6)`, local, project, x.Type, last, im.owner, im.now); err != nil {
				return err
			}
			if err := im.mapID("object", x.ID, local); err != nil {
				return err
			}
		}
		for _, r := range x.Revisions {
			if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO revisions (object_id, revision, action, removed, title, body, fields, author_id, created_at)
				VALUES (?, ?, 'update', 0, ?, '', '{}', ?, ?) ON CONFLICT DO NOTHING`, local, r.Revision, r.Title, im.owner, im.now); err != nil {
				return err
			}
		}
		im.objects[x.ID] = local
	}
	return nil
}

func (im *importer) mapID(kind, sourceID, local string) error {
	_, err := im.tx.ExecContext(im.ctx, `INSERT INTO import_ids (project_id, kind, source_id, local_id) VALUES (?, ?, ?, ?)`,
		im.projectID, kind, sourceID, local)
	return err
}

func (im *importer) recordRevision(kind, sourceID string, rev int, fp []byte) error {
	_, err := im.tx.ExecContext(im.ctx, `INSERT INTO import_revisions (project_id, kind, source_id, revision, fingerprint) VALUES (?, ?, ?, ?, ?)`,
		im.projectID, kind, sourceID, rev, fp)
	return err
}

// importedArtifacts maps the artifacts that earlier imports brought into the project.
func (im *importer) importedArtifacts() error {
	rows, err := im.tx.QueryContext(im.ctx, `SELECT source_id, local_id FROM import_ids WHERE project_id = ? AND kind = 'artifact'`, im.projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var source, local string
		if err := rows.Scan(&source, &local); err != nil {
			return err
		}
		im.artifacts[source] = local
	}
	return rows.Err()
}

func (im *importer) artifact(a *Artifact) error {
	fps := make([][]byte, len(a.Revisions))
	for j := range a.Revisions {
		fps[j] = fingerprint("artifact", a.Revisions[j])
	}
	local, from, err := im.target("artifact", a.ID, fps, `SELECT current_revision FROM artifacts WHERE id = ? AND project_id = ?`)
	if err != nil {
		return err
	}
	if local == "" {
		if local, err = core.NewID(); err != nil {
			return err
		}
		if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO artifacts (id, project_id, current_revision, created_by, created_at)
			VALUES (?, ?, ?, ?, ?)`, local, im.projectID, a.CurrentRevision, im.principals[a.CreatedBy.ID], a.CreatedAt); err != nil {
			return err
		}
		if err := im.mapID("artifact", a.ID, local); err != nil {
			return err
		}
		im.sum.Artifacts++
	}
	im.artifacts[a.ID] = local
	// Importing it again also brings it back from the trash.
	res, err := im.tx.ExecContext(im.ctx, `UPDATE artifacts SET trashed_at = NULL, trashed_by = NULL WHERE id = ? AND trashed_at IS NOT NULL`, local)
	if err != nil {
		return err
	}
	restored, err := res.RowsAffected()
	if err != nil {
		return err
	}
	im.sum.RestoredArtifacts += int(restored)
	if from == len(a.Revisions) {
		return nil
	}
	for _, r := range a.Revisions[from:] {
		if _, err := im.tx.ExecContext(im.ctx, `INSERT INTO artifact_revisions
			(artifact_id, revision, filename, declared_media_type, digest, size, author_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, local, r.Revision, r.Filename, r.DeclaredMediaType, r.Blob.SHA256, r.Blob.Size,
			im.principals[r.Author.ID], r.CreatedAt); err != nil {
			return err
		}
		if err := im.recordRevision("artifact", a.ID, r.Revision, fingerprint("artifact", r)); err != nil {
			return err
		}
		im.sum.ArtifactRevisions++
	}
	_, err = im.tx.ExecContext(im.ctx, `UPDATE artifacts SET current_revision = ? WHERE id = ?`, a.CurrentRevision, local)
	return err
}

// fingerprint hashes everything the bundle says about one source revision, with source
// IDs, so that the same revision always yields the same value across exports.
func fingerprint(kind string, rev any) []byte {
	b, err := json.Marshal([]any{kind, rev})
	if err != nil {
		panic(err) // bundle metadata types always marshal
	}
	h := sha256.Sum256(b)
	return h[:]
}
