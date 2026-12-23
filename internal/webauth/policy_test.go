package webauth

import (
	"net/http"
	"net/url"
	"testing"
)

func TestURLPolicy(t *testing.T) {
	cfg := func(issuer string) *Config {
		return &Config{PublicURL: "https://cellar.example", Issuer: issuer, ClientID: "c", ClientSecret: "s", Subject: "x"}
	}
	prod, dev := New(cfg("https://id.example"), nil, nil), New(cfg("http://127.0.0.1:9000"), nil, nil)
	cases := []struct {
		raw       string
		prod, dev bool
	}{
		{"https://id.example/token", true, true},
		{"https://login.other-host.example/oauth2/v2.0/token?p=b2c_policy", true, true}, // multi-host providers, queries kept
		{"http://id.example/token", false, false},
		{"http://127.0.0.1:9000/token", false, true},
		{"http://localhost/jwks", false, true},
		{"http://[::1]:8/jwks", false, true},
		{"https://u:p@id.example/token", false, false},
		{"https://id.example/token#f", false, false},
		{"https://id.example/token#", false, false},
		{"ftp://id.example/token", false, false},
		{"/token", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		if got := prod.allowEndpoint(c.raw); got != c.prod {
			t.Errorf("https issuer, %q: %v", c.raw, got)
		}
		if got := dev.allowEndpoint(c.raw); got != c.dev {
			t.Errorf("loopback issuer, %q: %v", c.raw, got)
		}
	}
}

func TestRedirectPolicy(t *testing.T) {
	a := New(&Config{PublicURL: "https://cellar.example", Issuer: "https://id.example"}, nil, nil)
	req := func(method, raw string, h ...string) *http.Request {
		u, _ := url.Parse(raw)
		r := &http.Request{Method: method, URL: u, Header: http.Header{}}
		for i := 0; i < len(h); i += 2 {
			r.Header.Set(h[i], h[i+1])
		}
		return r
	}
	next := req("GET", "https://keys.example/jwks")
	cases := []struct {
		name  string
		first *http.Request
		next  *http.Request
		ok    bool
	}{
		{"discovery GET to https", req("GET", "https://id.example/.well-known/openid-configuration"), next, true},
		{"GET downgraded to http", req("GET", "https://id.example/jwks"), req("GET", "http://keys.example/jwks"), false},
		{"GET with credentials in target", req("GET", "https://id.example/jwks"), req("GET", "https://u:p@keys.example/jwks"), false},
		{"token POST", req("POST", "https://id.example/token"), req("POST", "https://id.example/token2"), false},
		{"token POST turned GET", req("POST", "https://id.example/token"), next, false},
		{"GET with Authorization", req("GET", "https://id.example/x", "Authorization", "Basic eDp5"), next, false},
	}
	for _, c := range cases {
		if err := a.checkRedirect(c.next, []*http.Request{c.first}); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	long := make([]*http.Request, 10)
	for i := range long {
		long[i] = next
	}
	if a.checkRedirect(next, long) == nil {
		t.Error("followed an eleventh redirect")
	}
}
