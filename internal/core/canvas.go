package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// A canvas is a document or note whose content is fields.canvas: the canonical JSON of
// a Canvas. Its body is plain text derived from the elements, so search, excerpts,
// context and embeddings never see the JSON, and its references are derived from its
// cards, so they are pinned and checked like any other reference.
const (
	FieldCanvas    = "canvas"
	FormatCanvas   = "canvas"
	FormatMarkdown = "markdown"

	CanvasVersion = 1

	maxCanvasElements = 1000
	maxCanvasText     = 4000 // runes
	maxCanvasCoord    = 1e6
	maxCanvasSize     = 1e5
)

// Canvas element kinds.
const (
	KindText   = "text"
	KindSticky = "sticky"
	KindShape  = "shape"
	KindGroup  = "group"
	KindImage  = "image"
	KindCard   = "card"
	KindArrow  = "arrow"
)

var (
	canvasIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	canvasShapes    = []string{"rectangle", "ellipse", "diamond"}
	canvasSides     = []string{"top", "right", "bottom", "left"}
	canvasEnds      = []string{"none", "arrow"}
	canvasColors    = []string{"gray", "red", "orange", "yellow", "green", "blue", "purple", "pink"}
	// canvasAllowed lists the optional attributes each kind accepts besides id and kind.
	canvasAllowed = map[string][]string{
		KindText:   {"geometry", "text", "color", "parent"},
		KindSticky: {"geometry", "text", "color", "parent"},
		KindShape:  {"geometry", "text", "color", "parent", "shape"},
		KindGroup:  {"geometry", "text", "color"},
		KindImage:  {"geometry", "text", "parent", "artifact_id", "revision"},
		KindCard:   {"geometry", "text", "color", "parent", "object_id", "revision", "section"},
		KindArrow:  {"text", "color", "from", "to", "from_side", "to_side", "from_end", "to_end"},
	}
)

// Canvas is the structured content of a canvas. Elements are drawn in order.
type Canvas struct {
	Version  int             `json:"version"`
	Elements []CanvasElement `json:"elements"`
}

// CanvasElement is one element. Which attributes apply depends on Kind:
// geometry (x, y, width, height) on every kind but arrow; text as the content of text,
// sticky and shape, and as the label or alt text of the others; shape on a shape;
// parent naming a group; from and to naming the elements an arrow connects, from_side
// and to_side fixing the side it meets them at (empty: the nearest), from_end and
// to_end its ends (empty: none and arrow);
// artifact_id and revision naming an artifact revision of the same project on an
// image; object_id, revision and optional section citing an object of the same
// project on a card. Revision 0 on input pins the current revision.
type CanvasElement struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Width      float64 `json:"width,omitempty"`
	Height     float64 `json:"height,omitempty"`
	Text       string  `json:"text,omitempty"`
	Shape      string  `json:"shape,omitempty"`
	Color      string  `json:"color,omitempty"`
	Parent     string  `json:"parent,omitempty"`
	From       string  `json:"from,omitempty"`
	To         string  `json:"to,omitempty"`
	FromSide   string  `json:"from_side,omitempty"`
	ToSide     string  `json:"to_side,omitempty"`
	FromEnd    string  `json:"from_end,omitempty"`
	ToEnd      string  `json:"to_end,omitempty"`
	ArtifactID string  `json:"artifact_id,omitempty"`
	ObjectID   string  `json:"object_id,omitempty"`
	Revision   int     `json:"revision,omitempty"`
	Section    string  `json:"section,omitempty"`
}

// CanvasChange edits a canvas: each upsert replaces the element with its ID in place
// or appends it, and each delete removes an existing element. Front then moves the
// elements it lists to the end, in its order, so they are drawn above the rest. A
// non-empty Title renames the canvas. Deleting an element does not delete what refers to it.
type CanvasChange struct {
	Title  string          `json:"title,omitempty"`
	Upsert []CanvasElement `json:"upsert,omitempty"`
	Delete []string        `json:"delete,omitempty"`
	Front  []string        `json:"front,omitempty"`
}

