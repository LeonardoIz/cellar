// Command cellar runs the Cellar server and its local administration commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LeonardoIz/cellar/internal/backup"
	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/bundle"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
	"github.com/LeonardoIz/cellar/internal/httpapi"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

const usage = `Usage:
  cellar serve [-addr ADDR] [-data DIR]          run the HTTP server
  cellar bootstrap [-data DIR] [-rotate]         create the owner and print its token once
  cellar export -project ID|SLUG -out DIR [-data DIR] [-include-notes]
                                                 write one project as a Markdown bundle to a new directory
  cellar verify-bundle -in DIR                   check an exported bundle completely without opening a database
  cellar import -in DIR -project SLUG [-data DIR] [-include-notes]
                                                 import a verified bundle into a new or earlier imported project
  cellar import-markdown -in FILE -project ID|SLUG -type note|document [-title TITLE] [-data DIR]
                                                 add one Markdown file to an existing project as a new
                                                 private note or a document visible to its clients
  cellar backup -out DIR [-data DIR]             copy the database and referenced artifact files to a new directory
  cellar restore -in DIR [-data DIR]             verify a backup and copy it into an empty data directory, offline

Environment: CELLAR_ADDR (default 127.0.0.1:8080), CELLAR_DATA_DIR (default ./data).
CELLAR_PUBLIC_URL is the web view's origin, needed by every sign-in below; it also lets MCP
clients connect through OAuth.
Optional password sign-in: CELLAR_USERNAME, CELLAR_PASSWORD or CELLAR_PASSWORD_FILE.
Optional OIDC sign-in: CELLAR_OIDC_ISSUER, CELLAR_OIDC_CLIENT_ID, CELLAR_OIDC_CLIENT_SECRET or
CELLAR_OIDC_CLIENT_SECRET_FILE, and CELLAR_OIDC_USERNAME or CELLAR_OIDC_SUBJECT.
CELLAR_ARTIFACT_MAX_BYTES limits each artifact revision (default 67108864, 64 MiB).
Optional artifact listener: CELLAR_ARTIFACT_PUBLIC_URL enables it and then requires
CELLAR_PUBLIC_URL on a different hostname; CELLAR_ARTIFACT_ADDR (default 127.0.0.1:8081).
Optional semantic search is set up by the owner in the web view, under Settings, Search.
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "cellar:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("missing command")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := fs.String("data", env("CELLAR_DATA_DIR", "data"), "data directory")
	switch args[0] {
	case "serve":
		addr := fs.String("addr", env("CELLAR_ADDR", "127.0.0.1:8080"), "listen address")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		signInCfg, err := webauth.LoadConfig(os.Getenv)
		if err != nil {
			return err
		}
		maxBytes, err := artifactLimit(os.Getenv)
		if err != nil {
			return err
		}
		artOrigin, err := artifactOrigin(os.Getenv)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serve(ctx, *addr, *data, maxBytes, signInCfg, env("CELLAR_ARTIFACT_ADDR", "127.0.0.1:8081"), artOrigin,
			slog.New(slog.NewTextHandler(stderr, nil)), nil)
	case "bootstrap":
		rotate := fs.Bool("rotate", false, "replace the existing owner token")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return bootstrap(context.Background(), *data, *rotate, stdout, stderr)
	case "export":
		project := fs.String("project", "", "project ID or slug (required)")
		out := fs.String("out", "", "new output directory outside the data directory (required)")
		notes := fs.Bool("include-notes", false, "also export the owner's private notes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *project == "" || *out == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("export needs -project and -out and takes no other arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return export(ctx, *data, *out, bundle.Options{Project: *project, IncludeNotes: *notes}, stdout)
	case "verify-bundle":
		in := fs.String("in", "", "bundle directory (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *in == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("verify-bundle needs -in and takes no other arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return verifyBundle(ctx, *in, stdout)
	case "import":
		in := fs.String("in", "", "bundle directory (required)")
		project := fs.String("project", "", "destination slug: a new project or one imported earlier from the same source (required)")
		notes := fs.Bool("include-notes", false, "allow importing the bundle's private notes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *in == "" || *project == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("import needs -in and -project and takes no other arguments")
		}
		maxBytes, err := artifactLimit(os.Getenv)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return importBundle(ctx, *data, *in, bundle.ImportOptions{Project: *project, IncludeNotes: *notes, MaxBlobBytes: maxBytes}, stdout)
	case "import-markdown":
		in := fs.String("in", "", "Markdown file (required)")
		project := fs.String("project", "", "existing project ID or slug (required)")
		typ := fs.String("type", "", "note, private to the owner, or document, visible to every client (required)")
		title := fs.String("title", "", "object title (default: the file name without its extension)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *in == "" || *project == "" || *typ == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("import-markdown needs -in, -project and -type and takes no other arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return importMarkdown(ctx, *data, *in, *project, *typ, *title, stdout)
	case "backup":
		out := fs.String("out", "", "new output directory outside the data directory (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *out == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("backup needs -out and takes no other arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return backupData(ctx, *data, *out, stdout)
	case "restore":
		in := fs.String("in", "", "backup directory, which is only read (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *in == "" || fs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return errors.New("restore needs -in and takes no other arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		m, err := backup.Restore(ctx, *in, *data)
		if err != nil {
			return err
		}
		var size int64
		for _, b := range m.Blobs {
			size += b.Size
		}
		fmt.Fprintf(stdout, "Restored %s to %s: schema version %d, database %d bytes, %d blobs (%d bytes)\n",
			*in, *data, m.SchemaVersion, m.Database.Size, len(m.Blobs), size)
		return nil
	default:
		fmt.Fprint(stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// defaultArtifactMaxBytes is a conservative per-revision limit for artifact uploads.
const defaultArtifactMaxBytes = 64 << 20

// artifactLimit reads CELLAR_ARTIFACT_MAX_BYTES, which must be a positive byte count when set.
func artifactLimit(getenv func(string) string) (int64, error) {
	v := getenv("CELLAR_ARTIFACT_MAX_BYTES")
	if v == "" {
		return defaultArtifactMaxBytes, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("CELLAR_ARTIFACT_MAX_BYTES must be a positive number of bytes, got %q", v)
	}
	return n, nil
}

// artifactOrigin reads CELLAR_ARTIFACT_PUBLIC_URL and returns it normalized, or "" when
// it is unset and the artifact listener stays disabled. Browsers share cookies across
// ports, so the application's CELLAR_PUBLIC_URL is then required on another hostname.
func artifactOrigin(getenv func(string) string) (string, error) {
	raw := getenv("CELLAR_ARTIFACT_PUBLIC_URL")
	if raw == "" {
		return "", nil
	}
	origin, artHost, err := publicOrigin("CELLAR_ARTIFACT_PUBLIC_URL", raw)
	if err != nil {
		return "", err
	}
	appRaw := getenv("CELLAR_PUBLIC_URL")
	if appRaw == "" {
		return "", errors.New("CELLAR_PUBLIC_URL is required when CELLAR_ARTIFACT_PUBLIC_URL is set")
	}
	_, appHost, err := publicOrigin("CELLAR_PUBLIC_URL", appRaw)
	if err != nil {
		return "", err
	}
	if appHost == artHost {
		return "", errors.New("CELLAR_ARTIFACT_PUBLIC_URL and CELLAR_PUBLIC_URL must use different hostnames; a different port does not isolate cookies")
	}
	return origin, nil
}

// publicOrigin validates an https origin, or plain http on a loopback or .localhost host,
// and returns it with its canonical hostname: lowercase, without a trailing dot, IP
// addresses in standard form and the scheme's default port removed.
func publicOrigin(name, raw string) (origin, host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", "", fmt.Errorf("%s must be scheme://host[:port] without path, query or credentials, got %q", name, raw)
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	} else if host == "" || strings.ContainsAny(host, ":%") || endsInNumber(host) {
		return "", "", fmt.Errorf("%s has an invalid or non-canonical host %q", name, u.Hostname())
	}
	for _, c := range host {
		if c > 0x7f {
			return "", "", fmt.Errorf("%s must use the ASCII (punycode) form of its hostname", name)
		}
	}
	port := u.Port()
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", "", fmt.Errorf("%s has an invalid port %q", name, port)
		}
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLocalHost(host)) {
		return "", "", fmt.Errorf("%s must use https (plain http only on a loopback or .localhost host)", name)
	}
	hostport := host
	if port != "" {
		hostport = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	return u.Scheme + "://" + hostport, host, nil
}

// endsInNumber reports whether browsers would parse host as an IPv4 address (WHATWG URL),
// such as 127.1 or 0x7f.0.0.1, which net.ParseIP rejected as non-canonical.
func endsInNumber(host string) bool {
	last := host[strings.LastIndexByte(host, '.')+1:]
	if hex, ok := strings.CutPrefix(last, "0x"); ok {
		last = strings.TrimLeft(hex, "0123456789abcdef")
		return last == ""
	}
	return last != "" && strings.Trim(last, "0123456789") == ""
}

func isLocalHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func bootstrap(ctx context.Context, dir string, rotate bool, stdout, stderr io.Writer) error {
	db, err := store.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	token, err := core.New(db).BootstrapOwner(ctx, rotate)
	if err != nil {
		return err
	}
	fmt.Fprintln(stderr, "Owner token (shown once, store it securely):")
	fmt.Fprintln(stdout, token)
	return nil
}

// export writes one project from an existing data directory, which it never creates or migrates.
func export(ctx context.Context, dir, out string, opt bundle.Options, stdout io.Writer) error {
	db, err := store.OpenExisting(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	bs, err := blobs.Open(dir)
	if err != nil {
		return err
	}
	sum, err := bundle.Export(ctx, db, bs, dir, out, opt)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Exported project %s (%s) to %s: %d objects, %d revisions, %d artifacts, %d artifact revisions, %d blobs (%d bytes)\n",
		sum.Project.Slug, sum.Project.ID, out, sum.Objects, sum.Revisions, sum.Artifacts, sum.ArtifactRevisions, sum.Blobs, sum.BlobBytes)
	externalNotice(stdout, sum.External)
	return nil
}

// externalNotice says that a bundle cites entries it does not have.
func externalNotice(w io.Writer, n int) {
	if n > 0 {
		fmt.Fprintf(w, "Notice: it cites %d %s of other projects, which are not in the bundle. Where it is imported, those citations keep the title and the project's name but cannot be opened.\n",
			n, map[bool]string{true: "entry", false: "entries"}[n == 1])
	}
}

// backupData copies an existing data directory, which it never creates or migrates, while the server may run.
func backupData(ctx context.Context, dir, out string, stdout io.Writer) error {
	db, err := store.OpenExisting(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	bs, err := blobs.Open(dir)
	if err != nil {
		return err
	}
	m, err := backup.Create(ctx, db, bs, dir, out)
	if err != nil {
		return err
	}
	var size int64
	for _, b := range m.Blobs {
		size += b.Size
	}
	fmt.Fprintf(stdout, "Backed up %s to %s: schema version %d, database %d bytes, %d blobs (%d bytes)\n",
		dir, out, m.SchemaVersion, m.Database.Size, len(m.Blobs), size)
	return nil
}

// verifyBundle loads and checks a bundle read-only; it never touches a data directory.
func verifyBundle(ctx context.Context, dir string, stdout io.Writer) error {
	b, err := bundle.Load(ctx, dir)
	if err != nil {
		return err
	}
	defer b.Close()
	s := b.Summary
	fmt.Fprintf(stdout, "Verified bundle of project %s (%s) in %s: notes %s, %d objects, %d revisions, %d artifacts, %d artifact revisions, %d blobs (%d bytes)\n",
		s.Project.Slug, s.Project.ID, dir, map[bool]string{true: "included", false: "excluded"}[b.Manifest.IncludeNotes],
		s.Objects, s.Revisions, s.Artifacts, s.ArtifactRevisions, s.Blobs, s.BlobBytes)
	externalNotice(stdout, s.External)
	return nil
}

// importBundle verifies a bundle and checks it against opt before it opens the existing
// database. A preflight failure leaves the destination untouched.
func importBundle(ctx context.Context, dir, in string, opt bundle.ImportOptions, stdout io.Writer) error {
	b, err := bundle.Load(ctx, in)
	if err != nil {
		return err
	}
	defer b.Close()
	if err := bundle.CheckImport(b, opt); err != nil {
		return err
	}
	db, err := store.OpenWritable(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	bs, err := blobs.Open(dir)
	if err != nil {
		return err
	}
	sum, err := bundle.Import(ctx, db, bs, b, opt)
	if err != nil {
		return err
	}
	verb := "Updated"
	if sum.CreatedProject {
		verb = "Created"
	} else if sum.Revisions == 0 && sum.ArtifactRevisions == 0 && sum.RestoredArtifacts == 0 && sum.Blobs == 0 && sum.Principals == 0 {
		verb = "Unchanged"
	}
	fmt.Fprintf(stdout, "%s project %s (%s) from %s: %d new objects, %d new revisions, %d new artifacts, %d new artifact revisions, %d new blobs (%d bytes), %d provenance clients, %d artifacts restored from the trash\n",
		verb, sum.Project.Slug, sum.Project.ID, in, sum.Objects, sum.Revisions, sum.Artifacts, sum.ArtifactRevisions, sum.Blobs, sum.BlobBytes, sum.Principals, sum.RestoredArtifacts)
	externalNotice(stdout, b.Summary.External)
	return nil
}

// serve runs until ctx is cancelled or a listener fails, then drains requests on every
// listener and closes the database. ready, if not nil, receives the bound application
// address and then, when enabled, the artifact address, once every listener is open.
// maxBytes limits each artifact revision. signInCfg, if not nil, holds the public URL and the
// optional owner sign-in methods. artOrigin, if not "", enables the artifact listener on artAddr.
func serve(ctx context.Context, addr, dir string, maxBytes int64, signInCfg *webauth.Config, artAddr, artOrigin string,
	log *slog.Logger, ready chan<- string) error {
	db, err := store.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	if db.UpgradedFrom > 0 {
		log.Info("database upgraded", "from", db.UpgradedFrom, "to", store.SchemaVersion(), "copy", filepath.Join(dir, store.UpgradeCopy))
	}
	bs, err := blobs.Open(dir)
	if err != nil {
		return err
	}
	svc := core.New(db)
	defer svc.Close()
	// The manager closes before the database: deferred calls run in reverse order.
	sem, err := semantic.NewManager(svc, nil)
	if err != nil {
		return err
	}
	defer sem.Close()
	arts, err := core.NewArtifacts(svc, bs, maxBytes)
	if err != nil {
		return err
	}

	auth := webauth.New(signInCfg, svc, log)
	defer auth.Close()
	var grants *delivery.Delivery
	if artOrigin != "" {
		cfg := delivery.Config{Origin: artOrigin}
		if auth.Enabled() {
			cfg.SignInURL = auth.PublicURL() + httpapi.ArtifactSignInPath
			cfg.HomeURL = auth.PublicURL() + "/artifacts"
		}
		if grants, err = delivery.New(arts, cfg); err != nil {
			return err
		}
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	lns := []net.Listener{ln}
	if grants != nil {
		aln, err := net.Listen("tcp", artAddr)
		if err != nil {
			ln.Close()
			return fmt.Errorf("artifact listener: %w", err)
		}
		lns = append(lns, aln)
	}
	// Every listener is bound: collect blobs now and then periodically, stopping before the database closes.
	gcCtx, gcStop := context.WithCancel(ctx)
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		collectBlobs(gcCtx, janitor{arts, svc, log, dir}, log, blobInterval, time.Now)
	}()
	defer func() { gcStop(); <-gcDone }()
	// Restore stored opt-ins only once serving is certain; a failure leaves local search unaffected.
	if err := sem.Start(ctx); err != nil {
		log.Warn("semantic search not restored", "err", err)
	}

	errLog := slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	hub := live.New(svc, log)
	if auth.Enabled() { // configuration names the owner, so no bootstrap is needed
		if err := svc.EnsureOwner(ctx); err != nil {
			return err
		}
	}
	hub.Session = auth.LiveSession
	srv := &http.Server{
		Handler:           httpapi.Handler(svc, arts, grants, db, hub, auth, sem, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          errLog,
	}
	srv.RegisterOnShutdown(hub.Close)
	servers := []*http.Server{srv}
	attrs := []any{"addr", ln.Addr().String(), "data", dir, "password", auth.PasswordEnabled(), "oidc", auth.OIDCEnabled(),
		"mcp_oauth", auth.PublicURL() != "", "artifact_max_bytes", maxBytes}
	if grants != nil {
		// Only artifacts are served here. Downloads of large revisions get a longer write bound.
		servers = append(servers, &http.Server{
			Handler:           grants.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      10 * time.Minute,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          errLog,
		})
		attrs = append(attrs, "artifact_addr", lns[1].Addr().String(), "artifact_origin", artOrigin)
	}
	log.Info("cellar listening", attrs...)
	if ready != nil {
		for _, l := range lns {
			ready <- l.Addr().String()
		}
	}
	errc := make(chan error, len(servers))
	for i, s := range servers {
		go func() { errc <- s.Serve(lns[i]) }()
	}

	select {
	case err = <-errc:
		log.Error("listener failed, shutting down", "err", err)
	case <-ctx.Done():
		log.Info("shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	errs := make([]error, len(servers)+1)
	errs[0] = err
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i+1] = s.Shutdown(shutdownCtx) }()
	}
	sem.Close() // cancel provider work while HTTP requests drain
	wg.Wait()
	return errors.Join(errs...)
}

// blobInterval is how often serve looks for unreferenced artifact bytes after startup.
const blobInterval = time.Hour

// janitor deletes for good what has been in the trash long enough before each blob collection,
// and the copy of the database from before an upgrade once it is as old.
type janitor struct {
	*core.Artifacts
	svc *core.Service
	log *slog.Logger
	dir string
}

func (j janitor) CollectBlobs(ctx context.Context, now time.Time) (blobs.Stats, error) {
	n, err := j.svc.PurgeExpired(ctx, now)
	if err != nil && ctx.Err() == nil {
		j.log.Warn("trash not emptied", "err", err)
	}
	if n > 0 {
		j.log.Info("trash expired", "deleted", n)
	}
	if err := store.RemoveUpgradeCopy(j.dir, now.AddDate(0, 0, -core.TrashDays)); err != nil {
		j.log.Warn("copy from before the upgrade not deleted", "err", err)
	}
	return j.Artifacts.CollectBlobs(ctx, now)
}

// collectBlobs runs c.CollectBlobs now and then every interval until ctx is done,
// logging only aggregate counts. A busy store is skipped until the next run.
func collectBlobs(ctx context.Context, c interface {
	CollectBlobs(context.Context, time.Time) (blobs.Stats, error)
}, log *slog.Logger, interval time.Duration, now func() time.Time) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		st, err := c.CollectBlobs(ctx, now())
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, blobs.ErrBusy):
			log.Debug("blob collection skipped: store in use")
		case err != nil:
			log.Warn("blob collection stopped", "err", err, "removed_blobs", st.Blobs, "removed_staging", st.Staging, "freed_bytes", st.Bytes)
		case st != (blobs.Stats{}):
			log.Info("blob collection", "removed_blobs", st.Blobs, "removed_staging", st.Staging, "freed_bytes", st.Bytes)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
