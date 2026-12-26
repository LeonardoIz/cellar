package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func TestBootstrapCommand(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if err := run([]string{"bootstrap", "-data", dir}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	first := strings.TrimSpace(out.String())
	if !strings.HasPrefix(first, "cellar_") || strings.Contains(errOut.String(), first) {
		t.Fatalf("stdout %q stderr %q", out.String(), errOut.String())
	}
	if err := run([]string{"bootstrap", "-data", dir}, io.Discard, io.Discard); err == nil {
		t.Fatal("second bootstrap succeeded")
	}
	out.Reset()
	if err := run([]string{"bootstrap", "-data", dir, "-rotate"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if rotated := strings.TrimSpace(out.String()); rotated == first || rotated == "" {
		t.Fatalf("rotate returned %q", rotated)
	}
	if err := run([]string{"nope"}, io.Discard, io.Discard); err == nil {
		t.Fatal("unknown command accepted")
	}
}

func TestServeShutsDownGracefully(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	var token bytes.Buffer
	if err := bootstrap(ctx, dir, false, &token, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Startup collection removes an abandoned upload past the grace period and keeps a recent one.
	if _, err := blobs.Open(dir); err != nil {
		t.Fatal(err)
	}
	old, young := filepath.Join(dir, "blobs", "staging", "put-1"), filepath.Join(dir, "blobs", "staging", "put-2")
	for _, p := range []string{old, young} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-blobs.Grace - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	go func() {
		done <- serve(ctx, "127.0.0.1:0", dir, defaultArtifactMaxBytes, nil, "", "", log, ready)
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(old); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("startup collection did not run")
		}
	}
	if _, err := os.Lstat(young); err != nil {
		t.Fatalf("recent staging file: %v", err)
	}
	res, err := http.Get("http://" + addr + "/health")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("health: %v %v", res, err)
	}
	res.Body.Close()

	// A live stream is hijacked, so Shutdown alone would not end it.
	ws, _, err := websocket.Dial(context.Background(), "ws://"+addr+"/api/v1/live",
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"http://" + addr}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	auth := `{"type":"auth","token":"` + strings.TrimSpace(token.String()) + `"}`
	if err := ws.Write(context.Background(), websocket.MessageText, []byte(auth)); err != nil {
		t.Fatal(err)
	}
	if _, b, err := ws.Read(context.Background()); err != nil || !strings.Contains(string(b), "ready") {
		t.Fatalf("live: %s %v", b, err)
	}

	cancel()
	if _, _, err := ws.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("live stream after shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	if _, err := http.Get("http://" + addr + "/health"); err == nil {
		t.Fatal("server still accepting after shutdown")
	}
	if fi, err := os.Stat(filepath.Join(dir, "blobs", "sha256")); err != nil || !fi.IsDir() {
		t.Fatalf("blob store not opened under the data directory: %v", err)
	}
}

func TestArtifactLimitConfig(t *testing.T) {
	for v, want := range map[string]int64{"": 64 << 20, "1": 1, "1048576": 1 << 20} {
		if got, err := artifactLimit(func(string) string { return v }); err != nil || got != want {
			t.Errorf("%q: %d %v, want %d", v, got, err, want)
		}
	}
	for _, v := range []string{"0", "-1", "64MiB", "1.5", " 10", "9223372036854775808"} {
		if _, err := artifactLimit(func(string) string { return v }); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
	// serve refuses to start, before opening the data directory, with an invalid limit.
	t.Setenv("CELLAR_ARTIFACT_MAX_BYTES", "0")
	dir := filepath.Join(t.TempDir(), "data")
	err := run([]string{"serve", "-addr", "127.0.0.1:0", "-data", dir}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "CELLAR_ARTIFACT_MAX_BYTES") {
		t.Fatalf("serve with limit 0: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("data directory touched: %v", err)
	}
}

func TestArtifactOriginConfig(t *testing.T) {
	getenv := func(app, art string) func(string) string {
		return func(k string) string {
			return map[string]string{"CELLAR_PUBLIC_URL": app, "CELLAR_ARTIFACT_PUBLIC_URL": art}[k]
		}
	}
	// Disabled unless the artifact URL is set, whatever the application URL.
	for _, app := range []string{"", "https://cellar.example", "nonsense"} {
		if got, err := artifactOrigin(getenv(app, "")); got != "" || err != nil {
			t.Errorf("app %q without artifact URL: %q %v", app, got, err)
		}
	}
	for _, c := range []struct{ app, art, want string }{
		{"https://cellar.example", "https://artifacts.example", "https://artifacts.example"},
		{"https://cellar.example", "HTTPS://Artifacts.Example.:443/", "https://artifacts.example"},
		{"https://cellar.example:8443", "https://artifacts.example:8443", "https://artifacts.example:8443"},
		{"http://cellar.localhost:8080", "http://artifacts.localhost:8081", "http://artifacts.localhost:8081"},
		{"http://localhost:8080", "http://127.0.0.1:8081", "http://127.0.0.1:8081"},
		{"http://127.0.0.1:8080", "http://[::1]:8081", "http://[::1]:8081"},
		{"http://127.0.0.1", "http://[0:0:0:0:0:0:0:1]:80", "http://[::1]"},
	} {
		if got, err := artifactOrigin(getenv(c.app, c.art)); got != c.want || err != nil {
			t.Errorf("%q / %q: %q %v, want %q", c.app, c.art, got, err, c.want)
		}
	}
	for _, c := range []struct{ app, art string }{
		{"", "https://artifacts.example"},                             // the application URL is required
		{"https://cellar.example", "https://cellar.example:8443"},     // only the port differs
		{"https://Cellar.Example.", "https://cellar.example:444"},     // case and trailing dot
		{"http://127.0.0.1:8080", "http://[::ffff:127.0.0.1]:8081"},   // IPv4-mapped spelling
		{"http://[::1]:8080", "http://[0::1]:8081"},                   // IPv6 spelling
		{"https://cellar.example", "http://artifacts.example"},        // plain http off loopback
		{"http://cellar.example", "https://artifacts.example"},        // same, on the application URL
		{"https://cellar.example", "http://10.0.0.1:8081"},            // private is not loopback
		{"https://cellar.example", "https://artifacts.example/base"},  // path
		{"https://cellar.example", "https://artifacts.example?x"},     // query
		{"https://cellar.example", "https://artifacts.example#f"},     // fragment
		{"https://cellar.example", "https://u:p@artifacts.example"},   // credentials
		{"https://cellar.example", "artifacts.example"},               // not a URL
		{"https://cellar.example", "ftp://artifacts.example"},         // scheme
		{"https://cellar.example", "https://artifacts.example:0"},     // port 0
		{"https://cellar.example", "https://artifacts.example:65536"}, // port out of range
		{"https://cellar.example", "https://artifacts.example:0443"},  // non-canonical port
		{"https://cellar.example", "https://artifacts.example:x"},     // non-numeric port
		{"https://cellar.example", "https://127.1"},                   // short IPv4 spelling
		{"https://cellar.example", "https://0x7f.0.0.1"},              // hex IPv4 spelling
		{"https://cellar.example", "https://2130706433"},              // integer IPv4 spelling
		{"https://cellar.example", "https://[fe80::1%25eth0]"},        // zoned IPv6
		{"https://cellar.example", "https://ärtifacts.example"},       // non-ASCII hostname
		{"https://cellar.example/app", "https://artifacts.example"},   // path on the application URL
	} {
		if got, err := artifactOrigin(getenv(c.app, c.art)); err == nil {
			t.Errorf("%q / %q accepted as %q", c.app, c.art, got)
		}
	}

	// serve refuses an invalid pair before opening the data directory.
	t.Setenv("CELLAR_PUBLIC_URL", "https://cellar.example")
	t.Setenv("CELLAR_ARTIFACT_PUBLIC_URL", "https://cellar.example:8443")
	dir := filepath.Join(t.TempDir(), "data")
	err := run([]string{"serve", "-addr", "127.0.0.1:0", "-data", dir}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "different hostnames") {
		t.Fatalf("serve with shared hostname: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("data directory touched: %v", err)
	}
}

// artifactHost is the public artifact hostname a reverse proxy would keep in Host.
const artifactHost = "artifacts.localhost:8081"

func TestServeArtifactListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	var tok bytes.Buffer
	if err := bootstrap(ctx, dir, false, &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	owner := strings.TrimSpace(tok.String())
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, nil))
	ready := make(chan string, 2)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, "127.0.0.1:0", dir, defaultArtifactMaxBytes, nil, "127.0.0.1:0", "http://"+artifactHost, log, ready)
	}()
	app, art := <-ready, <-ready
	if app == art {
		t.Fatalf("both listeners on %s", app)
	}

	call := func(method, url, host, body string, header ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		if host != "" {
			req.Host = host
		}
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	auth := []string{"Authorization", "Bearer " + owner, "Content-Type", "application/json"}
	if code, b := call("POST", "http://"+app+"/api/v1/projects", "", `{"slug":"dock","name":"Dock"}`, auth...); code != 201 {
		t.Fatalf("project: %d %s", code, b)
	}
	code, b := call("POST", "http://"+app+"/api/v1/projects/dock/artifacts?filename=a.txt", "", "first", "Authorization", "Bearer "+owner)
	if code != 201 {
		t.Fatalf("upload: %d %s", code, b)
	}
	id := b[strings.Index(b, `"id":"`)+6:][:36]
	code, b = call("POST", "http://"+app+"/api/v1/projects/dock/artifacts/"+id+"/grants", "", `{"mode":"download"}`, auth...)
	prefix := `"url":"http://` + artifactHost + `/g/`
	if code != 201 || !strings.Contains(b, prefix) {
		t.Fatalf("grant: %d %s", code, b)
	}
	path := "/g/" + b[strings.Index(b, prefix)+len(prefix):][:43]

	// The artifact listener serves the grant for its public hostname and nothing else.
	if code, b := call("GET", "http://"+art+path, artifactHost, ""); code != 200 || b != "first" {
		t.Fatalf("redeem: %d %q", code, b)
	}
	if code, _ := call("GET", "http://"+art+path, "", ""); code != http.StatusMisdirectedRequest {
		t.Fatalf("redeem without the public Host: %d", code)
	}
	for _, p := range []string{"/health", "/api/v1/me", "/mcp", "/auth/oidc/login", "/auth/artifacts"} {
		if code, b := call("GET", "http://"+art+p, artifactHost, "", "Authorization", "Bearer "+owner); code != 404 || strings.Contains(b, "{") {
			t.Errorf("artifact listener %s: %d %q", p, code, b)
		}
	}
	// The application listener never serves the bytes.
	if _, b := call("GET", "http://"+app+path, "", ""); b == "first" {
		t.Fatal("application listener served the artifact")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	for _, a := range []string{app, art} {
		if _, err := http.Get("http://" + a + "/health"); err == nil {
			t.Errorf("%s still accepting after shutdown", a)
		}
	}
	if strings.Contains(logs.String(), path) || strings.Contains(logs.String(), "/g/") {
		t.Fatalf("a grant URL reached the logs: %s", logs.String())
	}
}

func TestServeBindErrors(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freeAddr := free.Addr().String()
	free.Close()

	// A busy artifact port fails startup and releases the application port.
	ready := make(chan string, 2)
	err = serve(context.Background(), freeAddr, t.TempDir(), defaultArtifactMaxBytes, nil, busy.Addr().String(), "http://"+artifactHost, log, ready)
	if err == nil || !strings.Contains(err.Error(), "artifact listener") || len(ready) != 0 {
		t.Fatalf("busy artifact port: %v, %d ready", err, len(ready))
	}
	if l, err := net.Listen("tcp", freeAddr); err != nil {
		t.Fatalf("application port not released: %v", err)
	} else {
		l.Close()
	}
	// A busy application port fails before the artifact listener opens.
	if err := serve(context.Background(), busy.Addr().String(), t.TempDir(), defaultArtifactMaxBytes, nil, freeAddr, "http://"+artifactHost, log, ready); err == nil {
		t.Fatal("busy application port accepted")
	}

	// Disabled: one listener only, even with an artifact address configured.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, "127.0.0.1:0", t.TempDir(), defaultArtifactMaxBytes, nil, freeAddr, "", log, ready)
	}()
	<-ready
	if l, err := net.Listen("tcp", freeAddr); err != nil {
		t.Fatalf("disabled artifact listener bound %s: %v", freeAddr, err)
	} else {
		l.Close()
	}
	cancel()
	if err := <-done; err != nil || len(ready) != 0 {
		t.Fatalf("disabled serve: %v, %d extra ready", err, len(ready))
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type fakeCollector struct {
	mu    sync.Mutex
	times []time.Time
	res   []error
}

func (c *fakeCollector) CollectBlobs(ctx context.Context, now time.Time) (blobs.Stats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := len(c.times)
	c.times = append(c.times, now)
	if i < len(c.res) {
		return blobs.Stats{Blobs: 1}, c.res[i]
	}
	return blobs.Stats{Blobs: 2, Staging: 1, Bytes: 10}, nil
}

func TestCollectBlobsLoop(t *testing.T) {
	var logs bytes.Buffer
	var logMu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logs.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := &fakeCollector{res: []error{blobs.ErrBusy, errors.New("database is locked")}}
	clock := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		collectBlobs(ctx, c, log, time.Millisecond, func() time.Time { return clock })
	}()
	for {
		c.mu.Lock()
		n := len(c.times)
		c.mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("collection loop ignored cancellation")
	}
	if !c.times[0].Equal(clock) {
		t.Fatal("injected clock not used")
	}
	logMu.Lock()
	out := logs.String()
	logMu.Unlock()
	for _, want := range []string{"skipped: store in use", "blob collection stopped", "removed_blobs=2 removed_staging=1 freed_bytes=10"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A listener that fails to bind stops startup before any blob collection runs.
func TestServeBindFailureCollectsNothing(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, addrs := range map[string][2]string{
		"application": {busy.Addr().String(), "127.0.0.1:0"},
		"artifact":    {"127.0.0.1:0", busy.Addr().String()},
	} {
		dir := t.TempDir()
		if _, err := blobs.Open(dir); err != nil {
			t.Fatal(err)
		}
		old := filepath.Join(dir, "blobs", "staging", "put-1")
		if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-blobs.Grace - time.Hour)
		if err := os.Chtimes(old, past, past); err != nil {
			t.Fatal(err)
		}
		if err := serve(context.Background(), addrs[0], dir, defaultArtifactMaxBytes, nil, addrs[1], "http://"+artifactHost, log, nil); err == nil {
			t.Fatalf("%s: busy port accepted", name)
		}
		if _, err := os.Lstat(old); err != nil {
			t.Fatalf("%s: collection ran after a bind failure: %v", name, err)
		}
	}
}

func TestExportCommand(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	missing := filepath.Join(parent, "nodata")
	err := run([]string{"export", "-data", missing, "-project", "alpha", "-out", filepath.Join(parent, "out")}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("export from a missing data directory succeeded")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("export created the missing data directory")
	}
	for _, args := range [][]string{{"export", "-project", "alpha"}, {"export", "-out", "x"}, {"export", "-project", "alpha", "-out", "x", "extra"}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}

	dir := t.TempDir()
	var token bytes.Buffer
	if err := bootstrap(ctx, dir, false, &token, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	owner, err := svc.Authenticate(ctx, strings.TrimSpace(token.String()))
	if err == nil {
		_, err = svc.CreateProject(ctx, owner, "alpha", "Alpha")
	}
	if err == nil {
		_, err = svc.CreateObject(ctx, owner, "alpha", "", core.Draft{Type: core.TypeNote, Title: "private", Body: "private"})
	}
	var cited core.Object
	if err == nil {
		cited, err = svc.CreateObject(ctx, owner, "alpha", "", core.Draft{Type: core.TypeNote, Title: "cited"})
	}
	if err == nil {
		_, err = svc.CreateProject(ctx, owner, "beta", "Beta")
	}
	if err == nil {
		_, err = svc.CreateObject(ctx, owner, "beta", "", core.Draft{Type: core.TypeNote, Title: "citing", References: []core.RefInput{{ObjectID: cited.ID}}})
	}
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(parent, "bundle")
	var stdout bytes.Buffer

	// What a project cites of others does not travel, and every command says so.
	beta := filepath.Join(parent, "beta")
	for _, args := range [][]string{
		{"export", "-data", dir, "-project", "beta", "-out", beta, "-include-notes"},
		{"verify-bundle", "-in", beta},
		{"import", "-data", dir, "-in", beta, "-project", "copy", "-include-notes"},
	} {
		stdout.Reset()
		if err := run(args, &stdout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "Notice: it cites 1 entry of other projects") {
			t.Fatalf("%s: stdout %q", args[0], stdout.String())
		}
	}
	stdout.Reset()
	if err := run([]string{"export", "-data", dir, "-project", "alpha", "-out", out}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "0 objects") {
		t.Fatalf("stdout %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(out, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"export", "-data", dir, "-project", "alpha", "-out", out, "-include-notes"}, io.Discard, io.Discard); err == nil {
		t.Fatal("export overwrote an existing bundle")
	}
	stdout.Reset()
	if err := run([]string{"export", "-data", dir, "-project", "alpha", "-out", out + "-notes", "-include-notes"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "2 objects") || strings.Contains(stdout.String(), "Notice") {
		t.Fatalf("stdout %q", stdout.String())
	}

	// verify-bundle reads only the bundle: it works without -data and never creates one.
	stdout.Reset()
	if err := run([]string{"verify-bundle", "-data", missing, "-in", out + "-notes"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "notes included, 2 objects, 2 revisions") || !strings.Contains(got, "project alpha") {
		t.Fatalf("stdout %q", got)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verify-bundle created the data directory")
	}
	for _, args := range [][]string{{"verify-bundle"}, {"verify-bundle", "-in", out, "extra"}, {"verify-bundle", "-in", missing}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	notes, _ := filepath.Glob(filepath.Join(out+"-notes", "objects", "*", "1.md"))
	if len(notes) != 2 || os.WriteFile(notes[0], []byte("tampered"), 0o600) != nil {
		t.Fatalf("note bodies %v", notes)
	}
	if err := run([]string{"verify-bundle", "-in", out + "-notes"}, io.Discard, io.Discard); !errors.Is(err, bundle.ErrInvalid) {
		t.Fatalf("tampered bundle: %v", err)
	}
}

func TestBackupCommand(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	missing := filepath.Join(parent, "nodata")
	if err := run([]string{"backup", "-data", missing, "-out", filepath.Join(parent, "out")}, io.Discard, io.Discard); err == nil {
		t.Fatal("backup from a missing data directory succeeded")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("backup created the missing data directory")
	}
	for _, args := range [][]string{{"backup"}, {"backup", "-out", "x", "extra"}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}

	dir := t.TempDir()
	if err := bootstrap(ctx, dir, false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(parent, "backup")
	var stdout bytes.Buffer
	if err := run([]string{"backup", "-data", dir, "-out", out}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Backed up "+dir+" to "+out) || !strings.Contains(stdout.String(), "0 blobs") {
		t.Fatalf("stdout %q", stdout.String())
	}
	for _, name := range []string{"manifest.json", "cellar.db"} {
		if fi, err := os.Stat(filepath.Join(out, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, fi, err)
		}
	}
	if err := run([]string{"backup", "-data", dir, "-out", out}, io.Discard, io.Discard); err == nil {
		t.Fatal("backup overwrote an existing directory")
	}
}

func TestRestoreCommand(t *testing.T) {
	ctx := context.Background()
	for _, args := range [][]string{{"restore"}, {"restore", "-in", "x", "extra"}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	src := t.TempDir()
	var token bytes.Buffer
	if err := bootstrap(ctx, src, false, &token, io.Discard); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(t.TempDir(), "backup")
	if err := run([]string{"backup", "-data", src, "-out", in}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	var stdout bytes.Buffer
	if err := run([]string{"restore", "-in", in, "-data", data}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Restored "+in+" to "+data) || !strings.Contains(stdout.String(), "0 blobs") {
		t.Fatalf("stdout %q", stdout.String())
	}
	db, err := store.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := core.New(db).Authenticate(ctx, strings.TrimSpace(token.String())); err != nil {
		t.Fatalf("restored owner token: %v", err)
	}
	before, err := os.ReadFile(filepath.Join(data, "cellar.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"restore", "-in", in, "-data", data}, io.Discard, io.Discard); err == nil {
		t.Fatal("restore overwrote a data directory")
	}
	if after, err := os.ReadFile(filepath.Join(data, "cellar.db")); err != nil || !bytes.Equal(before, after) {
		t.Fatal("refused restore changed the database")
	}
}

func TestImportCommand(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	src := t.TempDir()
	var token bytes.Buffer
	if err := bootstrap(ctx, src, false, &token, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	owner, err := svc.Authenticate(ctx, strings.TrimSpace(token.String()))
	if err == nil {
		_, err = svc.CreateProject(ctx, owner, "alpha", "Alpha")
	}
	if err == nil {
		_, err = svc.CreateObject(ctx, owner, "alpha", "", core.Draft{Type: core.TypeNote, Title: "private", Body: "private"})
	}
	if err != nil {
		t.Fatal(err)
	}
	bs, err := blobs.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	arts, err := core.NewArtifacts(svc, bs, 1<<20)
	if err == nil {
		_, err = arts.Create(ctx, owner, "alpha", "", core.ArtifactInput{Filename: "a.txt"}, strings.NewReader("a"))
	}
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(parent, "bundle")
	if err := run([]string{"export", "-data", src, "-project", "alpha", "-out", in, "-include-notes"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}

	missing := filepath.Join(parent, "nodata")
	if err := run([]string{"import", "-data", missing, "-in", in, "-project", "copy", "-include-notes"}, io.Discard, io.Discard); err == nil {
		t.Fatal("import into a missing data directory succeeded")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("import created the missing data directory")
	}
	for _, args := range [][]string{{"import", "-in", in}, {"import", "-project", "copy"}, {"import", "-in", in, "-project", "copy", "extra"}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	// The bundle holds a note: refused without -include-notes, before the database is opened.
	if err := run([]string{"import", "-data", missing, "-in", in, "-project", "copy"}, io.Discard, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "-include-notes") {
		t.Fatalf("notes imported implicitly: %v", err)
	}
	t.Setenv("CELLAR_ARTIFACT_MAX_BYTES", "0")
	if err := run([]string{"import", "-data", src, "-in", in, "-project", "copy", "-include-notes"}, io.Discard, io.Discard); err == nil {
		t.Fatal("invalid artifact limit accepted")
	}
	t.Setenv("CELLAR_ARTIFACT_MAX_BYTES", "")

	var stdout bytes.Buffer
	if err := run([]string{"import", "-data", src, "-in", in, "-project", "copy", "-include-notes"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "Created project copy") || !strings.Contains(got, "1 new objects, 1 new revisions") {
		t.Fatalf("stdout %q", got)
	}
	stdout.Reset()
	if err := run([]string{"import", "-data", src, "-in", in, "-project", "copy", "-include-notes"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "Unchanged project copy") || !strings.Contains(got, "0 new objects, 0 new revisions") ||
		!strings.Contains(got, "0 artifacts restored from the trash") {
		t.Fatalf("stdout %q", got)
	}

	// Importing again brings an artifact back from the trash, and says so.
	if db, err = store.Open(ctx, src); err != nil {
		t.Fatal(err)
	}
	svc = core.New(db)
	arts, err = core.NewArtifacts(svc, bs, 1<<20)
	var list []core.Artifact
	if err == nil {
		list, err = arts.List(ctx, owner, "copy")
	}
	if err == nil {
		err = arts.Delete(ctx, owner, "copy", list[0].ID)
	}
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := run([]string{"import", "-data", src, "-in", in, "-project", "copy", "-include-notes"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "Updated project copy") || !strings.Contains(got, "1 artifacts restored from the trash") {
		t.Fatalf("stdout %q", got)
	}
	if err := run([]string{"import", "-data", src, "-in", in, "-project", "alpha", "-include-notes"}, io.Discard, io.Discard); !errors.Is(err, bundle.ErrImportConflict) {
		t.Fatalf("import over the source project: %v", err)
	}
}
