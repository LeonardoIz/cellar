// Package bundle writes one project as a portable Markdown bundle.
//
// Layout of a bundle directory. Every path is generated from validated IDs,
// revision numbers and digests, never from titles or filenames:
//
//	manifest.json                    format, version, source project and an index of the files below
//	objects/<object-id>/object.json  object metadata with every revision and its ordered references
//	objects/<object-id>/<rev>.md     exact Markdown bytes of one revision
//	artifacts/<artifact-id>.json     artifact metadata with every revision
//	blobs/sha256/<digest>            artifact bytes, stored once per digest
//
// JSON is indented, maps are sorted and lists follow IDs and revision numbers, so
// exporting unchanged data again yields identical bytes. Timestamps are copied verbatim.
// Credentials, grants, provider settings, vectors and idempotency records are never written.
package bundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
)

// Format and Version identify the bundle layout in manifest.json. A bundle with a revision
// that uses something new in 0.4.0, being historical or citing artifacts, has Version040,
// which earlier builds cannot read. Otherwise one that cites entries of other projects has
// VersionExternal, and any other keeps Version, which builds before 0.3.0 can read.
// Manifest.External lists what is cited of other projects, in VersionExternal and Version040.
const (
	Format          = "cellar-project-bundle"
	Version         = 1
	VersionExternal = 2
	Version040      = 3
)

// Manifest is the content of manifest.json.
type Manifest struct {
	Format       string  `json:"format"`
	Version      int     `json:"version"`
	Project      Project `json:"project"`
	IncludeNotes bool    `json:"include_notes"`
	Objects      []Entry `json:"objects"`
	Artifacts    []Entry `json:"artifacts"`
	Blobs        []File  `json:"blobs"`
	// External lists what the project cites of others, which does not travel.
	External []External `json:"external,omitempty"`
}

// External is an entry of another project that the exported one cites. Only the titles of
// the cited revisions and the name of its project are written.
type External struct {
	ID        string             `json:"id"`
	Type      string             `json:"type"`
	ProjectID string             `json:"project_id"`
	Project   string             `json:"project"`
	Revisions []ExternalRevision `json:"revisions"`
}

// ExternalRevision is a cited revision of an External.
type ExternalRevision struct {
	Revision int    `json:"revision"`
	Title    string `json:"title"`
}

// Project identifies the source project.
type Project struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

// Entry indexes one object or artifact metadata file.
type Entry struct {
	ID   string `json:"id"`
	Type string `json:"type,omitempty"`
	Path string `json:"path"`
}

// File locates exact bytes in the bundle with their SHA-256 digest (lowercase hex) and size.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Author attributes a revision to its source principal.
type Author struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Object is the content of objects/<id>/object.json.
type Object struct {
	ID              string `json:"id"`
	Type            string `json:"type"`
	CurrentRevision int    `json:"current_revision"`
	CreatedBy       Author `json:"created_by"`
	CreatedAt       string `json:"created_at"`
	// Purged marks an object deleted for good that others cite: its revisions have no text.
	Purged    bool       `json:"purged,omitempty"`
	Revisions []Revision `json:"revisions"`
}

// Revision is one immutable object revision. Undoes identifies the revision being reverted.
type Revision struct {
	Revision   int               `json:"revision"`
	Action     string            `json:"action"`
	Undoes     *int              `json:"undoes"`
	Removed    bool              `json:"removed"`
	Title      string            `json:"title"`
	Fields     map[string]string `json:"fields"`
	Body       File              `json:"body"`
	References []Reference       `json:"references"`
	// Artifacts are the cited artifacts, in citation order. One deleted at the source is
	// not in the bundle.
	Artifacts []ArtifactReference `json:"artifacts,omitempty"`
	Author    Author              `json:"author"`
	CreatedAt string              `json:"created_at"`
}

// Reference pins an exact revision of another exported object or an External, optionally one section, in citation order.
type Reference struct {
	ObjectID string `json:"object_id"`
	Revision int    `json:"revision"`
	Section  string `json:"section"`
}

