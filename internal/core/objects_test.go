package core

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/LeonardoIz/cellar/internal/store"
)

const reportR1 = "# Tide gauge review\n\n## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken hourly.\n"

func TestSlugsCannotLookLikeUUIDs(t *testing.T) {
	f := setup(t)
	other := f.project(t, "other")
	for _, slug := range []string{other.ID, "00000000-0000-0000-0000-000000000000"} {
		_, err := f.svc.CreateProject(f.ctx, f.owner, slug, "Shadow")
		wantErr(t, err, ErrInvalid)
	}
	f.project(t, "0000-0000") // hyphenated digits that are not UUIDs stay valid
}

// A v1 database may already hold a slug equal to another project's ID.
func TestAmbiguousLegacyReferenceIsRefused(t *testing.T) {
	f := setup(t)
	target := f.project(t, "target")
	noErr(t, f.svc.db.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `INSERT INTO projects (id, slug, name, created_at) VALUES ('legacy-id', ?, 'Legacy', '2026-01-01T00:00:00.000000000Z')`, target.ID)
		return err
	}))

	_, err := f.svc.GetProject(f.ctx, f.owner, target.ID)
	wantErr(t, err, ErrConflict)
	for _, c := range []Principal{f.a, f.b} {
		_, err := f.svc.GetProject(f.ctx, c, target.ID)
		wantErr(t, err, ErrNotFound)
		_, err = f.svc.CreateObject(f.ctx, c, target.ID, "", Draft{Type: TypeFinding, Title: "Misrouted"})
		wantErr(t, err, ErrNotFound)
	}
	// The unambiguous identifiers still work.
	if p, err := f.svc.GetProject(f.ctx, f.a, "target"); err != nil || p.ID != target.ID {
		t.Fatalf("slug lookup = %v, %v", p, err)
	}
	if p, err := f.svc.GetProject(f.ctx, f.b, "legacy-id"); err != nil || p.Slug != target.ID {
		t.Fatalf("id lookup = %v, %v", p, err)
	}
}

