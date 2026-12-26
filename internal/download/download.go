// Package download writes everything the owner has as a ZIP of plain files, readable without
// Cellar: entries as Markdown, canvases as JSON Canvas and artifacts as they are. It holds
// what is current, private notes included, without earlier revisions or the trash. It cannot
// be imported: bundles and backups are for that.
package download

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/LeonardoIz/cellar/internal/core"
)

const timeLayout = time.RFC3339

// folders maps object types and global kinds to the folder that holds them.
var folders = map[string]string{
	core.TypeDocument: "notes", core.TypeNote: "private-notes", core.TypeFinding: "findings", core.TypeDecision: "decisions",
	core.TypeHandoff: "handoffs", core.TypeSkill: "skills", core.GlobalContext: "context",
}

type writer struct {
	z     *zip.Writer
	svc   *core.Service
	arts  *core.Artifacts
	owner core.Principal
	names map[string]bool   // paths taken, in lower case
	files map[string]string // the path of each entry and artifact by ID, and of each artifact by its project's ID and its digest
}

// content is what the ZIP takes of one project.
type content struct {
	project   core.Project
	artifacts []core.Artifact
	objects   []core.Change
	byName    map[string]string // the path of each artifact by filename
}

// Write writes the ZIP to w. An error leaves it incomplete.
func Write(ctx context.Context, w io.Writer, svc *core.Service, arts *core.Artifacts, owner core.Principal) error {
	if !owner.IsOwner() {
		return core.ErrForbidden
	}
	d := &writer{z: zip.NewWriter(w), svc: svc, arts: arts, owner: owner, names: map[string]bool{}, files: map[string]string{}}
	projects, err := svc.ListProjects(ctx, owner)
	if err != nil {
		return err
	}
	if err := d.global(ctx); err != nil {
		return err
	}
	// Every name is chosen first, so that entries can point at each other, of other projects too.
	list := make([]content, 0, len(projects))
	for _, p := range projects {
		c, err := d.choose(ctx, p)
		if errors.Is(err, core.ErrNotFound) {
			continue // deleted meanwhile
		}
		if err != nil {
			return fmt.Errorf("project %s: %w", p.Slug, err)
		}
		list = append(list, c)
	}
	for _, c := range list {
		if err := d.project(ctx, c); err != nil {
			return fmt.Errorf("project %s: %w", c.project.Slug, err)
		}
	}
	return d.z.Close()
}

