package webauth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secretFile, []byte("from-file\n"), 0o600)
	passFile := filepath.Join(t.TempDir(), "password")
	os.WriteFile(passFile, []byte("from-file-long\n"), 0o600)
	full := map[string]string{"CELLAR_PUBLIC_URL": "https://cellar.example/", "CELLAR_OIDC_ISSUER": "https://id.example/realms/x",
		"CELLAR_OIDC_CLIENT_ID": "cellar", "CELLAR_OIDC_CLIENT_SECRET": "s", "CELLAR_OIDC_SUBJECT": "sub-1"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range full {
			m[a] = b
		}
		m[k] = v
		return m
	}
	load := func(m map[string]string) (*Config, error) { return LoadConfig(func(k string) string { return m[k] }) }

	if c, err := load(nil); c != nil || err != nil {
		t.Fatalf("no variables: %v %v", c, err)
	}
	if c, err := load(map[string]string{"CELLAR_PUBLIC_URL": "https://Cellar.example:443/"}); err != nil || c.PublicURL != "https://cellar.example" || c.password() || c.oidc() {
		t.Fatalf("public URL alone: %v %v", c, err)
	}
	pass := map[string]string{"CELLAR_PUBLIC_URL": "http://cellar.localhost:8080", "CELLAR_USERNAME": "leo", "CELLAR_PASSWORD": "short"} // any length is the owner's choice
	if c, err := load(pass); err != nil || !c.password() || c.oidc() {
		t.Fatalf("password: %+v %v", c, err)
	}
	if c, err := load(map[string]string{"CELLAR_PUBLIC_URL": "https://cellar.example", "CELLAR_USERNAME": "leo", "CELLAR_PASSWORD_FILE": passFile}); err != nil || c.Password != "from-file-long" {
		t.Fatalf("password file: %+v %v", c, err)
	}
	named := with("CELLAR_OIDC_SUBJECT", "")
	named["CELLAR_OIDC_USERNAME"] = "leo"
	if c, err := load(named); err != nil || c.OIDCUsername != "leo" || c.password() {
		t.Fatalf("OIDC username: %+v %v", c, err)
	}
	c, err := load(full)
	if err != nil || c.PublicURL != "https://cellar.example" || c.Issuer != "https://id.example/realms/x" {
		t.Fatalf("full: %+v %v", c, err)
	}
	m := with("CELLAR_OIDC_CLIENT_SECRET", "")
	m["CELLAR_OIDC_CLIENT_SECRET_FILE"] = secretFile
	if c, err := load(m); err != nil || c.ClientSecret != "from-file" {
		t.Fatalf("secret file: %+v %v", c, err)
	}
	if c, err := load(with("CELLAR_PUBLIC_URL", "http://127.0.0.1:8080")); err != nil || c.PublicURL != "http://127.0.0.1:8080" {
		t.Fatalf("loopback http: %v", err)
	}
	missing := with("CELLAR_OIDC_CLIENT_SECRET", "")
	missing["CELLAR_OIDC_CLIENT_SECRET_FILE"] = secretFile + "x"
	for name, bad := range map[string]map[string]string{
		"partial":           {"CELLAR_OIDC_SUBJECT": "sub-1"},
		"both secrets":      with("CELLAR_OIDC_CLIENT_SECRET_FILE", secretFile),
		"missing file":      missing,
		"no public URL":     with("CELLAR_PUBLIC_URL", ""),
		"remote http":       with("CELLAR_PUBLIC_URL", "http://cellar.example"),
		"public URL path":   with("CELLAR_PUBLIC_URL", "https://cellar.example/app"),
		"public URL query":  with("CELLAR_PUBLIC_URL", "https://cellar.example/?a=1"),
		"http issuer":       with("CELLAR_OIDC_ISSUER", "http://id.example"),
		"issuer with creds": with("CELLAR_OIDC_ISSUER", "https://u:p@id.example"),
		"no subject":        with("CELLAR_OIDC_SUBJECT", ""),
		"two owners":        with("CELLAR_OIDC_USERNAME", "leo"),
		"password only":     {"CELLAR_PUBLIC_URL": "https://cellar.example", "CELLAR_PASSWORD": "correct horse battery"},
		"username only":     {"CELLAR_PUBLIC_URL": "https://cellar.example", "CELLAR_USERNAME": "leo"},
		"no URL, password":  {"CELLAR_USERNAME": "leo", "CELLAR_PASSWORD": "correct horse battery"},
	} {
		if _, err := load(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
