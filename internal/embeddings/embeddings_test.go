package embeddings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeKey = "test-key-not-a-secret"

func vec(dims int, seed float64) []float64 {
	v := make([]float64, dims)
	for i := range v {
		v[i] = seed + float64(i)/1000
	}
	return v
}

func asError(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error, got %T %v", err, err)
	}
	return e
}

// fixtureServer checks the request body against testdata/<req>, written by hand from
// the provider's API reference, and answers with testdata/<resp>.
func fixtureServer(t *testing.T, path, req, resp string, check func(*http.Request)) *httptest.Server {
	t.Helper()
	wantReq, err := os.ReadFile("testdata/" + req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile("testdata/" + resp)
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != path || r.URL.RawQuery != "" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		check(r)
		got, _ := io.ReadAll(r.Body)
		var g, w2 any
		if err := json.Unmarshal(got, &g); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		_ = json.Unmarshal(wantReq, &w2)
		if !reflect.DeepEqual(g, w2) {
			t.Errorf("request body\n got %s\nwant %s", got, wantReq)
		}
		_, _ = w.Write(body)
	}))
}

func TestGeminiProtocolFixture(t *testing.T) {
	var calls atomic.Int32
	srv := fixtureServer(t, "/v1beta/models/gemini-embedding-2:batchEmbedContents",
		"gemini_batch_request.json", "gemini_batch_response.json", func(r *http.Request) {
			calls.Add(1)
			if r.Header.Get("X-Goog-Api-Key") != fakeKey || r.Header.Get("Authorization") != "" {
				t.Error("key must be sent only in x-goog-api-key")
			}
		})
	defer srv.Close()

	g, err := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL + "/v1beta/", Dimensions: 128})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("construction must not call the provider")
	}
	p := g.Profile()
	if p != (Profile{Provider: "gemini", Endpoint: srv.URL + "/v1beta", Model: "gemini-embedding-2",
		Dimensions: 128, RequestDimensions: true, Preprocessing: GeminiPreprocessing}) {
		t.Fatalf("profile %+v", p)
	}
	if strings.Contains(fmt.Sprintf("%+v", p), fakeKey) {
		t.Fatal("profile leaks key")
	}
	vs, err := g.Embed(context.Background(), Query, []string{"alpha", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 || len(vs[0]) != 128 || vs[0][0] != 1.0/1024 || vs[0][127] != 128.0/1024 || vs[1][0] != -1.0/1024 {
		t.Fatalf("vectors not decoded in input order")
	}
}

func TestOpenAIProtocolFixture(t *testing.T) {
	srv := fixtureServer(t, "/v1/embeddings", "openai_request.json", "openai_response.json", func(r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			t.Error("missing bearer key")
		}
	})
	defer srv.Close()
	o, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "text-embedding-3-small", APIKey: fakeKey,
		Dimensions: 3, SendDimensions: true})
	if err != nil {
		t.Fatal(err)
	}
	vs, err := o.Embed(context.Background(), Passage, []string{"alpha", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if vs[0][1] != float32(-0.009327292) || vs[1][0] != -0.25 {
		t.Fatalf("vectors not reordered by index: %v", vs)
	}
}

func TestGeminiPassageFormatAndDimensions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Requests []struct {
				Content struct {
					Parts []struct{ Text string } `json:"parts"`
				} `json:"content"`
				Config struct {
					OutputDimensionality int   `json:"outputDimensionality"`
					AutoTruncate         *bool `json:"autoTruncate"`
				} `json:"embedContentConfig"`
			} `json:"requests"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c := body.Requests[0].Config
		if body.Requests[0].Content.Parts[0].Text != "title: none | text: doc" || c.OutputDimensionality != 768 ||
			c.AutoTruncate == nil || *c.AutoTruncate {
			t.Errorf("request %+v", body)
		}
		fmt.Fprintf(w, `{"embeddings":[{"values":%s}]}`, mustJSON(vec(768, 1)))
	}))
	defer srv.Close()
	g, err := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL, Model: "models/gemini-embedding-2", Dimensions: 768})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Embed(context.Background(), Passage, []string{"doc"}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAIShuffledIndicesAndPrefix(t *testing.T) {
	var got openAIRequest
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/embeddings" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		fmt.Fprintf(w, `{"data":[{"index":2,"embedding":%s},{"index":0,"embedding":%s},{"index":1,"embedding":%s}]}`,
			mustJSON(vec(4, 3)), mustJSON(vec(4, 1)), mustJSON(vec(4, 2)))
	}))
	defer srv.Close()
	o, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/api/v1", Model: "org/model", APIKey: fakeKey, Dimensions: 4, SendDimensions: true})
	if err != nil {
		t.Fatal(err)
	}
	vs, err := o.Embed(context.Background(), Passage, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if vs[0][0] != 1 || vs[1][0] != 2 || vs[2][0] != 3 {
		t.Fatalf("vectors not reordered by index")
	}
	if auth != "Bearer "+fakeKey || got.Model != "org/model" || got.Dimensions != 4 || strings.Join(got.Input, ",") != "a,b,c" {
		t.Fatalf("request %+v auth %q", got, auth)
	}
}

func TestOpenAIOmitsOptionalFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if _, ok := raw["dimensions"]; ok || r.Header.Get("Authorization") != "" {
			t.Error("dimensions or key sent without configuration")
		}
		fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%s}]}`, mustJSON(vec(3, 1)))
	}))
	defer srv.Close()
	o, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3})
	if err != nil {
		t.Fatal(err)
	}
	if o.Profile().RequestDimensions {
		t.Fatal("profile must record dimensions as native")
	}
	if _, err := o.Embed(context.Background(), Query, []string{"q"}); err != nil {
		t.Fatal(err)
	}
}

