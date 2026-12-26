package bundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
)

// ErrInvalid wraps every reason a bundle is rejected, so callers can tell a bad bundle
// from cancellation or a failing disk.
var ErrInvalid = errors.New("invalid bundle")

// Memory bounds while loading. Metadata is held in memory; bodies and blobs are streamed.
const (
	maxJSONFile      = 64 << 20  // one manifest, object or artifact metadata file
	maxMetadataBytes = 256 << 20 // all metadata files of one bundle together
)

// Bundle is a bundle directory that Load has verified completely. Its metadata
// is in manifest order: objects and artifacts by ID, revisions ascending and references
// in citation order. It holds the directory open; files are only ever opened beneath it,
// at paths generated from validated IDs and digests, without following links.
type Bundle struct {
	Manifest  Manifest
	Objects   []Object
	Artifacts []Artifact
	Summary   Summary

	root   *os.File
	bodies map[revKey]File
	blobs  map[string]File
}

// Load opens dir read-only and verifies it as a bundle: strict canonical JSON,
// generated paths, unique sorted IDs, valid project, object, author and artifact metadata,
// consecutive revisions with consistent create, update and undo semantics, references to
// present unremoved revisions and existing sections or to listed external ones, note privacy, an exact file tree
// without links or special files, and the size and SHA-256 of every body and blob.
// The caller must Close the bundle. Reads through OpenBody, ReadBody and OpenBlob verify
// the bytes again, so an importer never relies on this check alone.
func Load(ctx context.Context, dir string) (*Bundle, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, bad("open %s: %v", dir, err)
	}
	b := &Bundle{root: os.NewFile(uintptr(fd), dir), bodies: map[revKey]File{}, blobs: map[string]File{}}
	l := &loader{ctx: ctx, b: b, authors: map[string]Author{}}
	if err := l.load(); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

// Close releases the bundle directory.
func (b *Bundle) Close() error { return b.root.Close() }

// OpenBody streams the Markdown of one revision. The reader fails instead of returning
// EOF unless the bytes match the recorded size and digest.
func (b *Bundle) OpenBody(ctx context.Context, objectID string, rev int) (io.ReadCloser, error) {
	f, ok := b.bodies[revKey{objectID, rev}]
	if !ok {
		return nil, fmt.Errorf("object %s revision %d is not in the bundle", objectID, rev)
	}
	return b.openVerified(ctx, f)
}

// ReadBody returns the verified Markdown of one revision, at most core.MaxObjectBody bytes.
func (b *Bundle) ReadBody(ctx context.Context, objectID string, rev int) (string, error) {
	r, err := b.OpenBody(ctx, objectID, rev)
	if err != nil {
		return "", err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	return string(data), err
}

// OpenBlob streams the artifact bytes with the given digest, verified like OpenBody.
func (b *Bundle) OpenBlob(ctx context.Context, digest string) (io.ReadCloser, error) {
	f, ok := b.blobs[digest]
	if !ok {
		return nil, fmt.Errorf("blob %s is not in the bundle", digest)
	}
	return b.openVerified(ctx, f)
}

func (b *Bundle) openVerified(ctx context.Context, want File) (io.ReadCloser, error) {
	f, err := b.open(want.Path, 0)
	if err != nil {
		return nil, err
	}
	return &verified{ctx: ctx, f: f, want: want, h: sha256.New()}, nil
}

// open opens rel beneath the bundle root, refusing links, escapes and, unless dir is
// O_DIRECTORY, anything but a regular file. O_NONBLOCK keeps a FIFO from blocking the open.
func (b *Bundle) open(rel string, dir int) (*os.File, error) {
	fd, err := unix.Openat2(int(b.root.Fd()), rel, &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | dir),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, bad("open %s: %v", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel)
	if dir == 0 {
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			f.Close()
			return nil, bad("%s is not a regular file", rel)
		}
	}
	return f, nil
}