// CanvasObject is an object revision whose canvas is decoded. Fields omit the raw canvas.
type CanvasObject struct {
	Object
	Canvas Canvas `json:"canvas"`
}

// ParseCanvas decodes and validates the canonical or input JSON of a canvas.
func ParseCanvas(raw string) (Canvas, error) {
	var c Canvas
	if len(raw) > maxObjectBody {
		return c, fmt.Errorf("%w: canvas must be at most %d bytes", ErrInvalid, maxObjectBody)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(&c)
	if err == nil && dec.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data")
	}
	if err != nil {
		return c, fmt.Errorf("%w: canvas: %v", ErrInvalid, err)
	}
	return c, c.validate()
}

// RemapCanvas rewrites the object and artifact IDs of a stored canvas through the given
// maps, for bundle import. An object missing from its map is an error. An artifact missing
// from its map was deleted at the source: the image keeps the ID it had there.
func RemapCanvas(raw string, objects, artifacts map[string]string) (string, error) {
	var c Canvas
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return "", err
	}
	for i := range c.Elements {
		e := &c.Elements[i]
		m, id := objects, &e.ObjectID
		if e.Kind == KindImage {
			m, id = artifacts, &e.ArtifactID
		} else if e.Kind != KindCard {
			continue
		}
		local, ok := m[*id]
		if !ok && e.Kind == KindImage {
			continue
		}
		if !ok {
			return "", fmt.Errorf("canvas element %q: %s is not in the bundle", e.ID, *id)
		}
		*id = local
	}
	return canonicalCanvas(c)
}

func (c Canvas) validate() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: canvas: "+format, append([]any{ErrInvalid}, args...)...)
	}
	if c.Version != CanvasVersion {
		return invalid("version must be %d", CanvasVersion)
	}
	if len(c.Elements) > maxCanvasElements {
		return invalid("at most %d elements", maxCanvasElements)
	}
	kinds := make(map[string]string, len(c.Elements))
	for _, e := range c.Elements {
		if !canvasIDPattern.MatchString(e.ID) {
			return invalid("element IDs must be 1-64 letters, digits, hyphens or underscores, got %q", e.ID)
		}
		if _, dup := kinds[e.ID]; dup {
			return invalid("duplicate element ID %q", e.ID)
		}
		kinds[e.ID] = e.Kind
	}
	cards := map[RefInput]bool{}
	for _, e := range c.Elements {
		bad := func(msg string, args ...any) error {
			return invalid("element %q: "+msg, append([]any{e.ID}, args...)...)
		}
		allowed, ok := canvasAllowed[e.Kind]
		if !ok {
			return bad("kind must be one of text, sticky, shape, group, image, card or arrow")
		}
		for _, a := range e.attributes() {
			if !slices.Contains(allowed, a) {
				return bad("%s does not apply to a %s", a, e.Kind)
			}
		}
		if slices.Contains(allowed, "geometry") {
			if e.Width <= 0 || e.Height <= 0 || e.Width > maxCanvasSize || e.Height > maxCanvasSize {
				return bad("width and height must be positive and at most %g", float64(maxCanvasSize))
			}
			if e.X < -maxCanvasCoord || e.X > maxCanvasCoord || e.Y < -maxCanvasCoord || e.Y > maxCanvasCoord {
				return bad("x and y must be within ±%g", float64(maxCanvasCoord))
			}
		}
		if !utf8.ValidString(e.Text) || utf8.RuneCountInString(e.Text) > maxCanvasText {
			return bad("text must be valid UTF-8 of at most %d characters", maxCanvasText)
		}
		if e.Color != "" && !slices.Contains(canvasColors, e.Color) {
			return bad("color must be one of %s", strings.Join(canvasColors, ", "))
		}
		if e.Revision < 0 {
			return bad("revision must not be negative")
		}
		if e.Parent != "" && kinds[e.Parent] != KindGroup {
			return bad("parent must name a group")
		}
		switch e.Kind {
		case KindShape:
			if !slices.Contains(canvasShapes, e.Shape) {
				return bad("shape must be one of %s", strings.Join(canvasShapes, ", "))
			}
		case KindArrow:
			for _, end := range []string{e.From, e.To} {
				if k, ok := kinds[end]; !ok || k == KindArrow {
					return bad("from and to must name elements that are not arrows")
				}
			}
			if e.From == e.To {
				return bad("an arrow must connect two different elements")
			}
			for _, side := range []string{e.FromSide, e.ToSide} {
				if side != "" && !slices.Contains(canvasSides, side) {
					return bad("from_side and to_side must be one of %s", strings.Join(canvasSides, ", "))
				}
			}
			for _, end := range []string{e.FromEnd, e.ToEnd} {
				if end != "" && !slices.Contains(canvasEnds, end) {
					return bad("from_end and to_end must be none or arrow")
				}
			}
		case KindImage:
			if e.ArtifactID == "" || len(e.ArtifactID) > 64 {
				return bad("an image needs an artifact_id")
			}
		case KindCard:
			if e.ObjectID == "" || len(e.ObjectID) > 64 || len(e.Section) > 200 {
				return bad("a card needs an object_id and a section of at most 200 bytes")
			}
			cards[RefInput{e.ObjectID, e.Revision, e.Section}] = true
		}
	}
	if len(cards) > maxReferences {
		return invalid("cards may cite at most %d distinct object revisions or sections", maxReferences)
	}
	return nil
}

