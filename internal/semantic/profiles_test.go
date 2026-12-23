package semantic

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// provider is an OpenAI-compatible service that records the key of each request.
func provider(t *testing.T) (base string, keys func() []string) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		var rows []map[string]any
		for i := range req.Input {
			rows = append(rows, map[string]any{"index": i, "embedding": []int{1, 2, 3, 4}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1", func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func TestProfileValidation(t *testing.T) {
	f := setup(t)
	m := f.manager(t, nil)
	const key = "sk-SECRET"
	ok := core.EmbeddingProfile{Name: "p", Provider: "openai-compatible", Endpoint: "http://embedder/v1/", Model: "m", Dimensions: 4, APIKey: key}
	if err := m.SaveProfile(f.ctx, core.Principal{Kind: "client"}, ok); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("client saved a profile: %v", err)
	}
	if err := m.DeleteProfile(f.ctx, core.Principal{Kind: "client"}, "p"); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("client deleted a profile: %v", err)
	}
	for name, change := range map[string]func(*core.EmbeddingProfile){
		"name":              func(p *core.EmbeddingProfile) { p.Name = "Bad Name" },
		"provider":          func(p *core.EmbeddingProfile) { p.Provider = "openai" },
		"no address":        func(p *core.EmbeddingProfile) { p.Endpoint = "" },
		"public http":       func(p *core.EmbeddingProfile) { p.Endpoint = "http://api.example.test/v1" },
		"key in address":    func(p *core.EmbeddingProfile) { p.Endpoint = "https://u:" + key + "@h.test/v1" },
		"key in query":      func(p *core.EmbeddingProfile) { p.Endpoint = "https://h.test/v1?key=" + key },
		"key with spaces":   func(p *core.EmbeddingProfile) { p.APIKey = key + " x" },
		"no model":          func(p *core.EmbeddingProfile) { p.Model = "" },
		"no dimensions":     func(p *core.EmbeddingProfile) { p.Dimensions = 0 },
		"negative":          func(p *core.EmbeddingProfile) { p.Dimensions = -1 },
		"gemini no key":     func(p *core.EmbeddingProfile) { *p = core.EmbeddingProfile{Name: "g", Provider: "gemini"} },
		"gemini dimensions": func(p *core.EmbeddingProfile) { p.Provider, p.Dimensions = "gemini", 4096 },
	} {
		p := ok
		change(&p)
		err := m.SaveProfile(f.ctx, f.owner, p)
		if !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: the error leaks the key: %v", name, err)
		}
	}
	if st := f.status(t, m); len(st.Profiles) != 0 {
		t.Fatalf("a rejected profile was kept: %+v", st)
	}

	// Gemini needs only a key.
	if err := m.SaveProfile(f.ctx, f.owner, core.EmbeddingProfile{Name: "gemini", Provider: "gemini", APIKey: key}); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveProfile(f.ctx, f.owner, ok); err != nil {
		t.Fatal(err)
	}
	ps := f.status(t, m).Profiles
	if ps[0].Endpoint != embeddings.GeminiBaseURL || ps[0].Model != embeddings.GeminiDefaultModel || ps[0].Dimensions != embeddings.GeminiDefaultDimensions ||
		!ps[0].HasKey || ps[1].Endpoint != "http://embedder/v1" {
		t.Fatalf("profiles %+v", ps)
	}
	if raw := string(must(json.Marshal(f.status(t, m)))); strings.Contains(raw, "SECRET") {
		t.Fatalf("status leaks the key: %s", raw)
	}
	same := ok
	same.Name = "other"
	if err := m.SaveProfile(f.ctx, f.owner, same); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second name for one vector space: %v", err)
	}
	if err := m.DeleteProfile(f.ctx, f.owner, "absent"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}
}

// A saved profile survives a restart. A new key takes effect at once and keeps the index;
// a stored key never follows the profile to another address.
func TestProfileLifecycle(t *testing.T) {
	f := setup(t)
	f.doc(core.TypeDocument, "Gauge", "pressure gauge")
	base, keys := provider(t)
	elsewhere, otherKeys := provider(t)
	m := f.manager(t, nil)
	p := core.EmbeddingProfile{Name: "p", Provider: "openai-compatible", Endpoint: base, Model: "m", Dimensions: 4, APIKey: "k1"}
	if err := m.SaveProfile(f.ctx, f.owner, p); err != nil {
		t.Fatal(err)
	}
	if len(keys()) != 0 {
		t.Fatal("saving contacted the provider")
	}

	moved := p
	moved.Endpoint, moved.APIKey = elsewhere, ""
	if err := m.SaveProfile(f.ctx, f.owner, moved); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("a stored key moved to another address: %v", err)
	}

	// Saving again withdraws the approval of an earlier test.
	if err := m.Test(f.ctx, f.owner, "p"); err != nil {
		t.Fatal(err)
	}
	p.APIKey = ""
	if err := m.SaveProfile(f.ctx, f.owner, p); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(f.ctx, f.owner, "p"); !errors.Is(err, ErrNotTested) {
		t.Fatalf("activated an edited profile without a test: %v", err)
	}
	f.enable(t, m, "p")
	f.indexed(t, m)
	gen, calls := f.status(t, m).Generation, len(keys())

	// The active profile accepts a new key only.
	larger := p
	larger.Model = "m2"
	if err := m.SaveProfile(f.ctx, f.owner, larger); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("changed the active model: %v", err)
	}
	if err := m.DeleteProfile(f.ctx, f.owner, "p"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("deleted the active profile: %v", err)
	}
	p.APIKey = "k2"
	if err := m.SaveProfile(f.ctx, f.owner, p); err != nil {
		t.Fatal(err)
	}
	f.indexed(t, m)
	if st := f.status(t, m); st.State != StateActive || st.Generation != gen || len(keys()) != calls {
		t.Fatalf("a new key lost the index: %+v, %d calls", st, len(keys())-calls)
	}
	search := func() {
		t.Helper()
		if hits, err := m.Search(f.ctx, f.owner, "alpha", "gauge", 5); err != nil || len(hits) != 1 {
			t.Fatalf("search: %v %v", hits, err)
		}
		if ks := keys(); ks[len(ks)-1] != "k2" {
			t.Fatalf("searched with key %q", ks[len(ks)-1])
		}
	}
	search()

	m.Close()
	f.open(t)
	m = f.manager(t, nil)
	if st := f.status(t, m); st.State != StateActive || st.Active != "p" || st.Generation != gen {
		t.Fatalf("after a restart: %+v", st)
	}
	search()

	if err := m.Disable(f.ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteProfile(f.ctx, f.owner, "p"); err != nil {
		t.Fatal(err)
	}
	if ps := must(f.svc.EmbeddingProfiles(f.ctx)); len(ps) != 0 || len(f.status(t, m).Profiles) != 0 {
		t.Fatal("the deleted profile is still stored")
	}
	if len(otherKeys()) != 0 {
		t.Fatalf("another address received keys %q", otherKeys())
	}
}
