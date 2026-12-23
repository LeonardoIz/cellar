package core

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// A finished handoff leaves the context but stays listed, searchable and reopenable.
func TestClosedHandoff(t *testing.T) {
	f, _ := harbor(t)
	hs := "harbor-survey"
	draft := func(status string) Draft {
		d := Draft{Type: TypeHandoff, Title: "Swap pump zebrafinch", Fields: map[string]string{"next_action": "Order the part"}}
		if status != "" {
			d.Fields[FieldStatus] = status
		}
		return d
	}
	open := must(f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: "Still open", Fields: map[string]string{"next_action": "Go on"}}))
	h := must(f.svc.CreateObject(f.ctx, f.a, hs, "", draft("")))
	before, _ := getContext(t, f, f.a, "zebrafinch", 0)
	if len(before.Handoffs) != 2 {
		t.Fatalf("open handoffs %+v", before.Handoffs)
	}
	for _, bad := range []string{"open", "DONE", " "} {
		_, err := f.svc.UpdateObject(f.ctx, f.a, hs, h.ID, "", 1, draft(bad))
		wantErr(t, err, ErrInvalid)
	}
	_, err := f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "x", Fields: map[string]string{FieldStatus: StatusDone}})
	wantErr(t, err, ErrInvalid)

	must(f.svc.UpdateObject(f.ctx, f.a, hs, h.ID, "", 1, draft(StatusDone)))
	for _, task := range []string{"", "zebrafinch"} { // recent, and matching the task
		got, raw := getContext(t, f, f.a, task, 0)
		if len(got.Handoffs) != 1 || got.Handoffs[0].ID != open.ID || strings.Contains(raw, "zebrafinch") || got.Omitted != before.Omitted {
			t.Fatalf("context for %q: %s", task, raw)
		}
	}
	if got := hitIDs(t, f, f.a, "zebrafinch"); len(got) != 1 {
		t.Fatalf("closed handoff not searchable: %v", got)
	}
	if got := hitIDs(t, f, f.a, "done"); len(got) != 0 {
		t.Fatalf("the status is searchable text: %v", got)
	}
	closed := func() (ids []string) {
		for _, c := range must(f.svc.ListObjects(f.ctx, f.a, hs, "", false)) {
			if c.Closed {
				ids = append(ids, c.ObjectID)
			}
		}
		for _, n := range must(f.svc.Overview(f.ctx, f.owner, hs, 0)).Nodes {
			if n.Closed {
				ids = append(ids, n.ID)
			}
		}
		return ids
	}
	if got := closed(); !slices.Equal(got, []string{h.ID, h.ID}) {
		t.Fatalf("closed in the list and the overview: %v", got)
	}

	must(f.svc.UpdateObject(f.ctx, f.a, hs, h.ID, "", 2, draft("")))
	if got, _ := getContext(t, f, f.a, "", 0); len(got.Handoffs) != 2 || len(closed()) != 0 {
		t.Fatalf("reopened: %+v", got.Handoffs)
	}
}

// Many finished handoffs do not push an open one out of the recent ones.
func TestClosedHandoffsLeaveRoom(t *testing.T) {
	f, _ := harbor(t)
	fields := map[string]string{"next_action": "Go on"}
	open := must(f.svc.CreateObject(f.ctx, f.a, "harbor-survey", "", Draft{Type: TypeHandoff, Title: "Old and open", Fields: fields}))
	for range 25 {
		must(f.svc.CreateObject(f.ctx, f.a, "harbor-survey", "", Draft{Type: TypeHandoff, Title: "Finished",
			Fields: map[string]string{"next_action": "None", FieldStatus: StatusDone}}))
	}
	if got, _ := getContext(t, f, f.a, "", 0); len(got.Handoffs) != 1 || got.Handoffs[0].ID != open.ID {
		t.Fatalf("handoffs %+v", got.Handoffs)
	}
}

func TestSearchFallsBackToSomeWords(t *testing.T) {
	f, objs := hybridFixture(t)
	search := func(q string, r SemanticRanker) SearchResult {
		t.Helper()
		return must(f.svc.HybridSearch(f.ctx, f.a, "hy", q, 0, r))
	}
	if res := search("gauge calibration", nil); res.Partial || len(res.Results) != 1 {
		t.Fatalf("every word: %+v", res)
	}
	for name, r := range map[string]SemanticRanker{"local": nil, "no semantic hits": ranker()} {
		res := search("calibration battery unicorn", r)
		got := ids(res.Results)
		slices.Sort(got)
		want := []string{objs["tide"].ID, objs["maint"].ID}
		slices.Sort(want)
		if !res.Partial || !slices.Equal(got, want) {
			t.Fatalf("%s: some words: %+v", name, res)
		}
	}
	if res := search("unicorn dragon", nil); res.Partial || len(res.Results) != 0 {
		t.Fatalf("no word: %+v", res)
	}
	if res := search("PIN unicorn", nil); len(res.Results) != 0 { // only in a private note
		t.Fatalf("a client found a note: %+v", res)
	}
	// A semantic match is a better answer than some of the words.
	if res := search("battery unicorn", ranker(semHit(objs["sediment"], 1))); res.Partial || !slices.Equal(ids(res.Results), []string{objs["sediment"].ID}) {
		t.Fatalf("semantic: %+v", res)
	}
}

func TestPages(t *testing.T) {
	f, _ := harbor(t)
	hs := "harbor-survey"
	for range 4 {
		o := must(f.svc.CreateObject(f.ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "Finding"}))
		must(f.svc.UpdateObject(f.ctx, f.a, hs, o.ID, "", 1, Draft{Type: TypeFinding, Title: "Finding again"}))
	}
	must(f.svc.CreateCanvas(f.ctx, f.a, hs, "", "", "Map", Canvas{Version: 1, Elements: []CanvasElement{}}))

	all := must(f.svc.ListObjects(f.ctx, f.a, hs, "", false))
	var got []Change
	for after := ""; ; after = got[len(got)-1].ObjectID {
		page := must(f.svc.ListObjectsPage(f.ctx, f.a, hs, ListOptions{After: after, Limit: 2}))
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
	}
	if !slices.Equal(got, all) {
		t.Fatalf("pages hold %d objects, want %d", len(got), len(all))
	}
	if list := must(f.svc.ListObjectsPage(f.ctx, f.a, hs, ListOptions{Format: FormatCanvas})); len(list) != 1 || list[0].Title != "Map" {
		t.Fatalf("canvases %+v", list)
	}
	if list := must(f.svc.ListObjectsPage(f.ctx, f.a, hs, ListOptions{Format: FormatMarkdown})); len(list) != len(all)-1 {
		t.Fatalf("Markdown %+v", list)
	}

	// The same instant for every revision: the cursor also needs the ID and revision.
	at := "2026-12-01T00:00:00.000000000Z"
	if err := f.svc.db.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE revisions SET created_at = ?`, at)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	history := must(f.svc.History(f.ctx, f.owner, hs, "", 0))
	got = nil
	for before := ""; ; {
		page := must(f.svc.History(f.ctx, f.owner, hs, before, 3))
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
		last := page[len(page)-1]
		before = HistoryCursor(last.CreatedAt, last.ObjectID, last.Revision)
	}
	if len(got) < 10 || !slices.Equal(got, history) {
		t.Fatalf("pages hold %d revisions, want %d", len(got), len(history))
	}
	for _, bad := range []string{"x", "a_b_c", "2026-12-01_x_1", at + "_x_y", at + "_x"} {
		_, err := f.svc.History(f.ctx, f.owner, hs, bad, 3)
		wantErr(t, err, ErrInvalid)
	}
}
