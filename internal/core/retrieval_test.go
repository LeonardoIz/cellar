package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/store"
)

// resumed builds the acceptance scenario up to step 5: A's finding, decision and
// handoff cite report r1, the owner then writes r2. The private note is owner-only.
func resumed(t *testing.T) (*fixture, map[string]Object) {
	f, report := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	cite := []RefInput{{ObjectID: report.ID, Revision: 1, Section: "Findings"}}
	objs := map[string]Object{
		"note":     must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Private: ferry contact", Body: "Call Marisol Quint at 555-0147"})),
		"finding":  must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "G-7 drift is 4 mm per month", References: cite})),
		"decision": must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeDecision, Title: "Replace gauge G-7 before March", References: cite})),
		"handoff": must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: "Decide G-7 replacement",
			Fields:     map[string]string{"progress": "Finding and decision recorded", "next_action": "Request quote from Brightwater Marine"},
			References: cite})),
	}
	objs["report"] = must(f.svc.UpdateObject(ctx, f.owner, hs, report.ID, "", 1, Draft{Title: report.Title, Body: strings.Replace(reportR1, "4 mm", "9 mm", 1)}))
	return f, objs
}

func hitIDs(t *testing.T, f *fixture, actor Principal, query string) []string {
	t.Helper()
	res, err := f.svc.Search(f.ctx, actor, "harbor-survey", query, 0)
	noErr(t, err)
	ids := []string{}
	for _, h := range res.Results {
		ids = append(ids, h.ObjectID)
	}
	return ids
}

func getContext(t *testing.T, f *fixture, actor Principal, task string, budget int) (ContextResult, string) {
	t.Helper()
	b, err := f.svc.Context(f.ctx, actor, "harbor-survey", task, budget)
	noErr(t, err)
	var res ContextResult
	noErr(t, json.Unmarshal(b, &res))
	if n := CountTokens(string(b)); n != res.Tokens || (budget > 0 && n > budget) || (budget == 0 && n > DefaultContextTokens) {
		t.Fatalf("payload has %d tokens, reports %d, budget %d", n, res.Tokens, budget)
	}
	return res, string(b)
}

func TestCountTokensMatchesCl100k(t *testing.T) {
	// Reference counts from tiktoken's cl100k_base.
	for s, want := range map[string]int{"": 0, "hello world": 2, "tiktoken is great!": 6} {
		if got := CountTokens(s); got != want {
			t.Errorf("CountTokens(%q) = %d, want %d", s, got, want)
		}
	}
	// Special tokens are ordinary text, never a single token.
	if CountTokens("<|endoftext|>") < 2 {
		t.Error("special token counted as one token")
	}
}

func TestSearchScopeAndPrivacy(t *testing.T) {
	f, objs := resumed(t)
	other := f.project(t, "other")
	must(f.svc.CreateObject(f.ctx, f.owner, other.Slug, "", Draft{Type: TypeFinding, Title: "Gauge G-7 elsewhere"}))

	for _, c := range []Principal{f.a, f.b} {
		for _, q := range []string{"Marisol", "555-0147", "ferry contact", "private"} {
			if got := hitIDs(t, f, c, q); len(got) != 0 {
				t.Fatalf("%s found the note with %q: %v", c.Name, q, got)
			}
		}
	}
	if got := hitIDs(t, f, f.owner, "555-0147"); len(got) != 1 || got[0] != objs["note"].ID {
		t.Fatalf("owner search = %v", got)
	}
	got := hitIDs(t, f, f.b, "G-7")
	if len(got) != 4 { // finding, decision, handoff and report, nothing from the other project
		t.Fatalf("G-7 hits = %v", got)
	}
	if got := hitIDs(t, f, f.b, "brightwater"); len(got) != 1 || got[0] != objs["handoff"].ID {
		t.Fatalf("handoff fields not searchable: %v", got)
	}
	res := must(f.svc.Search(f.ctx, f.b, "harbor-survey", "drifts", 0))
	if len(res.Results) != 1 || res.Results[0].Revision != 2 || !strings.Contains(res.Results[0].Snippet, "9 mm") ||
		res.SearchModes[0] != ModeFTS5 {
		t.Fatalf("drifts = %+v", res)
	}
	if got := hitIDs(t, f, f.b, "4-mm"); slices.Contains(got, objs["report"].ID) {
		t.Fatalf("superseded report text still indexed: %v", got)
	}

	// FTS5 syntax in the query is plain text.
	for _, q := range []string{`"G-7`, `G-7 OR NOT (`, `NEAR(drift`, `title:G`, `G* ^7`, `a"b'c`, "AND", "-7"} {
		if _, err := f.svc.Search(f.ctx, f.b, "harbor-survey", q, 0); err != nil {
			t.Errorf("Search(%q) = %v", q, err)
		}
	}
	for _, q := range []string{"", "  ", "***", `"()"`, "🚢", strings.Repeat("a", maxQueryBytes+1), "\xff"} {
		_, err := f.svc.Search(f.ctx, f.b, "harbor-survey", q, 0)
		wantErr(t, err, ErrInvalid)
	}
	for _, n := range []int{-1, maxSearchLimit + 1} {
		_, err := f.svc.Search(f.ctx, f.b, "harbor-survey", "G-7", n)
		wantErr(t, err, ErrInvalid)
	}
	if res := must(f.svc.Search(f.ctx, f.b, "harbor-survey", "G-7", 2)); len(res.Results) != 2 {
		t.Fatalf("limit ignored: %d", len(res.Results))
	}
}

