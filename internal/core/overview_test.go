package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOverview(t *testing.T) {
	f := setupArtifacts(t)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f.svc.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	ctx, o := f.ctx, f.owner

	doc := must(f.svc.CreateObject(ctx, o, "alpha", "", Draft{Type: TypeDocument, Title: "Gauge review", Body: "## Findings\n\nDrift."}))
	dec := must(f.svc.CreateObject(ctx, o, "alpha", "", Draft{Type: TypeDecision, Title: "Replace G-7",
		References: []RefInput{{ObjectID: doc.ID, Section: "Findings"}}}))
	must(f.svc.UpdateObject(ctx, o, "alpha", doc.ID, "", 1, Draft{Title: "Gauge review", Body: "## Findings\n\nMore drift."}))
	note := must(f.svc.CreateObject(ctx, o, "alpha", "", Draft{Type: TypeNote, Title: "Private", References: []RefInput{{ObjectID: doc.ID}}}))
	art := must(f.art.Create(ctx, f.a, "alpha", "", ArtifactInput{Filename: "tides.csv"}, strings.NewReader("a,b\n")))
	cv := must(f.svc.CreateCanvas(ctx, o, "alpha", "", TypeDocument, "Map", Canvas{Version: 1, Elements: []CanvasElement{
		{ID: "c", Kind: KindCard, Width: 10, Height: 10, ObjectID: doc.ID},
		{ID: "i", Kind: KindImage, Width: 10, Height: 10, ArtifactID: art.ID},
		{ID: "j", Kind: KindImage, Width: 10, Height: 10, ArtifactID: art.ID},
	}}))
	// gone is removed after cite cites it: neither it nor the edge to it appears.
	gone := must(f.svc.CreateObject(ctx, o, "alpha", "", Draft{Type: TypeFinding, Title: "Gone"}))
	cite := must(f.svc.CreateObject(ctx, o, "alpha", "", Draft{Type: TypeHandoff, Title: "Cites gone", Fields: map[string]string{"next_action": "Check"}, References: []RefInput{{ObjectID: gone.ID}}}))
	must(f.svc.UndoObject(ctx, o, "alpha", gone.ID, "", 1))
	beta := must(f.svc.CreateObject(ctx, o, "beta", "", Draft{Type: TypeFinding, Title: "Beta finding"}))
	g := must(f.svc.CreateGlobal(ctx, o, "", GlobalDraft{Kind: GlobalContext, Title: "Answer in Spanish", Body: "secret body"}))
	gr := must(f.svc.CreateGlobal(ctx, o, "", GlobalDraft{Kind: GlobalFinding, Title: "Removed"}))
	must(f.svc.RemoveGlobal(ctx, o, gr.ID, "", 1))

	ov := must(f.svc.Overview(ctx, o, "", 0))
	ids := func(ov Overview) (s []string) {
		for _, n := range ov.Nodes {
			s = append(s, n.ID)
		}
		return s
	}
	// Newest first; removed objects and global entries are left out.
	want := []string{g.ID, beta.ID, cite.ID, cv.ID, art.ID, note.ID, doc.ID, dec.ID}
	if got := ids(ov); !slices.Equal(got, want) || ov.Truncated || ov.Limit != OverviewDefaultLimit || ov.ProjectID != "" {
		t.Fatalf("nodes %v, want %v (truncated %v)", got, want, ov.Truncated)
	}
	if n := ov.Nodes[0]; n.Kind != "global" || n.Type != GlobalContext || n.ProjectID != "" || n.Revision != 1 {
		t.Fatalf("global node %+v", n)
	}
	if n := ov.Nodes[3]; n.Kind != "object" || n.Format != "canvas" || n.ProjectID != f.p.ID || n.Title != "Map" {
		t.Fatalf("canvas node %+v", n)
	}
	if n := ov.Nodes[4]; n.Kind != "artifact" || n.Title != "tides.csv" || n.Type != "" || n.MediaType == "" {
		t.Fatalf("artifact node %+v", n)
	}
	if n := ov.Nodes[6]; n.Revision != 2 || n.Type != TypeDocument || n.Format != "markdown" {
		t.Fatalf("document node %+v", n)
	}
	var edges []string
	for _, e := range ov.Edges {
		edges = append(edges, fmt.Sprintf("%s>%s %s r%d %s %v", e.From, e.To, e.Kind, e.Revision, e.Section, e.Outdated))
	}
	wantEdges := []string{
		fmt.Sprintf("%s>%s image r1  false", cv.ID, art.ID), // two images of one artifact make one edge
		fmt.Sprintf("%s>%s reference r2  false", cv.ID, doc.ID),
		fmt.Sprintf("%s>%s reference r1 Findings true", dec.ID, doc.ID),
		fmt.Sprintf("%s>%s reference r2  false", note.ID, doc.ID),
	}
	slices.Sort(wantEdges)
	if slices.Sort(edges); !slices.Equal(edges, wantEdges) || ov.EdgesTruncated {
		t.Fatalf("edges\n%v\nwant\n%v", strings.Join(edges, "\n"), strings.Join(wantEdges, "\n"))
	}

	// A focus covers one project and drops global memory.
	if ov := must(f.svc.Overview(ctx, o, "beta", 0)); !slices.Equal(ids(ov), []string{beta.ID}) || ov.ProjectID != f.q.ID || len(ov.Edges) != 0 {
		t.Fatalf("beta focus %+v", ov)
	}
	// Truncation keeps the newest nodes and only edges between them.
	ov = must(f.svc.Overview(ctx, o, "alpha", 3))
	if !slices.Equal(ids(ov), []string{cite.ID, cv.ID, art.ID}) || !ov.Truncated || len(ov.Edges) != 1 || ov.Edges[0].Kind != "image" {
		t.Fatalf("truncated %+v", ov)
	}
	if ov := must(f.svc.Overview(ctx, o, "alpha", 6)); ov.Truncated || len(ov.Nodes) != 6 {
		t.Fatalf("exact limit %+v", ov)
	}

	_, err := f.svc.Overview(ctx, f.a, "", 0)
	wantErr(t, err, ErrForbidden)
	if err := f.svc.SetClientAccess(ctx, o, f.a.ID, AccessFull); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Overview(ctx, f.a, "alpha", 0)
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.Overview(ctx, o, "missing", 0)
	wantErr(t, err, ErrNotFound)
	for _, n := range []int{-1, OverviewMaxLimit + 1} {
		_, err = f.svc.Overview(ctx, o, "", n)
		wantErr(t, err, ErrInvalid)
	}
	if ov := must(f.svc.Overview(ctx, o, "", OverviewMaxLimit)); len(ov.Nodes) != 8 {
		t.Fatalf("max limit %d nodes", len(ov.Nodes))
	}
}