// ArtifactReference pins a revision of an artifact, with its filename as cited.
type ArtifactReference struct {
	ArtifactID string `json:"artifact_id"`
	Revision   int    `json:"revision"`
	Filename   string `json:"filename"`
}

// Artifact is the content of artifacts/<id>.json.
type Artifact struct {
	ID              string             `json:"id"`
	CurrentRevision int                `json:"current_revision"`
	CreatedBy       Author             `json:"created_by"`
	CreatedAt       string             `json:"created_at"`
	Revisions       []ArtifactRevision `json:"revisions"`
}

// ArtifactRevision is one immutable artifact revision. Filename is metadata only.
type ArtifactRevision struct {
	Revision          int    `json:"revision"`
	Filename          string `json:"filename"`
	DeclaredMediaType string `json:"declared_media_type"`
	Blob              File   `json:"blob"`
	Author            Author `json:"author"`
	CreatedAt         string `json:"created_at"`
}

// Options selects what Export writes.
type Options struct {
	Project      string // project ID or slug
	IncludeNotes bool   // include the owner's private notes; excluded by default
}

// Summary counts what Export wrote.
type Summary struct {
	Project           Project
	Objects           int
	Revisions         int
	Artifacts         int
	ArtifactRevisions int
	Blobs             int
	BlobBytes         int64
	External          int // entries of other projects cited but not included
}

// testHookSnapshot, if set, runs once the read snapshot has started.
var testHookSnapshot func()

// Export writes the project to out, which must not exist, must be outside dataDir and
// whose parent must exist. It holds the blob store's shared lock, so collection cannot
// run, from before its single read transaction until every blob is copied and verified.
// It builds the bundle in a private sibling directory and publishes it with one rename
// that never replaces an existing path; on failure it removes everything it wrote.
func Export(ctx context.Context, db *sql.DB, bs *blobs.Store, dataDir, out string, opt Options) (sum Summary, err error) {
	out, err = FreshDestination(dataDir, out)
	if err != nil {
		return sum, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(out), ".cellar-export-*") // 0700
	if err != nil {
		return sum, err
	}
	defer func() {
		if err != nil {
			if rerr := os.RemoveAll(tmp); rerr != nil {
				err = errors.Join(err, fmt.Errorf("partial export left in %s: %w", tmp, rerr))
			}
		}
	}()

	release, err := bs.Hold(ctx)
	if err != nil {
		return sum, err
	}
	defer release()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()

	w := &writer{root: tmp}
	if sum, err = w.export(ctx, tx, bs, opt); err != nil {
		return sum, err
	}
	if err := SyncTree(tmp); err != nil {
		return sum, err
	}
	if err := ctx.Err(); err != nil {
		return sum, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, out, unix.RENAME_NOREPLACE); err != nil {
		return sum, &os.LinkError{Op: "publish", Old: tmp, New: out, Err: err}
	}
	return sum, SyncDir(filepath.Dir(out))
}