// verified passes through at most want.Size bytes and turns EOF into an error unless
// their size and digest match. It reads one byte past the size to detect a longer file.
type verified struct {
	ctx  context.Context
	f    *os.File
	want File
	h    hash.Hash
	n    int64
	err  error
}

func (v *verified) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if err := v.ctx.Err(); err != nil {
		return 0, err
	}
	// Add the probe byte only when the remaining length fits inside p.
	if rem := v.want.Size - v.n; int64(len(p)) > rem {
		p = p[:rem+1]
	}
	n, err := v.f.Read(p)
	v.n += int64(n)
	if v.n > v.want.Size {
		v.err = bad("%s is larger than its recorded %d bytes", v.want.Path, v.want.Size)
		return 0, v.err
	}
	v.h.Write(p[:n])
	if err == io.EOF && (v.n != v.want.Size || hex.EncodeToString(v.h.Sum(nil)) != v.want.SHA256) {
		v.err = bad("%s does not match its recorded size and SHA-256", v.want.Path)
		return n, v.err
	}
	return n, err
}

func (v *verified) Close() error { return v.f.Close() }

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

type loader struct {
	ctx      context.Context
	b        *Bundle
	metadata int64
	authors  map[string]Author
	owner    string
	sections map[Reference]bool
	external map[revKey]string // the type of each external revision
	cited    map[revKey]bool   // the external revisions that something cites
}

func (l *loader) load() error {
	b, m := l.b, &l.b.Manifest
	if err := l.readJSON(manifestPath, m); err != nil {
		return err
	}
	if err := l.manifest(); err != nil {
		return err
	}
	b.Summary.Project = m.Project
	objects := map[string]*Object{}
	b.Objects = make([]Object, len(m.Objects))
	for i, e := range m.Objects {
		if err := l.object(e, &b.Objects[i]); err != nil {
			return err
		}
		objects[e.ID] = &b.Objects[i]
		b.Summary.Revisions += len(b.Objects[i].Revisions)
	}
	b.Summary.Objects = len(b.Objects)
	needed := slices.ContainsFunc(b.Objects, func(o Object) bool { return slices.ContainsFunc(o.Revisions, needs040) })
	if needed != (m.Version == Version040) {
		return bad("version %d does not match what the revisions use", m.Version)
	}
	used := map[string]bool{}
	b.Artifacts = make([]Artifact, len(m.Artifacts))
	for i, e := range m.Artifacts {
		if err := l.artifact(e, &b.Artifacts[i], used); err != nil {
			return err
		}
		b.Summary.ArtifactRevisions += len(b.Artifacts[i].Revisions)
	}
	b.Summary.Artifacts = len(b.Artifacts)
	if len(used) != len(b.blobs) {
		return bad("the manifest lists blobs that no artifact revision uses")
	}
	if err := l.tree(); err != nil {
		return err
	}
	if err := l.contents(objects); err != nil {
		return err
	}
	if len(l.cited) != len(l.external) {
		return bad("the manifest lists external revisions that nothing cites")
	}
	b.Summary.External = len(m.External)
	for _, f := range m.Blobs {
		if err := l.drain(f); err != nil {
			return err
		}
		b.Summary.Blobs++
		b.Summary.BlobBytes += f.Size
	}
	return nil
}

// readJSON decodes a metadata file and requires the exact bytes Export writes for that
// value, which rules out unknown or duplicate keys, other spellings and trailing data.
func (l *loader) readJSON(rel string, v any) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	f, err := l.b.open(rel, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(blobs.ContextReader(l.ctx, f), maxJSONFile+1))
	if err != nil {
		return err
	}
	if l.metadata += int64(len(data)); len(data) > maxJSONFile || l.metadata > maxMetadataBytes {
		return bad("%s exceeds the metadata size limit", rel)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return bad("%s: %v", rel, err)
	}
	canon, err := json.MarshalIndent(v, "", "  ")
	if err != nil || !bytes.Equal(append(canon, '\n'), data) {
		return bad("%s is not canonical JSON", rel)
	}
	return nil
}