// harbor sets up the fictional handoff project with A and B granted and the report at r1.
func harbor(t *testing.T) (*fixture, Object) {
	f := setup(t)
	f.project(t, "harbor-survey")
	report := must(f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", Draft{Type: TypeDocument, Title: "Tide gauge review", Body: reportR1}))
	return f, report
}

func TestHandoffScenario(t *testing.T) {
	f, report := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	note := must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Private: ferry contact", Body: "Call Marisol Quint at 555-0147"}))
	cite := []RefInput{{ObjectID: report.ID, Revision: 1, Section: "Findings"}}

	finding := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "G-7 drift is 4 mm per month", References: cite}))
	decision := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeDecision, Title: "Replace gauge G-7 before March", References: cite}))
	handoff := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: "Decide G-7 replacement",
		Fields:     map[string]string{"progress": "Finding and decision recorded", "next_action": "Request quote from Brightwater Marine"},
		References: []RefInput{{ObjectID: report.ID, Section: "Findings"}}})) // revision 0 pins r1
	for _, o := range []Object{finding, decision, handoff} {
		if o.Author.Name != "Client A" || o.CreatedAt.IsZero() || len(o.References) != 1 || o.References[0].CitedRevision != 1 {
			t.Fatalf("%s stored as %+v", o.Type, o)
		}
	}

	r2 := must(f.svc.UpdateObject(ctx, f.owner, hs, report.ID, "", 1, Draft{Title: report.Title, Body: strings.Replace(reportR1, "4 mm", "9 mm", 1)}))
	if r2.Revision != 2 || r2.CurrentRevision != 2 {
		t.Fatalf("r2 = %+v", r2)
	}

	// B sees cited and current revisions in one read, and both section versions.
	got := must(f.svc.GetObject(ctx, f.b, hs, handoff.ID, 0))
	ref := got.References[0]
	if ref.CitedRevision != 1 || ref.CurrentRevision != 2 || !ref.Outdated || ref.Section != "Findings" || ref.Title != "Tide gauge review" {
		t.Fatalf("handoff reference = %+v", ref)
	}
	if got.Fields["next_action"] != "Request quote from Brightwater Marine" || got.Author.Name != "Client A" {
		t.Fatalf("handoff = %+v", got)
	}
	cited := must(f.svc.ReadSection(ctx, f.b, hs, report.ID, ref.CitedRevision, "Findings"))
	current := must(f.svc.ReadSection(ctx, f.b, hs, report.ID, 0, "Findings"))
	if cited.Content != "Gauge G-7 drifts 4 mm per month." || cited.Revision != 1 || cited.CurrentRevision != 2 {
		t.Fatalf("cited section = %+v", cited)
	}
	if current.Content != "Gauge G-7 drifts 9 mm per month." || current.Revision != 2 {
		t.Fatalf("current section = %+v", current)
	}
	if revs := must(f.svc.ListRevisions(ctx, f.b, hs, report.ID)); len(revs) != 2 || revs[1].Author.Kind != KindOwner {
		t.Fatalf("report history = %+v", revs)
	}

	// The private note stays with the owner.
	for _, c := range []Principal{f.a, f.b} {
		for _, o := range must(f.svc.ListObjects(ctx, c, hs, "", true)) {
			if o.Type == TypeNote {
				t.Fatalf("%s lists the note", c.Name)
			}
		}
		_, err := f.svc.GetObject(ctx, c, hs, note.ID, 0)
		wantErr(t, err, ErrNotFound)
		_, err = f.svc.ListRevisions(ctx, c, hs, note.ID)
		wantErr(t, err, ErrNotFound)
		_, err = f.svc.History(ctx, c, hs, "", 0)
		wantErr(t, err, ErrForbidden)
	}
	if got := must(f.svc.ListObjects(ctx, f.owner, hs, "", false)); len(got) != 5 {
		t.Fatalf("owner lists %d objects", len(got))
	}

	// Owner undoes the decision: it leaves current listings, history keeps everything.
	undone := must(f.svc.UndoObject(ctx, f.owner, hs, decision.ID, "", 1))
	if !undone.Removed || undone.Revision != 2 {
		t.Fatalf("undo = %+v", undone)
	}
	if got := must(f.svc.ListObjects(ctx, f.b, hs, TypeDecision, false)); len(got) != 0 {
		t.Fatalf("undone decision still current: %+v", got)
	}
	if got := must(f.svc.ListObjects(ctx, f.b, hs, TypeDecision, true)); len(got) != 1 || !got[0].Removed {
		t.Fatalf("include_removed = %+v", got)
	}
	if old := must(f.svc.GetObject(ctx, f.b, hs, decision.ID, 1)); old.Removed || old.Title != "Replace gauge G-7 before March" {
		t.Fatalf("historical decision = %+v", old)
	}
	if got := must(f.svc.ListObjects(ctx, f.b, hs, "", false)); len(got) != 3 {
		t.Fatalf("finding, handoff and report should remain, got %+v", got)
	}
	history := must(f.svc.History(ctx, f.owner, hs, "", 0))
	if h := history[0]; h.ObjectID != decision.ID || h.Action != "undo" || h.Undoes != 1 || h.Author.Kind != KindOwner {
		t.Fatalf("latest history = %+v", h)
	}
	if len(history) != 7 {
		t.Fatalf("history has %d entries, want 7", len(history))
	}

	// Undoing the undo restores the decision with its reference.
	restored := must(f.svc.UndoObject(ctx, f.owner, hs, decision.ID, "", 2))
	if restored.Removed || restored.Revision != 3 || len(restored.References) != 1 {
		t.Fatalf("restore = %+v", restored)
	}
	_, err := f.svc.UndoObject(ctx, f.a, hs, decision.ID, "", 3)
	wantErr(t, err, ErrForbidden)

	// Revoking a client hides everything from it.
	noErr(t, f.svc.RevokeClient(ctx, f.owner, f.b.ID))
	_, err = f.svc.GetObject(ctx, f.b, hs, handoff.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.ReadSection(ctx, f.b, hs, report.ID, 1, "Findings")
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.ListObjects(ctx, f.b, hs, "", false)
	wantErr(t, err, ErrNotFound)
	_, err = f.svc.CreateObject(ctx, f.b, hs, "", Draft{Type: TypeFinding, Title: "Sneaky"})
	wantErr(t, err, ErrNotFound)
	noErr(t, f.svc.RevokeClient(ctx, f.owner, f.a.ID))
	_, err = f.svc.UpdateObject(ctx, f.a, hs, finding.ID, "", 1, Draft{Title: "Stale principal"})
	wantErr(t, err, ErrNotFound)
	if got := must(f.svc.ListRevisions(ctx, f.owner, hs, finding.ID)); got[0].Author.Name != "Client A" {
		t.Fatalf("attribution lost after revocation: %+v", got)
	}
}

