package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
)

// Fake keys: tests assert they never appear in logs.
const (
	gemKey = "fake-gem-key-7Qx2"
	oaiKey = "fake-oai-key-9Zr4"
)

// fakeProvider is a local httptest embedding service that counts calls and records
// the credential header it was sent. hold, when set, blocks each call until the
// request is canceled and records that cancellation.
type fakeProvider struct {
	*httptest.Server
	mu       sync.Mutex
	calls    int
	auth     []string
	arrived  chan struct{}
	canceled chan struct{}
}

func newFakeProvider(t *testing.T, gemini, hold bool, dims int) *fakeProvider {
	f := &fakeProvider{arrived: make(chan struct{}, 100), canceled: make(chan struct{}, 100)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input    []string          `json:"input"`
			Requests []json.RawMessage `json:"requests"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.calls++
		f.auth = append(f.auth, r.Header.Get("Authorization")+r.Header.Get("X-Goog-Api-Key"))
		f.mu.Unlock()
		f.arrived <- struct{}{}
		if hold {
			<-r.Context().Done()
			f.canceled <- struct{}{}
			return
		}
		vec := make([]float32, dims)
		for i := range vec {
			vec[i] = 0.5
		}
		var rows []map[string]any
		if gemini {
			for range req.Requests {
				rows = append(rows, map[string]any{"values": vec})
			}
			json.NewEncoder(w).Encode(map[string]any{"embeddings": rows})
			return
		}
		for i := range req.Input {
			rows = append(rows, map[string]any{"index": i, "embedding": vec})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeProvider) count() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]string(nil), f.auth...)
}

// lockedBuffer collects logs written by the server goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startServe runs serve until the returned stop is called; stop returns serve's error.
func startServe(t *testing.T, dir string, out io.Writer) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- serve(ctx, "127.0.0.1:0", dir, defaultArtifactMaxBytes, nil, "", "",
			slog.New(slog.NewTextHandler(out, nil)), ready)
	}()
	select {
	case addr := <-ready:
		resp, err := http.Get("http://" + addr + "/health")
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("GET /health: %s", resp.Status)
		}
	case err := <-done:
		cancel()
		t.Fatal(err)
	}
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("serve did not stop")
			return nil
		}
	}
}

// setUp stores both profiles, as the owner's settings do, and one shared document, and
// activates the profile called active, if any, without contacting a provider.
func setUp(t *testing.T, dir, gemBase, oaiBase, active string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := core.New(db)
	token, err := svc.BootstrapOwner(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := svc.Authenticate(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProject(ctx, owner, "alpha", "Alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateObject(ctx, owner, "alpha", "", core.Draft{Type: core.TypeDocument, Title: "Tide table", Body: "Fake passage about tides."}); err != nil {
		t.Fatal(err)
	}
	m, err := semantic.NewManager(svc, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, p := range []core.EmbeddingProfile{
		{Name: "gem", Provider: "gemini", Endpoint: gemBase + "/v1beta", Dimensions: 128, APIKey: gemKey},
		{Name: "oai", Provider: "openai-compatible", Endpoint: oaiBase + "/v1", Model: "fake-embed", Dimensions: 8, APIKey: oaiKey},
	} {
		if err := m.SaveProfile(ctx, owner, p); err != nil {
			t.Fatal(err)
		}
	}
	if active == "" {
		return
	}
	st, err := m.Status(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range st.Profiles {
		if p.Name == active {
			if _, err := svc.ActivateSemantic(ctx, owner, core.SemanticProfile{Profile: p.Profile, Chunking: core.ChunkingVersion}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func assertNoKeys(t *testing.T, logs string) {
	t.Helper()
	if strings.Contains(logs, gemKey) || strings.Contains(logs, oaiKey) {
		t.Errorf("logs leak a key: %s", logs)
	}
}

func TestServeMakesNoProviderCallsWithoutOptIn(t *testing.T) {
	gem, oai := newFakeProvider(t, true, false, 128), newFakeProvider(t, false, false, 8)
	dir := t.TempDir()
	setUp(t, dir, gem.URL, oai.URL, "")
	var logs lockedBuffer
	stop := startServe(t, dir, &logs)
	time.Sleep(50 * time.Millisecond)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if g, _ := gem.count(); g != 0 {
		t.Errorf("gemini got %d calls", g)
	}
	if o, _ := oai.count(); o != 0 {
		t.Errorf("openai-compatible got %d calls", o)
	}
	assertNoKeys(t, logs.String())
}

func TestServeRestoresOptInAndDrainsOnShutdown(t *testing.T) {
	gem, oai := newFakeProvider(t, true, false, 128), newFakeProvider(t, false, true, 8)
	dir := t.TempDir()
	setUp(t, dir, gem.URL, oai.URL, "oai")

	// The stored opt-in resumes after restart and only reaches its own provider.
	var logs lockedBuffer
	stop := startServe(t, dir, &logs)
	select {
	case <-oai.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("restored profile was not indexed")
	}
	// Shutdown cancels the in-flight request and drains it before serve (and the database) closes.
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oai.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight provider request was not canceled")
	}
	_, auth := oai.count()
	if g, _ := gem.count(); g != 0 || auth[0] != "Bearer "+oaiKey {
		t.Fatalf("gemini calls %d, openai auth %q", g, auth)
	}
	assertNoKeys(t, logs.String())
}

func TestServeIndexesWithGeminiProfile(t *testing.T) {
	gem := newFakeProvider(t, true, false, 128)
	dir := t.TempDir()
	setUp(t, dir, gem.URL, gem.URL, "gem")
	var logs lockedBuffer
	stop := startServe(t, dir, &logs)
	select {
	case <-gem.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("gemini profile was not indexed", logs.String())
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, auth := gem.count(); auth[0] != gemKey {
		t.Fatalf("gemini key header %q", auth[0])
	}
	assertNoKeys(t, logs.String())
}