// FreshDestination returns out as a clean absolute path after checking that it does not
// exist, that its parent is a directory and that it is not inside the data directory.
// Backups share it.
func FreshDestination(dataDir, out string) (string, error) {
	if out == "" {
		return "", errors.New("an output directory is required")
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("output parent: %w", err)
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if _, err := os.Lstat(abs); err == nil {
		return "", fmt.Errorf("%s already exists; choose a new output directory", abs)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	data, err := filepath.Abs(dataDir)
	if err == nil {
		data, err = filepath.EvalSymlinks(data)
	}
	if err != nil {
		return "", fmt.Errorf("data directory: %w", err)
	}
	if rel, err := filepath.Rel(data, abs); err != nil || filepath.IsLocal(rel) {
		return "", fmt.Errorf("output %s must be outside the data directory %s", abs, data)
	}
	return abs, nil
}

type writer struct {
	root     string
	metadata int64
}

func (w *writer) export(ctx context.Context, tx *sql.Tx, bs *blobs.Store, opt Options) (Summary, error) {
	var sum Summary
	p, err := findProject(ctx, tx, opt.Project)
	if err != nil {
		return sum, err
	}
	sum.Project = p
	if testHookSnapshot != nil {
		testHookSnapshot()
	}
	m := Manifest{Format: Format, Version: Version, Project: p, IncludeNotes: opt.IncludeNotes,
		Objects: []Entry{}, Artifacts: []Entry{}, Blobs: []File{}}

	// Selected objects are known first so that every reference can be checked against them.
	objects, err := loadObjects(ctx, tx, p.ID, opt.IncludeNotes)
	if err != nil {
		return sum, err
	}
	if m.External, err = loadExternal(ctx, tx, p.ID, opt.IncludeNotes); err != nil {
		return sum, err
	}
	external := map[string]bool{}
	for _, x := range m.External {
		external[x.ID] = true
	}
	if sum.External = len(m.External); sum.External > 0 {
		m.Version = VersionExternal
	}
	refs, err := loadRefs(ctx, tx, p.ID, opt.IncludeNotes)
	if err != nil {
		return sum, err
	}
	for key, list := range refs {
		for _, r := range list {
			if _, ok := objects[r.ObjectID]; !ok && !external[r.ObjectID] {
				return sum, fmt.Errorf("revision %d of object %s cites %s, which is not exported", key.rev, key.id, r.ObjectID)
			}
		}
	}
	cited, err := loadArtifactRefs(ctx, tx, p.ID, opt.IncludeNotes)
	if err != nil {
		return sum, err
	}
	if err := w.mkdir("objects"); err != nil {
		return sum, err
	}
	if err := w.writeRevisions(ctx, tx, p.ID, opt.IncludeNotes, objects, refs, cited, &m, &sum); err != nil {
		return sum, err
	}

	arts, err := loadArtifacts(ctx, tx, p.ID)
	if err != nil {
		return sum, err
	}
	if err := w.mkdir("artifacts"); err != nil {
		return sum, err
	}
	if err := w.mkdir("blobs"); err != nil {
		return sum, err
	}
	if err := w.mkdir(filepath.Join("blobs", "sha256")); err != nil {
		return sum, err
	}
	copied := map[string]int64{}
	for _, a := range arts {
		for i := range a.Revisions {
			b := &a.Revisions[i].Blob
			if size, ok := copied[b.SHA256]; ok {
				if size != b.Size {
					return sum, fmt.Errorf("blob %s has conflicting recorded sizes", b.SHA256)
				}
			} else {
				if err := w.copyBlob(ctx, bs, *b); err != nil {
					return sum, fmt.Errorf("artifact %s revision %d: %w", a.ID, a.Revisions[i].Revision, err)
				}
				copied[b.SHA256] = b.Size
				m.Blobs = append(m.Blobs, *b)
				sum.Blobs++
				sum.BlobBytes += b.Size
			}
			sum.ArtifactRevisions++
		}
		path := artifactPath(a.ID)
		if err := w.writeJSON(path, a); err != nil {
			return sum, err
		}
		m.Artifacts = append(m.Artifacts, Entry{ID: a.ID, Path: path})
		sum.Artifacts++
	}
	// Index blobs by digest regardless of which artifact copied them first.
	slices.SortFunc(m.Blobs, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return sum, w.writeJSON(manifestPath, m)
}

func findProject(ctx context.Context, tx *sql.Tx, ref string) (Project, error) {
	if ref == "" {
		return Project{}, errors.New("a project ID or slug is required")
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, slug, name, created_at FROM projects WHERE (id = ?1 OR slug = ?1) AND trashed_at IS NULL LIMIT 2`, ref)
	if err != nil {
		return Project{}, err
	}
	defer rows.Close()
	var found []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.CreatedAt); err != nil {
			return Project{}, err
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return Project{}, err
	}
	switch len(found) {
	case 0:
		return Project{}, fmt.Errorf("project %q not found", ref)
	case 2:
		return Project{}, fmt.Errorf("%q is one project's ID and another's slug, use the other identifier", ref)
	}
	if !safeID(found[0].ID) {
		return Project{}, fmt.Errorf("project ID %q has an unexpected form", found[0].ID)
	}
	return found[0], nil
}

// noteClause keeps notes only when ?2 is true. It expects the objects table as o.
const noteClause = `(o.type <> 'note' OR ?2)`

// exportedClause is noteClause without the entries deleted for good that only other projects cite.
const exportedClause = noteClause + ` AND (o.purged_at IS NULL OR EXISTS (
	SELECT 1 FROM refs f JOIN objects c ON c.id = f.object_id WHERE f.target_id = o.id AND c.project_id = ?1))`

// loadExternal lists the cited revisions of other projects' entries, with nothing but
// their titles, by object ID and revision.
func loadExternal(ctx context.Context, tx *sql.Tx, projectID string, notes bool) ([]External, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT t.id, t.type, p.id, p.name, tr.revision, tr.title
		FROM refs f JOIN objects o ON o.id = f.object_id
		JOIN objects t ON t.id = f.target_id JOIN projects p ON p.id = t.project_id
		JOIN revisions tr ON tr.object_id = t.id AND tr.revision = f.target_revision
		WHERE o.project_id = ?1 AND t.project_id <> ?1 AND `+noteClause+` ORDER BY t.id, tr.revision`, projectID, notes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []External
	for rows.Next() {
		var x External
		var r ExternalRevision
		if err := rows.Scan(&x.ID, &x.Type, &x.ProjectID, &x.Project, &r.Revision, &r.Title); err != nil {
			return nil, err
		}
		if !safeID(x.ID) || !safeID(x.ProjectID) {
			return nil, fmt.Errorf("object ID %q has an unexpected form", x.ID)
		}
		if n := len(list); n == 0 || list[n-1].ID != x.ID {
			list = append(list, x)
		}
		last := &list[len(list)-1]
		last.Revisions = append(last.Revisions, r)
	}
	return list, rows.Err()
}

func loadObjects(ctx context.Context, tx *sql.Tx, projectID string, notes bool) (map[string]*Object, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.id, o.type, o.current_revision, o.created_at, o.purged_at IS NOT NULL, u.id, u.name, u.kind
		FROM objects o JOIN principals u ON u.id = o.created_by
		WHERE o.project_id = ?1 AND `+exportedClause, projectID, notes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	objects := map[string]*Object{}
	for rows.Next() {
		o := &Object{Revisions: []Revision{}}
		if err := rows.Scan(&o.ID, &o.Type, &o.CurrentRevision, &o.CreatedAt, &o.Purged, &o.CreatedBy.ID, &o.CreatedBy.Name, &o.CreatedBy.Kind); err != nil {
			return nil, err
		}
		if !safeID(o.ID) {
			return nil, fmt.Errorf("object ID %q has an unexpected form", o.ID)
		}
		objects[o.ID] = o
	}
	return objects, rows.Err()
}

type revKey struct {
	id  string
	rev int
}

func loadRefs(ctx context.Context, tx *sql.Tx, projectID string, notes bool) (map[revKey][]Reference, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.object_id, f.revision, f.target_id, f.target_revision, f.section
		FROM refs f JOIN objects o ON o.id = f.object_id
		WHERE o.project_id = ?1 AND `+noteClause+` ORDER BY f.object_id, f.revision, f.position`, projectID, notes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[revKey][]Reference{}
	for rows.Next() {
		var k revKey
		var r Reference
		if err := rows.Scan(&k.id, &k.rev, &r.ObjectID, &r.Revision, &r.Section); err != nil {
			return nil, err
		}
		refs[k] = append(refs[k], r)
	}
	return refs, rows.Err()
}

func loadArtifactRefs(ctx context.Context, tx *sql.Tx, projectID string, notes bool) (map[revKey][]ArtifactReference, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.object_id, f.revision, f.artifact_id, f.artifact_revision, f.filename
		FROM artifact_refs f JOIN objects o ON o.id = f.object_id
		WHERE o.project_id = ?1 AND `+noteClause+` ORDER BY f.object_id, f.revision, f.position`, projectID, notes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[revKey][]ArtifactReference{}
	for rows.Next() {
		var k revKey
		var r ArtifactReference
		if err := rows.Scan(&k.id, &k.rev, &r.ArtifactID, &r.Revision, &r.Filename); err != nil {
			return nil, err
		}
		refs[k] = append(refs[k], r)
	}
	return refs, rows.Err()
}

// writeRevisions streams every revision body straight to its file, keeping one body in
// memory at a time, and writes each object's metadata once its last revision is seen.
func (w *writer) writeRevisions(ctx context.Context, tx *sql.Tx, projectID string, notes bool,
	objects map[string]*Object, refs map[revKey][]Reference, cited map[revKey][]ArtifactReference, m *Manifest, sum *Summary) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.object_id, r.revision, r.action, r.undoes, r.removed, r.title, r.fields,
			r.body, r.created_at, u.id, u.name, u.kind
		FROM revisions r JOIN objects o ON o.id = r.object_id JOIN principals u ON u.id = r.author_id
		WHERE o.project_id = ?1 AND `+exportedClause+` ORDER BY r.object_id, r.revision`, projectID, notes)
	if err != nil {
		return err
	}
	defer rows.Close()
	var cur *Object
	flush := func() error {
		if cur == nil {
			return nil
		}
		if n := len(cur.Revisions); n == 0 || cur.Revisions[n-1].Revision != cur.CurrentRevision {
			return fmt.Errorf("object %s: revisions do not reach current revision %d", cur.ID, cur.CurrentRevision)
		}
		path := objectPath(cur.ID)
		if err := w.writeJSON(path, cur); err != nil {
			return err
		}
		m.Objects = append(m.Objects, Entry{ID: cur.ID, Type: cur.Type, Path: path})
		sum.Objects++
		return nil
	}
	for rows.Next() {
		var id, fields string
		var body []byte
		var undoes sql.NullInt64
		var r Revision
		if err := rows.Scan(&id, &r.Revision, &r.Action, &undoes, &r.Removed, &r.Title, &fields, &body, &r.CreatedAt,
			&r.Author.ID, &r.Author.Name, &r.Author.Kind); err != nil {
			return err
		}
		if cur == nil || cur.ID != id {
			if err := flush(); err != nil {
				return err
			}
			if cur = objects[id]; cur == nil {
				return fmt.Errorf("revision of unknown object %s", id)
			}
			if err := w.mkdir(filepath.Join("objects", id)); err != nil {
				return err
			}
		}
		if undoes.Valid {
			n := int(undoes.Int64)
			r.Undoes = &n
		}
		if err := json.Unmarshal([]byte(fields), &r.Fields); err != nil {
			return fmt.Errorf("object %s revision %d fields: %w", id, r.Revision, err)
		}
		if r.Fields == nil {
			r.Fields = map[string]string{}
		}
		r.Artifacts = cited[revKey{id, r.Revision}]
		if needs040(r) {
			m.Version = Version040
		}
		r.References = refs[revKey{id, r.Revision}]
		if r.References == nil {
			r.References = []Reference{}
		}
		path := bodyPath(id, r.Revision)
		if r.Body, err = w.writeFile(path, bytes.NewReader(body)); err != nil {
			return err
		}
		cur.Revisions = append(cur.Revisions, r)
		sum.Revisions++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	if sum.Objects != len(objects) {
		return fmt.Errorf("%d objects have no revisions", len(objects)-sum.Objects)
	}
	return nil
}

// needs040 reports whether a revision needs Version040: it is historical, the only status
// that replaced_by comes with, or it cites artifacts.
func needs040(r Revision) bool {
	return r.Fields[core.FieldStatus] == core.StatusHistorical || len(r.Artifacts) > 0
}

func loadArtifacts(ctx context.Context, tx *sql.Tx, projectID string) ([]*Artifact, error) {
	rows, err := tx.QueryContext(ctx, `SELECT x.id, x.current_revision, x.created_at, c.id, c.name, c.kind,
			r.revision, r.filename, r.declared_media_type, r.digest, r.size, r.created_at, u.id, u.name, u.kind
		FROM artifacts x JOIN principals c ON c.id = x.created_by
		JOIN artifact_revisions r ON r.artifact_id = x.id JOIN principals u ON u.id = r.author_id
		WHERE x.project_id = ? AND x.trashed_at IS NULL ORDER BY x.id, r.revision`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*Artifact
	for rows.Next() {
		var a Artifact
		var r ArtifactRevision
		if err := rows.Scan(&a.ID, &a.CurrentRevision, &a.CreatedAt, &a.CreatedBy.ID, &a.CreatedBy.Name, &a.CreatedBy.Kind,
			&r.Revision, &r.Filename, &r.DeclaredMediaType, &r.Blob.SHA256, &r.Blob.Size, &r.CreatedAt,
			&r.Author.ID, &r.Author.Name, &r.Author.Kind); err != nil {
			return nil, err
		}
		if !safeID(a.ID) {
			return nil, fmt.Errorf("artifact ID %q has an unexpected form", a.ID)
		}
		if !validDigest(r.Blob.SHA256) {
			return nil, fmt.Errorf("artifact %s revision %d has an invalid digest", a.ID, r.Revision)
		}
		r.Blob.Path = blobPath(r.Blob.SHA256)
		if n := len(list); n == 0 || list[n-1].ID != a.ID {
			list = append(list, &a)
		}
		last := list[len(list)-1]
		last.Revisions = append(last.Revisions, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, a := range list {
		if a.Revisions[len(a.Revisions)-1].Revision != a.CurrentRevision {
			return nil, fmt.Errorf("artifact %s: revisions do not reach current revision %d", a.ID, a.CurrentRevision)
		}
	}
	return list, nil
}

// copyBlob streams a stored blob into the bundle and fails unless its digest and size match.
func (w *writer) copyBlob(ctx context.Context, bs *blobs.Store, want File) error {
	f, err := bs.Open(want.SHA256)
	if err != nil {
		return fmt.Errorf("blob %s unavailable: %w", want.SHA256, err)
	}
	defer f.Close()
	got, err := w.writeFile(want.Path, ctxReader{ctx, f})
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("blob %s does not match its recorded digest and size", want.SHA256)
	}
	return nil
}

// writeFile creates a new owner-only file at the bundle path rel, fills it from r and
// syncs it, returning its digest and size.
func (w *writer) writeFile(rel string, r io.Reader) (File, error) {
	f, err := os.OpenFile(filepath.Join(w.root, filepath.FromSlash(rel)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return File{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return File{}, err
	}
	return File{Path: rel, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

func (w *writer) writeJSON(rel string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	// Never publish a bundle that exceeds the version 1 reader's limits.
	size := int64(len(b)) + 1 // trailing newline
	if size > maxJSONFile || w.metadata+size > maxMetadataBytes {
		return fmt.Errorf("%s exceeds the bundle metadata size limit", rel)
	}
	w.metadata += size
	_, err = w.writeFile(rel, bytes.NewReader(append(b, '\n')))
	return err
}

func (w *writer) mkdir(rel string) error {
	return os.Mkdir(filepath.Join(w.root, rel), 0o700)
}

// SyncTree makes every directory entry under root durable before publication.
func SyncTree(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return SyncDir(path)
	})
}

// SyncDir makes the entries of directory dir durable.
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Generated bundle paths. Loading accepts no other spelling.
const manifestPath = "manifest.json"

func objectPath(id string) string        { return "objects/" + id + "/object.json" }
func bodyPath(id string, rev int) string { return "objects/" + id + "/" + strconv.Itoa(rev) + ".md" }
func artifactPath(id string) string      { return "artifacts/" + id + ".json" }
func blobPath(digest string) string      { return "blobs/sha256/" + digest }

// safeID accepts the UUID shape Cellar generates, which is also a safe path component.
func safeID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range []byte(id) {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
				return false
			}
		}
	}
	return true
}

func validDigest(d string) bool {
	if len(d) != 64 {
		return false
	}
	for _, c := range []byte(d) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// ctxReader stops reading once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