func TestSearchUnicode(t *testing.T) {
	f, _ := harbor(t)
	doc := must(f.svc.CreateObject(f.ctx, f.a, "harbor-survey", "", Draft{Type: TypeDocument, Title: "Relevé naïve",
		Body: "Le café crème à Ünïcödé. 東京 港 measurement. Ελληνικά κείμενο."}))
	for _, q := range []string{"cafe", "CAFÉ", "unicode", "naive", "releve", "ελληνικά", "東京", "crème café"} {
		if got := hitIDs(t, f, f.b, q); len(got) != 1 || got[0] != doc.ID {
			t.Errorf("Search(%q) = %v", q, got)
		}
	}
}

func TestIndexFollowsUpdatesUndoAndRestore(t *testing.T) {
	f, _ := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	o := must(f.svc.CreateObject(ctx, f.a, hs, "k1", Draft{Type: TypeFinding, Title: "Alpha reading"}))
	must(f.svc.CreateObject(ctx, f.a, hs, "k1", Draft{Type: TypeFinding, Title: "Alpha reading"})) // replay
	if got := hitIDs(t, f, f.b, "alpha"); len(got) != 1 {
		t.Fatalf("alpha = %v", got)
	}
	must(f.svc.UpdateObject(ctx, f.a, hs, o.ID, "", 1, Draft{Title: "Beta reading"}))
	check := func(alpha, beta int) {
		t.Helper()
		if a, b := hitIDs(t, f, f.b, "alpha"), hitIDs(t, f, f.b, "beta"); len(a) != alpha || len(b) != beta {
			t.Fatalf("alpha %v beta %v, want %d and %d", a, b, alpha, beta)
		}
	}
	check(0, 1)
	must(f.svc.UndoObject(ctx, f.owner, hs, o.ID, "", 2)) // back to Alpha
	check(1, 0)
	must(f.svc.UndoObject(ctx, f.owner, hs, o.ID, "", 3)) // back to Beta
	check(0, 1)

	n := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeDecision, Title: "Gamma plan"}))
	must(f.svc.UndoObject(ctx, f.owner, hs, n.ID, "", 1)) // removal
	if got := hitIDs(t, f, f.owner, "gamma"); len(got) != 0 {
		t.Fatalf("removed object still found: %v", got)
	}
	must(f.svc.UndoObject(ctx, f.owner, hs, n.ID, "", 2)) // restore
	if got := hitIDs(t, f, f.b, "gamma"); len(got) != 1 {
		t.Fatalf("restored object not found: %v", got)
	}
	// A failed write leaves the index untouched.
	_, err := f.svc.UpdateObject(ctx, f.a, hs, o.ID, "", 1, Draft{Title: "Delta reading"})
	var stale *ConflictError
	if !errors.As(err, &stale) {
		t.Fatalf("stale update = %v", err)
	}
	check(0, 1)
	if got := hitIDs(t, f, f.b, "delta"); len(got) != 0 {
		t.Fatalf("rolled back write indexed: %v", got)
	}
}

