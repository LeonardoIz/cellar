package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

const (
	gaugeBody  = "## Overview\n\nQuarterly survey of the harbor instruments.\n\n## Readings\n\nThe tide gauge G-7 drifts 4 mm per month.\n"
	noteMarker = "Marisol Quint 555-0147"
)

// hybridEnv is semanticEnv with a document matching the fake's "tide" concept, a newer
// unrelated document and a private note about tides that must never leave the server.
func hybridEnv(t *testing.T) (e *env, owner, client, proj, gaugeID, pumpID string) {
	e, owner, client, _ = semanticEnv(t)
	proj = "/api/v1/projects/harbor"
	gaugeID = e.expect(201, "POST", proj+"/objects", owner, map[string]string{"type": "document", "title": "Gauge review", "body": gaugeBody}).body["id"].(string)
	pumpID = e.expect(201, "POST", proj+"/objects", owner, map[string]string{"type": "document", "title": "Pump schedule", "body": "Pump P-2 cycles hourly."}).body["id"].(string)
	e.expect(201, "POST", proj+"/objects", owner, map[string]string{"type": "note", "title": "Private tide contact", "body": noteMarker})
	return
}

// enableSemantic tests and activates the fake profile and waits for its first full pass.
func (e *env) enableSemantic(owner, proj string, docs int) {
	e.t.Helper()
	e.expect(200, "POST", "/api/v1/semantic/test", owner, map[string]string{"profile": "fake"})
	e.expect(200, "PUT", "/api/v1/semantic", owner, map[string]string{"profile": "fake"})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		st := e.expect(200, "GET", "/api/v1/semantic", owner, nil).body
		if ix, _ := st["indexer"].(map[string]any); ix != nil && ix["passes"].(float64) >= 1 && ix["idle"] == true {
			if ix["stored"].(float64) != float64(docs) || ix["failed"].(float64) != 0 {
				e.t.Fatalf("first pass: %v", st)
			}
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("indexing did not finish: %v", st)
		}
	}
}

func modes(t *testing.T, v any) string {
	t.Helper()
	b, _ := json.Marshal(v)
	return string(b)
}