func TestResponseRowLimit(t *testing.T) {
	var out openAIResponse
	data := `{"data":[` + strings.Repeat("{},", MaxBatch) + `{}]}`
	if err := json.Unmarshal([]byte(data), &out); err == nil || len(out.Data) > MaxBatch {
		t.Fatal("oversized result array was not stopped at the batch limit")
	}
}

func TestResponseValidation(t *testing.T) {
	cases := map[string]string{
		"wrong dims":     `{"data":[{"index":0,"embedding":[1,2]},{"index":1,"embedding":[1,2,3]}]}`,
		"zero vector":    `{"data":[{"index":0,"embedding":[0,0,0]},{"index":1,"embedding":[1,2,3]}]}`,
		"overflow":       `{"data":[{"index":0,"embedding":[1e300,0,0]},{"index":1,"embedding":[1,2,3]}]}`,
		"duplicate idx":  `{"data":[{"index":0,"embedding":[1,2,3]},{"index":0,"embedding":[1,2,3]}]}`,
		"missing idx":    `{"data":[{"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}]}`,
		"out of range":   `{"data":[{"index":0,"embedding":[1,2,3]},{"index":2,"embedding":[1,2,3]}]}`,
		"short":          `{"data":[{"index":0,"embedding":[1,2,3]}]}`,
		"malformed":      `{"data":[`,
		"too large":      `{"data":[` + strings.Repeat(" ", 1<<20) + `]}`,
		"string numbers": `{"data":[{"index":0,"embedding":["1",2,3]},{"index":1,"embedding":[1,2,3]}]}`,
		"null component": `{"data":[{"index":0,"embedding":[1,null,3]},{"index":1,"embedding":[1,2,3]}]}`,
		"null vector":    `{"data":[{"index":0,"embedding":null},{"index":1,"embedding":[1,2,3]}]}`,
		"base64 vector":  `{"data":[{"index":0,"embedding":"AACAPw=="},{"index":1,"embedding":[1,2,3]}]}`,
		"nested":         `{"data":[{"index":0,"embedding":[[1,2],3]},{"index":1,"embedding":[1,2,3]}]}`,
		"trailing data":  `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[1,2,3]}]} {}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer srv.Close()
			o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3})
			_, err := o.Embed(context.Background(), Passage, []string{"a", "b"})
			if e := asError(t, err); e.Kind != Permanent {
				t.Fatalf("kind %s", e.Kind)
			}
		})
	}
	t.Run("gemini null component", func(t *testing.T) {
		values := strings.Repeat("0.5,", 127)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"embeddings":[{"values":[%snull]}]}`, values)
		}))
		defer srv.Close()
		g, _ := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL, Dimensions: 128})
		if _, err := g.Embed(context.Background(), Passage, []string{"a"}); asError(t, err).Kind != Permanent {
			t.Fatal("null component must be rejected")
		}
	})
	t.Run("gemini count", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"embeddings":[{"values":%s}]}`, mustJSON(vec(128, 1)))
		}))
		defer srv.Close()
		g, _ := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL, Dimensions: 128})
		if _, err := g.Embed(context.Background(), Passage, []string{"a", "b"}); asError(t, err).Kind != Permanent {
			t.Fatal("count mismatch must be permanent")
		}
	})
}

func TestErrorClassification(t *testing.T) {
	secretBody := "upstream detail " + fakeKey
	cases := []struct {
		status int
		retry  string
		kind   Kind
		after  time.Duration
	}{
		{429, "7", RateLimited, 7 * time.Second},
		{429, "", RateLimited, 0},
		{429, "-3", RateLimited, 0},
		{429, "99999999", RateLimited, 24 * time.Hour},
		{503, "2", Transient, 2 * time.Second},
		{500, "", Transient, 0},
		{408, "", Transient, 0},
		{501, "", Permanent, 0},
		{400, "5", Permanent, 0},
		{401, "", Permanent, 0},
		{403, "", Permanent, 0},
		{404, "", Permanent, 0},
		{302, "", Permanent, 0},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.status, c.retry), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.retry != "" {
					w.Header().Set("Retry-After", c.retry)
				}
				w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
				w.WriteHeader(c.status)
				fmt.Fprint(w, secretBody)
			}))
			defer srv.Close()
			g, _ := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL})
			_, err := g.Embed(context.Background(), Query, []string{"private text"})
			e := asError(t, err)
			if e.Kind != c.kind || e.Status != c.status || e.RetryAfter != c.after {
				t.Fatalf("got %+v", e)
			}
			if strings.Contains(err.Error(), "upstream") || strings.Contains(err.Error(), fakeKey) || strings.Contains(err.Error(), "private") {
				t.Fatalf("error leaks data: %v", err)
			}
		})
	}
}

func TestRetryAfterDate(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if d := retryAfter(now.Add(90*time.Second).Format(http.TimeFormat), now); d != 90*time.Second {
		t.Fatalf("got %s", d)
	}
	if d := retryAfter("garbage", now); d != 0 {
		t.Fatalf("got %s", d)
	}
}

func TestNoRedirectFollowing(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/embeddings", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", APIKey: fakeKey, Dimensions: 3})
	_, err := o.Embed(context.Background(), Passage, []string{"a"})
	if e := asError(t, err); e.Kind != Permanent || e.Status != http.StatusTemporaryRedirect || leaked.Load() {
		t.Fatalf("redirect followed or misclassified: %+v leaked=%v", e, leaked.Load())
	}
}

func TestCancellationAndTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := o.Embed(ctx, Passage, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}

	o, _ = NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3, Timeout: 30 * time.Millisecond})
	if _, err := o.Embed(context.Background(), Passage, []string{"a"}); asError(t, err).Kind != Transient {
		t.Fatalf("timeout must be transient: %v", err)
	}
}

func TestCancellationDuringBody(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,`)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := o.Embed(ctx, Passage, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestVectorDecoding(t *testing.T) {
	var v vector
	if err := json.Unmarshal([]byte(` [ 1 , -2.5e-3,0 ] `), &v); err != nil || len(v) != 3 || v[1] != float32(-2.5e-3) {
		t.Fatalf("valid vector: %v %v", v, err)
	}
	if err := json.Unmarshal([]byte(`[ ]`), &v); err != nil || len(v) != 0 {
		t.Fatalf("empty vector: %v %v", v, err)
	}
	long := "[" + strings.Repeat("0,", maxDimensions) + "1]"
	for name, in := range map[string]string{
		"null":         `null`,
		"null element": `[1,null]`,
		"bool":         `[true]`,
		"string comma": `["1,2"]`,
		"object":       `[{"a":1}]`,
		"nested":       `[[1]]`,
		"overflow":     `[3.5e38]`,
		"too long":     long,
	} {
		if err := json.Unmarshal([]byte(in), &v); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestBatchCapacity(t *testing.T) {
	for dims, want := range map[int]int{0: 0, -1: 0, 1: MaxBatch, 3072: 100, 5242: 100, 5243: 99,
		maxDimensions: 8, maxDimensions + 1: 0} {
		if got := (Profile{Dimensions: dims}).BatchCapacity(); got != want {
			t.Errorf("dims %d: got %d want %d", dims, got, want)
		}
	}
	if responseLimit(MaxBatch, 3072) > 20<<20 || responseLimit(8, maxDimensions) > 20<<20 {
		t.Error("response limit exceeds the memory budget")
	}
}

// valuesJSON renders n synthetic non-zero vectors with Gemini-like pretty printing.
func valuesJSON(n, dims int, wrap func(i int, values string) string) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteString(",\n")
		}
		var vb strings.Builder
		vb.WriteString("[\n")
		for j := range dims {
			if j > 0 {
				vb.WriteString(",\n")
			}
			fmt.Fprintf(&vb, "          %.9f", float64(i+1)+float64(j)/float64(dims))
		}
		vb.WriteString("\n        ]")
		b.WriteString(wrap(i, vb.String()))
	}
	return b.String()
}

