package mcpserver_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// conceptEmbedder simulates a provider in process: texts about tides point one way,
// everything else another. fail, when set, fails every call.
type conceptEmbedder struct {
	mu    sync.Mutex
	fail  error
	texts []string
}

func (f *conceptEmbedder) Profile() embeddings.Profile {
	return embeddings.Profile{Provider: "openai-compatible", Endpoint: "https://embeddings.example/v1",
		Model: "fake-embed", Dimensions: 4, RequestDimensions: true, Preprocessing: "plain-v1"}
}

func (f *conceptEmbedder) Embed(_ context.Context, _ embeddings.Purpose, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, texts...)
	if f.fail != nil {
		return nil, f.fail
	}
	vs := make([][]float32, len(texts))
	for i, text := range texts {
		vs[i] = []float32{0, 1, 0, 0}
		if strings.Contains(strings.ToLower(text), "tid") { // "tide", "tidal"
			vs[i] = []float32{1, 0, 0, 0}
		}
	}
	return vs, nil
}

// reset sets the failure and returns, then forgets, what was sent so far.
func (f *conceptEmbedder) reset(fail error) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sent := f.texts
	f.fail, f.texts = fail, nil
	return sent
}

func TestHybridRetrievalMCP(t *testing.T) {
	fake := &conceptEmbedder{}
	e := setupCatalog(t, 1<<20, false, map[string]embeddings.Embedder{"fake": fake})
	ctx, hs := e.ctx, "harbor-survey"
	must(e.svc.CreateProject(ctx, e.owner, hs, "Harbor"))
	gauge := must(e.svc.CreateObject(ctx, e.owner, hs, "", core.Draft{Type: core.TypeDocument, Title: "Gauge review",
		Body: "## Overview\n\nQuarterly survey of the harbor instruments.\n\n## Readings\n\nThe tide gauge G-7 drifts 4 mm per month.\n"}))
	must(e.svc.CreateObject(ctx, e.owner, hs, "", core.Draft{Type: core.TypeDocument, Title: "Pump schedule", Body: "Pump P-2 cycles hourly."}))
	must(e.svc.CreateObject(ctx, e.owner, hs, "", core.Draft{Type: core.TypeNote, Title: "Private tide contact", Body: "Call Marisol Quint at 555-0147"}))
	a := e.connect("Client A")

	search := func(cs *mcp.ClientSession, query string) core.SearchResult {
		t.Helper()
		var res core.SearchResult
		ok(t, cs, "search", map[string]any{"project": hs, "query": query, "limit": 5}, &res)
		return res
	}
	modes := func(m []string) string { return strings.Join(m, ",") }

	// Disabled: the payload is the offline one and nothing reaches the provider.
	if res := search(a, "sea level tide"); modes(res.SearchModes) != "fts5" || len(res.Results) != 1 || !res.Partial {
		t.Fatalf("disabled search: %+v", res)
	}
	ok(t, a, "context", map[string]any{"project": hs, "task": "rising water"}, nil)
	if sent := fake.reset(nil); len(sent) != 0 {
		t.Fatalf("disabled project reached the provider: %q", sent)
	}

	// The owner opts in through the manager, as REST does; clients have no such tool.
	if err := e.sem.Test(ctx, e.owner, "fake"); err != nil {
		t.Fatal(err)
	}
	if err := e.sem.Activate(ctx, e.owner, "fake"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		st := must(e.sem.Status(ctx, e.owner))
		if st.Indexer != nil && st.Indexer.Passes >= 1 && st.Indexer.Idle {
			if st.Indexer.Stored != 2 || st.Indexer.Failed != 0 {
				t.Fatalf("first pass: %+v", st.Indexer)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("indexing did not finish: %+v", st)
		}
	}
	for _, text := range fake.reset(nil) {
		if strings.Contains(text, "Marisol") || strings.Contains(text, "Private tide") {
			t.Fatalf("private note sent to the provider: %q", text)
		}
	}
	var found struct{ Operations []struct{ Name string } }
	ok(t, a, "discover", map[string]any{"query": "semantic embedding profile"}, &found)
	for _, op := range found.Operations {
		if strings.Contains(op.Name, "semantic") {
			t.Fatalf("semantic controls exposed over MCP: %+v", found)
		}
	}

	// Semantic-only hit: no document holds the word "tidal".
	res := search(a, "tidal")
	if modes(res.SearchModes) != "fts5,semantic" || len(res.Results) == 0 || res.Results[0].ObjectID != gauge.ID ||
		!strings.Contains(res.Results[0].Snippet, "drifts 4 mm") {
		t.Fatalf("semantic-only search: %+v", res)
	}
	if sent := fake.reset(nil); !slices.Equal(sent, []string{"tidal"}) {
		t.Fatalf("query sent %q, want only the query", sent)
	}

	// Context cites the matched passage at a revision read can open, within budget.
	var c core.ContextResult
	text := ok(t, a, "context", map[string]any{"project": hs, "task": "tidal", "max_tokens": 2000}, &c)
	if n := core.CountTokens(text); n != c.Tokens || n > 2000 {
		t.Fatalf("context counts %d tokens, reports %d", n, c.Tokens)
	}
	if modes(c.SearchModes) != "fts5,semantic" || len(c.Documents) != 2 || c.Documents[0].ID != gauge.ID ||
		!strings.Contains(c.Documents[0].Text, "drifts 4 mm") || strings.Contains(text, "Marisol") {
		t.Fatalf("semantic context: %s", text)
	}
	var sec core.Section
	ok(t, a, "read", map[string]any{"project": hs, "object_id": gauge.ID, "revision": c.Documents[0].Revision, "section": "Readings"}, &sec)
	if !strings.Contains(sec.Content, "drifts 4 mm") {
		t.Fatalf("cited section: %+v", sec)
	}
	for _, budget := range []int{60, 80, 120} {
		if text, isErr := call(t, a, "context", map[string]any{"project": hs, "task": "tidal", "max_tokens": budget}); !isErr && core.CountTokens(text) > budget {
			t.Fatalf("max_tokens %d exceeded: %s", budget, text)
		}
	}
	for _, leak := range []string{"embeddings.example", "fake-embed"} {
		if strings.Contains(text, leak) {
			t.Fatalf("context leaks %q", leak)
		}
	}

	// A rate limit falls back to the local result.
	fake.reset(&embeddings.Error{Kind: embeddings.RateLimited})
	if res := search(a, "gauge"); modes(res.SearchModes) != "fts5" || len(res.Results) != 1 {
		t.Fatalf("rate-limited search: %+v", res)
	}
	ok(t, a, "context", map[string]any{"project": hs, "task": "tidal"}, &c)
	if modes(c.SearchModes) != "fts5" {
		t.Fatalf("rate-limited context modes %v", c.SearchModes)
	}

	// Revoked clients never reach the provider.
	fake.reset(nil)
	if err := e.svc.RevokeClient(ctx, e.owner, e.a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{"project": hs, "query": "tidal"}}); err == nil {
		t.Fatal("revoked client still searches")
	}
	if sent := fake.reset(nil); len(sent) != 0 {
		t.Fatalf("rejected callers reached the provider: %q", sent)
	}

	// After disable, no provider calls and only local results.
	if err := e.sem.Disable(ctx, e.owner); err != nil {
		t.Fatal(err)
	}
	fake.reset(nil)
	owner := e.connect("owner")
	if res := search(owner, "tidal"); modes(res.SearchModes) != "fts5" || len(res.Results) != 0 {
		t.Fatalf("search after disable: %+v", res)
	}
	ok(t, owner, "context", map[string]any{"project": hs, "task": "tidal"}, nil)
	if sent := fake.reset(nil); len(sent) != 0 {
		t.Fatalf("provider called after disable: %q", sent)
	}
}