// attributes names the optional attributes e sets.
func (e CanvasElement) attributes() []string {
	var out []string
	for _, a := range []struct {
		name string
		set  bool
	}{
		{"geometry", e.X != 0 || e.Y != 0 || e.Width != 0 || e.Height != 0},
		{"text", e.Text != ""}, {"shape", e.Shape != ""}, {"color", e.Color != ""}, {"parent", e.Parent != ""},
		{"from", e.From != ""}, {"to", e.To != ""},
		{"from_side", e.FromSide != ""}, {"to_side", e.ToSide != ""}, {"from_end", e.FromEnd != ""}, {"to_end", e.ToEnd != ""}, {"artifact_id", e.ArtifactID != ""},
		{"object_id", e.ObjectID != ""}, {"revision", e.Revision != 0}, {"section", e.Section != ""},
	} {
		if a.set {
			out = append(out, a.name)
		}
	}
	return out
}

// apply returns c with ch's upserts, deletes and order, not yet validated.
func (c Canvas) apply(ch CanvasChange) (Canvas, error) {
	index := make(map[string]int, len(c.Elements))
	for i, e := range c.Elements {
		index[e.ID] = i
	}
	deleted := map[string]bool{}
	for _, id := range ch.Delete {
		if _, ok := index[id]; !ok || deleted[id] {
			return c, fmt.Errorf("%w: canvas: cannot delete element %q: it does not exist or is listed twice", ErrInvalid, id)
		}
		deleted[id] = true
	}
	out := slices.Clone(c.Elements)
	seen := map[string]bool{}
	for _, e := range ch.Upsert {
		if deleted[e.ID] || seen[e.ID] {
			return c, fmt.Errorf("%w: canvas: element %q appears twice in one change", ErrInvalid, e.ID)
		}
		seen[e.ID] = true
		if i, ok := index[e.ID]; ok {
			out[i] = e
		} else {
			index[e.ID] = len(out)
			out = append(out, e)
		}
	}
	all := slices.Clone(out) // where index points
	out = slices.DeleteFunc(out, func(e CanvasElement) bool { return deleted[e.ID] })
	front := make([]CanvasElement, 0, len(ch.Front))
	raised := map[string]bool{}
	for _, id := range ch.Front {
		i, ok := index[id]
		if !ok || deleted[id] || raised[id] {
			return c, fmt.Errorf("%w: canvas: cannot bring element %q to the front: it does not exist or is listed twice", ErrInvalid, id)
		}
		raised[id] = true
		front = append(front, all[i])
	}
	out = append(slices.DeleteFunc(out, func(e CanvasElement) bool { return raised[e.ID] }), front...)
	return Canvas{Version: c.Version, Elements: out}, nil
}

