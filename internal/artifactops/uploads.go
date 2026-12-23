package artifactops

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"mime"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
)

const (
	// UploadPath starts the address an upload link takes its file at, on the application origin.
	UploadPath = "/upload/"
	// UploadTTL is how long an upload may still start after its link was issued.
	UploadTTL = 10 * time.Minute

	maxTickets = 1000
)

// pageChange is what a write sets on an artifact's page. An omitted field stays as it is.
type pageChange struct {
	Visibility  string  `json:"visibility,omitempty" jsonschema:"who can open its page: private (only the signed-in owner; the default), or unlisted (anyone with the URL). Ask the user before using unlisted"`
	Title       *string `json:"title,omitempty" jsonschema:"page title, at most 200 characters; empty shows the filename"`
	Description *string `json:"description,omitempty" jsonschema:"one line about it, at most 500 characters"`
}

func (c pageChange) apply(p core.ArtifactPage) core.ArtifactPage {
	if c.Visibility != "" {
		p.Visibility = c.Visibility
	}
	if c.Title != nil {
		p.Title = *c.Title
	}
	if c.Description != nil {
		p.Description = *c.Description
	}
	return p
}

type target struct {
	Project          string `json:"project" jsonschema:"project slug or ID"`
	Filename         string `json:"filename" jsonschema:"name with extension, without folders"`
	MediaType        string `json:"media_type,omitempty" jsonschema:"default: by the filename's extension"`
	ArtifactID       string `json:"artifact_id,omitempty" jsonschema:"adds a revision to this artifact, keeping its page URL; absent creates an artifact"`
	ExpectedRevision int    `json:"expected_revision,omitempty" jsonschema:"required with artifact_id: its current revision"`
	pageChange
}

