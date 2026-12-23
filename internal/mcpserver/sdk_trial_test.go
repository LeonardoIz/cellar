package mcpserver

// TestSDKCatalogTrial is the catalog-size trial: the real Python and TypeScript
// MCP SDKs (test/acceptance) against this package's handler over loopback Streamable
// HTTP and a temporary SQLite store, once with the content operations alone and once with
// 500 (those, the revisions module and synthetic test-only operations). It prints one
// "measure" JSON line per client and size. Opt-in: test/acceptance/catalog.sh.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/registry"
	"github.com/LeonardoIz/cellar/internal/revisions"
	"github.com/LeonardoIz/cellar/internal/store"
)

const (
	largeCatalog   = 500
	trialProject   = "catalog-trial"
	oversizeMarker = "OVERSIZED-PAYLOAD-"
	findingsR2     = "Gauge G-7 drifts 9 mm per month."
)

// syntheticOps returns n test-only operations, which fill the large catalog.
func syntheticOps(n int) []registry.Operation {
	read := func(id, desc string, limit int) registry.Operation {
		return registry.Operation{ID: id, Version: "1.0.0", Description: desc, Effects: registry.EffectRead,
			Permissions: []string{registry.PermObjectsRead}, Timeout: time.Second, MaxOutputBytes: limit}
	}
	ops := []registry.Operation{registry.New(read("trial.oversized", "Synthetic trial operation whose result exceeds its response limit.", 256),
		func(context.Context, core.Principal, struct{}) (string, error) {
			return strings.Repeat(oversizeMarker, 100), nil
		})}
	for i := range n - 1 {
		ops = append(ops, registry.New(read(fmt.Sprintf("trial.op_%03d", i), fmt.Sprintf("Synthetic trial operation %03d: returns its number.", i), 64),
			func(context.Context, core.Principal, struct{}) (map[string]int, error) {
				return map[string]int{"n": i}, nil
			}))
	}
	return ops
}

type sdkReply struct {
	Connected bool              `json:"connected"`
	Tools     []json.RawMessage `json:"tools"`
	IsError   bool              `json:"isError"`
	Text      string            `json:"text"`
	Error     string            `json:"error"`
	MS        float64           `json:"ms"`
}

// sdkClient drives py_client.py or ts_client.mjs over their stdin/stdout line protocol.
type sdkClient struct {
	t   *testing.T
	sdk string
	in  io.WriteCloser
	out *bufio.Reader
}

func startSDK(t *testing.T, dir, python, sdk, url, token string) *sdkClient {
	t.Helper()
	cmd := exec.Command("node", filepath.Join(dir, "ts_client.mjs"))
	if sdk == "python" {
		cmd = exec.Command(python, "-I", filepath.Join(dir, "py_client.py"))
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close() // EOF ends the client's session
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("%s client stderr:\n%s", sdk, strings.ReplaceAll(stderr.String(), token, "[token]"))
		}
	})
	c := &sdkClient{t: t, sdk: sdk, in: in, out: bufio.NewReader(out)}
	if r := c.send(map[string]string{"url": url, "token": token}); !r.Connected {
		t.Fatalf("%s client did not connect: %s", sdk, r.Error)
	}
	return c
}

func (c *sdkClient) send(msg any) sdkReply {
	c.t.Helper()
	b, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("%s client: %v", c.sdk, err)
	}
	line, err := c.out.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("%s client exited: %v", c.sdk, err)
	}
	var r sdkReply
	if err := json.Unmarshal(line, &r); err != nil {
		c.t.Fatalf("%s client reply %q: %v", c.sdk, line, err)
	}
	return r
}

func (c *sdkClient) call(tool string, args map[string]any) sdkReply {
	c.t.Helper()
	return c.send(map[string]any{"tool": tool, "arguments": args})
}

