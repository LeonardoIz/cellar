package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/embeddings"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// fakeEmbedder simulates a provider in process. hook, when set, runs in each call and
// may block or fail it.
type fakeEmbedder struct {
	mu    sync.Mutex
	hook  func(context.Context) error
	texts []string
}

func (f *fakeEmbedder) Profile() embeddings.Profile {
	return embeddings.Profile{Provider: "openai-compatible", Endpoint: "https://embeddings.example/v1",
		Model: "fake-embed", Dimensions: 4, RequestDimensions: true, Preprocessing: "plain-v1"}
}

func (f *fakeEmbedder) Embed(ctx context.Context, _ embeddings.Purpose, texts []string) ([][]float32, error) {
	f.mu.Lock()
	f.texts = append(f.texts, texts...)
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	vs := make([][]float32, len(texts))
	for i, text := range texts {
		vs[i] = conceptVector(text)
	}
	return vs, nil
}

// conceptVector stands in for meaning: texts about tides or sea level point one way,
// everything else another, so a query can match a passage that shares no word with it.
func conceptVector(text string) []float32 {
	if t := strings.ToLower(text); strings.Contains(t, "tide") || strings.Contains(t, "sea level") {
		return []float32{1, 0, 0, 0}
	}
	return []float32{0, 1, 0, 0}
}

func (f *fakeEmbedder) set(hook func(context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook, f.texts = hook, nil
}

func (f *fakeEmbedder) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.texts)
}

func profileStatus(t *testing.T, r response) map[string]any {
	t.Helper()
	ps := r.body["profiles"].([]any)
	if len(ps) != 1 {
		t.Fatalf("profiles: %v", r.body)
	}
	return ps[0].(map[string]any)
}

