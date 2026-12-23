package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/artifactops"
	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
)

// uploadTimeout bounds one artifact upload, from its headers to the response.
const uploadTimeout = 10 * time.Minute

func (a *api) createArtifact(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.uploadArtifact(w, r, p, false)
}

func (a *api) updateArtifact(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.uploadArtifact(w, r, p, true)
}

// uploadArtifact streams the raw request body into a new artifact revision. The query
// carries the filename and, for updates, expected_revision; Content-Type is stored as
// the declared media type and never trusted for rendering.
func (a *api) uploadArtifact(w http.ResponseWriter, r *http.Request, p core.Principal, update bool) {
	allowed := []string{"filename"}
	if update {
		allowed = append(allowed, "expected_revision")
	}
	q, ok := strictQuery(w, r, allowed...)
	if !ok {
		return
	}
	expected := 0
	if update {
		n, err := strconv.Atoi(q.Get("expected_revision"))
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "invalid", "expected_revision must be a positive integer")
			return
		}
		expected = n
	}
	in := core.ArtifactInput{Filename: q.Get("filename"), MediaType: r.Header.Get("Content-Type")}
	project, key := r.PathValue("project"), r.Header.Get("Idempotency-Key")
	a.receive(w, r, func(ctx context.Context, body io.Reader) (any, error) {
		if update {
			return a.arts.Update(ctx, p, project, r.PathValue("artifact"), key, expected, in, body)
		}
		return a.arts.Create(ctx, p, project, key, in, body)
	})
}

// uploadByLink takes the file of an upload link issued over MCP. The link carries the
// authorization, so no header or cookie counts here.
func (a *api) uploadByLink(w http.ResponseWriter, r *http.Request) {
	t, ok := a.uploads.Lookup(r.PathValue("token"))
	r.URL.Path = artifactops.UploadPath // the token is a secret: keep it out of the log
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "unknown or expired upload link")
		return
	}
	a.receive(w, r, func(ctx context.Context, body io.Reader) (any, error) { return t.Store(ctx, body) })
}

// receive streams the request body into store, within the limits of an upload, and answers with its result.
func (a *api) receive(w http.ResponseWriter, r *http.Request, store func(context.Context, io.Reader) (any, error)) {
	for _, h := range []string{"Content-Type", "Idempotency-Key", "Content-Encoding"} {
		if len(r.Header.Values(h)) > 1 {
			writeError(w, http.StatusBadRequest, "invalid", h+" must be sent at most once")
			return
		}
	}
	// Stored bytes are exactly the bytes received; a coded body would hash and download differently.
	if ce := r.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Encoding is not supported for artifact uploads")
		return
	}
	// The server-wide timeouts suit JSON requests; an upload gets its own, larger bound.
	// Wrappers without deadline support keep the server-wide timeouts, which still bound the request.
	deadline := time.Now().Add(uploadTimeout)
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(deadline)
	rc.SetWriteDeadline(deadline.Add(30 * time.Second))
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	body := &uploadBody{r: r.Body}
	if r.ContentLength > a.arts.MaxBytes() {
		// Refuse a declared oversize body without reading it, after access has been checked.
		body.r = errReader{blobs.ErrTooLarge}
	}
	x, err := store(ctx, body)
	if err != nil && !errors.Is(err, core.ErrTooLarge) && (body.err != nil || ctx.Err() != nil) {
		// Nothing was recorded; the client can retry with the same Idempotency-Key.
		a.log.Info("artifact upload interrupted", "path", r.URL.Path, "err", err)
		writeError(w, http.StatusBadRequest, "invalid", "the upload was interrupted before the body was complete")
		return
	}
	a.respond(w, r, http.StatusCreated, x, err)
}

func (a *api) getArtifact(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r, "revision"); !ok {
		return
	}
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	x, err := a.arts.Get(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"), rev)
	a.respond(w, r, http.StatusOK, x, err)
}

func (a *api) deleteArtifact(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	a.respond(w, r, http.StatusNoContent, nil, a.arts.Delete(r.Context(), p, r.PathValue("project"), r.PathValue("artifact")))
}

// allArtifacts lists the artifacts of every project with who can open each one.
func (a *api) allArtifacts(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	list, err := a.arts.Pages(r.Context(), p)
	type entry struct {
		Artifact core.Artifact     `json:"artifact"`
		Project  string            `json:"project"`
		Page     core.ArtifactPage `json:"page"`
	}
	out := make([]entry, len(list))
	for i, e := range list {
		out[i] = entry{e.Artifact, e.Project, e.Page}
	}
	a.respond(w, r, http.StatusOK, map[string]any{"artifacts": out}, err)
}

func (a *api) listArtifacts(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	list, err := a.arts.List(r.Context(), p, r.PathValue("project"))
	a.respond(w, r, http.StatusOK, map[string]any{"artifacts": list}, err)
}

// resolveAttachment returns the artifact revision a Markdown attachment reference names in this project.
// Metadata only, like listArtifacts: bytes still come from /content.
func (a *api) resolveAttachment(w http.ResponseWriter, r *http.Request, p core.Principal) {
	q, ok := strictQuery(w, r, "ref")
	if !ok {
		return
	}
	x, err := a.arts.Resolve(r.Context(), p, r.PathValue("project"), q.Get("ref"))
	a.respond(w, r, http.StatusOK, x, err)
}