func TestSyntheticFullBatches(t *testing.T) {
	t.Run("gemini 100x3072", func(t *testing.T) {
		body := `{"embeddings":[` + valuesJSON(100, 3072, func(_ int, v string) string { return `{"values":` + v + `}` }) + `]}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		defer srv.Close()
		g, _ := NewGemini(GeminiConfig{APIKey: fakeKey, BaseURL: srv.URL})
		texts := make([]string, 100)
		for i := range texts {
			texts[i] = fmt.Sprint("text ", i)
		}
		vs, err := g.Embed(context.Background(), Passage, texts)
		if err != nil {
			t.Fatal(err)
		}
		if len(vs) != 100 || vs[99][0] != 100 || len(vs[99]) != 3072 {
			t.Fatal("unexpected vectors")
		}
	})
	t.Run("openai 8x65536 and capacity", func(t *testing.T) {
		var calls atomic.Int32
		body := `{"data":[` + valuesJSON(8, maxDimensions, func(i int, v string) string {
			return fmt.Sprintf(`{"index":%d,"embedding":%s}`, i, v)
		}) + `]}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			fmt.Fprint(w, body)
		}))
		defer srv.Close()
		o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: maxDimensions})
		if int64(len(body)) > responseLimit(8, maxDimensions) {
			t.Fatalf("pretty-printed body %d exceeds limit", len(body))
		}
		texts := make([]string, 9)
		for i := range texts {
			texts[i] = "t"
		}
		if _, err := o.Embed(context.Background(), Passage, texts); !errors.Is(err, ErrInvalidInput) || calls.Load() != 0 {
			t.Fatalf("batch over capacity must be rejected locally: %v", err)
		}
		vs, err := o.Embed(context.Background(), Passage, texts[:8])
		if err != nil {
			t.Fatal(err)
		}
		if len(vs) != 8 || vs[7][0] != 8 {
			t.Fatal("unexpected vectors")
		}
	})
}