func (l *loader) manifest() error {
	m := &l.b.Manifest
	// load checks that Version040 is used exactly when it is needed.
	if want := map[bool]int{true: VersionExternal, false: Version}[len(m.External) > 0]; m.Format != Format ||
		m.Version != want && m.Version != Version040 {
		return bad("unsupported format %q version %d", m.Format, m.Version)
	}
	p := m.Project
	if !safeID(p.ID) || core.ValidateProject(p.Slug, p.Name) != nil || strings.TrimSpace(p.Name) != p.Name {
		return bad("invalid project metadata")
	}
	if err := timestamp(p.CreatedAt); err != nil {
		return err
	}
	if m.Objects == nil || m.Artifacts == nil || m.Blobs == nil {
		return bad("manifest lists are required")
	}
	for i, e := range m.Objects {
		if !safeID(e.ID) || i > 0 && e.ID <= m.Objects[i-1].ID || e.Path != objectPath(e.ID) {
			return bad("manifest object %d: IDs must be unique, sorted and at their generated path", i+1)
		}
		if e.Type == core.TypeNote && !m.IncludeNotes {
			return bad("object %s is a note but the bundle excludes notes", e.ID)
		}
	}
	for i, e := range m.Artifacts {
		if !safeID(e.ID) || i > 0 && e.ID <= m.Artifacts[i-1].ID || e.Path != artifactPath(e.ID) || e.Type != "" {
			return bad("manifest artifact %d: IDs must be unique, sorted and at their generated path", i+1)
		}
	}
	for i, f := range m.Blobs {
		if !blobs.ValidDigest(f.SHA256) || i > 0 && f.Path <= m.Blobs[i-1].Path || f.Path != blobPath(f.SHA256) || f.Size < 0 {
			return bad("manifest blob %d: digests must be unique, sorted and at their generated path", i+1)
		}
		l.b.blobs[f.SHA256] = f
	}
	return l.externals()
}

// externals checks what the bundle says about entries of other projects.
func (l *loader) externals() error {
	m := &l.b.Manifest
	l.external, l.cited = map[revKey]string{}, map[revKey]bool{}
	names := map[string]string{} // project ID → name
	for i, x := range m.External {
		if !safeID(x.ID) || i > 0 && x.ID <= m.External[i-1].ID || !core.ValidType(x.Type) || len(x.Revisions) == 0 {
			return bad("manifest external %d: IDs must be unique and sorted, with a type and revisions", i+1)
		}
		if slices.ContainsFunc(m.Objects, func(e Entry) bool { return e.ID == x.ID }) {
			return bad("external object %s is in the bundle", x.ID)
		}
		if name, ok := names[x.ProjectID]; !safeID(x.ProjectID) || x.ProjectID == m.Project.ID || ok && name != x.Project ||
			core.ValidateName(x.Project) != nil || strings.TrimSpace(x.Project) != x.Project {
			return bad("external object %s: invalid project", x.ID)
		}
		names[x.ProjectID] = x.Project
		if x.Type == core.TypeNote && !m.IncludeNotes {
			return bad("external object %s is a note but the bundle excludes notes", x.ID)
		}
		for j, r := range x.Revisions {
			if r.Revision < 1 || j > 0 && r.Revision <= x.Revisions[j-1].Revision ||
				core.ValidateName(r.Title) != nil || strings.TrimSpace(r.Title) != r.Title {
				return bad("external object %s: revisions must be unique and sorted, with a title", x.ID)
			}
			l.external[revKey{x.ID, r.Revision}] = x.Type
		}
	}
	return nil
}

// author requires a valid principal that is identical wherever its ID appears, and one owner.
func (l *loader) author(a Author) error {
	if !safeID(a.ID) || a.Kind != core.KindOwner && a.Kind != core.KindClient ||
		core.ValidateName(a.Name) != nil || strings.TrimSpace(a.Name) != a.Name {
		return bad("invalid author %q", a.ID)
	}
	if prev, ok := l.authors[a.ID]; ok && prev != a {
		return bad("author %s appears with different names or kinds", a.ID)
	}
	l.authors[a.ID] = a
	if a.Kind == core.KindOwner {
		if l.owner != "" && l.owner != a.ID {
			return bad("more than one owner")
		}
		l.owner = a.ID
	}
	return nil
}

