package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/artifactops"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
)

type exportFile struct {
	Format    string `json:"format"`
	ProjectID string `json:"project_id"`
	Objects   []struct {
		ObjectID   string            `json:"object_id"`
		Type       string            `json:"type"`
		Revision   int               `json:"revision"`
		Title      string            `json:"title"`
		Body       string            `json:"body"`
		Fields     map[string]string `json:"fields"`
		References []map[string]any  `json:"references"`
		Author     core.Author       `json:"author"`
	} `json:"objects"`
}

func fetch(t *testing.T, url string) (int, []byte) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	return res.StatusCode, must(io.ReadAll(res.Body))
}

// TestArtifactExport retrieves a result larger than 1 MiB by reference over real MCP:
// export pinned revisions, then fetch them through a grant on the artifact listener.
func TestArtifactExport(t *testing.T) {
	e := setupWith(t, 4<<20, true)
	ctx, o := e.ctx, e.owner
	proj := must(e.svc.CreateProject(ctx, o, "ax", "Export"))
	must(e.svc.CreateProject(ctx, o, "other", "Other"))
	// Five ~250 KiB documents make an export above 1 MiB; doc 0 gets a newer revision.
	var picks []map[string]any
	var docs []core.Object
	for i := range 5 {
		body := fmt.Sprintf("## Part %d\n\n", i) + strings.Repeat(fmt.Sprintf("line %d of the survey log\n", i), 250<<10/26)
		d := must(e.svc.CreateObject(ctx, o, "ax", "", core.Draft{Type: core.TypeDocument, Title: fmt.Sprintf("Log %d", i), Body: body}))
		docs = append(docs, d)
		picks = append(picks, map[string]any{"object_id": d.ID, "revision": 1})
	}
	must(e.svc.UpdateObject(ctx, o, "ax", docs[0].ID, "", 1, core.Draft{Title: "Log 0", Body: "rewritten"}))
	finding := must(e.svc.CreateObject(ctx, o, "ax", "", core.Draft{Type: core.TypeFinding, Title: "Drift confirmed",
		References: []core.RefInput{{ObjectID: docs[1].ID, Section: "Part 1"}}}))
	picks = append([]map[string]any{{"object_id": finding.ID, "revision": 1}}, picks...)
	note := must(e.svc.CreateObject(ctx, o, "ax", "", core.Draft{Type: core.TypeNote, Title: "Private", Body: "owner only"}))
	foreign := must(e.svc.CreateObject(ctx, o, "other", "", core.Draft{Type: core.TypeDocument, Title: "Elsewhere", Body: "x"}))

	a := e.connect("Client A")
	args := map[string]any{"project": "ax", "objects": picks, "idempotency_key": "export-1"}
	var ref artifactops.Ref
	text := ok(t, a, "execute", exec("artifacts.export", args), &ref)
	if ref.ProjectID != proj.ID || ref.ArtifactID == "" || ref.Revision != 1 || ref.Size <= 1<<20 || ref.Objects != 6 ||
		ref.MediaType != "application/json" || len(text) > 1024 || strings.Contains(text, "http") || strings.Contains(text, "current_revision") {
		t.Fatalf("export reference: %s", text)
	}
	if x := must(e.svc.GetObject(ctx, o, "ax", docs[0].ID, 0)); x.Revision != 2 {
		t.Fatal("setup: doc 0 should be at revision 2")
	}
	if arts, err := e.svc.ListObjects(ctx, o, "ax", "", false); err != nil || len(arts) != 7 {
		t.Fatalf("export must not create objects: %d %v", len(arts), err)
	}

	// The grant is the only place a URL appears; the download holds the pinned content.
	var g delivery.Grant
	ok(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": ref.ArtifactID, "revision": 1, "mode": "download"}), &g)
	if !strings.HasPrefix(g.URL, e.art.URL+"/g/") || g.Revision != 1 || g.Mode != delivery.Download {
		t.Fatalf("grant %+v", g)
	}
	status, raw := fetch(t, g.URL)
	if status != http.StatusOK || int64(len(raw)) != ref.Size {
		t.Fatalf("download: %d, %d bytes", status, len(raw))
	}
	var f exportFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Format != artifactops.Format || f.ProjectID != proj.ID || len(f.Objects) != 6 || f.Objects[0].ObjectID != finding.ID {
		t.Fatalf("export header %s %s %d", f.Format, f.ProjectID, len(f.Objects))
	}
	if d := f.Objects[1]; d.ObjectID != docs[0].ID || d.Revision != 1 || d.Body != docs[0].Body || d.Author.ID != o.ID {
		t.Fatalf("pinned revision 1 not exported: %s r%d", d.ObjectID, d.Revision)
	}
	if r := f.Objects[0].References; len(r) != 1 || r[0]["object_id"] != docs[1].ID || r[0]["revision"] != 1.0 || r[0]["section"] != "Part 1" || r[0]["current_revision"] != nil {
		t.Fatalf("references %v", r)
	}
	if strings.Contains(string(raw), "owner only") || strings.Contains(string(raw), "current_revision") {
		t.Fatal("export leaks private or volatile data")
	}
	if x := must(e.svc.ListRevisions(ctx, o, "ax", docs[0].ID)); len(x) != 2 {
		t.Fatal("export changed object history")
	}

	// A retry after newer revisions appear returns the original artifact unchanged.
	must(e.svc.UpdateObject(ctx, o, "ax", docs[1].ID, "", 1, core.Draft{Title: "Log 1", Body: "newer"}))
	if again := ok(t, a, "execute", exec("artifacts.export", args), nil); again != text {
		t.Fatalf("retry changed the result:\n%s\n%s", text, again)
	}
	args2 := map[string]any{"project": "ax", "objects": picks[:2], "idempotency_key": "export-1"}
	fails(t, a, "execute", exec("artifacts.export", args2), "conflict:")

	// Preview of a small export; revision 0, private notes, foreign and bad selections fail.
	var small artifactops.Ref
	ok(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "idempotency_key": "small",
		"objects": []map[string]any{{"object_id": finding.ID, "revision": 1}}}), &small)
	ok(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": small.ArtifactID, "revision": 1, "mode": "preview"}), &g)
	if status, page := fetch(t, g.URL); status != http.StatusOK || !strings.Contains(string(page), "Drift confirmed") {
		t.Fatalf("preview %d", status)
	}
	sel := func(id string, rev int) map[string]any {
		return map[string]any{"project": "ax", "idempotency_key": "bad-" + id, "objects": []map[string]any{{"object_id": id, "revision": rev}}}
	}
	fails(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": ref.ArtifactID, "revision": 0, "mode": "download"}), "invalid:")
	fails(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": ref.ArtifactID, "revision": 2, "mode": "download"}), "not_found:")
	fails(t, a, "execute", exec("artifacts.export", sel(note.ID, 1)), "not_found:")
	fails(t, a, "execute", exec("artifacts.export", sel(foreign.ID, 1)), "not_found:")
	fails(t, a, "execute", exec("artifacts.export", sel(docs[0].ID, 0)), "invalid:")
	fails(t, a, "execute", exec("artifacts.export", sel(docs[0].ID, 3)), "not_found:")
	fails(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "objects": picks[:1]}), "invalid:")
	fails(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "objects": []any{}, "idempotency_key": "none"}), "invalid:")
	fails(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "idempotency_key": "dup",
		"objects": []map[string]any{picks[1], picks[1]}}), "invalid:")
	many := make([]map[string]any, artifactops.MaxSelection+1)
	for i := range many {
		many[i] = map[string]any{"object_id": docs[0].ID, "revision": i + 1}
	}
	fails(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "objects": many, "idempotency_key": "many"}), "invalid:")
	// The owner sees the note but still cannot export it.
	ow := e.connect("owner")
	fails(t, ow, "execute", exec("artifacts.export", sel(note.ID, 1)), "invalid:")

	// Read-only access stops exports; revoking the token also stops outstanding links.
	ok(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": ref.ArtifactID, "revision": 1, "mode": "download"}), &g)
	if err := e.svc.SetClientAccess(ctx, o, e.a.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	fails(t, a, "execute", exec("artifacts.export", map[string]any{"project": "ax", "objects": picks[:1], "idempotency_key": "after"}), "forbidden:")
	ok(t, a, "execute", exec("artifacts.grant", map[string]any{"project": "ax", "artifact_id": ref.ArtifactID, "revision": 1, "mode": "download"}), &g)
	if err := e.svc.RevokeClient(ctx, o, e.a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "execute", Arguments: exec("artifacts.export", args)}); err == nil {
		t.Fatal("revoked client still exports")
	}
	if status, _ := fetch(t, g.URL); status != http.StatusNotFound {
		t.Fatalf("link after revocation: %d", status)
	}
}