// ok calls a tool that must succeed and decodes its JSON text into v.
func (c *sdkClient) ok(tool string, args map[string]any, v any) sdkReply {
	c.t.Helper()
	r := c.call(tool, args)
	if r.IsError || r.Error != "" {
		c.t.Fatalf("%s %s %v: %s%s", c.sdk, tool, args, r.Text, r.Error)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(r.Text), v); err != nil {
			c.t.Fatalf("%s %s: %v: %s", c.sdk, tool, err, r.Text)
		}
	}
	return r
}

func (c *sdkClient) fails(tool string, args map[string]any, prefix string) sdkReply {
	c.t.Helper()
	r := c.call(tool, args)
	if !r.IsError || !strings.HasPrefix(r.Text, prefix) {
		c.t.Fatalf("%s %s %v: want error %q, got %+v", c.sdk, tool, args, prefix, r)
	}
	return r
}

// canonical re-encodes JSON with sorted keys and no whitespace.
func canonical(t *testing.T, v any) []byte {
	t.Helper()
	var x any
	if err := json.Unmarshal(must(json.Marshal(v)), &x); err != nil {
		t.Fatal(err)
	}
	return must(json.Marshal(x))
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func median(xs []float64) float64 {
	slices.Sort(xs)
	return xs[len(xs)/2]
}

type measurement struct {
	SDK              string  `json:"sdk"`
	Operations       int     `json:"operations"`
	ToolsListBytes   int     `json:"tools_list_bytes"`
	ToolsListSHA256  string  `json:"tools_list_sha256"`
	MatchesBaseline  bool    `json:"tools_list_matches_go_baseline"`
	DiscoverAll      int     `json:"discover_all_count"`
	DiscoverAllBytes int     `json:"discover_all_bytes"`
	DiscoverAllMS    float64 `json:"discover_all_median_ms"`
	DiscoverQueryMS  float64 `json:"discover_query_median_ms"`
	ToolsListMS      float64 `json:"tools_list_ms"`
	TooLargeBytes    int     `json:"too_large_error_bytes,omitempty"`
	Revoked          string  `json:"after_revocation"`
}

func TestSDKCatalogTrial(t *testing.T) {
	if os.Getenv("CELLAR_SDK_TRIAL") != "1" {
		t.Skip("opt-in: run test/acceptance/catalog.sh")
	}
	dir := must(filepath.Abs("../../test/acceptance"))
	cache := os.Getenv("CELLAR_ACCEPTANCE_CACHE")
	if cache == "" {
		cache = filepath.Join(dir, ".cache")
	}
	python := filepath.Join(cache, "venv", "bin", "python")
	for _, f := range []string{python, filepath.Join(dir, "node_modules", "@modelcontextprotocol", "sdk", "package.json")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("missing %s: run test/acceptance/catalog.sh", f)
		}
	}
	var baseline struct{ Tools json.RawMessage }
	if err := json.Unmarshal(must(os.ReadFile("testdata/catalog.json")), &baseline); err != nil {
		t.Fatal(err)
	}
	baselineTools := canonical(t, baseline.Tools)

	ctx := context.Background()
	db := must(store.Open(ctx, t.TempDir()))
	t.Cleanup(func() { db.Close() })
	svc := core.New(db)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	owner := must(svc.Authenticate(ctx, must(svc.BootstrapOwner(ctx, false))))
	must(svc.CreateProject(ctx, owner, trialProject, "Catalog trial"))
	doc := must(svc.CreateObject(ctx, owner, trialProject, "", core.Draft{Type: core.TypeDocument, Title: "Tide gauge review",
		Body: "## Findings\n\nGauge G-7 drifts 4 mm per month.\n"}))
	must(svc.UpdateObject(ctx, owner, trialProject, doc.ID, "", 1, core.Draft{Title: "Tide gauge review",
		Body: "## Findings\n\n" + findingsR2 + "\n"}))

	small := [][]registry.Operation{catalog(svc)}
	smallSize := len(small[0])
	large := [][]registry.Operation{catalog(svc), revisions.Operations(svc)}
	large = append(large, syntheticOps(largeCatalog-smallSize-len(large[1])))
	tools := map[string]map[int][]byte{"python": {}, "typescript": {}} // canonical tools/list by SDK and size
	for _, modules := range [][][]registry.Operation{small, large} {
		reg, size := registry.NewRegistry(), 0
		for _, m := range modules {
			if err := reg.Register(m...); err != nil {
				t.Fatal(err)
			}
			size += len(m)
		}
		start := time.Now()
		for range 1000 {
			reg.Discover("revision history")
		}
		t.Logf(`measure {"sdk":"go-in-process","operations":%d,"discover_query_ns_per_op":%d}`, size, time.Since(start).Nanoseconds()/1000)

		srv := httptest.NewServer(handler(svc, nil, "", log, modules...))
		t.Cleanup(srv.Close)
		for _, sdk := range []string{"python", "typescript"} {
			t.Run(fmt.Sprintf("%s/%d", sdk, size), func(t *testing.T) {
				m, list := trialRun(t, svc, owner, dir, python, sdk, srv.URL+"/mcp", size, doc.ID)
				tools[sdk][size] = list
				m.MatchesBaseline = bytes.Equal(list, baselineTools)
				t.Logf("measure %s", must(json.Marshal(m)))
				if !m.MatchesBaseline {
					t.Fatal("tools/list differs from the original six-tool catalog")
				}
			})
		}
	}
	if t.Failed() {
		return
	}
	for sdk, bySize := range tools {
		if !bytes.Equal(bySize[smallSize], bySize[largeCatalog]) {
			t.Fatalf("%s: tools/list differs between %d and %d operations:\n%s\n%s", sdk, smallSize, largeCatalog, bySize[smallSize], bySize[largeCatalog])
		}
	}
}

