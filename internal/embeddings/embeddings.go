// Package embeddings adapts external text embedding providers behind a small interface.
// Adapters make no network calls on construction, never retry, never follow redirects
// and never log or return input text, keys or upstream error bodies. Retry policy
// belongs to the caller, guided by the classified *Error.
package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Purpose tells the provider which side of an asymmetric retrieval a text is on.
type Purpose int

const (
	// Passage is a stored document chunk.
	Passage Purpose = iota + 1
	// Query is a search query compared against passages.
	Query
)

// Profile identifies a vector space. Vectors from different profiles must never be
// mixed. It holds no secrets and is comparable, so it can key indexes and caches.
type Profile struct {
	Provider string `json:"provider"` // "gemini" or "openai-compatible"
	Endpoint string `json:"endpoint"` // canonical base URL, without credentials
	Model    string `json:"model"`
	// Dimensions is the exact length of every returned vector.
	Dimensions int `json:"dimensions"`
	// RequestDimensions reports whether Dimensions is sent to the provider rather than
	// being the model's native size.
	RequestDimensions bool `json:"request_dimensions"`
	// Preprocessing names the text formatting applied before sending; a change means
	// a new vector space.
	Preprocessing string `json:"preprocessing"`
}

// BatchCapacity is the largest number of texts one Embed call accepts for this
// profile: MaxBatch, lowered so the batch stays within MaxComponents. It is zero
// for an invalid dimension count.
func (p Profile) BatchCapacity() int {
	if p.Dimensions <= 0 || p.Dimensions > maxDimensions {
		return 0
	}
	return min(MaxBatch, MaxComponents/p.Dimensions)
}

// Embedder turns texts into vectors, one per input, in input order.
type Embedder interface {
	Profile() Profile
	Embed(ctx context.Context, purpose Purpose, texts []string) ([][]float32, error)
}

const (
	// MaxBatch is the largest number of texts accepted by one Embed call;
	// Profile.BatchCapacity may be lower for high-dimensional profiles.
	MaxBatch = 100
	// MaxComponents bounds the vector components of one call (texts × dimensions).
	// It fits 100 × 3072 and a single 65536-dimension vector, and with
	// maxComponentBytes keeps a raw response near 16 MiB.
	MaxComponents = 1 << 19
	// MaxTextBytes bounds one input text; callers chunk passages below it.
	MaxTextBytes = 32 << 10
	// DefaultTimeout applies when a config leaves Timeout zero.
	DefaultTimeout = 30 * time.Second
	// MaxTimeout is the longest accepted per-request timeout.
	MaxTimeout = 5 * time.Minute

	maxRetryAfter = 24 * time.Hour
	maxErrorDrain = 64 << 10
	maxDimensions = 1 << 16
	// maxComponentBytes allows for full float precision plus pretty-printing.
	maxComponentBytes = 32
	responseOverhead  = 64 << 10
)

// Kind classifies a provider failure for a future background worker.
type Kind string

const (
	// RateLimited means the provider asked to slow down; see Error.RetryAfter.
	RateLimited Kind = "rate_limited"
	// Transient failures may succeed if retried later.
	Transient Kind = "transient"
	// Permanent failures need a configuration or input change.
	Permanent Kind = "permanent"
)

// Error is a classified provider failure. Its message never includes input text,
// credentials or the upstream response body.
type Error struct {
	Kind   Kind
	Status int // HTTP status, zero when no response was received
	// RetryAfter is the delay the provider requested, zero when absent.
	RetryAfter time.Duration
	msg        string
	err        error
}

func (e *Error) Error() string { return e.msg }
func (e *Error) Unwrap() error { return e.err }

// ErrInvalidInput rejects a call before any request is sent.
var ErrInvalidInput = errors.New("embeddings: invalid input")

func checkInput(p Profile, purpose Purpose, texts []string) error {
	if purpose != Passage && purpose != Query {
		return fmt.Errorf("%w: unknown purpose", ErrInvalidInput)
	}
	if n := p.BatchCapacity(); len(texts) == 0 || len(texts) > n {
		return fmt.Errorf("%w: batch must hold 1 to %d texts", ErrInvalidInput, n)
	}
	for i, t := range texts {
		if strings.TrimSpace(t) == "" || len(t) > MaxTextBytes || !utf8.ValidString(t) {
			return fmt.Errorf("%w: text %d must be non-blank UTF-8 of at most %d bytes", ErrInvalidInput, i, MaxTextBytes)
		}
	}
	return nil
}