func (d *writer) global(ctx context.Context) error {
	list, err := d.svc.ListGlobal(ctx, d.owner, "", false, "", 0)
	if err != nil {
		return err
	}
	for _, c := range list {
		e, err := d.svc.GetGlobal(ctx, d.owner, c.EntryID, 0)
		if errors.Is(err, core.ErrNotFound) || err == nil && e.Removed {
			continue // deleted meanwhile
		}
		if err != nil {
			return err
		}
		head := header{{"title", e.Title}, {"type", e.Kind}, {"id", e.ID}, {"revision", e.Revision}, {"author", e.Author.Name}, {"updated", e.CreatedAt.Format(timeLayout)}}
		if e.Description != "" {
			head = append(head, field{"description", e.Description})
		}
		if err := d.text(d.name(path.Join("global", folders[e.Kind]), e.Title, ".md"), e.CreatedAt, head.String()+e.Body+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// choose lists what is in a project and names its files.
func (d *writer) choose(ctx context.Context, p core.Project) (content, error) {
	root := path.Join("projects", p.Slug)
	artifacts, err := d.arts.List(ctx, d.owner, p.ID)
	if err != nil {
		return content{}, err
	}
	objects, err := d.svc.ListObjects(ctx, d.owner, p.ID, "", false)
	if err != nil {
		return content{}, err
	}
	byName := map[string]string{}
	for _, a := range artifacts {
		file := d.name(path.Join(root, "artifacts"), a.Filename, "")
		d.files[a.ID], d.files[p.ID+a.Digest] = file, file
		if _, twice := byName[a.Filename]; twice {
			byName[a.Filename] = "" // ambiguous, as in Cellar
		} else {
			byName[a.Filename] = file
		}
	}
	for _, o := range objects {
		dir, ext := folders[o.Type], ".md"
		if o.Format == core.FormatCanvas {
			ext = ".canvas"
			dir = map[bool]string{true: "private-canvases", false: "canvases"}[o.Type == core.TypeNote]
		}
		d.files[o.ObjectID] = d.name(path.Join(root, dir), o.Title, ext)
	}
	return content{p, artifacts, objects, byName}, nil
}

func (d *writer) project(ctx context.Context, in content) error {
	for _, c := range in.objects {
		o, err := d.svc.GetObject(ctx, d.owner, in.project.ID, c.ObjectID, 0)
		if errors.Is(err, core.ErrNotFound) || err == nil && o.Removed {
			continue
		}
		if err != nil {
			return err
		}
		text := ""
		if o.Format == core.FormatCanvas {
			if text, err = canvas(o, d.files); err != nil {
				return fmt.Errorf("canvas %s: %w", o.ID, err)
			}
		} else {
			text = markdown(o, d.files, in.byName)
		}
		if err := d.text(d.files[o.ID], o.CreatedAt, text); err != nil {
			return err
		}
	}
	for _, a := range in.artifacts {
		if err := d.artifact(ctx, a, d.files[a.ID]); err != nil {
			return fmt.Errorf("artifact %s: %w", a.ID, err)
		}
	}
	return nil
}

func (d *writer) artifact(ctx context.Context, a core.Artifact, file string) error {
	_, r, err := d.arts.Open(ctx, d.owner, a.ProjectID, a.ID, a.Revision)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.Close()
	method := zip.Deflate
	if kind, _, _ := strings.Cut(a.DeclaredMediaType, "/"); kind == "image" || kind == "audio" || kind == "video" || strings.HasSuffix(a.DeclaredMediaType, "zip") {
		method = zip.Store // compressed already
	}
	w, err := d.z.CreateHeader(&zip.FileHeader{Name: file, Method: method, Modified: a.CreatedAt})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return err
}

func (d *writer) text(file string, at time.Time, text string) error {
	w, err := d.z.CreateHeader(&zip.FileHeader{Name: file, Method: zip.Deflate, Modified: at})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, text)
	return err
}

var reservedName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|conin\$|conout\$|(?:com|lpt)[1-9¹²³]) *(?:\.|$)`)

// name returns a free path in dir for title, safe on any system. ext is empty for a
// filename that brings its own.
func (d *writer) name(dir, title, ext string) string {
	base := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|#^[]`, r) {
			return '-'
		}
		return r
	}, title)
	if ext == "" {
		if ext = path.Ext(base); len(ext) > 12 {
			ext = ""
		}
		base = strings.TrimSuffix(base, ext)
	}
	base = strings.Trim(base, " .")
	if r := []rune(base); len(r) > 80 {
		base = strings.TrimSpace(string(r[:80]))
	}
	if base == "" {
		base = "untitled"
	}
	if reservedName.MatchString(base) {
		base = "_" + base
	}
	suffix := ""
	for n := 2; ; n++ {
		if limit := 255 - len(suffix) - len(ext); len(base) > limit {
			base = strings.TrimRight(strings.ToValidUTF8(base[:limit], ""), " .")
		}
		file := path.Join(dir, base+suffix+ext)
		key := strings.ToLower(file)
		if !d.names[key] {
			d.names[key] = true
			return file
		}
		suffix = fmt.Sprintf(" (%d)", n)
	}
}

type field struct {
	name  string
	value any
}

// header is YAML front matter. JSON strings, numbers and lists are valid YAML.
type header []field

func (h header) String() string {
	var b strings.Builder
	b.WriteString("---\n")
	for _, f := range h {
		if list, ok := f.value.([]string); ok {
			b.WriteString(f.name + ":\n")
			for _, x := range list {
				b.WriteString("  - " + quote(x) + "\n")
			}
			continue
		}
		b.WriteString(f.name + ": " + quote(f.value) + "\n")
	}
	b.WriteString("---\n\n")
	return b.String()
}

func quote(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v) // strings and integers always encode
	return strings.TrimSpace(b.String())
}

func replacement(o core.Object, files map[string]string) string {
	id := o.Fields[core.FieldReplacedBy]
	return cmp.Or(files[id], id)
}