func TestContextAcceptanceStep7(t *testing.T) {
	f, objs := resumed(t)
	res, raw := getContext(t, f, f.b, "", 0)

	for _, s := range []string{"Replace gauge G-7 before March", "Request quote from Brightwater Marine", "Decide G-7 replacement",
		"Finding and decision recorded", "G-7 drift is 4 mm per month", "Tide gauge review"} {
		if !strings.Contains(raw, s) {
			t.Errorf("context lacks %q", s)
		}
	}
	for _, s := range []string{"Marisol", "555-0147", "ferry contact", objs["note"].ID} {
		if strings.Contains(raw, s) {
			t.Fatalf("context leaks %q", s)
		}
	}
	if res.MaxTokens != DefaultContextTokens || res.Truncated || res.Omitted != 0 || len(res.SearchModes) != 1 || res.SearchModes[0] != ModeFTS5 ||
		res.Project.Slug != "harbor-survey" {
		t.Fatalf("metadata = %+v", res)
	}
	if len(res.Handoffs) != 1 || len(res.Decisions) != 1 || len(res.Findings) != 1 || len(res.Documents) != 1 {
		t.Fatalf("groups = %s", raw)
	}
	h := res.Handoffs[0]
	if h.Title != "Decide G-7 replacement" || h.Fields["progress"] != "Finding and decision recorded" ||
		h.Fields["next_action"] != "Request quote from Brightwater Marine" {
		t.Fatalf("handoff = %+v", h)
	}
	for _, it := range []ContextItem{h, res.Decisions[0], res.Findings[0]} {
		if it.Author != "Client A" || it.CreatedAt.IsZero() || len(it.References) != 1 {
			t.Fatalf("item = %+v", it)
		}
		r := it.References[0]
		if r.ObjectID != objs["report"].ID || r.CitedRevision != 1 || r.CurrentRevision != 2 || !r.Outdated || r.Section != "Findings" || r.Title != "Tide gauge review" {
			t.Fatalf("reference = %+v", r)
		}
	}
	// The cited report contributes its cited section at the current revision.
	if d := res.Documents[0]; d.Revision != 2 || d.Section != "Findings" || d.Text != "Gauge G-7 drifts 9 mm per month." {
		t.Fatalf("document = %+v", d)
	}

	// Undo removes the decision from context; the finding and handoff stay.
	must(f.svc.UndoObject(f.ctx, f.owner, "harbor-survey", objs["decision"].ID, "", 1))
	res, raw = getContext(t, f, f.b, "", 2000)
	if len(res.Decisions) != 0 || strings.Contains(raw, "Replace gauge") || len(res.Findings) != 1 || len(res.Handoffs) != 1 {
		t.Fatalf("after undo: %s", raw)
	}
}

func TestContextTaskRanking(t *testing.T) {
	f, objs := resumed(t)
	for i := range 5 {
		must(f.svc.CreateObject(f.ctx, f.a, "harbor-survey", "", Draft{Type: TypeFinding, Title: fmt.Sprintf("Unrelated finding %d", i)}))
	}
	res, _ := getContext(t, f, f.b, "G-7 drift", 2000)
	if res.Findings[0].ID != objs["finding"].ID {
		t.Fatalf("task match not first: %+v", res.Findings[0])
	}
	if d := res.Documents[0]; !strings.Contains(d.Text, "G-7") || d.ID != objs["report"].ID {
		t.Fatalf("document excerpt = %+v", d)
	}
}

func TestContextBudgets(t *testing.T) {
	f, _ := resumed(t)
	for _, n := range []int{-1, MaxContextTokens + 1} {
		_, err := f.svc.Context(f.ctx, f.b, "harbor-survey", "", n)
		wantErr(t, err, ErrInvalid)
	}
	for _, n := range []int{1, 10} {
		_, err := f.svc.Context(f.ctx, f.b, "harbor-survey", "", n)
		wantErr(t, err, ErrInvalid)
	}
	empty := func(r ContextResult) int {
		return len(r.Handoffs) + len(r.Decisions) + len(r.Findings) + len(r.Documents)
	}
	full, _ := getContext(t, f, f.b, "", 2000)
	sawPartial := false
	for budget := 60; budget <= full.Tokens+10; budget += 7 {
		b, err := f.svc.Context(f.ctx, f.b, "harbor-survey", "drift", budget)
		if err != nil {
			wantErr(t, err, ErrInvalid) // below the skeleton
			continue
		}
		var res ContextResult
		noErr(t, json.Unmarshal(b, &res))
		if n := CountTokens(string(b)); n > budget || n != res.Tokens {
			t.Fatalf("budget %d: %d tokens, reports %d", budget, n, res.Tokens)
		}
		if res.Omitted != 4-empty(res) || res.Truncated != (res.Omitted > 0 || anyClipped(res)) {
			t.Fatalf("budget %d: omitted %d with %d items: %s", budget, res.Omitted, empty(res), b)
		}
		sawPartial = sawPartial || (res.Omitted > 0 && empty(res) > 0)
		if res.Omitted > 0 && empty(res) == 0 && len(res.More) == 0 && budget > 200 {
			t.Fatalf("budget %d: nothing to follow up: %s", budget, b)
		}
	}
	if !sawPartial {
		t.Fatal("no budget produced a partial context")
	}
}