// TestArtifactExportLimits covers the configured size limit and a disabled artifact listener.
func TestArtifactExportLimits(t *testing.T) {
	e := setupWith(t, 300<<10, false)
	ctx, o := e.ctx, e.owner
	must(e.svc.CreateProject(ctx, o, "lim", "Limits"))
	var picks []map[string]any
	for i := range 2 {
		d := must(e.svc.CreateObject(ctx, o, "lim", "", core.Draft{Type: core.TypeDocument, Title: fmt.Sprint("Big ", i), Body: strings.Repeat("x", 200<<10)}))
		picks = append(picks, map[string]any{"object_id": d.ID, "revision": 1})
	}
	ow := e.connect("owner")
	fails(t, ow, "execute", exec("artifacts.export", map[string]any{"project": "lim", "objects": picks, "idempotency_key": "big"}), "too_large:")
	var ref artifactops.Ref
	ok(t, ow, "execute", exec("artifacts.export", map[string]any{"project": "lim", "objects": picks[:1], "idempotency_key": "one"}), &ref)
	fails(t, ow, "execute", exec("artifacts.grant", map[string]any{"project": "lim", "artifact_id": ref.ArtifactID, "revision": 1, "mode": "download"}), "not_found:")
}

// TestArtifactMetadata lists and reads artifact metadata over MCP: pages are bounded,
// no bytes or links appear, artifacts stay in their project and a revocation applies at once.
func TestArtifactMetadata(t *testing.T) {
	e := setup(t)
	ctx, o := e.ctx, e.owner
	must(e.svc.CreateProject(ctx, o, "meta", "Metadata"))
	must(e.svc.CreateProject(ctx, o, "hidden", "Hidden"))
	var ids []string
	for i := range 3 {
		x := must(e.arts.Create(ctx, o, "meta", "", core.ArtifactInput{Filename: fmt.Sprintf("f%d.txt", i), MediaType: "text/plain"},
			strings.NewReader("secret body "+fmt.Sprint(i))))
		ids = append(ids, x.ID)
	}
	must(e.arts.Update(ctx, o, "meta", ids[0], "", 1, core.ArtifactInput{Filename: "f0.txt"}, strings.NewReader("v2")))
	foreign := must(e.arts.Create(ctx, o, "hidden", "", core.ArtifactInput{Filename: "x.txt"}, strings.NewReader("x")))

	a := e.connect("Client A")
	type page struct {
		Artifacts  []core.Artifact `json:"artifacts"`
		NextOffset int             `json:"next_offset"`
	}
	var p1, p2 page
	text := ok(t, a, "execute", exec("artifacts.list", map[string]any{"project": "meta", "limit": 2}), &p1)
	if len(p1.Artifacts) != 2 || p1.NextOffset != 2 || p1.Artifacts[0].ID != ids[0] || p1.Artifacts[0].Revision != 2 ||
		strings.Contains(text, "secret body") || strings.Contains(text, "http") {
		t.Fatalf("first page: %s", text)
	}
	ok(t, a, "execute", exec("artifacts.list", map[string]any{"project": "meta", "offset": 2, "limit": 2}), &p2)
	if len(p2.Artifacts) != 1 || p2.NextOffset != 0 {
		t.Fatalf("second page: %+v", p2)
	}
	fails(t, a, "execute", exec("artifacts.list", map[string]any{"project": "meta", "limit": artifactops.MaxListLimit + 1}), "invalid:")

	var x core.Artifact
	ok(t, a, "execute", exec("artifacts.get", map[string]any{"project": "meta", "artifact_id": ids[0], "revision": 1}), &x)
	if x.Revision != 1 || x.CurrentRevision != 2 || x.Filename != "f0.txt" || x.DeclaredMediaType != "text/plain" || x.Author.ID != o.ID {
		t.Fatalf("get: %+v", x)
	}
	fails(t, a, "execute", exec("artifacts.get", map[string]any{"project": "meta", "artifact_id": foreign.ID}), "not_found:")
	fails(t, a, "execute", exec("artifacts.get", map[string]any{"project": "meta", "artifact_id": ids[0], "revision": 3}), "not_found:")
	fails(t, a, "execute", exec("artifacts.get", map[string]any{"project": "meta"}), "invalid:")
}

