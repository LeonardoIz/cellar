package mcpserver_test

import (
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

// Global memory is read through execute when the client's access includes it, in bounded pages, and
// never through the project tools.
func TestGlobalMemoryOverMCP(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	a, b, owner := e.connect("Client A"), e.connect("Client B"), e.connect("owner")
	var ids []string
	for _, title := range []string{"Answer in Spanish", "Prefer Gemini", "Old finding"} {
		ids = append(ids, must(e.svc.CreateGlobal(ctx, e.owner, "", core.GlobalDraft{Kind: core.GlobalContext, Title: title, Body: "zephyr"})).ID)
	}
	must(e.svc.RemoveGlobal(ctx, e.owner, ids[2], "", 1))
	must(e.svc.CreateProject(ctx, e.owner, "alpha", "Alpha"))

	fails(t, a, "execute", exec("global.list", nil), "forbidden: the owner has given this client no access to global memory")
	fails(t, a, "execute", exec("global.read", map[string]any{"entry_id": ids[0]}), "forbidden:")
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}

	// Without a project, search covers Global, for a client with access to it only.
	var found core.SearchResult
	ok(t, a, "search", map[string]any{"query": "zephyr"}, &found)
	if len(found.Results) != 2 || !found.Results[0].Global || found.Results[0].Type != core.GlobalContext {
		t.Fatalf("search everywhere: %+v", found)
	}
	ok(t, b, "search", map[string]any{"query": "zephyr"}, &found)
	if len(found.Results) != 0 {
		t.Fatalf("search without global access: %+v", found)
	}
	// A blank project is an unknown one, not every project.
	for _, project := range []string{"", "  "} {
		fails(t, a, "search", map[string]any{"project": project, "query": "zephyr"}, "not_found:")
	}

	var page struct {
		Entries   []core.GlobalChange
		NextAfter string `json:"next_after"`
	}
	ok(t, a, "execute", exec("global.list", map[string]any{"limit": 1}), &page)
	first := page.Entries[0].EntryID
	if len(page.Entries) != 1 || page.NextAfter != first {
		t.Fatalf("first page %+v", page)
	}
	page.NextAfter = ""
	ok(t, a, "execute", exec("global.list", map[string]any{"after": first, "limit": 1}), &page)
	if len(page.Entries) != 1 || page.NextAfter != "" || page.Entries[0].EntryID == first {
		t.Fatalf("last page (the removed entry is hidden) %+v", page)
	}
	fails(t, a, "execute", exec("global.list", map[string]any{"limit": 51}), "invalid:")
	fails(t, a, "execute", exec("global.list", map[string]any{"kind": "note"}), "invalid:")

	var entry core.GlobalEntry
	ok(t, a, "execute", exec("global.read", map[string]any{"entry_id": ids[1]}), &entry)
	if entry.Title != "Prefer Gemini" || entry.Body != "zephyr" || entry.Revision != 1 {
		t.Fatalf("read %+v", entry)
	}
	fails(t, a, "execute", exec("global.read", map[string]any{"entry_id": ids[2]}), "not_found:")
	fails(t, a, "execute", exec("global.read", map[string]any{"entry_id": ids[1], "revision": -1}), "invalid:")
	fails(t, b, "execute", exec("global.list", nil), "forbidden:")

	record := map[string]any{"kind": "decision", "title": "Ship small", "idempotency_key": "k1"}
	fails(t, a, "execute", exec("global.record", record), "forbidden: the owner has given this client read-only access")
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, core.AccessFull); err != nil {
		t.Fatal(err)
	}
	ok(t, a, "execute", exec("global.record", record), &entry)
	if entry.Author.ID != e.a.ID || entry.Kind != core.GlobalDecision {
		t.Fatalf("recorded %+v", entry)
	}
	update := map[string]any{"entry_id": entry.ID, "expected_revision": 1, "title": "Ship small", "body": "Always."}
	ok(t, a, "execute", exec("global.update", update), &entry)
	fails(t, a, "execute", exec("global.update", update), "conflict:")
	if entry.Revision != 2 || entry.Body != "Always." {
		t.Fatalf("updated %+v", entry)
	}
	must(e.svc.RemoveGlobal(ctx, e.owner, entry.ID, "", 2))

	// The project tools never return global memory.
	if text := ok(t, a, "search", map[string]any{"project": "alpha", "query": "zephyr"}, nil); text != `{"results":[],"search_modes":["fts5"]}` {
		t.Fatalf("search %s", text)
	}
	fails(t, a, "read", map[string]any{"project": "alpha", "object_id": ids[0]}, "not_found:")

	// Withdrawing it applies on the next call; the owner always reads.
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, core.AccessProjects); err != nil {
		t.Fatal(err)
	}
	fails(t, a, "execute", exec("global.list", nil), "forbidden:")
	ok(t, owner, "execute", exec("global.list", nil), &page)
	if len(page.Entries) != 2 {
		t.Fatalf("owner list %+v", page)
	}
}
