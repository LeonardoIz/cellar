// Package artifactops is an internal module that turns large results into private
// artifacts and returns references to them instead of the content. artifacts.list and
// artifacts.get read artifact metadata, never bytes. artifacts.write stores text given inline,
// artifacts.upload issues a link that takes a file of any size without passing it through
// the model, and artifacts.page sets who can open an artifact at its lasting address. artifacts.export
// streams a deterministic JSON export of pinned object revisions into core.Artifacts;
// artifacts.grant issues a short-lived link to one exact artifact revision. Both act
// through core with the caller's principal, so current access applies on every call.
package artifactops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
	"github.com/LeonardoIz/cellar/internal/registry"
)

const (
	// MaxSelection bounds the object revisions in one export.
	MaxSelection = 100
	// Format names the export layout; change it whenever the bytes for the same selection would change.
	Format    = "cellar.objects-export.v1"
	Filename  = "objects-export.json"
	MediaType = "application/json"

	// DefaultListLimit and MaxListLimit bound one artifacts.list page.
	DefaultListLimit = 20
	MaxListLimit     = 50
)

type listIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	Offset  int    `json:"offset,omitempty" jsonschema:"skip this many artifacts; pass next_offset to continue"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 50, default 20"`
}

type listOut struct {
	Artifacts []core.Artifact `json:"artifacts"`
	// NextOffset is set when more artifacts remain.
	NextOffset int `json:"next_offset,omitempty"`
}

type getIn struct {
	Project    string `json:"project" jsonschema:"project slug or ID"`
	ArtifactID string `json:"artifact_id" jsonschema:"artifact ID"`
	Revision   int    `json:"revision,omitempty" jsonschema:"exact revision; 0 or absent reads the current one"`
}

// Pick is one pinned object revision in an export selection.
type Pick struct {
	ObjectID string `json:"object_id" jsonschema:"object ID in this project"`
	Revision int    `json:"revision" jsonschema:"exact revision number, 1 or higher"`
}

