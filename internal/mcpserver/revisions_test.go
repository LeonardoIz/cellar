package mcpserver_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

type revPage struct {
	Revisions          []core.Change `json:"revisions"`
	NextBeforeRevision int           `json:"next_before_revision"`
}

func (p revPage) numbers() []int {
	var n []int
	for _, c := range p.Revisions {
		n = append(n, c.Revision)
	}
	return n
}

// TestRevisionsModule runs the second internal module through discover, describe and
// execute: paging, cursors under concurrent writes, privacy, validation, access
// removal and attribution.
func TestRevisionsModule(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	must(e.svc.CreateProject(ctx, e.owner, "rv", "Revisions"))
	must(e.svc.CreateProject(ctx, e.owner, "other", "Other"))
	doc := must(e.svc.CreateObject(ctx, e.owner, "rv", "", core.Draft{Type: core.TypeDocument, Title: "Pier report", Body: "secret body r1"}))
	// Revisions 2 to 14 alternate between Client A (even) and the owner (odd); 15 undoes 14.
	for rev := 2; rev <= 14; rev++ {
		actor := e.owner
		if rev%2 == 0 {
			actor = e.a
		}
		must(e.svc.UpdateObject(ctx, actor, "rv", doc.ID, "", rev-1, core.Draft{Title: fmt.Sprintf("Pier report r%d", rev), Body: "secret body"}))
	}
	must(e.svc.UndoObject(ctx, e.owner, "rv", doc.ID, "", 14))
	note := must(e.svc.CreateObject(ctx, e.owner, "rv", "", core.Draft{Type: core.TypeNote, Title: "Private", Body: "x"}))
	elsewhere := must(e.svc.CreateObject(ctx, e.owner, "other", "", core.Draft{Type: core.TypeFinding, Title: "Elsewhere"}))

	a := e.connect("Client A")
	var found struct{ Operations []struct{ Name string } }
	ok(t, a, "discover", map[string]any{"query": "revision history"}, &found)
	if len(found.Operations) == 0 || found.Operations[0].Name != "revisions.list" {
		t.Fatalf("discover: %+v", found)
	}
	var desc struct {
		Effects, Version string
		Permissions      []string
		InputSchema      struct {
			Properties map[string]any
			Required   []string
		} `json:"input_schema"`
	}
	ok(t, a, "describe", map[string]any{"name": "revisions.list"}, &desc)
	if desc.Effects != "read" || desc.Version != "1.0.0" || strings.Join(desc.Permissions, ",") != "objects:read" ||
		len(desc.InputSchema.Properties) != 4 || strings.Join(desc.InputSchema.Required, ",") != "project,object_id" {
		t.Fatalf("describe: %+v", desc)
	}

	list := func(args map[string]any) revPage {
		t.Helper()
		args["project"], args["object_id"] = "rv", doc.ID
		var p revPage
		text := ok(t, a, "execute", exec("revisions.list", args), &p)
		if strings.Contains(text, "secret body") || strings.Contains(text, `"body"`) {
			t.Fatalf("page carries bodies: %s", text)
		}
		return p
	}
	want := func(p revPage, revs string, next int) {
		t.Helper()
		if got := fmt.Sprint(p.numbers()); got != revs || p.NextBeforeRevision != next {
			t.Fatalf("page %s next %d, want %s next %d", got, p.NextBeforeRevision, revs, next)
		}
	}

	// Default page of 10, newest first, with attribution and actions.
	first := list(map[string]any{})
	want(first, "[15 14 13 12 11 10 9 8 7 6]", 6)
	if c := first.Revisions[0]; c.Action != "undo" || c.Undoes != 14 || c.Author.Kind != core.KindOwner {
		t.Fatalf("revision 15: %+v", c)
	}
	if c := first.Revisions[1]; c.Action != "update" || c.Author.ID != e.a.ID || c.Author.Name != "Client A" || c.Title != "Pier report r14" {
		t.Fatalf("revision 14: %+v", c)
	}

	// A newer write does not shift the exclusive cursor: no gaps, no repeats.
	must(e.svc.UpdateObject(ctx, e.a, "rv", doc.ID, "", 15, core.Draft{Title: "Pier report r16", Body: "secret body"}))
	last := list(map[string]any{"before_revision": first.NextBeforeRevision})
	want(last, "[5 4 3 2 1]", 0)
	if c := last.Revisions[4]; c.Action != "create" || c.Author.Kind != core.KindOwner {
		t.Fatalf("revision 1: %+v", c)
	}
	want(list(map[string]any{"limit": 3}), "[16 15 14]", 14)

	// Exact boundaries: a full last page has no cursor; nothing below 1 is an empty page.
	want(list(map[string]any{"before_revision": 6, "limit": 5}), "[5 4 3 2 1]", 0)
	want(list(map[string]any{"before_revision": 7, "limit": 5}), "[6 5 4 3 2]", 2)
	want(list(map[string]any{"limit": 20}), "[16 15 14 13 12 11 10 9 8 7 6 5 4 3 2 1]", 0)
	want(list(map[string]any{"before_revision": 1}), "[]", 0)
	want(list(map[string]any{"before_revision": 100, "limit": 1}), "[16]", 16)

	// Invalid input.
	for _, args := range []map[string]any{
		{"project": "rv", "object_id": doc.ID, "limit": 21},
		{"project": "rv", "object_id": doc.ID, "limit": -1},
		{"project": "rv", "object_id": doc.ID, "before_revision": -1},
		{"project": "rv", "object_id": doc.ID, "limit": "5"},
		{"project": "rv", "object_id": doc.ID, "body": true},
		{"project": "rv", "object_id": ""},
		{"project": "rv"},
	} {
		fails(t, a, "execute", exec("revisions.list", args), "invalid:")
	}

	// Privacy and project scoping: a note, an object of another project and an unknown
	// ID look the same to a client; the owner still sees the note.
	for _, args := range []map[string]any{
		{"project": "rv", "object_id": note.ID},
		{"project": "rv", "object_id": elsewhere.ID},
		{"project": "rv", "object_id": "no-such-object"},
		{"project": "nope", "object_id": doc.ID},
	} {
		fails(t, a, "execute", exec("revisions.list", args), "not_found:")
	}
	var own revPage
	ok(t, e.connect("owner"), "execute", exec("revisions.list", map[string]any{"project": "rv", "object_id": note.ID}), &own)
	want(own, "[1]", 0)
}
