// Package documents is an internal module that lets clients write shared documents
// (Markdown and canvas) and revise memory records through the operation registry.
// Every call goes through core with the caller's principal, so project access, note
// privacy, expected_revision, idempotency and live events apply as everywhere else.
// Canvases are only created as documents here, so clients never write private notes.
package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/registry"
)

const (
	DefaultElements = 100
	MaxElements     = 200
	// pageBytes bounds the encoded elements of one canvases.read page, below its response limit.
	pageBytes  = 192 << 10
	readLimit  = 256 << 10
	writeLimit = 16 << 10
	opTimeout  = 10 * time.Second
)

type listIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	After   string `json:"after,omitempty" jsonschema:"canvas ID to continue after; pass next_after from the previous page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 200, default 50"`
}

type listOut struct {
	Canvases []core.Change `json:"canvases"`
	// NextAfter is set when more canvases remain.
	NextAfter string `json:"next_after,omitempty"`
}

type region struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width" jsonschema:"positive"`
	Height float64 `json:"height" jsonschema:"positive"`
}

type readIn struct {
	Project  string   `json:"project" jsonschema:"project slug or ID"`
	ObjectID string   `json:"object_id" jsonschema:"canvas ID"`
	Revision int      `json:"revision,omitempty" jsonschema:"revision number; 0 or absent means current. Pass the returned revision when paging"`
	IDs      []string `json:"ids,omitempty" jsonschema:"return only these element IDs; at most 200"`
	Region   *region  `json:"region,omitempty" jsonschema:"return only elements whose box intersects this rectangle; an arrow matches when either end does"`
	Offset   int      `json:"offset,omitempty" jsonschema:"skip this many matching elements; pass next_offset to continue"`
	Limit    int      `json:"limit,omitempty" jsonschema:"1 to 200 elements, default 100; a page also stops at about 192 KiB"`
}

type readOut struct {
	ObjectID        string               `json:"object_id"`
	Type            string               `json:"type"`
	Title           string               `json:"title"`
	Revision        int                  `json:"revision"`
	CurrentRevision int                  `json:"current_revision"`
	Removed         bool                 `json:"removed"`
	Author          core.Author          `json:"author"`
	CreatedAt       time.Time            `json:"created_at"`
	References      []core.Reference     `json:"references"`
	Historical      bool                 `json:"historical,omitempty"`
	ReplacedBy      string               `json:"replaced_by,omitempty"`
	TotalElements   int                  `json:"total_elements"`
	Matched         int                  `json:"matched"`
	Elements        []core.CanvasElement `json:"elements"`
	// NextOffset is set when more matching elements remain.
	NextOffset int `json:"next_offset,omitempty"`
}