func anyClipped(r ContextResult) bool {
	for _, g := range [][]ContextItem{r.Handoffs, r.Decisions, r.Findings, r.Documents} {
		for _, it := range g {
			if it.TextTruncated {
				return true
			}
		}
	}
	return false
}

func TestContextOversizedProject(t *testing.T) {
	f, _ := resumed(t)
	ctx, hs := f.ctx, "harbor-survey"
	huge := strings.Repeat("Données du port 東京 🚢 ", maxObjectBody/40)
	must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeDocument, Title: "Huge log", Body: huge}))
	long := strings.Repeat("très long texte ", maxFieldRunes/17)
	for i := range 60 {
		must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: fmt.Sprintf("Handoff %d ✓ 港", i), Body: strings.Repeat("Données 東京 ", 300),
			Fields: map[string]string{"progress": long, "next_action": long}}))
	}
	start := time.Now()
	res, raw := getContext(t, f, f.b, "port 東京", 2000)
	if time.Since(start) > 10*time.Second {
		t.Fatalf("context took %v", time.Since(start))
	}
	if !res.Truncated || res.Omitted < 40 || len(res.Handoffs) == 0 || !strings.Contains(raw, "港") {
		t.Fatalf("oversized context: omitted %d, truncated %v", res.Omitted, res.Truncated)
	}
	for _, budget := range []int{300, 5000, MaxContextTokens} {
		getContext(t, f, f.b, "", budget)
	}
}

func TestRetrievalRespectsAccess(t *testing.T) {
	f, objs := resumed(t)
	ctx, hs := f.ctx, "harbor-survey"
	getContext(t, f, f.b, "G-7", 2000)
	noErr(t, f.svc.RevokeClient(ctx, f.owner, f.b.ID))
	for range 2 { // identical repeats get no cached answer
		_, err := f.svc.Context(ctx, f.b, hs, "G-7", 2000)
		wantErr(t, err, ErrNotFound)
		for _, q := range []string{"G-7", "drifts"} {
			_, err = f.svc.Search(ctx, f.b, hs, q, 0)
			wantErr(t, err, ErrNotFound)
		}
	}
	getContext(t, f, f.a, "G-7", 2000)
	noErr(t, f.svc.RevokeClient(ctx, f.owner, f.a.ID))
	_, err := f.svc.Search(ctx, f.a, hs, "G-7", 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.Context(ctx, f.a, hs, "", 0)
	wantErr(t, err, ErrNotFound)
	if res, _ := getContext(t, f, f.owner, "", 0); res.Handoffs[0].Author != "Client A" || res.Handoffs[0].ID != objs["handoff"].ID {
		t.Fatalf("attribution after revocation: %+v", res.Handoffs)
	}
}

func TestRetrievalSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db := must(store.Open(ctx, dir))
	svc := New(db)
	owner := must(svc.Authenticate(ctx, must(svc.BootstrapOwner(ctx, false))))
	must(svc.CreateProject(ctx, owner, "harbor-survey", "Harbor survey"))
	doc := must(svc.CreateObject(ctx, owner, "harbor-survey", "", Draft{Type: TypeDocument, Title: "Tide gauge review", Body: reportR1}))
	db.Close()

	db = must(store.Open(ctx, dir))
	defer db.Close()
	svc = New(db)
	res := must(svc.Search(ctx, owner, "harbor-survey", "G-7", 0))
	if len(res.Results) != 1 || res.Results[0].ObjectID != doc.ID {
		t.Fatalf("after reopen: %+v", res)
	}
	if b := must(svc.Context(ctx, owner, "harbor-survey", "", 0)); !strings.Contains(string(b), "Tide gauge review") {
		t.Fatalf("context after reopen: %s", b)
	}
}