func timestamp(v string) error {
	if _, err := core.ParseTimestamp(v); err != nil {
		return bad("%v", err)
	}
	return nil
}

// object checks one object's metadata. Bodies and reference targets are checked by contents.
func (l *loader) object(e Entry, o *Object) error {
	if err := l.readJSON(e.Path, o); err != nil {
		return err
	}
	if o.ID != e.ID || o.Type != e.Type {
		return bad("%s does not match its manifest entry", e.Path)
	}
	if err := l.author(o.CreatedBy); err != nil {
		return err
	}
	if err := timestamp(o.CreatedAt); err != nil {
		return err
	}
	if len(o.Revisions) == 0 || o.CurrentRevision != len(o.Revisions) ||
		o.Revisions[0].Author != o.CreatedBy || o.Revisions[0].CreatedAt != o.CreatedAt {
		return bad("object %s: revisions must start with its creation and end at the current revision", o.ID)
	}
	for i := range o.Revisions {
		r := &o.Revisions[i]
		fail := func(msg string) error { return bad("object %s revision %d: %s", o.ID, i+1, msg) }
		if r.Revision != i+1 {
			return fail("revisions must be consecutive from 1")
		}
		if err := l.author(r.Author); err != nil {
			return err
		}
		if err := timestamp(r.CreatedAt); err != nil {
			return err
		}
		if o.Type == core.TypeNote && r.Author.Kind != core.KindOwner {
			return fail("only the owner writes notes")
		}
		if r.Fields == nil || r.References == nil || strings.TrimSpace(r.Title) != r.Title {
			return fail("fields and references are required and the title is stored trimmed")
		}
		_, originalCanvas := o.Revisions[0].Fields[core.FieldCanvas]
		if _, canvas := r.Fields[core.FieldCanvas]; canvas != originalCanvas {
			return fail("document format cannot change between revisions")
		}
		if r.Body.Path != bodyPath(o.ID, r.Revision) || !blobs.ValidDigest(r.Body.SHA256) || r.Body.Size < 0 || r.Body.Size > core.MaxObjectBody {
			return fail("invalid body file")
		}
		switch r.Action {
		case "create":
			if i != 0 || r.Undoes != nil || r.Removed {
				return fail("only revision 1 is a creation, which neither undoes nor removes")
			}
		case "update":
			if i == 0 || r.Undoes != nil || o.Revisions[i-1].Removed {
				return fail("an update follows an unremoved revision and undoes nothing")
			}
			// Deleting copies the text it removes.
			if prev := o.Revisions[i-1]; r.Removed && !o.Purged && !sameContent(r, &prev) {
				return fail("a deletion must keep the content of the previous revision")
			}
		case "undo":
			// Undoing revision 1 copies it as a removal; undoing revision n copies revision n-1.
			if i == 0 || r.Undoes == nil || *r.Undoes != i {
				return fail("an undo reverts the previous revision")
			}
			src, removed := &o.Revisions[0], true
			if i > 1 {
				src = &o.Revisions[i-2]
				removed = src.Removed
			}
			if r.Removed != removed || !o.Purged && !sameContent(r, src) {
				return fail(fmt.Sprintf("an undo must restore revision %d", src.Revision))
			}
		default:
			return fail(fmt.Sprintf("unknown action %q", r.Action))
		}
		if o.Purged && (r.Body.Size != 0 || len(r.Fields) != 0 || len(r.References) != 0 || len(r.Artifacts) != 0) {
			return fail("an object deleted for good has no content")
		}
		l.b.bodies[revKey{o.ID, r.Revision}] = r.Body
	}
	if o.Purged && !o.Revisions[len(o.Revisions)-1].Removed {
		return bad("object %s: only a removed object is deleted for good", o.ID)
	}
	return nil
}