type createCanvasIn struct {
	Project        string               `json:"project" jsonschema:"project slug or ID"`
	Title          string               `json:"title" jsonschema:"1 to 200 characters"`
	Elements       []core.CanvasElement `json:"elements,omitempty" jsonschema:"initial elements; see canvases.apply for the element model"`
	IdempotencyKey string               `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

type applyIn struct {
	Project          string               `json:"project" jsonschema:"project slug or ID"`
	ObjectID         string               `json:"object_id" jsonschema:"canvas ID"`
	ExpectedRevision int                  `json:"expected_revision" jsonschema:"the current revision you read; a stale value fails with conflict and the current_revision"`
	Title            string               `json:"title,omitempty" jsonschema:"new title; empty keeps it"`
	Upsert           []core.CanvasElement `json:"upsert,omitempty" jsonschema:"elements to replace by id or append. kind is text, sticky, shape (shape: rectangle, ellipse or diamond), group, image (artifact_id), card (object_id, section) or arrow (from, to; optional from_side and to_side: top, right, bottom or left; from_end and to_end: none or arrow); all but arrow need x, y, width and height; parent names a group; revision 0 pins the current one"`
	Delete           []string             `json:"delete,omitempty" jsonschema:"element IDs to remove"`
	Front            []string             `json:"front,omitempty" jsonschema:"element IDs to draw above the rest, in this order"`
	IdempotencyKey   string               `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

type createDocIn struct {
	Project        string                  `json:"project" jsonschema:"project slug or ID"`
	Title          string                  `json:"title" jsonschema:"1 to 200 characters"`
	Body           string                  `json:"body,omitempty" jsonschema:"Markdown, at most 256 KiB"`
	References     []core.RefInput         `json:"references,omitempty" jsonschema:"evidence, of this project or another: object_id, revision (0 or absent pins the current one) and optional section heading; at most 50"`
	Artifacts      []core.ArtifactRefInput `json:"artifacts,omitempty" jsonschema:"files of this project to cite: artifact_id and revision (0 or absent pins the current one); at most 50"`
	IdempotencyKey string                  `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

// updateIn replaces only the attributes it sets; the rest are kept from expected_revision.
type updateIn struct {
	Project          string                   `json:"project" jsonschema:"project slug or ID"`
	ObjectID         string                   `json:"object_id" jsonschema:"object ID"`
	ExpectedRevision int                      `json:"expected_revision" jsonschema:"the current revision you read; a stale value fails with conflict and the current_revision"`
	Title            *string                  `json:"title,omitempty" jsonschema:"new title (a handoff's objective); absent keeps it"`
	Body             *string                  `json:"body,omitempty" jsonschema:"new Markdown body; absent keeps it"`
	References       *[]core.RefInput         `json:"references,omitempty" jsonschema:"replaces every reference; absent keeps them pinned as they are"`
	Artifacts        *[]core.ArtifactRefInput `json:"artifacts,omitempty" jsonschema:"replaces every cited artifact of this project (artifact_id, revision); absent keeps them"`
	NextAction       *string                  `json:"next_action,omitempty" jsonschema:"handoffs only: new next action; absent keeps it"`
	Progress         *string                  `json:"progress,omitempty" jsonschema:"handoffs only: new progress; absent keeps it, empty clears it"`
	Closed           *bool                    `json:"closed,omitempty" jsonschema:"handoffs only: true once its work is done, so context leaves it out; false opens it again; absent keeps it"`
	Historical       *bool                    `json:"historical,omitempty" jsonschema:"documents, findings and decisions: true once superseded, so context leaves it out; false makes it current again; absent keeps it"`
	ReplacedBy       *string                  `json:"replaced_by,omitempty" jsonschema:"only with historical: ID of the entry that replaces this one, cited if it is not already; empty clears it; absent keeps it"`
	IdempotencyKey   string                   `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

// writeOut is the compact result of every write: enough to chain the next edit.
type writeOut struct {
	ObjectID string `json:"object_id"`
	Type     string `json:"type"`
	Format   string `json:"format"`
	Title    string `json:"title"`
	Revision int    `json:"revision"`
	// Elements counts a canvas's elements.
	Elements *int `json:"elements,omitempty"`
}

func compact(o core.Object, err error) (writeOut, error) {
	return writeOut{ObjectID: o.ID, Type: o.Type, Format: o.Format, Title: o.Title, Revision: o.Revision}, err
}

func compactCanvas(o core.CanvasObject, err error) (writeOut, error) {
	out, err := compact(o.Object, err)
	if err == nil {
		out.Elements = new(len(o.Canvas.Elements))
	}
	return out, err
}

// Operations returns the module's operations for registry.Register.
func Operations(svc *core.Service) []registry.Operation {
	op := func(id, desc string, write bool, limit int) registry.Operation {
		o := registry.Operation{ID: id, Version: "1.0.0", Description: desc, Effects: registry.EffectRead,
			Permissions: []string{registry.PermObjectsRead}, Timeout: opTimeout, MaxOutputBytes: limit}
		if write {
			o.Effects, o.Permissions = registry.EffectWrite, []string{registry.PermObjectsWrite}
		}
		return o
	}
	return []registry.Operation{
		registry.New(op("canvases.list", "List a project's current canvases with ID, revision, title and author, in pages. Read one with canvases.read.", false, registry.MaxOutputBytes),
			func(ctx context.Context, p core.Principal, in listIn) (listOut, error) {
				list, next, err := ListPage(ctx, svc, p, in.Project, core.ListOptions{Format: core.FormatCanvas, After: in.After, Limit: in.Limit})
				return listOut{list, next}, err
			}),
		registry.New(op("canvases.read", "Read a canvas revision's elements in pages, optionally only given IDs or a region. Pass the returned revision and next_offset to continue.", false, readLimit),
			func(ctx context.Context, p core.Principal, in readIn) (readOut, error) {
				return read(ctx, svc, p, in)
			}),
		registry.New(op("canvases.create", "Create a shared canvas document, optionally with elements. Returns {object_id, revision, elements}.", true, writeLimit),
			func(ctx context.Context, p core.Principal, in createCanvasIn) (writeOut, error) {
				return compactCanvas(svc.CreateCanvas(ctx, p, in.Project, in.IdempotencyKey, core.TypeDocument, in.Title,
					core.Canvas{Version: core.CanvasVersion, Elements: in.Elements}))
			}),
		registry.New(op("canvases.apply", "Edit a canvas atomically at expected_revision: upsert elements by ID, delete IDs, bring IDs to the front, rename. Returns the new revision.", true, writeLimit),
			func(ctx context.Context, p core.Principal, in applyIn) (writeOut, error) {
				return compactCanvas(svc.ApplyCanvas(ctx, p, in.Project, in.ObjectID, in.IdempotencyKey, in.ExpectedRevision,
					core.CanvasChange{Title: in.Title, Upsert: in.Upsert, Delete: in.Delete, Front: in.Front}))
			}),
		registry.New(op("documents.create", "Create a shared Markdown document citing pinned references. Returns {object_id, revision}.", true, writeLimit),
			func(ctx context.Context, p core.Principal, in createDocIn) (writeOut, error) {
				return compact(svc.CreateObject(ctx, p, in.Project, in.IdempotencyKey,
					core.Draft{Type: core.TypeDocument, Title: in.Title, Body: in.Body, References: in.References, Artifacts: in.Artifacts}))
			}),
		registry.New(op("documents.update", "Revise a shared Markdown document at expected_revision; attributes left out are kept. historical marks it superseded, canvases too. Canvas content changes through canvases.apply.", true, writeLimit),
			func(ctx context.Context, p core.Principal, in updateIn) (writeOut, error) {
				return compact(update(ctx, svc, p, in, core.TypeDocument))
			}),
		registry.New(op("memory.update", "Revise a finding, decision or handoff at expected_revision; attributes left out are kept. closed finishes a handoff; historical marks a superseded finding or decision. Returns the revision.", true, writeLimit),
			func(ctx context.Context, p core.Principal, in updateIn) (writeOut, error) {
				return compact(update(ctx, svc, p, in, core.TypeFinding, core.TypeDecision, core.TypeHandoff))
			}),
	}
}

const (
	defaultPage = 50
	maxPage     = 200
)

// ListPage returns one page of a project's objects and the ID to continue after, if any.
func ListPage(ctx context.Context, svc *core.Service, p core.Principal, project string, opt core.ListOptions) ([]core.Change, string, error) {
	if opt.Limit == 0 {
		opt.Limit = defaultPage
	}
	if opt.Limit < 1 || opt.Limit > maxPage {
		return nil, "", fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, maxPage)
	}
	n := opt.Limit
	opt.Limit++ // one extra row tells whether another page exists
	list, err := svc.ListObjectsPage(ctx, p, project, opt)
	if len(list) <= n {
		return list, "", err
	}
	return list[:n], list[n-1].ObjectID, err
}

// Citations returns one page of the entries that cite an object and the ID to continue after, if any.
func Citations(ctx context.Context, svc *core.Service, p core.Principal, project, objectID, after string, limit int) ([]core.Citation, string, error) {
	if limit == 0 {
		limit = defaultPage
	}
	if limit < 1 || limit > maxPage {
		return nil, "", fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, maxPage)
	}
	list, err := svc.Citations(ctx, p, project, objectID, after, limit+1)
	if len(list) <= limit {
		return list, "", err
	}
	return list[:limit], list[limit-1].ObjectID, err
}