// semanticEnv starts a server with a project the client can read.
func semanticEnv(t *testing.T) (e *env, owner, client, path string) {
	e = start(t, t.TempDir())
	owner = e.bootstrap()
	a := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Agent", "access": "projects"}).body
	client = a["token"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	return e, owner, client, "/api/v1/semantic"
}

func TestSemanticRoutes(t *testing.T) {
	e, owner, client, p := semanticEnv(t)
	fake := map[string]string{"profile": "fake"}

	// Clients never see or manage semantic settings, even with project access.
	e.expect(403, "GET", p, client, nil)
	e.expect(403, "POST", p+"/test", client, fake)
	e.expect(403, "PUT", p, client, fake)
	e.expect(403, "POST", p+"/test", client, map[string]string{"text": "not a profile"})
	e.expect(403, "DELETE", p, client, nil)

	st := e.expect(200, "GET", p, owner, nil)
	ps := profileStatus(t, st)
	if st.body["state"] != "disabled" || st.body["active"] != nil || st.body["indexer"] != nil ||
		ps["name"] != "fake" || ps["provider"] != "openai-compatible" || ps["endpoint"] != "https://embeddings.example/v1" ||
		ps["model"] != "fake-embed" || ps["dimensions"] != float64(4) || ps["request_dimensions"] != true ||
		ps["preprocessing"] != "plain-v1" || ps["tested"] != false || ps["last_test"] != nil {
		t.Fatalf("initial status: %v", st.body)
	}

	// The body names a catalog profile only: no endpoints, keys or sample text.
	e.expect(400, "POST", p+"/test", owner, map[string]string{"profile": "fake", "endpoint": "https://evil.example"})
	e.expect(400, "POST", p+"/test", owner, map[string]string{"profile": "fake", "text": "private notes"})
	e.expect(400, "PUT", p, owner, map[string]string{"profile": "fake", "api_key": "sk-x"})
	e.expect(400, "POST", p+"/test", owner, map[string]string{"profile": " "})
	e.expect(404, "POST", p+"/test", owner, map[string]string{"profile": "missing"})
	e.expect(409, "PUT", p, owner, fake) // not tested
	if n := len(e.embedder.sent()); n != 0 {
		t.Fatalf("provider called %d times by rejected requests", n)
	}

	// A failed test reports a category, never the provider's message.
	for leak, category := range map[error]string{
		errors.New("upstream rejected sk-LEAK for https://internal.example/x"): "provider_failed",
		&embeddings.Error{Kind: embeddings.RateLimited}:                        "rate_limited",
	} {
		e.embedder.set(func(context.Context) error { return leak })
		r := e.expect(502, "POST", p+"/test", owner, fake)
		msg := r.body["error"].(map[string]any)["message"].(string)
		if r.body["error"].(map[string]any)["code"] != "test_failed" || !strings.HasSuffix(msg, ": "+category) || strings.Contains(msg, "LEAK") {
			t.Fatalf("failed test: %v", r.body)
		}
		if ps := profileStatus(t, e.expect(200, "GET", p, owner, nil)); ps["tested"] != false || ps["last_test"] != category {
			t.Fatalf("status after failed test: %v", ps)
		}
		e.expect(409, "PUT", p, owner, fake)
	}

	e.embedder.set(nil)
	r := e.expect(200, "POST", p+"/test", owner, fake)
	if ps := profileStatus(t, r); ps["tested"] != true || ps["last_test"] != "ok" || r.body["state"] != "disabled" {
		t.Fatalf("after test: %v", r.body)
	}
	if got := e.embedder.sent(); !slices.Equal(got, []string{semantic.TestSample, semantic.TestSample}) {
		t.Fatalf("test sent %q, want the fixed sample as passage and query", got)
	}

	r = e.expect(200, "PUT", p, owner, fake)
	if r.body["state"] != "active" || r.body["active"] != "fake" || r.body["generation"] == nil || r.body["indexer"] == nil {
		t.Fatalf("after activate: %v", r.body)
	}
	if ix := r.body["indexer"].(map[string]any); ix["passes"] == nil || ix["stored"] == nil || ix["idle"] == nil {
		t.Fatalf("indexer progress: %v", ix)
	}
	e.expect(200, "PUT", p, owner, fake) // already active: a no-op

	r = e.expect(200, "DELETE", p, owner, nil)
	if r.body["state"] != "disabled" || r.body["active"] != nil || profileStatus(t, r)["tested"] != false {
		t.Fatalf("after disable: %v", r.body)
	}
	e.expect(200, "DELETE", p, owner, nil)
	e.expect(409, "PUT", p, owner, fake) // the earlier approval was used

	e.sem.Close()
	e.expect(503, "POST", p+"/test", owner, fake)
}

func TestSemanticTestTimeout(t *testing.T) {
	e, owner, _, p := semanticEnv(t)
	defer func(d time.Duration) { semanticTimeout = d }(semanticTimeout)
	semanticTimeout = 50 * time.Millisecond
	e.embedder.set(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	e.expect(504, "POST", p+"/test", owner, map[string]string{"profile": "fake"})
	if ps := profileStatus(t, e.expect(200, "GET", p, owner, nil)); ps["tested"] != false {
		t.Fatalf("timed-out test approved the profile: %v", ps)
	}
}

func TestSemanticDisableCancelsTest(t *testing.T) {
	e, owner, _, p := semanticEnv(t)
	started := make(chan struct{})
	var once sync.Once
	e.embedder.set(func(ctx context.Context) error { once.Do(func() { close(started) }); <-ctx.Done(); return ctx.Err() })
	done := make(chan int)
	go func() { done <- e.do("POST", p+"/test", owner, map[string]string{"profile": "fake"}).status }()
	<-started
	e.expect(200, "DELETE", p, owner, nil)
	if status := <-done; status != 409 {
		t.Fatalf("superseded test: %d, want 409", status)
	}
	if ps := profileStatus(t, e.expect(200, "GET", p, owner, nil)); ps["tested"] != false {
		t.Fatalf("superseded test approved the profile: %v", ps)
	}
}

// The owner sets a provider up over the API. Its key goes in and never comes out.
func TestSemanticProfileRoutes(t *testing.T) {
	e, owner, client, p := semanticEnv(t)
	const key = "sk-SECRET"
	path := p + "/profiles/mine"
	body := map[string]any{"provider": "gemini", "api_key": key}
	e.expect(403, "PUT", path, client, body)
	e.expect(403, "DELETE", path, client, nil)
	e.expect(400, "PUT", path, owner, map[string]any{"provider": "gemini"})
	e.expect(400, "PUT", path, owner, map[string]any{"provider": "gemini", "api_key": key, "extra": 1})
	r := e.expect(200, "PUT", path, owner, body)
	ps := r.body["profiles"].([]any)
	if len(ps) != 2 || ps[1].(map[string]any)["name"] != "mine" || ps[1].(map[string]any)["has_key"] != true || r.body["state"] != "disabled" {
		t.Fatalf("after saving: %v", r.body)
	}
	if strings.Contains(fmt.Sprint(r.body), "SECRET") {
		t.Fatalf("the key came back: %v", r.body)
	}
	// Later edits may leave the key out.
	e.expect(200, "PUT", path, owner, map[string]any{"provider": "gemini", "dimensions": 768})
	if ps := e.expect(200, "DELETE", path, owner, nil).body["profiles"].([]any); len(ps) != 1 {
		t.Fatalf("after deleting: %v", ps)
	}
	e.expect(404, "DELETE", path, owner, nil)
}

// With no catalog the routes still answer, and local use is unaffected.
func TestSemanticOffline(t *testing.T) {
	db := must(store.Open(context.Background(), t.TempDir()))
	e := &env{t: t, db: db}
	e.srv = httptest.NewServer(conformance(t, &e.seen, newHandler(t, db, slog.New(slog.NewTextHandler(io.Discard, nil)))))
	t.Cleanup(func() { e.srv.Close(); db.Close() })
	owner := e.bootstrap()
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	p := "/api/v1/semantic"
	r := e.expect(200, "GET", p, owner, nil)
	if r.body["state"] != "disabled" || len(r.body["profiles"].([]any)) != 0 {
		t.Fatalf("offline status: %v", r.body)
	}
	e.expect(404, "POST", p+"/test", owner, map[string]string{"profile": "fake"})
	e.expect(404, "PUT", p, owner, map[string]string{"profile": "fake"})
	e.expect(200, "DELETE", p, owner, nil)
	e.expect(200, "GET", "/api/v1/projects/harbor/search?q=harbor", owner, nil)
}
