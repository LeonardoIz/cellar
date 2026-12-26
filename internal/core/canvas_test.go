package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func box(id, kind, text string) CanvasElement {
	return CanvasElement{ID: id, Kind: kind, Width: 100, Height: 50, Text: text}
}

func TestCanvasValidation(t *testing.T) {
	ok := func(es ...CanvasElement) Canvas { return Canvas{Version: 1, Elements: es} }
	shape := box("s", KindShape, "")
	shape.Shape = "ellipse"
	if err := ok(box("t", KindText, "x"), shape, CanvasElement{ID: "a", Kind: KindArrow, From: "t", To: "s"}).validate(); err != nil {
		t.Fatal(err)
	}
	child := box("c", KindSticky, "")
	child.Parent = "t"
	colored := box("t", KindText, "")
	colored.Color = "#ff0000"
	nested := box("g2", KindGroup, "")
	nested.Parent = "g"
	arrowGeometry := CanvasElement{ID: "a", Kind: KindArrow, From: "t", To: "u", X: 5}
	cardOnText := box("t", KindText, "")
	cardOnText.ObjectID = "x"
	arrow := func(set func(*CanvasElement)) Canvas {
		a := CanvasElement{ID: "a", Kind: KindArrow, From: "t", To: "u"}
		set(&a)
		return ok(box("t", KindText, ""), box("u", KindText, ""), a)
	}
	if err := arrow(func(a *CanvasElement) { a.FromSide, a.ToSide, a.FromEnd, a.ToEnd = "top", "left", "arrow", "none" }).validate(); err != nil {
		t.Fatal(err)
	}
	sided := box("t", KindText, "")
	sided.FromSide = "top"
	for name, c := range map[string]Canvas{
		"bad side":       arrow(func(a *CanvasElement) { a.ToSide = "middle" }),
		"bad end":        arrow(func(a *CanvasElement) { a.FromEnd = "dot" }),
		"side on text":   ok(sided),
		"version":        {Version: 2},
		"duplicate id":   ok(box("t", KindText, ""), box("t", KindSticky, "")),
		"bad id":         ok(box("a b", KindText, "")),
		"unknown kind":   ok(box("t", "html", "")),
		"no size":        ok(CanvasElement{ID: "t", Kind: KindText}),
		"far away":       ok(CanvasElement{ID: "t", Kind: KindText, Width: 1, Height: 1, X: 2e6}),
		"css color":      ok(colored),
		"bad shape":      ok(box("s", KindShape, "")),
		"parent not grp": ok(box("t", KindText, ""), child),
		"nested group":   ok(box("g", KindGroup, ""), nested),
		"dangling arrow": ok(box("t", KindText, ""), CanvasElement{ID: "a", Kind: KindArrow, From: "t", To: "gone"}),
		"self arrow":     ok(box("t", KindText, ""), CanvasElement{ID: "a", Kind: KindArrow, From: "t", To: "t"}),
		"arrow geometry": ok(box("t", KindText, ""), box("u", KindText, ""), arrowGeometry),
		"foreign attr":   ok(cardOnText),
		"image no id":    ok(box("i", KindImage, "")),
		"long text":      ok(box("t", KindText, strings.Repeat("x", maxCanvasText+1))),
	} {
		if err := c.validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, raw := range []string{`{"version":1,"elements":[],"script":"x"}`, `{"version":1,"elements":[{"id":"t","kind":"text","width":1,"height":1,"href":"https://x"}]}`, `{"version":1,"elements":[]} {}`} {
		if _, err := ParseCanvas(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestCanvasLifecycle(t *testing.T) {
	f, report := harbor(t)
	note := must(f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", Draft{Type: TypeNote, Title: "Private", Body: "secret-note-body"}))
	card := box("card", KindCard, "")
	card.ObjectID, card.Section = report.ID, "Findings"
	c := Canvas{Version: 1, Elements: []CanvasElement{box("g", KindGroup, "Gauge cluster"), box("s", KindSticky, "Drift zebrafinch"), card,
		{ID: "a", Kind: KindArrow, From: "s", To: "card"}}}

	// Clients may create shared canvases, never private ones, and a shared canvas cannot cite a note.
	_, err := f.svc.CreateCanvas(f.ctx, f.a, "harbor-survey", "", TypeNote, "Mine", c)
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.CreateCanvas(f.ctx, f.a, "harbor-survey", "", TypeFinding, "Wrong type", c)
	wantErr(t, err, ErrInvalid)
	bad := c
	bad.Elements = append([]CanvasElement{{ID: "n", Kind: KindCard, Width: 1, Height: 1, ObjectID: note.ID}}, c.Elements...)
	_, err = f.svc.CreateCanvas(f.ctx, f.owner, "harbor-survey", "", "", "Leaky", bad)
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.CreateCanvas(f.ctx, f.owner, "harbor-survey", "", "", "No image", Canvas{Version: 1,
		Elements: []CanvasElement{{ID: "i", Kind: KindImage, Width: 1, Height: 1, ArtifactID: "missing"}}})
	wantErr(t, err, ErrInvalid)

	cv := must(f.svc.CreateCanvas(f.ctx, f.a, "harbor-survey", "cv-1", "", "Evidence map", c))
	if cv.Format != FormatCanvas || cv.Body != "Gauge cluster\n\nDrift zebrafinch" || len(cv.Fields) != 0 ||
		cv.Canvas.Elements[2].Revision != report.Revision || len(cv.References) != 1 || cv.References[0].Section != "Findings" {
		t.Fatalf("created %+v", cv)
	}
	if again := must(f.svc.CreateCanvas(f.ctx, f.a, "harbor-survey", "cv-1", "", "Evidence map", c)); again.ID != cv.ID {
		t.Fatal("idempotent create made a second canvas")
	}
	private := must(f.svc.CreateCanvas(f.ctx, f.owner, "harbor-survey", "", TypeNote, "Private map",
		Canvas{Version: 1, Elements: []CanvasElement{box("t", KindText, "Private zebrafinch")}}))

	// Listings tell formats apart; clients never see the private canvas.
	for actor, want := range map[string]int{f.owner.ID: 2, f.a.ID: 1} {
		p := f.owner
		if actor == f.a.ID {
			p = f.a
		}
		n := 0
		for _, o := range must(f.svc.ListObjectsPage(f.ctx, p, "harbor-survey", ListOptions{Excerpts: true})) {
			if o.Format == FormatCanvas {
				n++
				if strings.Contains(o.Excerpt, "{") {
					t.Fatalf("excerpt exposes JSON: %q", o.Excerpt)
				}
			} else if o.Format != FormatMarkdown {
				t.Fatalf("format %q", o.Format)
			}
		}
		if n != want {
			t.Fatalf("%s sees %d canvases, want %d", p.Name, n, want)
		}
	}
	_, err = f.svc.GetCanvas(f.ctx, f.a, "harbor-survey", private.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", private.ID, "", 1, CanvasChange{Title: "x"})
	wantErr(t, err, ErrNotFound)

	// Search and context see the derived text, never the JSON.
	if r := must(f.svc.Search(f.ctx, f.a, "harbor-survey", "zebrafinch", 10)); len(r.Results) != 1 || r.Results[0].ObjectID != cv.ID {
		t.Fatalf("search: %+v", r)
	}
	for _, q := range []string{"sticky", "elements", report.ID} {
		if r := must(f.svc.Search(f.ctx, f.owner, "harbor-survey", q, 10)); len(r.Results) != 0 {
			t.Fatalf("search %q matched the canvas JSON: %+v", q, r)
		}
	}
	if ctx := string(must(f.svc.Context(f.ctx, f.owner, "harbor-survey", "zebrafinch", 4000))); strings.Contains(ctx, `\"elements\"`) || strings.Contains(ctx, `"canvas"`) {
		t.Fatalf("context exposes JSON: %s", ctx)
	}
	chunks := must(ObjectChunks(TypeDocument, cv.Title, cv.Body, map[string]string{FieldCanvas: `{"version":1,"elements":[]}`}))
	for _, ch := range chunks {
		if strings.Contains(ch.Text, "version") {
			t.Fatalf("chunk exposes JSON: %q", ch.Text)
		}
	}

	// Batches are all or nothing, checked against the expected revision, and idempotent.
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "", 1, CanvasChange{Delete: []string{"s"}})
	wantErr(t, err, ErrInvalid) // the arrow would dangle
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "", 1, CanvasChange{Delete: []string{"nope"}})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "", 1, CanvasChange{Upsert: []CanvasElement{box("s", KindText, ""), box("s", KindText, "")}})
	wantErr(t, err, ErrInvalid)
	ch := CanvasChange{Upsert: []CanvasElement{box("s", KindText, "Moved"), box("new", KindSticky, "Added")}, Delete: []string{"a", "card"}}
	r2 := must(f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "ap-1", 1, ch))
	if r2.Revision != 2 || len(r2.References) != 0 || r2.Body != "Gauge cluster\n\nMoved\n\nAdded" ||
		r2.Canvas.Elements[1].ID != "s" || r2.Canvas.Elements[2].ID != "new" {
		t.Fatalf("applied %+v", r2)
	}
	if again := must(f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "ap-1", 1, ch)); again.Revision != 2 {
		t.Fatalf("replay wrote revision %d", again.Revision)
	}
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", cv.ID, "", 1, CanvasChange{Title: "Stale"})
	var stale *ConflictError
	if !errors.As(err, &stale) || stale.CurrentRevision != 2 {
		t.Fatalf("stale apply: %v", err)
	}
	_, err = f.svc.ApplyCanvas(f.ctx, f.a, "harbor-survey", report.ID, "", report.Revision, CanvasChange{Title: "x"})
	wantErr(t, err, ErrInvalid)

	// The format never changes through a generic update.
	_, err = f.svc.UpdateObject(f.ctx, f.a, "harbor-survey", cv.ID, "", 2, Draft{Title: "Markdown now", Body: "text"})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.UpdateObject(f.ctx, f.a, "harbor-survey", report.ID, "", report.Revision,
		Draft{Title: report.Title, Fields: map[string]string{FieldCanvas: `{"version":1,"elements":[]}`}})
	wantErr(t, err, ErrInvalid)
	raw, _ := json.Marshal(c)
	full := must(f.svc.UpdateObject(f.ctx, f.a, "harbor-survey", cv.ID, "", 2,
		Draft{Title: "Evidence map", Body: "ignored", Fields: map[string]string{FieldCanvas: string(raw)}}))
	if full.Format != FormatCanvas || full.Body != "Gauge cluster\n\nDrift zebrafinch" || len(full.References) != 1 {
		t.Fatalf("full update %+v", full)
	}

	// Undo restores the previous canvas with its references.
	u := must(f.svc.GetCanvas(f.ctx, f.owner, "harbor-survey", must(f.svc.UndoObject(f.ctx, f.owner, "harbor-survey", cv.ID, "", 3)).ID, 0))
	if u.Revision != 4 || u.Body != r2.Body || len(u.References) != 0 || len(u.Canvas.Elements) != 3 {
		t.Fatalf("undo %+v", u)
	}
	if hist := must(f.svc.ListRevisions(f.ctx, f.a, "harbor-survey", cv.ID)); len(hist) != 4 || hist[3].Format != FormatCanvas {
		t.Fatalf("history %+v", hist)
	}
}

func TestCanvasStoredContent(t *testing.T) {
	d := Draft{Type: TypeDocument, Title: "Map", Fields: map[string]string{FieldCanvas: `{"version":1,"elements":[]}`, "other": "ignored"}}
	wantErr(t, prepareCanvas(&d), ErrInvalid)
	delete(d.Fields, "other")
	d.Body = "not in the canvas"
	wantErr(t, ValidateDraft(d), ErrInvalid)
}

func TestCanvasFront(t *testing.T) {
	c := Canvas{Version: 1, Elements: []CanvasElement{box("a", KindText, ""), box("b", KindText, ""), box("c", KindText, "")}}
	order := func(ch CanvasChange) string {
		t.Helper()
		var ids []string
		for _, e := range must(c.apply(ch)).Elements {
			ids = append(ids, e.ID+e.Text)
		}
		return strings.Join(ids, " ")
	}
	if got := order(CanvasChange{Front: []string{"a"}}); got != "b c a" {
		t.Errorf("front: %s", got)
	}
	if got := order(CanvasChange{Upsert: []CanvasElement{box("b", KindText, "!"), box("d", KindText, "")}, Delete: []string{"a"}, Front: []string{"d", "b"}}); got != "c d b!" {
		t.Errorf("batch: %s", got)
	}
	if got := order(CanvasChange{Delete: []string{"a"}, Front: []string{"b"}}); got != "c b" {
		t.Errorf("after a delete: %s", got)
	}
	for _, front := range [][]string{{"nope"}, {"a", "a"}} {
		if _, err := c.apply(CanvasChange{Front: front}); !errors.Is(err, ErrInvalid) {
			t.Errorf("front %q: %v", front, err)
		}
	}
	if _, err := c.apply(CanvasChange{Delete: []string{"a"}, Front: []string{"a"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("front of a deleted element: %v", err)
	}
	if c.Elements[0].ID != "a" {
		t.Error("apply changed its receiver")
	}
}