func TestReferenceValidation(t *testing.T) {
	f, report := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	note := must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Private"}))
	gone := must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeDocument, Title: "Gone"}))
	must(f.svc.UndoObject(ctx, f.owner, hs, gone.ID, "", 1))

	bad := []RefInput{
		{ObjectID: "missing"},
		{ObjectID: note.ID},                 // private note from a shared object
		{ObjectID: report.ID, Revision: 2},  // future revision
		{ObjectID: report.ID, Revision: -1}, // nonsense
		{ObjectID: report.ID, Section: "Missing"},
		{ObjectID: gone.ID, Revision: 2}, // removal
		{ObjectID: ""},
	}
	for _, actor := range []Principal{f.owner, f.a} {
		for _, r := range bad {
			_, err := f.svc.CreateObject(ctx, actor, hs, "", Draft{Type: TypeFinding, Title: "X", References: []RefInput{r}})
			wantErr(t, err, ErrInvalid)
		}
	}
	// Notes may cite notes, but only the owner writes notes.
	must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Linked", References: []RefInput{{ObjectID: note.ID}}}))
	_, err := f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeNote, Title: "Mine"})
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.UpdateObject(ctx, f.a, hs, note.ID, "", 1, Draft{Title: "Edit"})
	wantErr(t, err, ErrNotFound)
	if got := must(f.svc.ListRevisions(ctx, f.owner, hs, note.ID)); len(got) != 1 {
		t.Fatalf("note changed: %+v", got)
	}
}

func TestDraftValidation(t *testing.T) {
	f, report := harbor(t)
	for _, d := range []Draft{
		{Type: "memo", Title: "X"},
		{Type: TypeFinding, Title: " "},
		{Type: TypeFinding, Title: "X", Body: "\xff"},
		{Type: TypeFinding, Title: "X", Body: strings.Repeat("x", maxObjectBody+1)},
		{Type: TypeFinding, Title: "X", Fields: map[string]string{"progress": "no"}},
		{Type: TypeHandoff, Title: "X", Fields: map[string]string{"progress": "missing next action"}},
		{Type: TypeHandoff, Title: "X", Fields: map[string]string{"next_action": strings.Repeat("x", maxFieldRunes+1)}},
	} {
		_, err := f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", d)
		wantErr(t, err, ErrInvalid)
	}
	_, err := f.svc.UpdateObject(f.ctx, f.owner, "harbor-survey", report.ID, "", 0, Draft{Title: "No expectation"})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.UpdateObject(f.ctx, f.owner, "harbor-survey", report.ID, "", 1, Draft{Type: TypeDecision, Title: "Retype"})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "bad key", Draft{Type: TypeFinding, Title: "X"})
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.ListObjects(f.ctx, f.owner, "harbor-survey", "memo", false)
	wantErr(t, err, ErrInvalid)
	_, err = f.svc.GetObject(f.ctx, f.owner, "harbor-survey", report.ID, 9)
	wantErr(t, err, ErrNotFound)
}