func (a *api) listArtifactRevisions(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	list, err := a.arts.Revisions(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"))
	a.respond(w, r, http.StatusOK, map[string]any{"revisions": list}, err)
}

func (a *api) artifactHistory(w http.ResponseWriter, r *http.Request, p core.Principal) {
	before, limit, ok := historyQuery(w, r)
	if !ok {
		return
	}
	list, err := a.arts.History(r.Context(), p, r.PathValue("project"), before, limit+1)
	out := map[string]any{"revisions": list}
	if len(list) > limit {
		last := list[limit-1]
		out["revisions"], out["next_before"] = list[:limit], core.HistoryCursor(last.CreatedAt, last.ID, last.Revision)
	}
	a.respond(w, r, http.StatusOK, out, err)
}

// artifactContent returns one revision's bytes as base64 inside JSON, so the application
// origin never serves artifact bytes a browser could render or execute. The kind and
// media type come from the content itself; the declared media type is never trusted.
func (a *api) artifactContent(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r, "revision"); !ok {
		return
	}
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	x, b, err := a.arts.Content(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"), rev)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	kind, mediaType := previewKind(b)
	if kind == "" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"this artifact is not text, PDF, a PNG, JPEG, GIF or WebP image, MP3, WAV or Ogg audio, or MP4 or WebM video; use a download grant")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": x, "kind": kind, "media_type": mediaType, "data": b})
}

// previewKind classifies content by its bytes: an allowed raster image, audio or video, a PDF, or valid UTF-8 text
// without NUL bytes (Markdown, HTML and SVG are text: shown as source). It returns "" for anything else.
func previewKind(b []byte) (kind, mediaType string) {
	if bytes.HasPrefix(b, []byte("%PDF-")) {
		return "pdf", "application/pdf"
	}
	switch t := http.DetectContentType(b); t {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return "image", t
	case "audio/mpeg", "audio/wave":
		return "audio", t
	case "application/ogg":
		return "audio", "audio/ogg"
	case "video/mp4", "video/webm":
		return "video", t
	}
	// An MP3 without an ID3 tag starts with an MPEG audio frame: 11 sync bits and a defined layer.
	if len(b) >= 4 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x06 != 0 {
		return "audio", "audio/mpeg"
	}
	if utf8.Valid(b) && bytes.IndexByte(b, 0) < 0 {
		return "text", "text/plain; charset=utf-8"
	}
	return "", ""
}

// issueGrant returns a short-lived link on the artifact origin. The link is a bearer
// capability, so it is never logged; the response is no-store like every API response.
func (a *api) issueGrant(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if a.grants == nil {
		writeError(w, http.StatusNotFound, "not_found", "artifact delivery is not enabled")
		return
	}
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	var in struct {
		Mode     delivery.Mode   `json:"mode"`
		Revision json.RawMessage `json:"revision"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	rev := 0
	if in.Revision != nil {
		if err := json.Unmarshal(in.Revision, &rev); err != nil || rev < 1 {
			writeError(w, http.StatusBadRequest, "invalid", "revision must be a positive integer")
			return
		}
	}
	g, err := a.grants.Issue(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"), rev, in.Mode)
	a.respond(w, r, http.StatusCreated, g, err)
}

// page answers with an artifact's page and, when the artifact origin is enabled, its address.
func (a *api) page(w http.ResponseWriter, r *http.Request, p core.ArtifactPage, err error) {
	out := struct {
		core.ArtifactPage
		URL string `json:"url,omitempty"`
	}{ArtifactPage: p}
	if a.grants != nil {
		out.URL = a.grants.PageURL(p.Key)
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *api) getPage(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	x, err := a.arts.Page(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"))
	a.page(w, r, x, err)
}

func (a *api) setPage(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if _, ok := strictQuery(w, r); !ok {
		return
	}
	var in core.ArtifactPage
	if !a.decode(w, r, &in) {
		return
	}
	x, err := a.arts.SetPage(r.Context(), p, r.PathValue("project"), r.PathValue("artifact"), in)
	a.page(w, r, x, err)
}

// artifactSignIn answers a sign-in started on the artifact origin: it hands the owner's
// session over, or sends the browser to the web view to sign in first and come back.
func (a *api) artifactSignIn(w http.ResponseWriter, r *http.Request) {
	if a.grants == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	state := r.URL.Query().Get("state")
	if check := a.signIn.Recheck(r); check != nil {
		if _, err := check(r.Context()); err == nil {
			if to, ok := a.grants.HandOff(check, state); ok {
				http.Redirect(w, r, to, http.StatusSeeOther)
				return
			}
		}
	}
	http.Redirect(w, r, "/sign-in#state="+url.QueryEscape(state), http.StatusSeeOther)
}

// strictQuery rejects unknown and repeated query parameters, so a typo or an ambiguous
// request never silently falls back to a default.
func strictQuery(w http.ResponseWriter, r *http.Request, allowed ...string) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid", "malformed query string")
		return nil, false
	}
	for name, vs := range q {
		switch {
		case !slices.Contains(allowed, name):
			writeError(w, http.StatusBadRequest, "invalid", "unknown query parameter "+strconv.Quote(name))
			return nil, false
		case len(vs) > 1:
			writeError(w, http.StatusBadRequest, "invalid", name+" must be given at most once")
			return nil, false
		}
	}
	return q, true
}

// uploadBody remembers a failed body read, so a broken upload is not reported as a server error.
type uploadBody struct {
	r   io.Reader
	err error
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, blobs.ErrTooLarge) {
		b.err = err
	}
	return n, err
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