type writeIn struct {
	target
	Content        string `json:"content" jsonschema:"the whole file as text; a request holds at most 1 MiB"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

type pageIn struct {
	Project    string `json:"project" jsonschema:"project slug or ID"`
	ArtifactID string `json:"artifact_id" jsonschema:"artifact ID"`
	pageChange
}

// Page is an artifact's page with its address, empty when the artifact listener is disabled.
type Page struct {
	URL         string `json:"url,omitempty"`
	Visibility  string `json:"visibility"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// Stored is the artifact revision a write made and its page.
type Stored struct {
	ProjectID  string `json:"project_id"`
	ArtifactID string `json:"artifact_id"`
	Revision   int    `json:"revision"`
	Filename   string `json:"filename"`
	MediaType  string `json:"media_type"`
	Size       int64  `json:"size"`
	Digest     string `json:"digest"`
	Page       Page   `json:"page"`
}

// Upload is an issued upload link. URL is a bearer capability: show it only to its principal.
type Upload struct {
	URL       string    `json:"url"`
	Command   string    `json:"command" jsonschema:"sends FILE; the JSON answer is the stored artifact with its page"`
	MaxBytes  int64     `json:"max_bytes"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Uploads issues upload links and stores what they take. Links live in memory only.
type Uploads struct {
	arts   *core.Artifacts
	grants *delivery.Delivery // nil when the artifact listener is disabled
	origin string             // of the application; empty issues no links
	now    func() time.Time

	mu      sync.Mutex
	tickets map[string]Ticket
}

// NewUploads returns an Uploads whose links are on origin, the application's public address.
func NewUploads(arts *core.Artifacts, grants *delivery.Delivery, origin string) *Uploads {
	return &Uploads{arts: arts, grants: grants, origin: origin, now: time.Now, tickets: map[string]Ticket{}}
}

// Ticket is one accepted write waiting for its bytes. It acts as the principal it was
// issued to, whose access is checked again when the bytes arrive.
type Ticket struct {
	u       *Uploads
	actor   core.Principal
	project string // ID
	key     string // idempotency key: repeating an upload returns the first result
	in      target
	expires time.Time
}

// ticket checks in as far as possible without its bytes.
func (u *Uploads) ticket(ctx context.Context, p core.Principal, in target) (Ticket, error) {
	if (in.ArtifactID == "") != (in.ExpectedRevision == 0) || in.ExpectedRevision < 0 {
		return Ticket{}, fmt.Errorf("%w: give artifact_id and expected_revision together to add a revision, or neither", core.ErrInvalid)
	}
	if _, err := core.NormalizePage(in.apply(core.ArtifactPage{Visibility: core.PagePrivate})); err != nil {
		return Ticket{}, err
	}
	if in.MediaType == "" {
		in.MediaType = mime.TypeByExtension(strings.ToLower(path.Ext(in.Filename)))
	}
	proj, _, err := u.arts.CheckWrite(ctx, p, in.Project, in.ArtifactID, core.ArtifactInput{Filename: in.Filename, MediaType: in.MediaType})
	return Ticket{u: u, actor: p, project: proj.ID, in: in}, err
}

func (u *Uploads) issue(ctx context.Context, p core.Principal, in target) (Upload, error) {
	if u.origin == "" {
		return Upload{}, fmt.Errorf("%w: upload links need CELLAR_PUBLIC_URL on this server; use artifacts.write", core.ErrNotFound)
	}
	t, err := u.ticket(ctx, p, in)
	if err != nil {
		return Upload{}, err
	}
	token := rand.Text()
	t.key = "upload-" + rand.Text() // recorded with the artifact, so never the token
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for k, v := range u.tickets {
		if !now.Before(v.expires) {
			delete(u.tickets, k)
		}
	}
	if len(u.tickets) >= maxTickets {
		return Upload{}, delivery.ErrTooManyGrants
	}
	t.expires = now.Add(UploadTTL)
	u.tickets[token] = t
	url := u.origin + UploadPath + token
	return Upload{URL: url, Command: "curl -sS -T FILE '" + url + "'", MaxBytes: u.arts.MaxBytes(), ExpiresAt: t.expires}, nil
}

// Lookup returns the unexpired ticket of an upload link. A ticket stays valid after its
// upload, so that a client that lost the answer can ask again.
func (u *Uploads) Lookup(token string) (Ticket, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	t, ok := u.tickets[token]
	return t, ok && u.now().Before(t.expires)
}

// Store writes the artifact revision with the bytes of r, then its page.
func (t Ticket) Store(ctx context.Context, r io.Reader) (Stored, error) {
	in := core.ArtifactInput{Filename: t.in.Filename, MediaType: t.in.MediaType}
	var x core.Artifact
	var err error
	if t.in.ArtifactID == "" {
		x, err = t.u.arts.Create(ctx, t.actor, t.project, t.key, in, r)
	} else {
		x, err = t.u.arts.Update(ctx, t.actor, t.project, t.in.ArtifactID, t.key, t.in.ExpectedRevision, in, r)
	}
	if err != nil {
		return Stored{}, err
	}
	// The revision is committed: finish its page even if the caller has left.
	page, err := t.u.setPage(context.WithoutCancel(ctx), t.actor, x.ProjectID, x.ID, t.in.pageChange)
	if err != nil {
		return Stored{}, fmt.Errorf("artifact %s was stored but its page was not set: %w", x.ID, err)
	}
	return Stored{ProjectID: x.ProjectID, ArtifactID: x.ID, Revision: x.Revision, Filename: x.Filename,
		MediaType: x.DeclaredMediaType, Size: x.Size, Digest: x.Digest, Page: page}, nil
}

func (u *Uploads) setPage(ctx context.Context, p core.Principal, project, artifactID string, c pageChange) (Page, error) {
	g, err := u.arts.Page(ctx, p, project, artifactID)
	if err != nil {
		return Page{}, err
	}
	if c != (pageChange{}) {
		if g, err = u.arts.SetPage(ctx, p, project, artifactID, c.apply(g)); err != nil {
			return Page{}, err
		}
	}
	out := Page{Visibility: g.Visibility, Title: g.Title, Description: g.Description}
	if u.grants != nil {
		out.URL = u.grants.PageURL(g.Key)
	}
	return out, nil
}