func sameContent(a, b *Revision) bool {
	return a.Title == b.Title && maps.Equal(a.Fields, b.Fields) && a.Body.SHA256 == b.Body.SHA256 && a.Body.Size == b.Body.Size &&
		slices.Equal(a.References, b.References) && slices.Equal(a.Artifacts, b.Artifacts)
}

func (l *loader) artifact(e Entry, a *Artifact, used map[string]bool) error {
	if err := l.readJSON(e.Path, a); err != nil {
		return err
	}
	if a.ID != e.ID {
		return bad("%s does not match its manifest entry", e.Path)
	}
	if err := l.author(a.CreatedBy); err != nil {
		return err
	}
	if err := timestamp(a.CreatedAt); err != nil {
		return err
	}
	if len(a.Revisions) == 0 || a.CurrentRevision != len(a.Revisions) ||
		a.Revisions[0].Author != a.CreatedBy || a.Revisions[0].CreatedAt != a.CreatedAt {
		return bad("artifact %s: revisions must start with its creation and end at the current revision", a.ID)
	}
	for i, r := range a.Revisions {
		fail := func(msg string) error { return bad("artifact %s revision %d: %s", a.ID, i+1, msg) }
		if r.Revision != i+1 {
			return fail("revisions must be consecutive from 1")
		}
		if err := l.author(r.Author); err != nil {
			return err
		}
		if err := timestamp(r.CreatedAt); err != nil {
			return err
		}
		in, err := core.NormalizeArtifactInput(core.ArtifactInput{Filename: r.Filename, MediaType: r.DeclaredMediaType})
		if err != nil || in.MediaType != r.DeclaredMediaType {
			return fail("invalid filename or media type")
		}
		if f, ok := l.b.blobs[r.Blob.SHA256]; !ok || f != r.Blob {
			return fail("its blob is not listed in the manifest")
		}
		used[r.Blob.SHA256] = true
	}
	return nil
}