func canonicalCanvas(c Canvas) (string, error) {
	if c.Elements == nil {
		c.Elements = []CanvasElement{}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", err
	}
	s := strings.TrimSuffix(b.String(), "\n")
	if len(s) > maxObjectBody {
		return "", fmt.Errorf("%w: canvas must be at most %d bytes", ErrInvalid, maxObjectBody)
	}
	return s, nil
}

// cardRefs returns the distinct references c's cards make, in element order.
func cardRefs(c Canvas) []RefInput {
	refs := []RefInput{}
	for _, e := range c.Elements {
		if r := (RefInput{e.ObjectID, e.Revision, e.Section}); e.Kind == KindCard && !slices.Contains(refs, r) {
			refs = append(refs, r)
		}
	}
	return refs
}

// setCanvas stores c in d with the body and references derived from it. A canvas object
// accepts no other fields than those that mark it historical. The reference of d to its
// replacement stays, after those of the cards, when no card cites it.
func setCanvas(d *Draft, c Canvas) error {
	raw, err := canonicalCanvas(c)
	if err != nil {
		return err
	}
	refs := cardRefs(c)
	if id := d.Fields[FieldReplacedBy]; id != "" && !cites(refs, id) {
		if i := slices.IndexFunc(d.References, func(r RefInput) bool { return r.ObjectID == id }); i >= 0 {
			refs = append(refs, d.References[i])
		}
	}
	fields := map[string]string{FieldCanvas: raw}
	for _, k := range []string{FieldStatus, FieldReplacedBy} {
		if v, ok := d.Fields[k]; ok {
			fields[k] = v
		}
	}
	d.Fields, d.Body, d.References = fields, c.plainText(), refs
	return nil
}

// otherFields reports whether a canvas draft holds a field a canvas does not accept.
func otherFields(fields map[string]string) bool {
	for k := range fields {
		if k != FieldCanvas && k != FieldStatus && k != FieldReplacedBy {
			return true
		}
	}
	return false
}

func (c Canvas) plainText() string {
	var text []string
	for _, e := range c.Elements {
		if t := strings.TrimSpace(e.Text); t != "" {
			text = append(text, t)
		}
	}
	return strings.Join(text, "\n\n")
}

// prepareCanvas canonicalizes a draft that holds fields.canvas, replacing its body and
// references with the derived ones. Other drafts are left as they are.
func prepareCanvas(d *Draft) error {
	raw, ok := d.Fields[FieldCanvas]
	if !ok {
		return nil
	}
	if d.Type != TypeDocument && d.Type != TypeNote {
		return fmt.Errorf("%w: only documents and notes can be canvases", ErrInvalid)
	}
	if otherFields(d.Fields) {
		return fmt.Errorf("%w: a canvas accepts no other fields", ErrInvalid)
	}
	c, err := ParseCanvas(raw)
	if err != nil {
		return err
	}
	return setCanvas(d, c)
}

// validCanvasDraft checks a stored or prepared canvas draft: a valid canvas, no other
// field, and exactly the references its cards make, then the one to its replacement if no
// card cites it.
func validCanvasDraft(d Draft) error {
	c, err := ParseCanvas(d.Fields[FieldCanvas])
	if err != nil {
		return err
	}
	if otherFields(d.Fields) {
		return fmt.Errorf("%w: a canvas accepts no other fields", ErrInvalid)
	}
	if d.Body != c.plainText() {
		return fmt.Errorf("%w: canvas body must match its element text", ErrInvalid)
	}
	cards, refs := cardRefs(c), d.References
	if id, n := d.Fields[FieldReplacedBy], len(refs); n > 0 && refs[n-1].ObjectID == id && !cites(cards, id) {
		refs = refs[:n-1]
	}
	if !slices.Equal(cards, refs) {
		return fmt.Errorf("%w: a canvas's references must be the ones its cards make", ErrInvalid)
	}
	return nil
}

