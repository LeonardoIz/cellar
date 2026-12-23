package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestArtifactCitations(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	noErr(t, e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessFull))
	upload := func(project, name, content string) Artifact {
		return must(e.art.Create(ctx, e.owner, project, "", ArtifactInput{Filename: name, MediaType: "text/csv"}, strings.NewReader(content)))
	}
	data := upload("alpha", "data.csv", "1")
	elsewhere := upload("beta", "other.csv", "2")
	cite := func(id string, rev int) []ArtifactRefInput {
		return []ArtifactRefInput{{ArtifactID: id, Revision: rev}}
	}
	create := func(actor Principal, typ, title string, a []ArtifactRefInput) (Object, error) {
		return e.svc.CreateObject(ctx, actor, "alpha", "", Draft{Type: typ, Title: title, Artifacts: a})
	}

	for name, bad := range map[string][]ArtifactRefInput{
		"another project": cite(elsewhere.ID, 0),
		"no revision":     cite(data.ID, 2),
		"negative":        cite(data.ID, -1),
		"twice":           {{ArtifactID: data.ID}, {ArtifactID: data.ID, Revision: 1}},
		"too many":        make([]ArtifactRefInput, maxArtifactRefs+1),
	} {
		if _, err := create(e.a, TypeFinding, name, bad); err == nil {
			t.Fatalf("%s: accepted", name)
		} else {
			wantErr(t, err, ErrInvalid)
		}
	}
	_, err := e.svc.CreateObject(ctx, e.a, "alpha", "", Draft{Type: TypeDocument, Title: "Board",
		Fields: map[string]string{FieldCanvas: `{"version":1,"elements":[]}`}, Artifacts: cite(data.ID, 0)})
	wantErr(t, err, ErrInvalid)

	doc := must(create(e.a, TypeDocument, "Report", cite(data.ID, 0)))
	want := ArtifactReference{ArtifactID: data.ID, Filename: "data.csv", MediaType: "text/csv", CitedRevision: 1, CurrentRevision: 1}
	if !slices.Equal(doc.Artifacts, []ArtifactReference{want}) || len(doc.References) != 0 {
		t.Fatalf("created %+v", doc.Artifacts)
	}
	note := must(create(e.owner, TypeNote, "Private", cite(data.ID, 1)))
	board := must(e.svc.CreateCanvas(ctx, e.a, "alpha", "", TypeDocument, "Board", Canvas{Version: 1, Elements: []CanvasElement{
		{ID: "i", Kind: KindImage, Width: 1, Height: 1, ArtifactID: data.ID}}}))
	must(e.art.Update(ctx, e.owner, "alpha", data.ID, "", 1, ArtifactInput{Filename: "data-v2.csv"}, strings.NewReader("3")))
	want.CurrentRevision, want.Outdated = 2, true
	if got := must(e.svc.GetObject(ctx, e.a, "alpha", doc.ID, 0)).Artifacts; !slices.Equal(got, []ArtifactReference{want}) {
		t.Fatalf("outdated %+v", got)
	}

	cited := func(actor Principal) []string {
		var ids []string
		for _, c := range must(e.svc.ArtifactCitations(ctx, actor, "alpha", data.ID, "", 10)) {
			if c.CitedRevision != 1 || !c.Outdated {
				t.Fatalf("citation %+v", c)
			}
			ids = append(ids, c.ObjectID)
		}
		return ids
	}
	if got := cited(e.a); !slices.Equal(got, []string{doc.ID, board.ID}) {
		t.Fatalf("a client sees %v", got)
	}
	if got := cited(e.owner); !slices.Equal(got, []string{doc.ID, note.ID, board.ID}) {
		t.Fatalf("the owner sees %v", got)
	}
	if page := must(e.svc.ArtifactCitations(ctx, e.a, "alpha", data.ID, doc.ID, 1)); len(page) != 1 || page[0].ObjectID != board.ID {
		t.Fatalf("page %+v", page)
	}
	_, err = e.svc.ArtifactCitations(ctx, e.a, "alpha", elsewhere.ID, "", 10)
	wantErr(t, err, ErrNotFound)

	edges := must(e.svc.Overview(ctx, e.owner, "alpha", 0)).Edges
	if !slices.Contains(edges, OverviewEdge{From: doc.ID, To: data.ID, Kind: "reference", Revision: 1, Outdated: true}) {
		t.Fatalf("edges %+v", edges)
	}
	var res ContextResult
	raw := must(e.svc.Context(ctx, e.a, "alpha", "", 0))
	noErr(t, json.Unmarshal(raw, &res))
	if len(res.Documents) == 0 || !strings.Contains(string(raw), `"filename":"data.csv"`) || res.Tokens != CountTokens(string(raw)) {
		t.Fatalf("context %s", raw)
	}

	// The next revision keeps only what it lists.
	second := must(e.svc.UpdateObject(ctx, e.a, "alpha", doc.ID, "", 1, Draft{Title: "Report", Artifacts: cite(data.ID, 0)}))
	if second.Artifacts[0].CitedRevision != 2 || second.Artifacts[0].Filename != "data-v2.csv" {
		t.Fatalf("pinned %+v", second.Artifacts)
	}
	third := must(e.svc.UpdateObject(ctx, e.a, "alpha", doc.ID, "", 2, Draft{Title: "Report"}))
	if third.Artifacts != nil {
		t.Fatalf("cleared %+v", third.Artifacts)
	}
	if got := must(e.svc.UndoObject(ctx, e.owner, "alpha", doc.ID, "", 3)); len(got.Artifacts) != 1 || got.Artifacts[0].CitedRevision != 2 {
		t.Fatalf("undone %+v", got.Artifacts)
	}
	if got := must(e.svc.RestoreRevision(ctx, e.a, "alpha", doc.ID, "", 4, 1)); len(got.Artifacts) != 1 || got.Artifacts[0].CitedRevision != 1 {
		t.Fatalf("restored %+v", got.Artifacts)
	}

	// In the trash and then deleted for good: saving keeps what the entry already cites, and nothing new cites it.
	for i, purge := range []bool{false, true} {
		rev := 5 + i
		if purge {
			noErr(t, e.svc.Purge(ctx, e.owner, data.ID))
		} else {
			noErr(t, e.art.Delete(ctx, e.owner, "alpha", data.ID))
		}
		// r2 is cited only by an earlier revision.
		got := must(e.svc.UpdateObject(ctx, e.a, "alpha", doc.ID, "", rev, Draft{Title: "Report",
			Artifacts: []ArtifactRefInput{{ArtifactID: data.ID, Revision: 1}, {ArtifactID: data.ID, Revision: 2}}}))
		a := got.Artifacts[0]
		if len(got.Artifacts) != 2 || a.Filename != "data.csv" || !a.Removed || a.Purged != purge || got.Artifacts[1].Filename != "data-v2.csv" {
			t.Fatalf("purge %v: %+v", purge, got.Artifacts)
		}
		for _, bad := range [][]ArtifactRefInput{cite(data.ID, 0), cite(data.ID, 3)} {
			_, err := e.svc.UpdateObject(ctx, e.a, "alpha", doc.ID, "", rev+1, Draft{Title: "Report", Artifacts: bad})
			wantErr(t, err, ErrInvalid)
		}
		_, err := create(e.a, TypeFinding, "New", cite(data.ID, 1))
		wantErr(t, err, ErrInvalid)
		_, err = e.svc.ArtifactCitations(ctx, e.a, "alpha", data.ID, "", 10)
		wantErr(t, err, ErrNotFound)
	}

	// Deleting an entry for good, or its project, takes its citations along.
	kept := upload("alpha", "kept.csv", "4")
	other := must(create(e.a, TypeFinding, "Other", cite(kept.ID, 0)))
	before := e.count(t, "artifact_refs")
	must(e.svc.DeleteObject(ctx, e.a, "alpha", other.ID, "", 1))
	noErr(t, e.svc.Purge(ctx, e.owner, other.ID))
	if n := e.count(t, "artifact_refs"); n != before-1 {
		t.Fatalf("%d citations, had %d", n, before)
	}
	noErr(t, e.svc.DeleteProject(ctx, e.owner, "alpha"))
	noErr(t, e.svc.Purge(ctx, e.owner, e.p.ID))
	if n := e.count(t, "artifact_refs"); n != 0 {
		t.Fatalf("%d citations left", n)
	}
}
