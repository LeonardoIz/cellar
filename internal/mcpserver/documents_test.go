package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/core"
)

type canvasPage struct {
	ObjectID        string               `json:"object_id"`
	Revision        int                  `json:"revision"`
	CurrentRevision int                  `json:"current_revision"`
	TotalElements   int                  `json:"total_elements"`
	Matched         int                  `json:"matched"`
	Elements        []core.CanvasElement `json:"elements"`
	NextOffset      int                  `json:"next_offset"`
	References      []core.Reference     `json:"references"`
}

type written struct {
	ObjectID string `json:"object_id"`
	Type     string `json:"type"`
	Format   string `json:"format"`
	Title    string `json:"title"`
	Revision int    `json:"revision"`
	Elements int    `json:"elements"`
}

// subscribe opens the owner's live stream on the test server and waits for ready.
func (e *env) subscribe() *websocket.Conn {
	e.t.Helper()
	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/api/v1/live"
	c, _, err := websocket.Dial(e.ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {e.srv.URL}}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.CloseNow() })
	if err := c.Write(e.ctx, websocket.MessageText, []byte(`{"type":"auth","token":"`+e.tokens["owner"]+`"}`)); err != nil {
		e.t.Fatal(err)
	}
	if m := notice(e.t, c); m["type"] != "ready" {
		e.t.Fatalf("want ready, got %v", m)
	}
	return c
}