func TestConcurrentUpdatesConflict(t *testing.T) {
	f, report := harbor(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, conflicts := 0, 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := []Principal{f.a, f.b}[i%2]
			_, err := f.svc.UpdateObject(f.ctx, c, "harbor-survey", report.ID, "", 1, Draft{Title: "Tide gauge review", Body: c.Name})
			var ce *ConflictError
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.As(err, &ce) && ce.CurrentRevision == 2:
				conflicts++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 || conflicts != 19 {
		t.Fatalf("wins = %d, conflicts = %d", wins, conflicts)
	}
	if revs := must(f.svc.ListRevisions(f.ctx, f.owner, "harbor-survey", report.ID)); len(revs) != 2 {
		t.Fatalf("revisions = %d", len(revs))
	}
	// Removed objects only change through undo.
	must(f.svc.UndoObject(f.ctx, f.owner, "harbor-survey", report.ID, "", 2))
	must(f.svc.UndoObject(f.ctx, f.owner, "harbor-survey", report.ID, "", 3))
	gone := must(f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", Draft{Type: TypeFinding, Title: "Gone"}))
	must(f.svc.UndoObject(f.ctx, f.owner, "harbor-survey", gone.ID, "", 1))
	_, err := f.svc.UpdateObject(f.ctx, f.a, "harbor-survey", gone.ID, "", 2, Draft{Title: "Revive"})
	wantErr(t, err, ErrConflict)
}

func TestIdempotentRetries(t *testing.T) {
	f, report := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	d := Draft{Type: TypeFinding, Title: "G-7 drift is 4 mm per month"}

	var wg sync.WaitGroup
	ids := make([]string, 10)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := f.svc.CreateObject(ctx, f.a, hs, "finding-1", d)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = o.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("retries created different objects: %v", ids)
		}
	}
	if got := must(f.svc.ListObjects(ctx, f.owner, hs, TypeFinding, true)); len(got) != 1 {
		t.Fatalf("findings = %d", len(got))
	}
	// Keys are per principal; reuse with a different request is a conflict.
	_, err := f.svc.CreateObject(ctx, f.a, hs, "finding-1", Draft{Type: TypeFinding, Title: "Other"})
	wantErr(t, err, ErrConflict)
	if o := must(f.svc.CreateObject(ctx, f.b, hs, "finding-1", d)); o.ID == ids[0] {
		t.Fatal("key shared across principals")
	}

	upd := Draft{Title: "Tide gauge review", Body: "v2"}
	first := must(f.svc.UpdateObject(ctx, f.a, hs, report.ID, "upd-1", 1, upd))
	again := must(f.svc.UpdateObject(ctx, f.a, hs, report.ID, "upd-1", 1, upd))
	if first.Revision != 2 || again.Revision != 2 {
		t.Fatalf("update retry = %d, %d", first.Revision, again.Revision)
	}
	u1 := must(f.svc.UndoObject(ctx, f.owner, hs, report.ID, "undo-1", 2))
	u2 := must(f.svc.UndoObject(ctx, f.owner, hs, report.ID, "undo-1", 2))
	if u1.Revision != 3 || u2.Revision != 3 || u2.CurrentRevision != 3 {
		t.Fatalf("undo retry = %+v %+v", u1, u2)
	}
}