// TestArtifactPublish stores inline text and an uploaded file over MCP, revises it at the
// same page address, and refuses clients that may only read.
func TestArtifactPublish(t *testing.T) {
	e := setupWith(t, 2<<20, true)
	ctx, o := e.ctx, e.owner
	must(e.svc.CreateProject(ctx, o, "scratch", "Scratch"))
	a := e.connect("Client A")
	put := func(url, body string) (int, artifactops.Stored) {
		t.Helper()
		res := must(http.DefaultClient.Do(must(http.NewRequest("PUT", url, strings.NewReader(body)))))
		defer res.Body.Close()
		var s artifactops.Stored
		json.NewDecoder(res.Body).Decode(&s)
		return res.StatusCode, s
	}

	// Inline text, private by default; a retry with the key changes nothing.
	args := map[string]any{"project": "scratch", "filename": "plan.html", "content": "<h1>Plan</h1>", "title": "The plan", "idempotency_key": "k"}
	var s, again artifactops.Stored
	ok(t, a, "execute", exec("artifacts.write", args), &s)
	ok(t, a, "execute", exec("artifacts.write", args), &again)
	if s != again || s.Revision != 1 || !strings.HasPrefix(s.MediaType, "text/html") || s.Page.Visibility != "private" || s.Page.Title != "The plan" {
		t.Fatalf("write %+v, again %+v", s, again)
	}
	if status, _ := fetch(t, s.Page.URL); status != http.StatusNotFound {
		t.Fatalf("a private page opened: %d", status)
	}

	// A file above the 1 MiB request limit goes through a link, as a revision at the same address.
	big := strings.Repeat("<p>survey</p>", 120000)
	up := map[string]any{"project": "scratch", "filename": "plan.html", "artifact_id": s.ArtifactID, "expected_revision": 1, "visibility": "unlisted"}
	var link artifactops.Upload
	ok(t, a, "execute", exec("artifacts.upload", up), &link)
	if !strings.HasPrefix(link.URL, e.srv.URL+artifactops.UploadPath) || !strings.Contains(link.Command, link.URL) || link.MaxBytes != 2<<20 {
		t.Fatalf("link %+v", link)
	}
	status, s2 := put(link.URL, big)
	if status != http.StatusCreated || s2.ArtifactID != s.ArtifactID || s2.Revision != 2 || s2.Page.URL != s.Page.URL || s2.Page.Title != "The plan" || s2.Page.Visibility != "unlisted" {
		t.Fatalf("upload %d %+v", status, s2)
	}
	if status, retry := put(link.URL, big); status != http.StatusCreated || retry != s2 {
		t.Fatalf("retry %d %+v", status, retry)
	}
	if status, _ := put(link.URL, "other"); status != http.StatusConflict {
		t.Fatalf("a link stored two files: %d", status)
	}
	if status, body := fetch(t, s.Page.URL); status != http.StatusOK || string(body) != big {
		t.Fatalf("page %d, %d bytes", status, len(body))
	}
	if status, _ := put(e.srv.URL+artifactops.UploadPath+"nothing", "x"); status != http.StatusNotFound {
		t.Fatalf("unknown link: %d", status)
	}
	for _, x := range must(e.arts.Revisions(ctx, o, "scratch", s.ArtifactID)) {
		if x.Author.ID != e.a.ID {
			t.Fatalf("author %+v", x.Author)
		}
	}

	// Too large stores nothing and leaves the link usable.
	delete(up, "artifact_id")
	delete(up, "expected_revision")
	ok(t, a, "execute", exec("artifacts.upload", up), &link)
	if status, _ := put(link.URL, strings.Repeat("x", 2<<20+1)); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d", status)
	}
	if status, _ := put(link.URL, "fits"); status != http.StatusCreated {
		t.Fatalf("after too large: %d", status)
	}

	var page artifactops.Page
	ok(t, a, "execute", exec("artifacts.page", map[string]any{"project": "scratch", "artifact_id": s.ArtifactID}), &page)
	if page != s2.Page {
		t.Fatalf("page %+v", page)
	}
	ok(t, a, "execute", exec("artifacts.page", map[string]any{"project": "scratch", "artifact_id": s.ArtifactID, "visibility": "private", "title": ""}), &page)
	if page.Visibility != "private" || page.Title != "" {
		t.Fatalf("page after the change %+v", page)
	}
	if status, _ := fetch(t, s.Page.URL); status != http.StatusNotFound {
		t.Fatalf("a page made private still opens: %d", status)
	}

	for name, bad := range map[string]map[string]any{
		"folder":             {"filename": "a/b.html"},
		"visibility":         {"visibility": "open"},
		"revision only":      {"expected_revision": 1},
		"artifact only":      {"artifact_id": s.ArtifactID},
		"negative":           {"artifact_id": s.ArtifactID, "expected_revision": -1},
		"another's artifact": {"artifact_id": "nope", "expected_revision": 1},
	} {
		in := map[string]any{"project": "scratch", "filename": "x.txt"}
		for k, v := range bad {
			in[k] = v
		}
		want := "invalid:"
		if name == "another's artifact" {
			want = "not_found:"
		}
		fails(t, a, "execute", exec("artifacts.upload", in), want)
	}

	// Losing write access stops the links already issued, and new ones.
	ok(t, a, "execute", exec("artifacts.upload", up), &link)
	if err := e.svc.SetClientAccess(ctx, o, e.a.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	if status, _ := put(link.URL, "late"); status != http.StatusForbidden {
		t.Fatalf("link after losing access: %d", status)
	}
	for _, op := range []string{"artifacts.write", "artifacts.upload"} {
		in := map[string]any{"project": "scratch", "filename": "x.txt"}
		if op == "artifacts.write" {
			in["content"] = "x"
		}
		fails(t, a, "execute", exec(op, in), "forbidden:")
	}
	fails(t, a, "execute", exec("artifacts.page", map[string]any{"project": "scratch", "artifact_id": s.ArtifactID}), "forbidden:")
}