func markdown(o core.Object, files, byName map[string]string) string {
	head := header{{"title", o.Title}, {"type", o.Type}, {"id", o.ID}, {"revision", o.Revision}, {"author", o.Author.Name}, {"updated", o.CreatedAt.Format(timeLayout)}}
	for _, k := range []string{core.FieldDescription, "progress", "next_action", core.FieldStatus} {
		if v := o.Fields[k]; v != "" {
			head = append(head, field{k, v})
		}
	}
	if v := replacement(o, files); v != "" {
		head = append(head, field{core.FieldReplacedBy, v})
	}
	if len(o.References) > 0 {
		refs := []string{}
		for _, r := range o.References {
			ref := files[r.ObjectID]
			if ref == "" {
				ref = r.Title + " (deleted)"
				if r.Project != "" {
					ref = r.Project + ": " + ref
				}
			}
			if r.Section != "" {
				ref += "#" + r.Section
			}
			refs = append(refs, fmt.Sprintf("%s (r%d)", ref, r.CitedRevision))
		}
		head = append(head, field{"references", refs})
	}
	if len(o.Artifacts) > 0 {
		cited := []string{}
		for _, a := range o.Artifacts {
			file := files[a.ArtifactID]
			if file == "" {
				file = a.Filename + " (deleted)"
			}
			cited = append(cited, fmt.Sprintf("%s (r%d)", file, a.CitedRevision))
		}
		head = append(head, field{"artifacts", cited})
	}
	return head.String() + attachment.ReplaceAllStringFunc(o.Body, func(m string) string {
		ref := m[len(attachmentStart) : len(m)-1]
		digest, _, pinned := strings.Cut(ref, "/")
		file := files[o.ProjectID+digest]
		if name, err := url.PathUnescape(ref); err == nil && !pinned {
			file = byName[name]
		}
		if file == "" {
			return m // an earlier revision, which the ZIP leaves out
		}
		return "](../artifacts/" + url.PathEscape(path.Base(file)) + ")"
	}) + "\n"
}

const attachmentStart = "](" + core.AttachmentPrefix

var attachment = regexp.MustCompile(`\]\(attachments/[^()\s]+\)`)

// node and edge are those of the JSON Canvas format, https://jsoncanvas.org.
type node struct {
	ID      string  `json:"id"`
	Type    string  `json:"type"`
	X       int     `json:"x"`
	Y       int     `json:"y"`
	Width   int     `json:"width"`
	Height  int     `json:"height"`
	Color   string  `json:"color,omitempty"`
	Text    *string `json:"text,omitempty"`
	Label   string  `json:"label,omitempty"`
	File    string  `json:"file,omitempty"`
	Subpath string  `json:"subpath,omitempty"`
}

type edge struct {
	ID       string `json:"id"`
	FromNode string `json:"fromNode"`
	ToNode   string `json:"toNode"`
	FromSide string `json:"fromSide,omitempty"`
	ToSide   string `json:"toSide,omitempty"`
	FromEnd  string `json:"fromEnd,omitempty"`
	ToEnd    string `json:"toEnd,omitempty"`
	Color    string `json:"color,omitempty"`
	Label    string `json:"label,omitempty"`
}

var colors = map[string]string{"red": "1", "orange": "2", "yellow": "3", "green": "4", "blue": "5", "purple": "6", "pink": "#ec4899", "gray": "#8a8a8a"}

func canvas(o core.Object, files map[string]string) (string, error) {
	c, err := core.ParseCanvas(o.Fields[core.FieldCanvas])
	if err != nil {
		return "", err
	}
	titles := map[string]string{}
	for _, r := range o.References {
		titles[r.ObjectID] = r.Title
	}
	nodes, edges := []node{}, []edge{}
	for _, e := range c.Elements {
		if e.Kind == core.KindArrow {
			edges = append(edges, edge{ID: e.ID, FromNode: e.From, ToNode: e.To, FromSide: e.FromSide, ToSide: e.ToSide, FromEnd: e.FromEnd, ToEnd: e.ToEnd, Color: colors[e.Color], Label: e.Text})
			continue
		}
		round := func(f float64) int { return int(math.Round(f)) }
		n := node{ID: e.ID, X: round(e.X), Y: round(e.Y), Width: max(round(e.Width), 1), Height: max(round(e.Height), 1), Color: colors[e.Color]}
		file := files[cmp.Or(e.ObjectID, e.ArtifactID)]
		switch {
		case e.Kind == core.KindGroup:
			n.Type, n.Label = "group", e.Text
		case file != "":
			n.Type, n.File = "file", file
			if e.Section != "" {
				n.Subpath = "#" + e.Section
			}
		default: // text, or a card or an image of something deleted
			n.Type, n.Text = "text", new(cmp.Or(e.Text, titles[e.ObjectID]))
		}
		nodes = append(nodes, n)
	}
	// Groups go first: JSON Canvas draws nodes in order.
	slices.SortStableFunc(nodes, func(a, b node) int {
		return cmp.Compare(map[bool]int{true: 0, false: 1}[a.Type == "group"], map[bool]int{true: 0, false: 1}[b.Type == "group"])
	})
	board := map[string]any{"nodes": nodes, "edges": edges}
	if status := o.Fields[core.FieldStatus]; status != "" {
		board[core.FieldStatus] = status
	}
	if v := replacement(o, files); v != "" {
		board[core.FieldReplacedBy] = v
	}
	b, err := json.MarshalIndent(board, "", "\t")
	return string(b) + "\n", err
}