type exportIn struct {
	Project        string `json:"project" jsonschema:"project slug or ID"`
	Objects        []Pick `json:"objects" jsonschema:"1 to 100 distinct object revisions, exported in this order; private notes are rejected"`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"required; retrying with the same key and selection returns the original artifact instead of writing twice"`
}

// Ref is the durable reference export returns: no current revision and no link.
type Ref struct {
	ProjectID  string `json:"project_id"`
	ArtifactID string `json:"artifact_id"`
	Revision   int    `json:"revision"`
	Filename   string `json:"filename"`
	MediaType  string `json:"media_type"`
	Size       int64  `json:"size"`
	Digest     string `json:"digest"`
	Objects    int    `json:"objects"`
}

type grantIn struct {
	Project    string        `json:"project" jsonschema:"project slug or ID"`
	ArtifactID string        `json:"artifact_id" jsonschema:"artifact ID"`
	Revision   int           `json:"revision" jsonschema:"exact artifact revision, 1 or higher"`
	Mode       delivery.Mode `json:"mode" jsonschema:"download or preview (escaped text page for UTF-8 up to 1 MiB)"`
}

type deleteIn struct {
	Project    string `json:"project" jsonschema:"project slug or ID"`
	ArtifactID string `json:"artifact_id" jsonschema:"artifact ID"`
}

type deletedOut struct {
	DeletedID string `json:"deleted_id"`
}

// Operations returns the module's operations. grants may be nil when the artifact
// listener is disabled; artifacts.grant then fails, pages have no address and the rest works.
func Operations(arts *core.Artifacts, svc *core.Service, grants *delivery.Delivery, uploads *Uploads) []registry.Operation {
	return []registry.Operation{
		registry.New(registry.Operation{ID: "artifacts.list", Version: "1.0.0", Effects: registry.EffectRead,
			Description: "List a project's artifacts at their current revision, most recently changed first: ID, revision, filename, declared type, size, digest, author. Metadata only.",
			Permissions: []string{registry.PermArtifactsRead}, Timeout: 10 * time.Second, MaxOutputBytes: 64 << 10},
			func(ctx context.Context, p core.Principal, in listIn) (listOut, error) {
				return list(ctx, arts, p, in)
			}),
		registry.New(registry.Operation{ID: "artifacts.get", Version: "1.0.0", Effects: registry.EffectRead,
			Description: "Get the metadata of one artifact revision, the current one by default: filename, declared type, size, digest, author, time and current_revision. No content.",
			Permissions: []string{registry.PermArtifactsRead}, Timeout: 10 * time.Second, MaxOutputBytes: 4 << 10},
			func(ctx context.Context, p core.Principal, in getIn) (core.Artifact, error) {
				switch {
				case in.ArtifactID == "":
					return core.Artifact{}, fmt.Errorf("%w: artifact_id is required", core.ErrInvalid)
				case in.Revision < 0:
					return core.Artifact{}, fmt.Errorf("%w: revision must not be negative", core.ErrInvalid)
				}
				return arts.Get(ctx, p, in.Project, in.ArtifactID, in.Revision)
			}),
		registry.New(registry.Operation{ID: "artifacts.export", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Export pinned object revisions as one JSON artifact and return only its reference (artifact_id, revision, size, digest). Use for results too large to read inline.",
			Permissions: []string{registry.PermObjectsRead, registry.PermArtifactsWrite}, Timeout: registry.MaxTimeout, MaxOutputBytes: 4 << 10},
			func(ctx context.Context, p core.Principal, in exportIn) (Ref, error) {
				return export(ctx, arts, svc, p, in)
			}),
		registry.New(registry.Operation{ID: "artifacts.grant", Version: "1.0.0", Effects: registry.EffectRead,
			Description: "Get a 5-minute download or preview URL for one exact artifact revision. The URL is a bearer secret: do not store, log or share it; request a new one when needed.",
			Permissions: []string{registry.PermArtifactsRead}, Timeout: 10 * time.Second, MaxOutputBytes: 4 << 10},
			func(ctx context.Context, p core.Principal, in grantIn) (delivery.Grant, error) {
				if grants == nil {
					return delivery.Grant{}, fmt.Errorf("%w: artifact delivery is not enabled on this server", core.ErrNotFound)
				}
				if in.Revision < 1 {
					return delivery.Grant{}, fmt.Errorf("%w: revision must be 1 or higher", core.ErrInvalid)
				}
				return grants.Issue(ctx, p, in.Project, in.ArtifactID, in.Revision, in.Mode)
			}),
		registry.New(registry.Operation{ID: "artifacts.write", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Publish or save short text such as HTML, Markdown or SVG as an artifact or its new revision, with content inline. Returns its page URL. For files on disk use artifacts.upload.",
			Permissions: []string{registry.PermArtifactsWrite}, Timeout: 10 * time.Second, MaxOutputBytes: 8 << 10},
			func(ctx context.Context, p core.Principal, in writeIn) (Stored, error) {
				t, err := uploads.ticket(ctx, p, in.target)
				if err != nil {
					return Stored{}, err
				}
				t.key = in.IdempotencyKey
				return t.Store(ctx, strings.NewReader(in.Content))
			}),
		registry.New(registry.Operation{ID: "artifacts.upload", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Publish or save a file as an artifact or its new revision: returns a 10-minute URL to PUT it to with curl, whose answer has the page URL. The URL is a bearer secret.",
			Permissions: []string{registry.PermArtifactsWrite}, Timeout: 10 * time.Second, MaxOutputBytes: 4 << 10},
			func(ctx context.Context, p core.Principal, in target) (Upload, error) {
				return uploads.issue(ctx, p, in)
			}),
		registry.New(registry.Operation{ID: "artifacts.page", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Get or change an artifact's page: its lasting URL, title, description and visibility (private or unlisted). Omitted fields stay.",
			Permissions: []string{registry.PermArtifactsWrite}, Timeout: 10 * time.Second, MaxOutputBytes: 8 << 10},
			func(ctx context.Context, p core.Principal, in pageIn) (Page, error) {
				return uploads.setPage(ctx, p, in.Project, in.ArtifactID, in.pageChange)
			}),
		registry.New(registry.Operation{ID: "artifacts.delete", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Move an artifact to the trash with every revision and its page. trash.restore brings it back for 30 days. Only when the user asked for it. Needs full access.",
			Permissions: []string{registry.PermArtifactsWrite}, Timeout: 10 * time.Second, MaxOutputBytes: 4 << 10},
			func(ctx context.Context, p core.Principal, in deleteIn) (deletedOut, error) {
				return deletedOut{in.ArtifactID}, arts.Delete(ctx, p, in.Project, in.ArtifactID)
			}),
	}
}

func list(ctx context.Context, arts *core.Artifacts, p core.Principal, in listIn) (listOut, error) {
	if in.Limit == 0 {
		in.Limit = DefaultListLimit
	}
	if in.Limit < 1 || in.Limit > MaxListLimit || in.Offset < 0 {
		return listOut{}, fmt.Errorf("%w: limit must be 1 to %d and offset must not be negative", core.ErrInvalid, MaxListLimit)
	}
	all, err := arts.List(ctx, p, in.Project)
	if err != nil {
		return listOut{}, err
	}
	start := min(in.Offset, len(all))
	end := start + min(in.Limit, len(all)-start)
	out := listOut{Artifacts: all[start:end]}
	if end < len(all) {
		out.NextOffset = end
	}
	return out, nil
}

// exported is one object revision in the export. It holds only fields fixed when the
// revision was written, so the same selection always yields the same bytes.
type exported struct {
	ObjectID   string            `json:"object_id"`
	Type       string            `json:"type"`
	Revision   int               `json:"revision"`
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Fields     map[string]string `json:"fields"`
	References []exportedRef     `json:"references"`
	Author     core.Author       `json:"author"`
	CreatedAt  time.Time         `json:"created_at"`
}

type exportedRef struct {
	ObjectID string `json:"object_id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Section  string `json:"section,omitempty"`
	Revision int    `json:"revision"`
	core.ForeignProject
}