// trialRun exercises one SDK against one catalog with a fresh client identity, which it
// revokes at the end, and returns the measurements and the canonical tools/list.
func trialRun(t *testing.T, svc *core.Service, owner core.Principal, dir, python, sdk, url string, size int, docID string) (measurement, []byte) {
	ctx := context.Background()
	name := fmt.Sprintf("%s-%d", sdk, size)
	p, token, err := svc.CreateClient(ctx, owner, name, core.AccessProjects)
	if err != nil {
		t.Fatal(err)
	}
	c := startSDK(t, dir, python, sdk, url, token)
	m := measurement{SDK: sdk, Operations: size}
	project := map[string]any{"project": trialProject}
	with := func(kv ...any) map[string]any {
		out := map[string]any{"project": trialProject}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	execute := func(op string, args map[string]any) map[string]any {
		return map[string]any{"name": op, "arguments": args}
	}

	// The initial catalog: six tools with their schemas, recorded canonically.
	list := c.send(map[string]bool{"list": true})
	if list.Error != "" || len(list.Tools) != 6 {
		t.Fatalf("tools/list: %d tools, %s", len(list.Tools), list.Error)
	}
	canon := canonical(t, list.Tools)
	sum := sha256.Sum256(canon)
	m.ToolsListBytes, m.ToolsListSHA256, m.ToolsListMS = len(canon), hex.EncodeToString(sum[:8]), list.MS

	// context, search and read.
	ctxText := c.ok("context", with("max_tokens", 2000), nil).Text
	if !strings.Contains(ctxText, "Tide gauge review") {
		t.Fatalf("context: %s", ctxText)
	}
	var hits struct{ Results []map[string]any }
	if c.ok("search", with("query", "drifts"), &hits); len(hits.Results) == 0 {
		t.Fatal("search found nothing")
	}
	var sec struct {
		Content  string
		Revision int
	}
	if c.ok("read", with("object_id", docID, "section", "Findings"), &sec); sec.Content != findingsR2 || sec.Revision != 2 {
		t.Fatalf("read: %+v", sec)
	}

	// Discovery stays bounded; revisions.list is found and run on demand in the large catalog.
	var found struct {
		Operations []struct{ Name string }
	}
	var allMS, queryMS []float64
	for range 5 {
		r := c.ok("discover", map[string]any{}, &found)
		allMS, m.DiscoverAllBytes = append(allMS, r.MS), len(r.Text)
		queryMS = append(queryMS, c.ok("discover", map[string]any{"query": "revision history"}, nil).MS)
	}
	m.DiscoverAllMS, m.DiscoverQueryMS = median(allMS), median(queryMS)
	c.ok("discover", map[string]any{}, &found)
	m.DiscoverAll = len(found.Operations)
	c.ok("discover", map[string]any{"query": "revision history"}, &found)
	hasRevisions := len(found.Operations) > 0 && found.Operations[0].Name == "revisions.list"
	if size != largeCatalog {
		if m.DiscoverAll != min(size, registry.DiscoverLimit) || hasRevisions {
			t.Fatalf("small discover: %d operations, revisions.list first %v", m.DiscoverAll, hasRevisions)
		}
		c.fails("describe", map[string]any{"name": "revisions.list"}, "not_found:")
		c.fails("execute", execute("revisions.list", with("object_id", docID)), "not_found:")
	} else {
		if m.DiscoverAll != registry.DiscoverLimit || !hasRevisions {
			t.Fatalf("large discover: %d operations, revisions.list first %v", m.DiscoverAll, hasRevisions)
		}
		if c.ok("discover", map[string]any{"query": "synthetic trial operation"}, &found); len(found.Operations) != registry.DiscoverLimit {
			t.Fatalf("discover synthetic: %d", len(found.Operations))
		}
		var desc struct {
			Name        string
			InputSchema map[string]any `json:"input_schema"`
		}
		if c.ok("describe", map[string]any{"name": "revisions.list"}, &desc); desc.Name != "revisions.list" || desc.InputSchema["type"] != "object" {
			t.Fatalf("describe revisions.list: %+v", desc)
		}
		var revs struct{ Revisions []core.Change }
		if c.ok("execute", execute("revisions.list", with("object_id", docID)), &revs); len(revs.Revisions) != 2 || revs.Revisions[0].Revision != 2 {
			t.Fatalf("revisions.list: %+v", revs)
		}
		var n struct{ N int }
		if c.ok("execute", execute("trial.op_250", nil), &n); n.N != 250 {
			t.Fatalf("trial.op_250: %+v", n)
		}
		// The response limit rejects the result without returning any of it.
		r := c.fails("execute", execute("trial.oversized", nil), "too_large:")
		if strings.Contains(r.Text, oversizeMarker) || len(r.Text) > 256 {
			t.Fatalf("too_large error carries content: %q", r.Text)
		}
		m.TooLargeBytes = len(r.Text)
	}

	// Invalid input.
	c.fails("execute", execute("objects.list", with("extra", true)), "invalid:")
	c.fails("execute", execute("findings.record", project), "invalid:")
	c.fails("execute", map[string]any{"name": "objects.list", "arguments": "not an object"}, "invalid:")

	// Attribution: the write is stored under this client's identity.
	var obj core.Object
	c.ok("execute", execute("findings.record", with("title", "Finding from "+name)), &obj)
	stored := must(svc.GetObject(ctx, owner, trialProject, obj.ID, 0))
	if obj.Author.ID != p.ID || stored.Author.ID != p.ID || stored.Author.Name != name {
		t.Fatalf("attribution: returned %+v, stored %+v, want %s", obj.Author, stored.Author, p.ID)
	}

	// Revocation after describe: execute in the same session fails and writes nothing.
	c.ok("describe", map[string]any{"name": "findings.record"}, nil)
	before := len(must(svc.ListObjects(ctx, owner, trialProject, "", false)))
	if err := svc.RevokeClient(ctx, owner, p.ID); err != nil {
		t.Fatal(err)
	}
	r := c.call("execute", execute("findings.record", with("title", "After revocation by "+name)))
	if r.Error == "" && !r.IsError {
		t.Fatalf("execute after revocation succeeded: %s", r.Text)
	}
	redacted := strings.ReplaceAll(r.Error+r.Text, token, "[token]")
	m.Revoked = redacted[:min(len(redacted), 100)]
	if after := len(must(svc.ListObjects(ctx, owner, trialProject, "", false))); after != before {
		t.Fatalf("revoked client wrote: %d objects, want %d", after, before)
	}
	return m, canon
}