func TestInputValidationSendsNothing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	o, _ := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "m", Dimensions: 3})
	bad := [][]string{nil, {""}, {"  \n"}, {"ok", "\xff"}, {strings.Repeat("x", MaxTextBytes+1)}, make([]string, MaxBatch+1)}
	for i, texts := range bad {
		if _, err := o.Embed(context.Background(), Passage, texts); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("case %d: %v", i, err)
		}
	}
	if _, err := o.Embed(context.Background(), Purpose(9), []string{"a"}); !errors.Is(err, ErrInvalidInput) {
		t.Error("unknown purpose accepted")
	}
	if calls.Load() != 0 {
		t.Fatal("invalid input reached the provider")
	}
}

func TestConfigValidation(t *testing.T) {
	good := []string{"https://api.example.com/v1", "http://localhost:11434/v1", "http://127.0.0.1:8080",
		"http://ollama:11434/v1", "http://10.0.0.5/v1", "http://[::1]:9000", "http://embed.localhost"}
	for _, u := range good {
		if _, err := NewOpenAI(OpenAIConfig{BaseURL: u, Model: "m", Dimensions: 8}); err != nil {
			t.Errorf("%s rejected: %v", u, err)
		}
	}
	bad := []string{"", "api.example.com/v1", "http://api.example.com/v1", "https://user:pw@api.example.com/v1",
		"https://api.example.com/v1?key=x", "https://api.example.com/v1#f", "ftp://localhost/v1", "http://8.8.8.8/v1",
		"https://:443/v1", "http://:8080", "https://[]/v1", "https://api.example.com:0/v1", "https://api.example.com:65536/v1",
		"https://api.example.com:/v1", "http://localhost:99999", "https://api.example.com/v1%2Fembeddings",
		"https://api.example.com/v%31"}
	for _, u := range bad {
		if _, err := NewOpenAI(OpenAIConfig{BaseURL: u, Model: "m", Dimensions: 8}); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	if o, _ := NewOpenAI(OpenAIConfig{BaseURL: "HTTPS://API.Example.com:443/v1/", Model: "m", Dimensions: 8}); o.Profile().Endpoint != "https://api.example.com/v1" {
		t.Errorf("not canonical: %s", o.Profile().Endpoint)
	}
	for in, want := range map[string]string{
		"https://api.example.com:0443/v1": "https://api.example.com/v1",
		"http://localhost:08080/a%20b/":   "http://localhost:8080/a%20b",
	} {
		if o, err := NewOpenAI(OpenAIConfig{BaseURL: in, Model: "m", Dimensions: 8}); err != nil || o.Profile().Endpoint != want {
			t.Errorf("%s: %v %v", in, o, err)
		}
	}
	for name, cfg := range map[string]OpenAIConfig{
		"no model":    {BaseURL: "https://x.example/v1", Dimensions: 8},
		"no dims":     {BaseURL: "https://x.example/v1", Model: "m"},
		"key newline": {BaseURL: "https://x.example/v1", Model: "m", Dimensions: 8, APIKey: "a\nb"},
		"timeout":     {BaseURL: "https://x.example/v1", Model: "m", Dimensions: 8, Timeout: time.Hour},
	} {
		if _, err := NewOpenAI(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, cfg := range map[string]GeminiConfig{
		"no key":   {},
		"low dims": {APIKey: fakeKey, Dimensions: 64},
		"big dims": {APIKey: fakeKey, Dimensions: 4096},
		"model":    {APIKey: fakeKey, Model: "../x"},
	} {
		if _, err := NewGemini(cfg); err == nil {
			t.Errorf("gemini %s accepted", name)
		}
	}
	g, err := NewGemini(GeminiConfig{APIKey: fakeKey})
	if err != nil || g.Profile().Endpoint != GeminiBaseURL || g.Profile().Dimensions != 3072 {
		t.Fatalf("defaults: %+v %v", g, err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