// canonicalBase validates a configured base URL and returns it without a trailing
// slash. HTTPS is accepted anywhere; plain HTTP only for explicit local hosts.
func canonicalBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", errors.New("embeddings: base URL must be absolute")
	}
	if u.User != nil {
		return "", errors.New("embeddings: base URL must not contain credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("embeddings: base URL must not have a query or fragment")
	}
	// Re-encoding drops RawPath, so an escape such as %2F would silently become a
	// different path; accept only paths whose default encoding is what was written.
	if u.RawPath != "" {
		return "", errors.New("embeddings: base URL path has ambiguous escapes")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", errors.New("embeddings: base URL must have a host name")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLocal(host) {
			return "", errors.New("embeddings: plain http is allowed only for local hosts")
		}
	default:
		return "", errors.New("embeddings: base URL must use http or https")
	}
	port := u.Port()
	if port != "" || strings.HasSuffix(u.Host, ":") {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("embeddings: base URL has an invalid port")
		}
		port = strconv.Itoa(n)
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	u.Host = host
	if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	}
	if port != "" {
		u.Host += ":" + port
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// isLocal accepts loopback, .localhost, private or link-local IP literals and
// single-label names such as container service names.
func isLocal(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return host != "" && !strings.Contains(host, ".")
}

func checkTimeout(d time.Duration) (time.Duration, error) {
	if d == 0 {
		return DefaultTimeout, nil
	}
	if d < 0 || d > MaxTimeout {
		return 0, fmt.Errorf("embeddings: timeout must be between 0 and %s", MaxTimeout)
	}
	return d, nil
}

func checkSecret(s string) error {
	for _, r := range s {
		if r < 0x21 || r == 0x7f {
			return errors.New("embeddings: API key contains whitespace or control characters")
		}
	}
	return nil
}

func newClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// Never follow redirects: they could forward the key to another origin.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// post sends a JSON body and decodes a bounded JSON response into out.
func post(ctx context.Context, c *http.Client, provider, endpoint string, header http.Header, body any, out any, limit int64) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return &Error{Kind: Permanent, msg: "embeddings: " + provider + ": cannot build request"}
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// The url.Error may embed the request URL; it carries no key, but keep the
		// message generic anyway and expose the cause only through Unwrap.
		return &Error{Kind: Transient, msg: "embeddings: " + provider + ": request failed", err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorDrain))
		return statusError(provider, resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &Error{Kind: Transient, Status: resp.StatusCode, msg: "embeddings: " + provider + ": reading response failed", err: err}
	}
	if int64(len(data)) > limit {
		return invalid(provider, "response too large")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return invalid(provider, "malformed response")
	}
	return nil
}

func statusError(provider string, resp *http.Response) *Error {
	e := &Error{Kind: Permanent, Status: resp.StatusCode,
		msg: fmt.Sprintf("embeddings: %s: HTTP %d", provider, resp.StatusCode)}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Kind = RateLimited
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooEarly, resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented &&
		resp.StatusCode != http.StatusHTTPVersionNotSupported:
		e.Kind = Transient
	}
	if e.Kind != Permanent {
		e.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return e
}

// retryAfter parses delay-seconds or an HTTP date, clamped to [0, maxRetryAfter].
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var d time.Duration
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0
		}
		if n > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		d = time.Duration(n) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), maxRetryAfter)
}

func invalid(provider, what string) *Error {
	return &Error{Kind: Permanent, Status: http.StatusOK, msg: "embeddings: " + provider + ": " + what}
}

// responseLimit bounds the raw response for n vectors of dims components. With
// MaxComponents it stays near 16 MiB, and decoding can at most double it because
// each parsed float32 needs at least two raw bytes.
func responseLimit(n, dims int) int64 {
	return int64(n)*int64(dims)*maxComponentBytes + responseOverhead
}

// A byte limit alone still allows millions of empty rows. Stop decoding as
// soon as the provider exceeds the maximum number of results in one batch.
type responseRows[T any] []T

func (rows *responseRows[T]) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if tok, err := d.Token(); err != nil || tok != json.Delim('[') {
		return errors.New("expected an array of embeddings")
	}
	*rows = nil
	for d.More() {
		if len(*rows) == MaxBatch {
			return errors.New("too many embedding results")
		}
		var row T
		if err := d.Decode(&row); err != nil {
			return err
		}
		*rows = append(*rows, row)
	}
	_, err := d.Token()
	return err
}

// vector decodes a JSON array of numbers into float32. Unlike []float64 it rejects
// null and every other non-number element instead of storing zero, rejects values
// outside float32 range, and caps the length before allocating.
type vector []float32

func (v *vector) UnmarshalJSON(b []byte) error {
	// b is one JSON value already validated by encoding/json, so commas separate
	// elements unless an element is a string or container, which is rejected anyway.
	if len(b) < 2 || b[0] != '[' {
		return errors.New("vector is not an array")
	}
	rest := bytes.TrimSpace(b[1 : len(b)-1])
	if len(rest) == 0 {
		*v = vector{}
		return nil
	}
	n := bytes.Count(rest, []byte{','}) + 1
	if n > maxDimensions {
		return errors.New("vector is too long")
	}
	out := make(vector, 0, n)
	for rest != nil {
		tok := rest
		if i := bytes.IndexByte(rest, ','); i >= 0 {
			tok, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		tok = bytes.TrimSpace(tok)
		if len(tok) == 0 || (tok[0] != '-' && (tok[0] < '0' || tok[0] > '9')) {
			return errors.New("vector element is not a number")
		}
		f, err := strconv.ParseFloat(string(tok), 32)
		if err != nil {
			return errors.New("vector element is outside float32 range")
		}
		out = append(out, float32(f))
	}
	*v = out
	return nil
}

// checkVector checks length, finiteness and non-zero norm.
func checkVector(provider string, v vector, dims int) error {
	if len(v) != dims {
		return invalid(provider, fmt.Sprintf("vector has %d dimensions, want %d", len(v), dims))
	}
	nonzero := false
	for _, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return invalid(provider, "vector has a non-finite value")
		}
		nonzero = nonzero || f != 0
	}
	if !nonzero {
		return invalid(provider, "vector is all zeros")
	}
	return nil
}
