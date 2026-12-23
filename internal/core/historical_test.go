package core

import (
	"slices"
	"strings"
	"testing"
)

func mark(replacedBy string) map[string]string {
	f := map[string]string{FieldStatus: StatusHistorical}
	if replacedBy != "" {
		f[FieldReplacedBy] = replacedBy
	}
	return f
}

// A historical entry leaves the context but stays listed, searchable and flagged.
func TestHistoricalEntry(t *testing.T) {
	f, _ := harbor(t)
	hs := "harbor-survey"
	next := must(f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeDecision, Title: "Use radar gauges"}))
	old := must(f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeDecision, Title: "Use float zebrafinch"}))
	before, _ := getContext(t, f, f.a, "zebrafinch", 0)

	for typ, bad := range map[string]map[string]string{
		TypeDecision: {FieldStatus: StatusDone},
		TypeFinding:  {FieldReplacedBy: next.ID},
		TypeDocument: mark(next.ID[:35] + "x"), // a reference to it cannot be added
		TypeHandoff:  {"next_action": "x", FieldStatus: StatusHistorical},
		TypeSkill:    {FieldDescription: "x", FieldStatus: StatusHistorical},
	} {
		_, err := f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: typ, Title: "x-" + typ, Fields: bad})
		wantErr(t, err, ErrInvalid)
	}
	_, err := f.svc.UpdateObject(f.ctx, f.a, hs, old.ID, "", 1, Draft{Title: old.Title, Fields: mark(old.ID)})
	wantErr(t, err, ErrInvalid)
	note := must(f.svc.CreateObject(f.ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Private"}))
	_, err = f.svc.UpdateObject(f.ctx, f.owner, hs, old.ID, "", 1, Draft{Title: old.Title, Fields: mark(note.ID)})
	wantErr(t, err, ErrInvalid)

	fields := mark(next.ID)
	got := must(f.svc.UpdateObject(f.ctx, f.a, hs, old.ID, "", 1, Draft{Title: old.Title, Fields: fields}))
	if got.Fields[FieldReplacedBy] != next.ID || len(got.References) != 1 || got.References[0].ObjectID != next.ID ||
		got.References[0].CitedRevision != 1 || len(fields) != 2 {
		t.Fatalf("marked %+v", got)
	}
	for _, task := range []string{"", "zebrafinch"} {
		res, raw := getContext(t, f, f.a, task, 0)
		if len(res.Decisions) != 1 || res.Decisions[0].ID != next.ID || res.Omitted != before.Omitted || strings.Contains(raw, "zebrafinch") || len(res.More) != 0 {
			t.Fatalf("context for %q: %s", task, raw)
		}
	}
	for _, r := range []SemanticRanker{nil, ranker(semHit(got, 0))} {
		res := must(f.svc.HybridSearch(f.ctx, f.a, hs, "zebrafinch", 0, r))
		if len(res.Results) != 1 || !res.Results[0].Historical {
			t.Fatalf("search %+v", res)
		}
	}
	if res := must(f.svc.HybridSearch(f.ctx, f.a, hs, "gibberish", 0, ranker(semHit(got, 0)))); len(res.Results) != 1 || !res.Results[0].Historical {
		t.Fatalf("semantic only %+v", res)
	}
	for _, word := range []string{"historical", next.ID} {
		if ids := hitIDs(t, f, f.a, word); len(ids) != 0 {
			t.Fatalf("a mark is searchable text: %q %v", word, ids)
		}
	}
	flagged := func() (ids []string) {
		for _, c := range must(f.svc.ListObjects(f.ctx, f.a, hs, "", false)) {
			if c.Historical {
				ids = append(ids, c.ObjectID)
			}
		}
		for _, n := range must(f.svc.Overview(f.ctx, f.owner, hs, 0)).Nodes {
			if n.Historical {
				ids = append(ids, n.ID)
			}
		}
		return ids
	}
	if ids := flagged(); !slices.Equal(ids, []string{old.ID, old.ID}) {
		t.Fatalf("flagged %v", ids)
	}

	// Editing the reference away clears the replacement, not the mark.
	got = must(f.svc.UpdateObject(f.ctx, f.a, hs, old.ID, "", 2, Draft{Title: "Edited", Fields: got.Fields}))
	if got.Fields[FieldStatus] != StatusHistorical || got.Fields[FieldReplacedBy] != "" || len(got.References) != 0 {
		t.Fatalf("reference removed %+v", got)
	}
	// Undo brings both back, and reopening keeps the reference.
	got = must(f.svc.UndoObject(f.ctx, f.owner, hs, old.ID, "", 3))
	if got.Fields[FieldReplacedBy] != next.ID || len(got.References) != 1 {
		t.Fatalf("undone %+v", got)
	}
	got = must(f.svc.UpdateObject(f.ctx, f.a, hs, old.ID, "", 4, Draft{Title: old.Title, Fields: map[string]string{FieldReplacedBy: next.ID},
		References: []RefInput{{ObjectID: next.ID, Revision: 1}}}))
	if len(got.Fields) != 0 || len(got.References) != 1 || len(flagged()) != 0 {
		t.Fatalf("reopened %+v", got)
	}
}

// A canvas keeps its mark, and the reference to its replacement, through canvas edits.
func TestHistoricalCanvas(t *testing.T) {
	f, report := harbor(t)
	hs := "harbor-survey"
	next := must(f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeDocument, Title: "Next board"}))
	board := must(f.svc.CreateCanvas(f.ctx, f.a, hs, "", "", "Board", Canvas{Version: 1, Elements: []CanvasElement{}}))
	raw := must(f.svc.GetObject(f.ctx, f.a, hs, board.ID, 0)).Fields[FieldCanvas]
	draft := Draft{Title: "Board", Fields: mark(next.ID)}
	draft.Fields[FieldCanvas] = raw
	marked := must(f.svc.UpdateObject(f.ctx, f.a, hs, board.ID, "", 1, draft))
	if marked.Fields[FieldReplacedBy] != next.ID || len(marked.References) != 1 || marked.References[0].CitedRevision != 1 {
		t.Fatalf("marked %+v", marked)
	}
	must(f.svc.UpdateObject(f.ctx, f.a, hs, next.ID, "", 1, Draft{Title: "Next board, edited"}))

	card := func(id, target string) CanvasElement {
		return CanvasElement{ID: id, Kind: KindCard, Width: 200, Height: 100, ObjectID: target}
	}
	rev := 2
	apply := func(ch CanvasChange) CanvasObject {
		t.Helper()
		got := must(f.svc.ApplyCanvas(f.ctx, f.a, hs, board.ID, "", rev, ch))
		rev = got.Revision
		if got.Fields[FieldStatus] != StatusHistorical {
			t.Fatalf("lost the mark: %+v", got.Fields)
		}
		return got
	}
	got := apply(CanvasChange{Upsert: []CanvasElement{card("c", report.ID)}})
	if got.Fields[FieldReplacedBy] != next.ID || len(got.References) != 2 || got.References[1].ObjectID != next.ID || got.References[1].CitedRevision != 1 {
		t.Fatalf("edited %+v", got)
	}
	// A card that cites the replacement stands in for the extra reference, and takes it along.
	got = apply(CanvasChange{Upsert: []CanvasElement{card("n", next.ID)}})
	if len(got.References) != 2 {
		t.Fatalf("carded %+v", got.References)
	}
	got = apply(CanvasChange{Delete: []string{"n"}})
	if got.Fields[FieldReplacedBy] != "" || len(got.References) != 1 {
		t.Fatalf("card removed %+v", got)
	}
	if res, _ := getContext(t, f, f.a, "board", 0); slices.ContainsFunc(res.Documents, func(c ContextItem) bool { return c.ID == board.ID }) {
		t.Fatalf("context %+v", res.Documents)
	}
}