func export(ctx context.Context, arts *core.Artifacts, svc *core.Service, p core.Principal, in exportIn) (Ref, error) {
	if in.IdempotencyKey == "" {
		return Ref{}, fmt.Errorf("%w: idempotency_key is required", core.ErrInvalid)
	}
	if len(in.Objects) == 0 || len(in.Objects) > MaxSelection {
		return Ref{}, fmt.Errorf("%w: objects must list 1 to %d object revisions", core.ErrInvalid, MaxSelection)
	}
	seen := map[Pick]bool{}
	for i, pk := range in.Objects {
		if pk.ObjectID == "" || pk.Revision < 1 {
			return Ref{}, fmt.Errorf("%w: objects[%d] needs an object_id and a revision of 1 or higher", core.ErrInvalid, i)
		}
		if seen[pk] {
			return Ref{}, fmt.Errorf("%w: objects[%d] repeats an earlier entry", core.ErrInvalid, i)
		}
		seen[pk] = true
	}
	// Pin the project by ID so every read and the write target the same one.
	proj, err := svc.GetProject(ctx, p, in.Project)
	if err != nil {
		return Ref{}, err
	}

	// Stream object by object: memory holds one revision, never the whole export.
	pr, pw := io.Pipe()
	var genErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		genErr = generate(ctx, svc, p, proj.ID, in.Objects, pw)
		pw.CloseWithError(genErr)
	}()
	x, err := arts.Create(ctx, p, proj.ID, in.IdempotencyKey, core.ArtifactInput{Filename: Filename, MediaType: MediaType}, pr)
	pr.CloseWithError(io.ErrClosedPipe) // unblock the generator if Create stopped reading early
	<-done
	if err != nil {
		if genErr != nil && !errors.Is(genErr, io.ErrClosedPipe) {
			return Ref{}, genErr // the selection itself was rejected
		}
		return Ref{}, err
	}
	return Ref{ProjectID: x.ProjectID, ArtifactID: x.ID, Revision: x.Revision, Filename: x.Filename,
		MediaType: x.DeclaredMediaType, Size: x.Size, Digest: x.Digest, Objects: len(in.Objects)}, nil
}

// generate writes the export to w. Each read goes through core as p, so access is
// checked per object; private notes are refused even for the owner.
func generate(ctx context.Context, svc *core.Service, p core.Principal, projectID string, picks []Pick, w io.Writer) error {
	head, err := json.Marshal(struct {
		Format    string `json:"format"`
		ProjectID string `json:"project_id"`
	}{Format, projectID})
	if err != nil {
		return err
	}
	if _, err := w.Write(append(head[:len(head)-1], `,"objects":[`...)); err != nil {
		return err
	}
	for i, pk := range picks {
		o, err := svc.GetObject(ctx, p, projectID, pk.ObjectID, pk.Revision)
		if errors.Is(err, core.ErrNotFound) {
			return fmt.Errorf("%w: objects[%d]: object revision not found in this project", core.ErrNotFound, i)
		}
		if err != nil {
			return err
		}
		switch {
		case o.Type == core.TypeNote:
			return fmt.Errorf("%w: objects[%d] is a private note; notes are never exported", core.ErrInvalid, i)
		case o.Removed:
			return fmt.Errorf("%w: objects[%d]: revision %d is a removal", core.ErrInvalid, i, o.Revision)
		}
		e := exported{ObjectID: o.ID, Type: o.Type, Revision: o.Revision, Title: o.Title, Body: o.Body,
			Fields: o.Fields, References: []exportedRef{}, Author: o.Author, CreatedAt: o.CreatedAt.UTC()}
		if e.Fields == nil {
			e.Fields = map[string]string{}
		}
		for _, r := range o.References {
			if r.Type == core.TypeNote { // shared objects cannot cite notes; never let one through
				continue
			}
			e.References = append(e.References, exportedRef{ObjectID: r.ObjectID, Type: r.Type, Title: r.Title,
				Section: r.Section, Revision: r.CitedRevision, ForeignProject: r.ForeignProject})
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if i > 0 {
			b = append([]byte{','}, b...)
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	_, err = w.Write([]byte("]}\n"))
	return err
}