// Repeating a write or an upload answers with the page as the owner has left it since.
func TestArtifactRetryKeepsPagePrivate(t *testing.T) {
	e := setupWith(t, 2<<20, true)
	must(e.svc.CreateProject(e.ctx, e.owner, "scratch", "Scratch"))
	a := e.connect("Client A")
	in := map[string]any{"project": "scratch", "filename": "x.txt", "visibility": "unlisted", "title": "X"}
	var link artifactops.Upload
	ok(t, a, "execute", exec("artifacts.upload", in), &link)
	in["content"], in["idempotency_key"] = "x", "k"
	for name, store := range map[string]func() artifactops.Stored{
		"write": func() (s artifactops.Stored) {
			ok(t, a, "execute", exec("artifacts.write", in), &s)
			return s
		},
		"upload": func() (s artifactops.Stored) {
			res := must(http.DefaultClient.Do(must(http.NewRequest("PUT", link.URL, strings.NewReader("x")))))
			defer res.Body.Close()
			if err := json.NewDecoder(res.Body).Decode(&s); err != nil || res.StatusCode != http.StatusCreated {
				t.Fatalf("upload %d: %v", res.StatusCode, err)
			}
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := store()
			if s.Page.Visibility != "unlisted" || s.Page.Title != "X" {
				t.Fatalf("page %+v", s.Page)
			}
			must(e.arts.SetPage(e.ctx, e.owner, "scratch", s.ArtifactID, core.ArtifactPage{Visibility: core.PagePrivate}))
			want := s
			want.Page.Visibility, want.Page.Title = "private", ""
			if again := store(); again != want {
				t.Fatalf("retry %+v, want %+v", again, want)
			}
			if status, _ := fetch(t, s.Page.URL); status != http.StatusNotFound {
				t.Fatalf("a retry opened a private page: %d", status)
			}
		})
	}
}

// Without a public address there are no upload links, and inline text still works.
func TestArtifactPublishWithoutAddress(t *testing.T) {
	e := setup(t)
	must(e.svc.CreateProject(e.ctx, e.owner, "scratch", "Scratch"))
	a := e.connect("Client A")
	fails(t, a, "execute", exec("artifacts.upload", map[string]any{"project": "scratch", "filename": "x.txt"}), "not_found:")
	var s artifactops.Stored
	ok(t, a, "execute", exec("artifacts.write", map[string]any{"project": "scratch", "filename": "x.txt", "content": "x"}), &s)
	if s.Page.URL != "" || s.Size != 1 {
		t.Fatalf("stored %+v", s)
	}
}
