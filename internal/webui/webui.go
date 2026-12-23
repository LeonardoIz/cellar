// Package webui serves the owner web interface built from web/ by Vite.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// build holds a committed .gitkeep and, after `npm run build` in web/, the bundle in build/dist.
//
//go:embed all:build
var build embed.FS

const missing = `<!doctype html><meta charset="utf-8"><title>Cellar</title>
<p>The web interface is not built. Run <code>npm ci &amp;&amp; npm run build</code> in <code>web/</code>, then rebuild the server.</p>`

const mermaidCSP = "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src data:; " +
	"frame-ancestors 'self'; base-uri 'none'; form-action 'none'; sandbox allow-scripts"

// Handler serves the bundle, or a short notice when this binary was built without it.
func Handler() http.Handler {
	dist, _ := fs.Sub(build, "build/dist")
	return handler(dist)
}

// Font returns a bundled typeface by its file name in web/src/fonts, or nil when this binary has none.
func Font(name string) []byte {
	files, _ := fs.Glob(build, "build/dist/assets/"+name+"-*.woff2") // Vite adds a hash
	if len(files) == 0 {
		return nil
	}
	b, _ := build.ReadFile(files[0])
	return b
}

// IsView reports whether path is an address of the web view itself, which index.html serves:
// the view reads the rest of it.
func IsView(path string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	switch first {
	case "", "p", "global", "artifacts", "map", "settings", "new-project", "connect", "sign-in":
		return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//")
	}
	return false
}

func handler(dist fs.FS) http.Handler {
	if _, err := fs.Stat(dist, "index.html"); err != nil {
		dist = nil
	}
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Referrer-Policy", "no-referrer")
		if r.URL.Path == "/mermaid.html" {
			// The page that draws one Mermaid diagram inside the app: sandboxed to an opaque origin, with scripts from
			// here only, Mermaid's inline styles, and no requests, navigation targets or forms.
			h.Set("Content-Security-Policy", mermaidCSP)
			h.Set("X-Frame-Options", "SAMEORIGIN")
		} else {
			// Audio and video play only from blob: URLs the app builds from verified /content bytes, never from a server URL.
			h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src blob:; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			h.Set("X-Frame-Options", "DENY")
		}
		if dist == nil {
			if !IsView(r.URL.Path) {
				http.NotFound(w, r)
				return
			}
			h.Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(missing))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			h.Set("Cache-Control", "public, max-age=31536000, immutable") // Vite hashes asset names
			// The sandboxed diagram frame has an opaque origin, so its module scripts are cross-origin requests.
			// The bundle is public static code, readable by anyone who can load the page, and no credentials are allowed.
			h.Set("Access-Control-Allow-Origin", "*")
		}
		if IsView(r.URL.Path) {
			http.ServeFileFS(w, r, dist, "index.html")
			return
		}
		files.ServeHTTP(w, r)
	})
}