func TestSectionParsing(t *testing.T) {
	body := "Intro\n## A ##\none\n### A.1\nnested\n```\n## not a heading\n```\n## B\ntwo\n#hashtag\n# C#\nthree"
	cases := map[string]string{
		"A":   "one\n### A.1\nnested\n```\n## not a heading\n```",
		"A.1": "nested\n```\n## not a heading\n```",
		"B":   "two\n#hashtag",
		"C#":  "three",
	}
	for name, want := range cases {
		if got, ok := section(body, name); !ok || got != want {
			t.Errorf("section %q = %q, %v; want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"not a heading", "hashtag", "Intro", ""} {
		if _, ok := section(body, name); ok {
			t.Errorf("section %q found", name)
		}
	}
}

// The web view's sections() has the same cases.
func TestFencesFollowCommonMark(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want []string
	}{
		"shorter run":          {"````\n```\n# in\n```\n````\n# after", []string{"after"}},
		"longer run closes":    {"```\n# in\n`````  \n# after", []string{"after"}},
		"text after the run":   {"```\n```go\n# in\n```\n# after", []string{"after"}},
		"other character":      {"~~~\n```\n# in\n~~~\n# after", []string{"after"}},
		"inline code":          {"```x``` is code\n\n# after", []string{"after"}},
		"tilde with backticks": {"~~~ `x`\n# in\n~~~\n# after", []string{"after"}},
		"three spaces":         {"   ```\n# in\n   ```\n   # after", []string{"after"}},
		"four spaces":          {"    ```\n# in\n    ```\n    # code\n# two", []string{"two"}},
		"list item":            {"- Run\n\n  ```sh\n  # in\n    ```\n\n# after", []string{"after"}},
		"numbered item":        {"1. Run\n\n    ```\n# in\n   ```\n# after", []string{"after"}},
		"tab":                  {"\t```\n# in\n       ```\n# after\n\t# code", []string{"after"}},
		"indented closing":     {"```\n    ```\n# in\n```\n# after", []string{"after"}},
		"in a nested list":     {"1. a\n    - b\n\n        ```sh\n        # in\n        ```\n# after", []string{"after"}},
		"other spaces":         {"\u00a0~~~\n\u00a0# no\n# one\n~~~\n~~~\u00a0\n# in", []string{"one"}},
		"unclosed":             {"# before\r\n```\r\n# in", []string{"before"}},
	} {
		var code fence
		var got []string
		for _, line := range strings.Split(c.body, "\n") {
			if l, text := code.heading(line); l > 0 {
				got = append(got, text)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: headings %q, want %q", name, got, c.want)
		}
	}
	if got, ok := section("# A\n````\n```\n# B\n````\nend\n# B\ntrue", "A"); !ok || got != "````\n```\n# B\n````\nend" {
		t.Errorf("section A = %q %v", got, ok)
	}
	if got, _ := section("# A\n````\n```\n# B\n````\nend\n# B\ntrue", "B"); got != "true" {
		t.Errorf("section B = %q", got)
	}
	if main, pages := skillPages("Do it.\n````\n```\n# in\n````\n# Page"); main != "Do it.\n````\n```\n# in\n````" || !slices.Equal(pages, []string{"Page"}) {
		t.Errorf("skill %q, pages %q", main, pages)
	}
}

// Up to 0.4.0 the lines after ``` inside a longer fence were not code. What cites a heading
// found among them stays readable and can be saved again.
func TestSectionsCitedBeforeCommonMarkFences(t *testing.T) {
	f := setup(t)
	f.project(t, "hs")
	doc := must(f.svc.CreateObject(f.ctx, f.a, "hs", "", Draft{Type: TypeDocument, Title: "Doc", Body: "````\n```\n# Old\ntext\n````"}))
	refs := []RefInput{{ObjectID: doc.ID, Revision: 1, Section: "Old"}}
	x := must(f.svc.CreateObject(f.ctx, f.a, "hs", "", Draft{Type: TypeDocument, Title: "Citing", References: refs}))
	must(f.svc.UpdateObject(f.ctx, f.a, "hs", x.ID, "", 1, Draft{Title: "Citing", Body: "Edited", References: refs}))
	if s := must(f.svc.ReadSection(f.ctx, f.a, "hs", doc.ID, 1, "Old")); s.Content != "text\n````" {
		t.Fatalf("section %+v", s)
	}
}

func TestObjectsSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db := must(store.Open(ctx, dir))
	svc := New(db)
	owner := must(svc.Authenticate(ctx, must(svc.BootstrapOwner(ctx, false))))
	must(svc.CreateProject(ctx, owner, "demo", "Demo"))
	doc := must(svc.CreateObject(ctx, owner, "demo", "k", Draft{Type: TypeDocument, Title: "Doc", Body: reportR1}))
	db.Close()

	db = must(store.Open(ctx, dir))
	defer db.Close()
	svc = New(db)
	if got := must(svc.GetObject(ctx, owner, "demo", doc.ID, 1)); got.Body != reportR1 {
		t.Fatalf("after reopen: %+v", got)
	}
	if again := must(svc.CreateObject(ctx, owner, "demo", "k", Draft{Type: TypeDocument, Title: "Doc", Body: reportR1})); again.ID != doc.ID {
		t.Fatal("idempotency key forgotten across restart")
	}
}

// A write whose context ends right after the commit still reports the stored object.
func TestCommittedWriteSurvivesCancellation(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "late", "Late"))
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.svc.OnCommit(func(Event) { cancel() })
	obj, err := f.svc.CreateObject(ctx, f.owner, "late", "", Draft{Type: TypeFinding, Title: "Committed"})
	if err != nil || obj.Title != "Committed" || obj.Revision != 1 {
		t.Fatalf("got %+v, %v", obj, err)
	}
}