func TestHybridRetrievalREST(t *testing.T) {
	e, owner, client, proj, gaugeID, pumpID := hybridEnv(t)

	// Disabled: local results only and no provider work at all.
	r := e.expect(200, "GET", proj+"/search?q=gauge", client, nil)
	if modes(t, r.body["search_modes"]) != `["fts5"]` || len(r.body["results"].([]any)) != 1 {
		t.Fatalf("disabled search: %v", r.body)
	}
	e.expect(200, "GET", proj+"/context?task=sea+level", client, nil)
	if n := len(e.embedder.sent()); n != 0 {
		t.Fatalf("disabled project reached the provider %d times", n)
	}

	e.enableSemantic(owner, proj, 2)
	for _, text := range e.embedder.sent() {
		if strings.Contains(text, noteMarker) || strings.Contains(text, "Private tide") {
			t.Fatalf("private note sent to the provider: %q", text)
		}
	}

	// Semantic-only hit: no document contains "sea" and "level".
	e.embedder.set(nil)
	r = e.expect(200, "GET", proj+"/search?q=sea+level&limit=5", client, nil)
	res := r.body["results"].([]any)
	if len(res) == 0 {
		t.Fatalf("semantic-only search found nothing: %v", r.body)
	}
	first := res[0].(map[string]any)
	if modes(t, r.body["search_modes"]) != `["fts5","semantic"]` || first["object_id"] != gaugeID || first["revision"] != float64(1) ||
		!strings.Contains(first["snippet"].(string), "drifts 4 mm") || strings.Contains(first["snippet"].(string), "Quarterly") {
		t.Fatalf("semantic-only search: %v", r.body)
	}
	for _, h := range res {
		if strings.Contains(modes(t, h), "Private tide") {
			t.Fatalf("note in results: %v", r.body)
		}
	}
	if got := e.embedder.sent(); len(got) != 1 || got[0] != "sea level" {
		t.Fatalf("query sent %q, want only the query text", got)
	}

	// Owners do not get notes from semantic search either.
	r = e.expect(200, "GET", proj+"/search?q=sea+level&limit=5", owner, nil)
	if strings.Contains(modes(t, r.body), "Private tide") || strings.Contains(modes(t, r.body), noteMarker) {
		t.Fatalf("owner semantic results include the note: %v", r.body)
	}

	// The limit holds after fusion; text matches keep their own snippet.
	r = e.expect(200, "GET", proj+"/search?q=pump&limit=1", client, nil)
	if res := r.body["results"].([]any); len(res) != 1 || res[0].(map[string]any)["object_id"] != pumpID ||
		!strings.Contains(res[0].(map[string]any)["snippet"].(string), "Pump P-2") {
		t.Fatalf("fused search: %v", r.body)
	}

	// Context: the semantic match outranks the newer document and cites its passage
	// at the revision the client can open.
	status, raw := e.raw(proj+"/context?task=sea+level&max_tokens=2000", client)
	var c core.ContextResult
	if err := json.Unmarshal(raw, &c); status != 200 || err != nil {
		t.Fatalf("context %d %v: %s", status, err, raw)
	}
	if n := core.CountTokens(string(raw)); n != c.Tokens || n > c.MaxTokens {
		t.Fatalf("context counts %d tokens, reports %d of %d", n, c.Tokens, c.MaxTokens)
	}
	if modes(t, c.SearchModes) != `["fts5","semantic"]` || len(c.Documents) != 2 || c.Documents[0].ID != gaugeID ||
		c.Documents[0].Revision != 1 || !strings.Contains(c.Documents[0].Text, "drifts 4 mm") || strings.Contains(string(raw), noteMarker) {
		t.Fatalf("semantic context: %s", raw)
	}
	sec := e.expect(200, "GET", proj+"/objects/"+gaugeID+"/section?revision=1&name=Readings", client, nil).body
	if !strings.Contains(sec["content"].(string), "drifts 4 mm") {
		t.Fatalf("cited section: %v", sec)
	}
	// Small budgets still hold, with or without room for the mode label.
	for _, budget := range []int{60, 80, 120} {
		if status, raw := e.raw(proj+"/context?task=sea+level&max_tokens="+strconv.Itoa(budget), client); status == 200 && core.CountTokens(string(raw)) > budget {
			t.Fatalf("max_tokens %d exceeded: %s", budget, raw)
		}
	}
	// Nothing about the profile or its provider leaks into retrieval responses.
	for _, path := range []string{proj + "/search?q=sea+level", proj + "/context?task=sea+level"} {
		_, raw := e.raw(path, client)
		for _, secret := range []string{"embeddings.example", "fake-embed", "openai"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("%s leaks %q: %s", path, secret, raw)
			}
		}
	}

	// Rate limits and provider failures fall back to local results and report only a category.
	for err, category := range map[error]string{
		&embeddings.Error{Kind: embeddings.RateLimited}: "rate_limited",
		errors.New("upstream rejected sk-LEAK"):         "provider_failed",
	} {
		e.embedder.set(func(context.Context) error { return err })
		r = e.expect(200, "GET", proj+"/search?q=gauge", client, nil)
		if modes(t, r.body["search_modes"]) != `["fts5"]` || len(r.body["results"].([]any)) != 1 {
			t.Fatalf("fallback search: %v", r.body)
		}
		status, raw := e.raw(proj+"/context?task=sea+level", client)
		if status != 200 || !strings.Contains(string(raw), `"search_modes":["fts5"]`) {
			t.Fatalf("fallback context %d: %s", status, raw)
		}
		if st := e.expect(200, "GET", "/api/v1/semantic", owner, nil).body; st["last_search"] != category || strings.Contains(modes(t, st), "LEAK") {
			t.Fatalf("last_search %v, want %s", st["last_search"], category)
		}
	}

	// Unauthenticated and revoked callers never reach the provider.
	e.embedder.set(nil)
	e.expect(401, "GET", proj+"/search?q=sea+level", "", nil)
	me := e.expect(200, "GET", "/api/v1/me", client, nil).body["id"].(string)
	e.expect(204, "DELETE", "/api/v1/clients/"+me, owner, nil)
	e.expect(401, "GET", proj+"/search?q=sea+level", client, nil)
	e.expect(401, "GET", proj+"/context?task=sea+level", client, nil)
	if got := e.embedder.sent(); len(got) != 0 {
		t.Fatalf("rejected callers reached the provider: %q", got)
	}

	// After disable, no more provider calls and the payload is the local one.
	e.expect(200, "DELETE", "/api/v1/semantic", owner, nil)
	e.embedder.set(nil)
	r = e.expect(200, "GET", proj+"/search?q=sea+level", owner, nil)
	if modes(t, r.body["search_modes"]) != `["fts5"]` || len(r.body["results"].([]any)) != 0 {
		t.Fatalf("search after disable: %v", r.body)
	}
	e.expect(200, "GET", proj+"/context?task=sea+level", owner, nil)
	if got := e.embedder.sent(); len(got) != 0 {
		t.Fatalf("provider called after disable: %q", got)
	}
}