// try runs execute without failing the test, so goroutines can use it.
func try(cs *mcp.ClientSession, args map[string]any) (string, bool) {
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "execute", Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func notice(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("live: %v", err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

// TestCanvasRelay hands a shared canvas between two MCP clients over loopback HTTP:
// idempotent creation, bounded paged reads, a concurrent conflict and its retry, live
// notices, note privacy (also through card references), Markdown documents, memory
// revisions, and revocation.
func TestCanvasRelay(t *testing.T) {
	e := setup(t)
	ctx, pj := e.ctx, "relay"
	must(e.svc.CreateProject(ctx, e.owner, pj, "Relay"))
	finding := must(e.svc.CreateObject(ctx, e.owner, pj, "", core.Draft{Type: core.TypeFinding, Title: "Pump P-2 cycles hourly", Body: "## Detail\n\nSeen at night.\n"}))
	note := must(e.svc.CreateObject(ctx, e.owner, pj, "", core.Draft{Type: core.TypeNote, Title: "Private plan", Body: "Marisol 555-0147"}))
	noteCanvas := must(e.svc.CreateCanvas(ctx, e.owner, pj, "", core.TypeNote, "Private board",
		core.Canvas{Version: core.CanvasVersion, Elements: []core.CanvasElement{{ID: "s", Kind: core.KindSticky, Width: 1, Height: 1, Text: "Secret sticky"}}}))
	live := e.subscribe()
	a, b := e.connect("Client A"), e.connect("Client B")

	var found struct{ Operations []struct{ Name string } }
	ok(t, a, "discover", map[string]any{"query": "canvas edit"}, &found)
	if len(found.Operations) == 0 || !strings.HasPrefix(found.Operations[0].Name, "canvases.") {
		t.Fatalf("discover canvas: %+v", found)
	}

	// A creates the canvas; the retry with the same key returns it without a second write.
	create := exec("canvases.create", map[string]any{"project": pj, "title": "Pump board", "idempotency_key": "board-1",
		"elements": []map[string]any{
			{"id": "t1", "kind": "text", "x": 0, "y": 0, "width": 100, "height": 40, "text": "Pumps"},
			{"id": "c1", "kind": "card", "x": 0, "y": 100, "width": 200, "height": 80, "object_id": finding.ID, "section": "Detail"},
			{"id": "far", "kind": "sticky", "x": 5000, "y": 5000, "width": 50, "height": 50, "text": "Far away"},
			{"id": "a1", "kind": "arrow", "from": "t1", "to": "far"},
		}})
	var cv, again written
	text := ok(t, a, "execute", create, &cv)
	ok(t, a, "execute", create, &again)
	if cv.ObjectID == "" || cv != again || cv.Revision != 1 || cv.Type != "document" || cv.Format != "canvas" || cv.Elements != 4 {
		t.Fatalf("create %+v, retry %+v", cv, again)
	}
	if len(text) > 300 || strings.Contains(text, "Pumps") {
		t.Fatalf("write result is not compact: %s", text)
	}
	if m := notice(t, live); m["kind"] != "objects" || m["object_id"] != cv.ObjectID || m["revision"] != 1.0 {
		t.Fatalf("live create: %v", m)
	}

	// B finds it beside no private canvas and reads it in bounded pages.
	var list struct{ Canvases []core.Change }
	ok(t, b, "execute", exec("canvases.list", map[string]any{"project": pj}), &list)
	if len(list.Canvases) != 1 || list.Canvases[0].ObjectID != cv.ObjectID {
		t.Fatalf("B canvases %+v", list)
	}
	var page canvasPage
	page = canvasPage{}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "limit": 3}), &page)
	if page.TotalElements != 4 || len(page.Elements) != 3 || page.NextOffset != 3 || page.Elements[1].Revision != 1 || len(page.References) != 1 {
		t.Fatalf("page 1 %+v", page)
	}
	rev := page.Revision
	page = canvasPage{}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "revision": rev, "offset": 3}), &page)
	if len(page.Elements) != 1 || page.Elements[0].ID != "a1" || page.NextOffset != 0 {
		t.Fatalf("page 2 %+v", page)
	}
	page = canvasPage{}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID,
		"region": map[string]any{"x": 4900, "y": 4900, "width": 200, "height": 200}}), &page)
	if page.Matched != 2 || page.Elements[0].ID != "far" || page.Elements[1].ID != "a1" {
		t.Fatalf("region %+v", page)
	}
	page = canvasPage{}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "ids": []string{"c1", "missing"}}), &page)
	if page.Matched != 1 || page.Elements[0].ID != "c1" {
		t.Fatalf("ids %+v", page)
	}
	fails(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "limit": 201}), "invalid:")

	// A page also stops at its byte budget, well inside the response limit.
	big := core.Canvas{Version: core.CanvasVersion}
	for i := range 55 {
		big.Elements = append(big.Elements, core.CanvasElement{ID: fmt.Sprintf("e%d", i), Kind: core.KindText, Width: 1, Height: 1, Text: strings.Repeat("x", 4000)})
	}
	wall := must(e.svc.CreateCanvas(ctx, e.owner, pj, "", core.TypeDocument, "Wall", big))
	page = canvasPage{}
	text = ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": wall.ID}), &page)
	if page.NextOffset == 0 || page.NextOffset != len(page.Elements) || len(text) > 200<<10 {
		t.Fatalf("budget: %d elements, next %d, %d bytes", len(page.Elements), page.NextOffset, len(text))
	}
	if m := notice(t, live); m["object_id"] != wall.ID {
		t.Fatalf("live wall: %v", m)
	}

	// The generic read and context never carry the canvas JSON.
	var obj core.Object
	raw := ok(t, b, "read", map[string]any{"project": pj, "object_id": cv.ObjectID}, &obj)
	if obj.Format != "canvas" || len(obj.Fields) != 0 || strings.Contains(raw, `\"elements\"`) || !strings.Contains(obj.Body, "Far away") {
		t.Fatalf("read canvas: %s", raw)
	}
	if c, _ := call(t, b, "context", map[string]any{"project": pj, "task": "pump board"}); strings.Contains(c, `elements`) || strings.Contains(c, "Secret sticky") {
		t.Fatalf("context: %s", c)
	}

	// A and B edit revision 1 at the same time: exactly one wins, the other gets a conflict.
	edits := []map[string]any{
		exec("canvases.apply", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 1, "idempotency_key": "a-move",
			"upsert": []map[string]any{{"id": "t1", "kind": "text", "x": 10, "y": 0, "width": 100, "height": 40, "text": "Pumps (A)"}}}),
		exec("canvases.apply", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 1, "idempotency_key": "b-note",
			"upsert": []map[string]any{{"id": "s2", "kind": "sticky", "x": 0, "y": 300, "width": 60, "height": 60, "text": "Check P-3 (B)", "color": "yellow"}}}),
	}
	clients := []string{"A", "B"}
	results := make([]string, 2)
	errs := make([]bool, 2)
	var wg sync.WaitGroup
	sessions := []*mcp.ClientSession{a, b}
	for i, cs := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := try(cs, edits[i])
			results[i], errs[i] = res, err
		}()
	}
	wg.Wait()
	if errs[0] == errs[1] {
		t.Fatalf("want one winner: %v", results)
	}
	win, lose := 0, 1
	if errs[0] {
		win, lose = 1, 0
	}
	if !strings.HasPrefix(results[lose], "conflict:") || !strings.Contains(results[lose], "current_revision 2") {
		t.Fatalf("%s lost with %s", clients[lose], results[lose])
	}
	if m := notice(t, live); m["object_id"] != cv.ObjectID || m["revision"] != 2.0 {
		t.Fatalf("live edit: %v", m)
	}
	// The winner retries after a lost response: same revision, nothing new written.
	var w written
	if res, failed := try(sessions[win], edits[win]); failed || json.Unmarshal([]byte(res), &w) != nil || w.Revision != 2 {
		t.Fatalf("winner retry: %s", res)
	}
	// The loser rereads and applies on top of the winner's change.
	page = canvasPage{}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "limit": 1}), &page)
	retry := edits[lose]["arguments"].(map[string]any)
	retry["expected_revision"], retry["idempotency_key"] = page.CurrentRevision, clients[lose]+"-retry"
	if res, failed := try(sessions[lose], edits[lose]); failed || json.Unmarshal([]byte(res), &w) != nil || w.Revision != 3 || w.Elements != 5 {
		t.Fatalf("loser retry: %s", res)
	}
	if m := notice(t, live); m["revision"] != 3.0 {
		t.Fatalf("live retry: %v", m)
	}
	page = canvasPage{}
	ok(t, a, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "ids": []string{"t1", "s2"}}), &page)
	if page.Revision != 3 || page.Matched != 2 || page.Elements[0].Text != "Pumps (A)" || page.Elements[1].Text != "Check P-3 (B)" {
		t.Fatalf("merged %+v", page)
	}
	if revs := must(e.svc.ListRevisions(ctx, e.owner, pj, cv.ObjectID)); len(revs) != 3 {
		t.Fatalf("revisions %d", len(revs))
	}
	// The canvas and the Wall: retries created nothing more.
	if all := must(e.svc.ListObjects(ctx, e.owner, pj, core.TypeDocument, false)); len(all) != 2 {
		t.Fatalf("duplicate documents: %+v", all)
	}
	page = canvasPage{}
	ok(t, a, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID, "revision": 1, "ids": []string{"t1"}}), &page)
	if page.Revision != 1 || page.CurrentRevision != 3 || page.Elements[0].Text != "Pumps" {
		t.Fatalf("revision 1 %+v", page)
	}

	// Private notes stay invisible, directly and as card or reference targets.
	for _, args := range []map[string]any{
		exec("canvases.read", map[string]any{"project": pj, "object_id": noteCanvas.ID}),
		exec("canvases.apply", map[string]any{"project": pj, "object_id": noteCanvas.ID, "expected_revision": 1, "delete": []string{"s"}}),
		exec("documents.update", map[string]any{"project": pj, "object_id": note.ID, "expected_revision": 1, "body": "x"}),
		exec("memory.update", map[string]any{"project": pj, "object_id": note.ID, "expected_revision": 1, "body": "x"}),
	} {
		fails(t, b, "execute", args, "not_found:")
	}
	fails(t, b, "execute", exec("canvases.apply", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 3,
		"upsert": []map[string]any{{"id": "leak", "kind": "card", "x": 0, "y": 0, "width": 1, "height": 1, "object_id": note.ID}}}), "invalid:")
	fails(t, b, "execute", exec("documents.create", map[string]any{"project": pj, "title": "Leak", "references": []map[string]any{{"object_id": note.ID}}}), "invalid:")
	owner := e.connect("owner")
	fails(t, owner, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": note.ID, "expected_revision": 1, "body": "x"}), "invalid:")

	// Markdown documents: create, then a partial revision that keeps what it omits.
	var doc written
	ok(t, b, "execute", exec("documents.create", map[string]any{"project": pj, "title": "Pump notes", "body": "## Plan\n\nSwap P-2.\n",
		"references": []map[string]any{{"object_id": finding.ID}}, "idempotency_key": "doc-1"}), &doc)
	if doc.Revision != 1 || doc.Format != "markdown" || doc.Type != "document" {
		t.Fatalf("document %+v", doc)
	}
	ok(t, a, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": doc.ObjectID, "expected_revision": 1, "title": "Pump notes v2"}), &doc)
	got := must(e.svc.GetObject(ctx, e.owner, pj, doc.ObjectID, 0))
	if got.Revision != 2 || got.Title != "Pump notes v2" || got.Body != "## Plan\n\nSwap P-2.\n" || len(got.References) != 1 || got.Author.ID != e.a.ID {
		t.Fatalf("document r2 %+v", got)
	}
	fails(t, b, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": doc.ObjectID, "expected_revision": 1, "body": "stale"}), "conflict:")
	fails(t, b, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": doc.ObjectID, "expected_revision": 99, "body": "future"}), "conflict:")
	fails(t, b, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 3, "body": "x"}), "invalid:")
	fails(t, b, "execute", exec("documents.update", map[string]any{"project": pj, "object_id": finding.ID, "expected_revision": 1, "body": "x"}), "invalid:")

	// Memory revisions: a finding's body, a handoff's next action.
	upd := exec("memory.update", map[string]any{"project": pj, "object_id": finding.ID, "expected_revision": 1,
		"body": "## Detail\n\nSeen at night and at noon.\n", "idempotency_key": "f-2"})
	var f written
	ok(t, b, "execute", upd, &f)
	ok(t, b, "execute", upd, &f)
	if f.Revision != 2 || f.Title != "Pump P-2 cycles hourly" || len(must(e.svc.ListRevisions(ctx, e.owner, pj, finding.ID))) != 2 {
		t.Fatalf("finding %+v", f)
	}
	var h core.Object
	ok(t, a, "execute", exec("handoffs.record", map[string]any{"project": pj, "objective": "Swap P-2", "next_action": "Order part", "progress": "Diagnosed"}), &h)
	ok(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": h.ID, "expected_revision": 1, "next_action": "Install part"}), &f)
	if got := must(e.svc.GetObject(ctx, e.owner, pj, h.ID, 0)); got.Fields["next_action"] != "Install part" || got.Fields["progress"] != "Diagnosed" || got.Title != "Swap P-2" {
		t.Fatalf("handoff %+v", got.Fields)
	}
	// Closing keeps the rest, and a later update keeps it closed until it is opened again.
	for i, step := range []struct {
		args   map[string]any
		closed string
	}{{map[string]any{"closed": true}, core.StatusDone}, {map[string]any{"progress": "Installed"}, core.StatusDone}, {map[string]any{"closed": false}, ""}} {
		step.args["project"], step.args["object_id"], step.args["expected_revision"] = pj, h.ID, i+2
		ok(t, b, "execute", exec("memory.update", step.args), &f)
		if got := must(e.svc.GetObject(ctx, e.owner, pj, h.ID, 0)); got.Fields[core.FieldStatus] != step.closed || got.Fields["next_action"] != "Install part" {
			t.Fatalf("step %d: handoff %+v", i, got.Fields)
		}
	}
	fails(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": finding.ID, "expected_revision": 2, "closed": true}), "invalid:")
	// A superseded finding or document is marked, and later updates keep the mark.
	mark := func(op, id string, rev int, args map[string]any) core.Object {
		t.Helper()
		args["project"], args["object_id"], args["expected_revision"] = pj, id, rev
		ok(t, b, "execute", exec(op, args), nil)
		return must(e.svc.GetObject(ctx, e.owner, pj, id, 0))
	}
	m := mark("memory.update", finding.ID, 2, map[string]any{"historical": true, "replaced_by": doc.ObjectID})
	if m.Fields[core.FieldStatus] != core.StatusHistorical || m.Fields[core.FieldReplacedBy] != doc.ObjectID || len(m.References) != 1 {
		t.Fatalf("marked %+v", m)
	}
	if m = mark("memory.update", finding.ID, 3, map[string]any{"body": "Old."}); m.Fields[core.FieldReplacedBy] != doc.ObjectID {
		t.Fatalf("edit lost the mark %+v", m.Fields)
	}
	if m = mark("memory.update", finding.ID, 4, map[string]any{"references": []map[string]any{}}); m.Fields[core.FieldReplacedBy] != "" || m.Fields[core.FieldStatus] == "" {
		t.Fatalf("references replaced %+v", m.Fields)
	}
	if m = mark("memory.update", finding.ID, 5, map[string]any{"historical": false}); len(m.Fields) != 0 {
		t.Fatalf("current again %+v", m.Fields)
	}
	fails(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": finding.ID, "expected_revision": 6, "replaced_by": doc.ObjectID}), "invalid:")
	fails(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": h.ID, "expected_revision": 5, "historical": true}), "invalid:")
	old := must(e.svc.CreateCanvas(ctx, e.owner, pj, "", core.TypeDocument, "Old board", core.Canvas{Version: core.CanvasVersion, Elements: []core.CanvasElement{}}))
	if m = mark("documents.update", old.ID, 1, map[string]any{"historical": true, "replaced_by": doc.ObjectID}); m.Fields[core.FieldReplacedBy] != doc.ObjectID {
		t.Fatalf("marked canvas %+v", m.Fields)
	}
	ok(t, b, "execute", exec("canvases.apply", map[string]any{"project": pj, "object_id": old.ID, "expected_revision": 2, "title": "Old board"}), nil)
	var read struct {
		Historical bool
		ReplacedBy string `json:"replaced_by"`
	}
	ok(t, b, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": old.ID}), &read)
	if !read.Historical || read.ReplacedBy != doc.ObjectID {
		t.Fatalf("canvas read %+v", read)
	}

	// What cites an older revision is listed, a page at a time.
	cited := must(e.svc.CreateObject(ctx, e.owner, pj, "", core.Draft{Type: core.TypeDocument, Title: "Cited"}))
	citer := must(e.svc.CreateObject(ctx, e.owner, pj, "", core.Draft{Type: core.TypeDecision, Title: "Citer", References: []core.RefInput{{ObjectID: cited.ID}}}))
	must(e.svc.UpdateObject(ctx, e.owner, pj, cited.ID, "", 1, core.Draft{Title: "Cited again"}))
	var outdated struct {
		Citations []core.OutdatedCitation
		NextAfter string `json:"next_after"`
	}
	ok(t, b, "execute", exec("citations.outdated", map[string]any{"project": pj, "limit": 200}), &outdated)
	i := slices.IndexFunc(outdated.Citations, func(c core.OutdatedCitation) bool { return c.ObjectID == citer.ID })
	if i < 0 || outdated.Citations[i].Target.Title != "Cited again" || outdated.Citations[i].Target.CurrentRevision != 2 || outdated.NextAfter != "" {
		t.Fatalf("outdated %+v", outdated)
	}
	fails(t, b, "execute", exec("citations.outdated", map[string]any{"project": pj, "limit": 201}), "invalid:")

	// An artifact is cited by the operations that take references, kept when left out, and lists who cites it.
	file := must(e.arts.Create(ctx, e.owner, pj, "", core.ArtifactInput{Filename: "flow.csv"}, strings.NewReader("1")))
	cite := []map[string]any{{"artifact_id": file.ID}}
	var backed core.Object
	ok(t, b, "execute", exec("findings.record", map[string]any{"project": pj, "title": "Flow", "artifacts": cite}), &backed)
	ok(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": backed.ID, "expected_revision": 1, "body": "x"}), nil)
	var readBack core.Object
	ok(t, b, "read", map[string]any{"project": pj, "object_id": backed.ID}, &readBack)
	if len(readBack.Artifacts) != 1 || readBack.Artifacts[0].Filename != "flow.csv" || readBack.Artifacts[0].CitedRevision != 1 {
		t.Fatalf("artifacts %+v", readBack.Artifacts)
	}
	var by struct{ Citations []core.Citation }
	ok(t, b, "execute", exec("citations.list", map[string]any{"project": pj, "artifact_id": file.ID}), &by)
	if len(by.Citations) != 1 || by.Citations[0].ObjectID != backed.ID {
		t.Fatalf("cited by %+v", by)
	}
	for _, args := range []map[string]any{{"project": pj}, {"project": pj, "artifact_id": file.ID, "object_id": backed.ID}} {
		fails(t, b, "execute", exec("citations.list", args), "invalid:")
	}
	ok(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": backed.ID, "expected_revision": 2, "artifacts": []map[string]any{}}), nil)
	if got := must(e.svc.GetObject(ctx, e.owner, pj, backed.ID, 0)); got.Artifacts != nil {
		t.Fatalf("cleared %+v", got.Artifacts)
	}

	var objects struct {
		Objects   []core.Change
		NextAfter string `json:"next_after"`
	}
	ok(t, b, "execute", exec("objects.list", map[string]any{"project": pj, "limit": 1}), &objects)
	first := slices.Clone(objects.Objects)
	if len(first) != 1 || objects.NextAfter != first[0].ObjectID {
		t.Fatalf("first page %+v", objects)
	}
	ok(t, b, "execute", exec("objects.list", map[string]any{"project": pj, "after": objects.NextAfter, "limit": 200}), &objects)
	if len(objects.Objects) == 0 || objects.Objects[0].ObjectID <= first[0].ObjectID {
		t.Fatalf("second page %+v", objects)
	}
	fails(t, b, "execute", exec("objects.list", map[string]any{"project": pj, "limit": 201}), "invalid:")
	fails(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": finding.ID, "expected_revision": 2, "next_action": "x"}), "invalid:")
	fails(t, b, "execute", exec("memory.update", map[string]any{"project": pj, "object_id": doc.ObjectID, "expected_revision": 2, "body": "x"}), "invalid:")

	// Revocation: B's session fails at once and writes nothing; A loses the project with its access.
	if err := e.svc.RevokeClient(ctx, e.owner, e.b.ID); err != nil {
		t.Fatal(err)
	}
	if res, failed := try(b, exec("canvases.apply", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 3, "delete": []string{"far"}})); !failed {
		t.Fatalf("revoked client edited the canvas: %s", res)
	}
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	ok(t, a, "execute", exec("canvases.read", map[string]any{"project": pj, "object_id": cv.ObjectID}), nil)
	fails(t, a, "execute", exec("canvases.apply", map[string]any{"project": pj, "object_id": cv.ObjectID, "expected_revision": 3, "delete": []string{"far"}}), "forbidden:")
	if cur := must(e.svc.GetCanvas(ctx, e.owner, pj, cv.ObjectID, 0)); cur.Revision != 3 || len(cur.Canvas.Elements) != 5 {
		t.Fatalf("canvas after revocation: r%d, %d elements", cur.Revision, len(cur.Canvas.Elements))
	}
}