// tree requires exactly the files and directories the manifest implies, so nothing
// unlisted, such as an excluded note, hides in the bundle, and no link or special file.
func (l *loader) tree() error {
	want := map[string]bool{manifestPath: false, "objects": true, "artifacts": true, "blobs": true, "blobs/sha256": true}
	for _, o := range l.b.Objects {
		want[path.Dir(objectPath(o.ID))] = true
		want[objectPath(o.ID)] = false
	}
	for _, f := range l.b.bodies {
		want[f.Path] = false
	}
	for _, a := range l.b.Artifacts {
		want[artifactPath(a.ID)] = false
	}
	for _, f := range l.b.blobs {
		want[f.Path] = false
	}
	seen := 0
	var walk func(dir string) error
	walk = func(dir string) error {
		d, err := l.b.open(dir, unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		defer d.Close()
		for {
			if err := l.ctx.Err(); err != nil {
				return err
			}
			entries, err := d.ReadDir(256)
			for _, e := range entries {
				rel := path.Join(dir, e.Name())
				isDir, ok := want[rel]
				if !ok || isDir != e.IsDir() || !isDir && !e.Type().IsRegular() {
					return bad("unexpected entry %s", rel)
				}
				if seen++; isDir {
					if err := walk(rel); err != nil {
						return err
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := walk("."); err != nil {
		return err
	}
	if seen != len(want) {
		return bad("%d listed files or directories are missing", len(want)-seen)
	}
	return nil
}

// contents verifies every body against its digest and the object rules, and every reference
// against its target: present, not a removal, never a note cited by a shared object, and
// holding the cited section.
func (l *loader) contents(objects map[string]*Object) error {
	l.sections = map[Reference]bool{}
	artifacts, byID := map[string]int{}, map[string][]ArtifactRevision{}
	for _, a := range l.b.Artifacts {
		artifacts[a.ID], byID[a.ID] = len(a.Revisions), a.Revisions
	}
	for _, o := range l.b.Objects {
		for _, r := range o.Revisions {
			body, err := l.b.ReadBody(l.ctx, o.ID, r.Revision)
			if err != nil {
				return err
			}
			if o.Purged {
				continue // no content to check
			}
			refs := make([]core.RefInput, len(r.References))
			for j, f := range r.References {
				refs[j] = core.RefInput{ObjectID: f.ObjectID, Revision: f.Revision, Section: f.Section}
			}
			cited := make([]core.ArtifactRefInput, len(r.Artifacts))
			for j, a := range r.Artifacts {
				cited[j] = core.ArtifactRefInput{ArtifactID: a.ArtifactID, Revision: a.Revision}
				_, err := core.NormalizeArtifactInput(core.ArtifactInput{Filename: a.Filename})
				// One that is not in the bundle was deleted at the source.
				revs, ok := byID[a.ArtifactID]
				if !safeID(a.ArtifactID) || a.Revision < 1 || err != nil ||
					ok && (a.Revision > len(revs) || revs[a.Revision-1].Filename != a.Filename) {
					return bad("object %s revision %d artifact %d: not a revision of an artifact with that filename", o.ID, r.Revision, j+1)
				}
			}
			if err := core.ValidateDraft(core.Draft{Type: o.Type, Title: r.Title, Body: body, Fields: r.Fields, References: refs, Artifacts: cited}); err != nil {
				return bad("object %s revision %d: %v", o.ID, r.Revision, err)
			}
			if r.Fields[core.FieldReplacedBy] == o.ID {
				return bad("object %s revision %d: an entry cannot replace itself", o.ID, r.Revision)
			}
			if raw, ok := r.Fields[core.FieldCanvas]; ok {
				c, _ := core.ParseCanvas(raw) // valid: ValidateDraft parsed it
				for _, e := range c.Elements {
					if e.Kind != core.KindImage {
						continue
					}
					// Artifacts in the trash or deleted for good are not exported: their images stay, unavailable.
					if n, ok := artifacts[e.ArtifactID]; e.Revision < 1 || ok && e.Revision > n {
						return bad("object %s revision %d: canvas image %q names an artifact revision that is not in the bundle", o.ID, r.Revision, e.ID)
					}
				}
			}
			for j, f := range r.References {
				if err := l.reference(objects, o.Type, f, fmt.Sprintf("object %s revision %d reference %d", o.ID, r.Revision, j+1)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (l *loader) reference(objects map[string]*Object, srcType string, f Reference, where string) error {
	if typ, ok := l.external[revKey{f.ObjectID, f.Revision}]; ok {
		if typ == core.TypeNote && srcType != core.TypeNote {
			return bad("%s: only notes may cite notes", where)
		}
		l.cited[revKey{f.ObjectID, f.Revision}] = true
		return nil
	}
	t, ok := objects[f.ObjectID]
	switch {
	case !ok:
		return bad("%s: the target is not in the bundle", where)
	case t.Type == core.TypeNote && srcType != core.TypeNote:
		return bad("%s: only notes may cite notes", where)
	case f.Revision < 1 || f.Revision > len(t.Revisions):
		return bad("%s: revision %d does not exist", where, f.Revision)
	case t.Revisions[f.Revision-1].Removed:
		return bad("%s: revision %d is a removal", where, f.Revision)
	case f.Section == "" || t.Purged:
		return nil
	}
	found, ok := l.sections[f]
	if !ok {
		body, err := l.b.ReadBody(l.ctx, f.ObjectID, f.Revision)
		if err != nil {
			return err
		}
		found = core.HasSection(body, f.Section)
		l.sections[f] = found
	}
	if !found {
		return bad("%s: section %q not found in revision %d", where, f.Section, f.Revision)
	}
	return nil
}

func (l *loader) drain(f File) error {
	r, err := l.b.OpenBlob(l.ctx, f.SHA256)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(io.Discard, r)
	return err
}