// resolveDraft checks d's references in tx and returns them pinned. For a canvas it
// also checks every image's artifact, and pins cards and images in the canvas itself.
// objectID is the object being revised, empty for a new one: an image it already has, in any
// revision, stays valid after its artifact is deleted, so that the canvas can still be edited.
func resolveDraft(ctx context.Context, tx *sql.Tx, actor Principal, projectID, objectID string, d *Draft) ([]RefInput, error) {
	raw, ok := d.Fields[FieldCanvas]
	if !ok {
		return resolveRefs(ctx, tx, actor, projectID, d.Type, d.References)
	}
	c, err := ParseCanvas(raw)
	if err != nil {
		return nil, err
	}
	refs, err := resolveRefs(ctx, tx, actor, projectID, d.Type, d.References)
	if err != nil {
		return nil, err
	}
	pinned := make(map[RefInput]int, len(refs))
	for i, r := range d.References {
		pinned[r] = refs[i].Revision
	}
	artifacts := map[string]int{}
	for i := range c.Elements {
		e := &c.Elements[i]
		switch e.Kind {
		case KindCard:
			e.Revision = pinned[RefInput{e.ObjectID, e.Revision, e.Section}]
		case KindImage:
			current, ok := artifacts[e.ArtifactID]
			if !ok {
				err := tx.QueryRowContext(ctx, `SELECT current_revision FROM artifacts WHERE id = ? AND project_id = ? AND trashed_at IS NULL`,
					e.ArtifactID, projectID).Scan(&current)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				artifacts[e.ArtifactID] = current // 0 if there is none
			}
			if e.Revision == 0 {
				e.Revision = current
			}
			if e.Revision >= 1 && e.Revision <= current {
				continue
			}
			if kept, err := hasImage(ctx, tx, objectID, e.ArtifactID, e.Revision); err != nil {
				return nil, err
			} else if !kept {
				if current == 0 {
					return nil, fmt.Errorf("%w: canvas element %q: artifact not found in this project", ErrInvalid, e.ID)
				}
				return nil, fmt.Errorf("%w: canvas element %q: artifact revision %d does not exist", ErrInvalid, e.ID, e.Revision)
			}
		}
	}
	d.References = refs // pinned, for the reference to a replacement
	if err := setCanvas(d, c); err != nil {
		return nil, err
	}
	return d.References, nil
}