func TestConcurrentRetrieval(t *testing.T) {
	f, _ := resumed(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				if _, err := f.svc.Context(f.ctx, f.b, "harbor-survey", "G-7", 800); err != nil {
					t.Error(err)
				}
			} else {
				_, err := f.svc.CreateObject(f.ctx, f.a, "harbor-survey", "", Draft{Type: TypeFinding, Title: fmt.Sprintf("Parallel %d", i)})
				if err == nil {
					_, err = f.svc.Search(f.ctx, f.b, "harbor-survey", "parallel", 0)
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

// finish must drop items from the payload it encodes when the real count exceeds the
// budget, even though selection estimated that everything fits.
func TestFinishDropsItemsOverBudget(t *testing.T) {
	item := func(title string) ContextItem {
		return ContextItem{ID: title, Revision: 1, Title: title, Text: strings.Repeat("tide gauge ", 30), Author: "Client A"}
	}
	res := ContextResult{Project: ContextProject{"p", "harbor-survey", "Harbor survey"}, SearchModes: []string{ModeFTS5},
		Handoffs: []ContextItem{item("h1")}, Decisions: []ContextItem{item("d1")}, Findings: []ContextItem{},
		Documents: []ContextItem{item("doc1"), item("doc2")}, Omitted: 1, MaxTokens: 400}
	_, n, err := encodeCounted(res)
	noErr(t, err)
	res.MaxTokens = n - 1 // same digit count, so exactly the over-budget branch
	b, err := finish(res)
	noErr(t, err)
	var got ContextResult
	noErr(t, json.Unmarshal(b, &got))
	if n := CountTokens(string(b)); n > res.MaxTokens || n != got.Tokens {
		t.Fatalf("payload %d tokens, reports %d, budget %d", n, got.Tokens, res.MaxTokens)
	}
	if len(got.Documents) != 1 || got.Documents[0].ID != "doc1" || len(got.Handoffs) != 1 || len(got.Decisions) != 1 {
		t.Fatalf("wrong items kept: %s", b)
	}
	if !got.Truncated || got.Omitted != 2 || strings.Contains(string(b), "doc2") {
		t.Fatalf("omitted %d truncated %v: %s", got.Omitted, got.Truncated, b)
	}
	if len(res.Documents) != 2 { // the caller's result is untouched
		t.Fatal("finish modified its argument")
	}
}

func TestSearchAll(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	alpha, beta := f.project(t, "alpha"), f.project(t, "beta")
	gone := f.project(t, "gone")
	in := func(p string, d Draft) Object { return must(f.svc.CreateObject(ctx, f.owner, p, "", d)) }
	a := in("alpha", Draft{Type: TypeFinding, Title: "Zephyr at alpha", Fields: map[string]string{FieldStatus: StatusHistorical}})
	b := in("beta", Draft{Type: TypeDocument, Title: "Report", Body: "A zephyr in the body"})
	note := in("alpha", Draft{Type: TypeNote, Title: "Zephyr secret"})
	removed := in("beta", Draft{Type: TypeFinding, Title: "Zephyr removed"})
	must(f.svc.DeleteObject(ctx, f.owner, "beta", removed.ID, "", 1))
	in("gone", Draft{Type: TypeFinding, Title: "Zephyr in the trash"})
	if err := f.svc.DeleteProject(ctx, f.owner, gone.ID); err != nil {
		t.Fatal(err)
	}
	g := must(f.svc.CreateGlobal(ctx, f.owner, "", GlobalDraft{Kind: GlobalSkill, Title: "Sailing", Description: "When a zephyr blows", Body: "Trim the sails."}))
	old := must(f.svc.CreateGlobal(ctx, f.owner, "", GlobalDraft{Kind: GlobalContext, Title: "Zephyr rules"}))
	if err := f.svc.SetClientAccess(ctx, f.owner, f.a.ID, AccessRead); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetClientAccess(ctx, f.owner, f.b.ID, AccessProjects); err != nil {
		t.Fatal(err)
	}

	search := func(actor Principal, query string) (ids []string, res SearchResult) {
		t.Helper()
		res = must(f.svc.SearchAll(ctx, actor, query, 0))
		for _, h := range res.Results {
			ids = append(ids, h.ObjectID)
		}
		return ids, res
	}
	same := func(actor Principal, query string, want ...string) SearchResult {
		t.Helper()
		got, res := search(actor, query)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s searching %q: got %v, want %v", actor.Name, query, got, want)
		}
		return res
	}
	res := same(f.owner, "zephyr", a.ID, b.ID, note.ID, g.ID, old.ID)
	for _, h := range res.Results {
		switch h.ObjectID {
		case a.ID:
			if h.ProjectID != alpha.ID || h.Project != alpha.Name || h.ProjectSlug != "alpha" || !h.Historical || h.Global {
				t.Fatalf("project hit %+v", h)
			}
		case g.ID:
			if !h.Global || h.Type != GlobalSkill || h.ForeignProject != (ForeignProject{}) || h.Revision != 1 || !strings.Contains(h.Snippet, "zephyr") {
				t.Fatalf("global hit %+v", h)
			}
		case b.ID:
			if h.ProjectID != beta.ID {
				t.Fatalf("project hit %+v", h)
			}
		}
	}
	if res.Partial || !slices.Equal(res.SearchModes, []string{ModeFTS5}) {
		t.Fatalf("result %+v", res)
	}
	// Ranks alternate, projects first, up to the limit.
	two := must(f.svc.SearchAll(ctx, f.owner, "zephyr", 2)).Results
	if len(two) != 2 || two[0].Global || !two[1].Global {
		t.Fatalf("interleaved %+v", two)
	}
	same(f.a, "zephyr", a.ID, b.ID, g.ID, old.ID) // no notes
	same(f.b, "zephyr", a.ID, b.ID)               // and no Global without access to it
	// Every word in Global alone keeps projects from matching only some of them.
	if r := same(f.owner, "zephyr sails", g.ID); r.Partial {
		t.Fatal("partial")
	}
	if r := same(f.b, "zephyr sails", a.ID, b.ID); !r.Partial {
		t.Fatal("not partial")
	}

	// Every Global write keeps the index in step.
	must(f.svc.UpdateGlobal(ctx, f.owner, old.ID, "", 1, GlobalDraft{Title: "Mistral rules"}))
	same(f.owner, "mistral", old.ID)
	same(f.owner, "zephyr rules", a.ID, b.ID, note.ID, g.ID, old.ID) // partial: "rules" alone no longer joins "zephyr"
	must(f.svc.RestoreGlobalRevision(ctx, f.owner, old.ID, "", 2, 1))
	same(f.owner, "zephyr rules", old.ID)
	must(f.svc.RemoveGlobal(ctx, f.owner, old.ID, "", 3))
	same(f.owner, "rules")
	if err := f.svc.Restore(ctx, f.owner, old.ID); err != nil {
		t.Fatal(err)
	}
	same(f.owner, "rules", old.ID)
	must(f.svc.RemoveGlobal(ctx, f.owner, old.ID, "", 5))
	must(f.svc.RestoreGlobal(ctx, f.owner, old.ID, "", 6))
	same(f.owner, "rules", old.ID)
	must(f.svc.RemoveGlobal(ctx, f.owner, old.ID, "", 7))
	if err := f.svc.Purge(ctx, f.owner, old.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.svc.db.Read.QueryRow(`SELECT count(*) FROM global_fts WHERE entry_id = ?`, old.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("purged entry still indexed: %d %v", left, err)
	}
	if err := f.svc.Purge(ctx, f.owner, gone.ID); err != nil {
		t.Fatal(err)
	}
	same(f.owner, "trash")
	_, err := f.svc.SearchAll(ctx, f.owner, "!!", 0)
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.SearchAll(ctx, f.owner, "zephyr", 51)
	wantErr(t, err, ErrInvalid)

	// Both halves start from their full-text index.
	for query, c := range map[string]struct {
		index string
		args  []any
	}{
		searchProjectsSQL: {"search_fts", []any{KindOwner, f.owner.ID, `"zephyr"`, 10}},
		searchGlobalSQL:   {"global_fts", []any{`"zephyr"`, 10}},
	} {
		rows := must(f.svc.db.Read.Query(`EXPLAIN QUERY PLAN `+query, c.args...))
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		first := slices.IndexFunc(plan, func(l string) bool { return strings.HasPrefix(l, "SCAN") || strings.HasPrefix(l, "SEARCH") })
		if first < 0 || !strings.HasPrefix(plan[first], "SCAN "+c.index+" VIRTUAL TABLE INDEX") {
			t.Fatalf("plan of the %s search: %q", c.index, plan)
		}
	}
}