// ArtifactCitations is Citations for an artifact.
func ArtifactCitations(ctx context.Context, svc *core.Service, p core.Principal, project, artifactID, after string, limit int) ([]core.Citation, string, error) {
	if limit == 0 {
		limit = defaultPage
	}
	if limit < 1 || limit > maxPage {
		return nil, "", fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, maxPage)
	}
	list, err := svc.ArtifactCitations(ctx, p, project, artifactID, after, limit+1)
	if len(list) <= limit {
		return list, "", err
	}
	return list[:limit], list[limit-1].ObjectID, err
}

// OutdatedCitations is Citations for a project's outdated citations; the cursor names a reference.
func OutdatedCitations(ctx context.Context, svc *core.Service, p core.Principal, project, after string, limit int) ([]core.OutdatedCitation, string, error) {
	if limit == 0 {
		limit = defaultPage
	}
	if limit < 1 || limit > maxPage {
		return nil, "", fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, maxPage)
	}
	list, err := svc.OutdatedCitations(ctx, p, project, after, limit+1)
	if len(list) <= limit {
		return list, "", err
	}
	return list[:limit], list[limit-1].Cursor(), err
}

// update revises an object of one of types, starting from revision expected so a retry
// builds the same draft and its idempotency key matches.
func update(ctx context.Context, svc *core.Service, p core.Principal, in updateIn, types ...string) (core.Object, error) {
	if in.ExpectedRevision < 1 {
		return core.Object{}, fmt.Errorf("%w: expected_revision is required", core.ErrInvalid)
	}
	cur, err := svc.GetObject(ctx, p, in.Project, in.ObjectID, in.ExpectedRevision)
	if errors.Is(err, core.ErrNotFound) {
		// A future revision is a conflict only if the caller can see the object.
		current, currentErr := svc.GetObject(ctx, p, in.Project, in.ObjectID, 0)
		if currentErr == nil && current.Revision < in.ExpectedRevision {
			return core.Object{}, core.RevisionConflict(in.ExpectedRevision, current.Revision, current.Author.Name)
		}
	}
	if err != nil {
		return core.Object{}, err
	}
	if cur.Type == core.TypeSkill {
		return core.Object{}, fmt.Errorf("%w: a skill is revised with skills.update", core.ErrInvalid)
	}
	mark := in.Historical != nil || in.ReplacedBy != nil
	// A canvas is only marked here.
	markOnly := mark && in.Title == nil && in.Body == nil && in.References == nil && in.Artifacts == nil
	if !slices.Contains(types, cur.Type) || cur.Format != core.FormatMarkdown && !markOnly {
		return core.Object{}, fmt.Errorf("%w: this operation revises a Markdown %v, not a %s %s", core.ErrInvalid, types, cur.Format, cur.Type)
	}
	if cur.Type != core.TypeHandoff && (in.NextAction != nil || in.Progress != nil || in.Closed != nil) {
		return core.Object{}, fmt.Errorf("%w: next_action, progress and closed apply only to handoffs", core.ErrInvalid)
	}
	if cur.Type == core.TypeHandoff && mark {
		return core.Object{}, fmt.Errorf("%w: historical and replaced_by do not apply to handoffs; set closed", core.ErrInvalid)
	}
	d := core.Draft{Type: cur.Type, Title: cur.Title, Body: cur.Body, Fields: cur.Fields, References: []core.RefInput{}}
	for _, r := range cur.References {
		d.References = append(d.References, core.RefInput{ObjectID: r.ObjectID, Revision: r.CitedRevision, Section: r.Section})
	}
	for _, a := range cur.Artifacts {
		d.Artifacts = append(d.Artifacts, core.ArtifactRefInput{ArtifactID: a.ArtifactID, Revision: a.CitedRevision})
	}
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&d.Title, in.Title)
	set(&d.Body, in.Body)
	if in.References != nil {
		d.References = *in.References
	}
	if in.Artifacts != nil {
		d.Artifacts = *in.Artifacts
	}
	if mark {
		if err := setMark(&d, in.Historical, in.ReplacedBy, cur.Format); err != nil {
			return core.Object{}, err
		}
	}
	if cur.Type == core.TypeHandoff {
		next, progress := d.Fields["next_action"], d.Fields["progress"]
		closed := d.Fields[core.FieldStatus] == core.StatusDone
		if in.Closed != nil {
			closed = *in.Closed
		}
		set(&next, in.NextAction)
		set(&progress, in.Progress)
		d.Fields = map[string]string{"next_action": next}
		if progress != "" {
			d.Fields["progress"] = progress
		}
		if closed {
			d.Fields[core.FieldStatus] = core.StatusDone
		}
	}
	return svc.UpdateObject(ctx, p, in.Project, in.ObjectID, in.IdempotencyKey, in.ExpectedRevision, d)
}