// hasImage reports whether a revision of canvas objectID shows that artifact revision.
func hasImage(ctx context.Context, tx *sql.Tx, objectID, artifactID string, revision int) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM revisions r, json_each(json_extract(r.fields, '$.canvas'), '$.elements') e
		WHERE r.object_id = ? AND json_extract(e.value, '$.artifact_id') = ? AND json_extract(e.value, '$.revision') = ?)`,
		objectID, artifactID, revision).Scan(&ok)
	return ok, err
}

// textFields returns fields without the canvas and the marks, for indexing and context.
func textFields(fields map[string]string) map[string]string {
	out := make(map[string]string, len(fields))
	for k, v := range fields {
		if k != FieldCanvas && k != FieldStatus && k != FieldReplacedBy {
			out[k] = v
		}
	}
	return out
}

func formatOf(fields map[string]string) string {
	if _, ok := fields[FieldCanvas]; ok {
		return FormatCanvas
	}
	return FormatMarkdown
}

// formatColumn computes formatOf in SQL from the revision as r.
const formatColumn = `CASE WHEN json_type(r.fields, '$.canvas') IS NULL THEN 'markdown' ELSE 'canvas' END`

func canvasObject(o Object, err error) (CanvasObject, error) {
	if err != nil {
		return CanvasObject{}, err
	}
	raw, ok := o.Fields[FieldCanvas]
	if !ok {
		return CanvasObject{}, fmt.Errorf("%w: the object is not a canvas", ErrInvalid)
	}
	var c Canvas
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return CanvasObject{}, err
	}
	delete(o.Fields, FieldCanvas)
	return CanvasObject{Object: o, Canvas: c}, nil
}

// CreateCanvas stores revision 1 of a new canvas of type document (the default) or
// note. Idempotency works as in CreateObject.
func (s *Service) CreateCanvas(ctx context.Context, actor Principal, projectRef, idemKey, typ, title string, c Canvas) (CanvasObject, error) {
	if typ == "" {
		typ = TypeDocument
	}
	raw, err := canonicalCanvas(c)
	if err != nil {
		return CanvasObject{}, err
	}
	return canvasObject(s.CreateObject(ctx, actor, projectRef, idemKey, Draft{Type: typ, Title: title, Fields: map[string]string{FieldCanvas: raw}}))
}

// GetCanvas returns revision rev of a canvas, or its current revision when rev is 0.
func (s *Service) GetCanvas(ctx context.Context, actor Principal, projectRef, objectID string, rev int) (CanvasObject, error) {
	return canvasObject(s.GetObject(ctx, actor, projectRef, objectID, rev))
}

// ApplyCanvas applies ch to the current revision of a canvas as one new revision.
// expected must be the current revision, otherwise it fails with a *ConflictError.
// The result must be a valid canvas; nothing is written otherwise.
func (s *Service) ApplyCanvas(ctx context.Context, actor Principal, projectRef, objectID, idemKey string, expected int, ch CanvasChange) (CanvasObject, error) {
	if expected < 1 {
		return CanvasObject{}, fmt.Errorf("%w: expected_revision is required", ErrInvalid)
	}
	if ch.Title == "" && len(ch.Upsert) == 0 && len(ch.Delete) == 0 && len(ch.Front) == 0 {
		return CanvasObject{}, fmt.Errorf("%w: the change is empty", ErrInvalid)
	}
	return canvasObject(s.mutate(ctx, actor, projectRef, idemKey, []any{"canvas", objectID, expected, ch}, func(tx *sql.Tx, p Project, now string) (string, int, error) {
		h, err := loadHead(ctx, tx, actor, p.ID, objectID, expected)
		if err != nil {
			return "", 0, err
		}
		if !h.canvas {
			return "", 0, fmt.Errorf("%w: the object is not a canvas", ErrInvalid)
		}
		if h.removed {
			return "", 0, &ConflictError{h.current, "the object is in the trash, restore it first"}
		}
		var title, fields string
		if err := tx.QueryRowContext(ctx, `SELECT title, fields FROM revisions WHERE object_id = ? AND revision = ?`,
			objectID, h.current).Scan(&title, &fields); err != nil {
			return "", 0, err
		}
		var f map[string]string
		if err := json.Unmarshal([]byte(fields), &f); err != nil {
			return "", 0, err
		}
		var c Canvas
		if err := json.Unmarshal([]byte(f[FieldCanvas]), &c); err != nil {
			return "", 0, err
		}
		if c, err = c.apply(ch); err != nil {
			return "", 0, err
		}
		if err := c.validate(); err != nil {
			return "", 0, err
		}
		delete(f, FieldCanvas)
		d := Draft{Type: h.typ, Title: title, Fields: f} // setCanvas keeps the marks
		if ch.Title != "" {
			d.Title = ch.Title
		}
		if err := setCanvas(&d, c); err != nil {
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
		refs, err := resolveDraft(ctx, tx, actor, p.ID, objectID, &d)
		if err != nil {
			return "", 0, err
		}
		rev := h.current + 1
		if err := insertRevision(ctx, tx, objectID, rev, d, refs, actor.ID, now); err != nil {
			return "", 0, err
		}
		return objectID, rev, setCurrent(ctx, tx, objectID, rev)
	}))
}