func TestListObjectsWithExcerpts(t *testing.T) {
	f, report := harbor(t)
	ctx, hs := f.ctx, "harbor-survey"
	long := strings.Repeat("é", 400)
	h := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: "Decide G-7",
		Fields: map[string]string{"next_action": "Request  a\nquote", "progress": "Drift measured"}}))
	withBody := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeHandoff, Title: "Order parts",
		Body: "Supplier **confirmed**.", Fields: map[string]string{"next_action": "Pay"}}))
	big := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "Long", Body: long}))
	gone := must(f.svc.CreateObject(ctx, f.a, hs, "", Draft{Type: TypeFinding, Title: "Gone", Body: "Secret drift"}))
	must(f.svc.UndoObject(ctx, f.owner, hs, gone.ID, "", 1))
	note := must(f.svc.CreateObject(ctx, f.owner, hs, "", Draft{Type: TypeNote, Title: "Private", Body: "Budget worries"}))

	want := map[string]string{
		report.ID:   "Findings Gauge G-7 drifts 4 mm per month. Method Readings taken hourly.",
		h.ID:        "Request a quote",
		withBody.ID: "Supplier confirmed.",
		big.ID:      strings.Repeat("é", 160) + "…",
		gone.ID:     "",
		note.ID:     "Budget worries",
	}
	got := must(f.svc.ListObjectsPage(ctx, f.owner, hs, ListOptions{IncludeRemoved: true, Excerpts: true}))
	if len(got) != len(want) {
		t.Fatalf("owner listing = %d entries", len(got))
	}
	for _, c := range got {
		if c.Excerpt != want[c.ObjectID] {
			t.Errorf("%s excerpt = %q, want %q", c.Title, c.Excerpt, want[c.ObjectID])
		}
	}
	// A client never sees a private note, and the default listing carries no excerpt.
	for _, c := range must(f.svc.ListObjectsPage(ctx, f.b, hs, ListOptions{Excerpts: true})) {
		if c.ObjectID == note.ID || c.ObjectID == gone.ID {
			t.Fatalf("client listing has %s", c.Title)
		}
	}
	if got := must(f.svc.ListObjectsPage(ctx, f.b, hs, ListOptions{Type: TypeHandoff, Excerpts: true})); len(got) != 2 {
		t.Fatalf("handoff filter = %d", len(got))
	}
	for _, c := range must(f.svc.ListObjects(ctx, f.owner, hs, "", true)) {
		if c.Excerpt != "" {
			t.Fatalf("default listing has excerpt %q", c.Excerpt)
		}
	}
}

func TestPlainExcerpt(t *testing.T) {
	for body, want := range map[string]string{
		"":               "",
		"# Title only\n": "",
		"\n\n# Title\n\nFirst *line*.\n## Next\nMore":                                            "First line. Next More",
		"Intro\n# Later heading":                                                                 "Intro Later heading",
		"```go\ncode()\n```\n# Kept heading\n> quoted [link](http://x) ![alt](i.png)":            "Kept heading quoted link alt",
		"- [x] done\n1. `step` one\n---\n| a | b |\n|---|---|\n<b>bold</b> ~~old~~ __u__":        "done step one a b bold old u",
		"---\ntags: [demo]\n---\nStart with [[Plan#Risks|the plan]], [[Guide#Top]] and [[Map]].": "Start with the plan, Guide and Map.",
		"---\nAn unclosed rule":                                                                  "An unclosed rule",
		"> [!NOTE]\n> An _italic_ word, a snake_case_name.":                                      "An italic word, a snake_case_name.",
		"日本語の文章です。":                                                                              "日本語の文章です。",
	} {
		if got := plainExcerpt(body, excerptRunes); got != want {
			t.Errorf("plainExcerpt(%q) = %q, want %q", body, got, want)
		}
	}
	fenced := "Do\n````\n```\n# in\n````\n- a\n    - b\n\n        ```sh\n        run\n        ```\n```x``` after"
	if got := plainExcerpt(fenced, excerptRunes); got != "Do a b x after" {
		t.Errorf("around code = %q", got)
	}
	if got := plainExcerpt("one two three four", 9); got != "one two…" {
		t.Errorf("clipped = %q", got)
	}
}