// setMark applies historical and replaced_by, where nil keeps what d has.
func setMark(d *core.Draft, historical *bool, replacedBy *string, format string) error {
	fields := map[string]string{}
	maps.Copy(fields, d.Fields)
	d.Fields = fields
	if historical != nil {
		if *historical {
			fields[core.FieldStatus] = core.StatusHistorical
		} else {
			delete(fields, core.FieldStatus)
			delete(fields, core.FieldReplacedBy)
		}
	}
	switch {
	case replacedBy == nil:
	case *replacedBy == "":
		delete(fields, core.FieldReplacedBy)
	case fields[core.FieldStatus] != core.StatusHistorical:
		return fmt.Errorf("%w: replaced_by needs historical", core.ErrInvalid)
	default:
		fields[core.FieldReplacedBy] = *replacedBy
		// Asked for by name, so it is cited even if these references leave it out.
		if format == core.FormatMarkdown && !slices.ContainsFunc(d.References, func(r core.RefInput) bool { return r.ObjectID == *replacedBy }) {
			d.References = append(slices.Clip(d.References), core.RefInput{ObjectID: *replacedBy})
		}
	}
	return nil
}

func read(ctx context.Context, svc *core.Service, p core.Principal, in readIn) (readOut, error) {
	if in.Limit == 0 {
		in.Limit = DefaultElements
	}
	switch {
	case in.ObjectID == "":
		return readOut{}, fmt.Errorf("%w: object_id is required", core.ErrInvalid)
	case in.Limit < 1 || in.Limit > MaxElements:
		return readOut{}, fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, MaxElements)
	case in.Offset < 0:
		return readOut{}, fmt.Errorf("%w: offset must not be negative", core.ErrInvalid)
	case len(in.IDs) > MaxElements:
		return readOut{}, fmt.Errorf("%w: at most %d ids", core.ErrInvalid, MaxElements)
	case in.Region != nil && (in.Region.Width <= 0 || in.Region.Height <= 0):
		return readOut{}, fmt.Errorf("%w: region width and height must be positive", core.ErrInvalid)
	}
	c, err := svc.GetCanvas(ctx, p, in.Project, in.ObjectID, in.Revision)
	if err != nil {
		return readOut{}, err
	}
	matched := filter(c.Canvas.Elements, in.IDs, in.Region)
	out := readOut{ObjectID: c.ID, Type: c.Type, Title: c.Title, Revision: c.Revision, CurrentRevision: c.CurrentRevision,
		Removed: c.Removed, Author: c.Author, CreatedAt: c.CreatedAt, References: c.References,
		Historical: c.Fields[core.FieldStatus] == core.StatusHistorical, ReplacedBy: c.Fields[core.FieldReplacedBy],
		TotalElements: len(c.Canvas.Elements), Matched: len(matched), Elements: []core.CanvasElement{}}
	size := 0
	for i := in.Offset; i < len(matched); i++ {
		b, err := json.Marshal(matched[i])
		if err != nil {
			return readOut{}, err
		}
		if len(out.Elements) == in.Limit || len(out.Elements) > 0 && size+len(b) > pageBytes {
			out.NextOffset = i
			break
		}
		size += len(b) + 1
		out.Elements = append(out.Elements, matched[i])
	}
	return out, nil
}

// filter keeps elements named in ids (when given) that intersect r (when given).
func filter(all []core.CanvasElement, ids []string, r *region) []core.CanvasElement {
	byID := make(map[string]core.CanvasElement, len(all))
	for _, e := range all {
		byID[e.ID] = e
	}
	inside := func(e core.CanvasElement) bool {
		return e.X < r.X+r.Width && r.X < e.X+e.Width && e.Y < r.Y+r.Height && r.Y < e.Y+e.Height
	}
	out := []core.CanvasElement{}
	for _, e := range all {
		if len(ids) > 0 && !slices.Contains(ids, e.ID) {
			continue
		}
		if r != nil {
			if e.Kind == core.KindArrow {
				if !inside(byID[e.From]) && !inside(byID[e.To]) {
					continue
				}
			} else if !inside(e) {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}
