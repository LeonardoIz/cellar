package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/store"
)

type artifactFixture struct {
	*fixture
	dir  string
	art  *Artifacts
	p, q Project
}

const testMaxBytes = 1 << 20

func setupArtifacts(t *testing.T) *artifactFixture {
	t.Helper()
	f := &artifactFixture{fixture: &fixture{ctx: context.Background()}}
	f.dir = t.TempDir()
	f.reopen(t)
	f.p, f.q = f.project(t, "alpha"), f.project(t, "beta")
	return f
}

// reopen opens the database and blob store under f.dir, keeping the principals' IDs.
func (f *artifactFixture) reopen(t *testing.T) {
	t.Helper()
	first := f.art == nil
	db, err := store.Open(f.ctx, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b, err := blobs.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = New(db)
	if first {
		token := must(f.svc.BootstrapOwner(f.ctx, false))
		f.owner = must(f.svc.Authenticate(f.ctx, token))
		f.a, _ = f.client(t, "Client A")
		f.b, _ = f.client(t, "Client B")
	}
	f.art = must(NewArtifacts(f.svc, b, testMaxBytes))
}

func (f *artifactFixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.svc.db.Read.QueryRowContext(f.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *artifactFixture) blobCount(t *testing.T) int {
	t.Helper()
	return len(must(os.ReadDir(filepath.Join(f.dir, "blobs", "sha256"))))
}

func readAll(t *testing.T, f *artifactFixture, actor Principal, project, id string, rev int) (Artifact, string) {
	t.Helper()
	x, rc, err := f.art.Open(f.ctx, actor, project, id, rev)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, ok := rc.(*os.File); ok {
		t.Fatal("Open exposes the *os.File and its path")
	}
	return x, string(must(io.ReadAll(rc)))
}

// failReader fails the test if the service reads it.
type failReader struct{ t *testing.T }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("stream consumed")
	return 0, io.EOF
}

// hookReader runs hook before its first read, then serves data.
type hookReader struct {
	hook func()
	r    io.Reader
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.r.Read(p)
}

func TestNewArtifactsRequiresPositiveLimit(t *testing.T) {
	f := setupArtifacts(t)
	for _, n := range []int64{0, -1} {
		if _, err := NewArtifacts(f.svc, f.art.blobs, n); err == nil {
			t.Errorf("limit %d accepted", n)
		}
	}
	if _, err := NewArtifacts(f.svc, nil, 1); err == nil {
		t.Error("nil blob store accepted")
	}
}

func TestArtifactRevisionsKeepExactBytesAndAttribution(t *testing.T) {
	f := setupArtifacts(t)
	v1 := "id,reading\n1,4.0\n"
	x, err := f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "gauge.csv", MediaType: "Text/CSV; Charset=UTF-8"}, strings.NewReader(v1))
	if err != nil {
		t.Fatal(err)
	}
	if len(x.ID) != 36 || x.ID[14] != '7' || x.ProjectID != f.p.ID || x.Revision != 1 || x.CurrentRevision != 1 {
		t.Fatalf("created %+v", x)
	}
	if x.Author.ID != f.a.ID || x.Author.Kind != KindClient || x.Size != int64(len(v1)) ||
		x.DeclaredMediaType != "text/csv; charset=UTF-8" || x.Filename != "gauge.csv" || x.CreatedAt.IsZero() {
		t.Fatalf("metadata %+v", x)
	}

	v2 := "id,reading\n1,9.0\n"
	y, err := f.art.Update(f.ctx, f.b, f.p.ID, x.ID, "", 1, ArtifactInput{Filename: "gauge-v2.csv"}, strings.NewReader(v2))
	if err != nil {
		t.Fatal(err)
	}
	if y.ID != x.ID || y.Revision != 2 || y.Author.ID != f.b.ID || y.DeclaredMediaType != defaultMediaType || y.Digest == x.Digest {
		t.Fatalf("updated %+v", y)
	}

	old, body := readAll(t, f, f.a, "alpha", x.ID, 1)
	if body != v1 || old.Revision != 1 || old.CurrentRevision != 2 || old.Author.ID != f.a.ID || old.Filename != "gauge.csv" {
		t.Fatalf("revision 1: %+v %q", old, body)
	}
	cur, body := readAll(t, f, f.a, "alpha", x.ID, 0)
	if body != v2 || cur.Revision != 2 || cur.Author.ID != f.b.ID {
		t.Fatalf("current: %+v %q", cur, body)
	}
	_, err = f.art.Get(f.ctx, f.a, "alpha", x.ID, 3)
	wantErr(t, err, ErrNotFound)
	_, err = f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 0, ArtifactInput{Filename: "x"}, failReader{t})
	wantErr(t, err, ErrInvalid)

	// Restart: metadata and bytes survive a fresh database and blob store.
	f.reopen(t)
	cur, body = readAll(t, f, f.a, "alpha", x.ID, 0)
	if body != v2 || cur.Revision != 2 || cur.Author.Name != "Client B" {
		t.Fatalf("after restart: %+v %q", cur, body)
	}
	if _, body = readAll(t, f, f.owner, "alpha", x.ID, 1); body != v1 {
		t.Fatalf("revision 1 after restart: %q", body)
	}
}

func TestIdenticalBytesAcrossProjectsStaySeparate(t *testing.T) {
	f := setupArtifacts(t)
	data := "shared secret table\n"
	inP := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "t.txt"}, strings.NewReader(data)))
	inQ := must(f.art.Create(f.ctx, f.b, "beta", "", ArtifactInput{Filename: "t.txt"}, strings.NewReader(data)))
	if inP.Digest != inQ.Digest || inP.ID == inQ.ID || f.blobCount(t) != 1 {
		t.Fatalf("dedup: %+v %+v, %d blobs", inP, inQ, f.blobCount(t))
	}
	// Beta's artifact is not reachable through alpha by ID.
	_, err := f.art.Get(f.ctx, f.a, "alpha", inQ.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, _, err = f.art.Open(f.ctx, f.a, "alpha", inQ.ID, 0)
	wantErr(t, err, ErrNotFound)
	_, err = f.art.Update(f.ctx, f.a, "alpha", inQ.ID, "", 1, ArtifactInput{Filename: "t.txt"}, failReader{t})
	wantErr(t, err, ErrNotFound)
	// The digest is not an artifact ID.
	_, err = f.art.Get(f.ctx, f.a, "alpha", inP.Digest, 0)
	wantErr(t, err, ErrNotFound)
	if _, body := readAll(t, f, f.b, "beta", inQ.ID, 0); body != data {
		t.Fatalf("beta content %q", body)
	}
}

func TestArtifactMetadataValidation(t *testing.T) {
	f := setupArtifacts(t)
	for _, in := range []ArtifactInput{
		{Filename: ""}, {Filename: "."}, {Filename: ".."}, {Filename: "a/b"}, {Filename: `a\b`},
		{Filename: " lead"}, {Filename: "trail "}, {Filename: "nul\x00"}, {Filename: "tab\t"}, {Filename: "del\x7f"},
		{Filename: "c1\u0085"}, {Filename: "\u202egnp.exe"}, {Filename: "bad\xffutf8"}, {Filename: strings.Repeat("a", 256)},
		{Filename: "ok", MediaType: "text"}, {Filename: "ok", MediaType: "text/plain; ="},
		{Filename: "ok", MediaType: "text/" + strings.Repeat("a", 260)},
	} {
		_, err := f.art.Create(f.ctx, f.a, "alpha", "", in, failReader{t})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted: %v", in, err)
		}
	}
	_, err := f.art.Create(f.ctx, f.a, "alpha", "bad key", ArtifactInput{Filename: "ok"}, failReader{t})
	wantErr(t, err, ErrInvalid)
	_, err = f.art.Update(f.ctx, f.a, "alpha", "", "", 1, ArtifactInput{Filename: "ok"}, failReader{t})
	wantErr(t, err, ErrInvalid)
	if n := f.count(t, "artifacts"); n != 0 || f.blobCount(t) != 0 {
		t.Fatalf("%d artifacts, %d blobs after invalid input", n, f.blobCount(t))
	}
	x := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "résumé (final).pdf", MediaType: "application/pdf"}, strings.NewReader("%PDF")))
	if x.Filename != "résumé (final).pdf" {
		t.Fatalf("filename %q", x.Filename)
	}
}

func TestArtifactSizeErrorsAndCancellation(t *testing.T) {
	f := setupArtifacts(t)
	_, err := f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "big"}, bytes.NewReader(make([]byte, testMaxBytes+1)))
	wantErr(t, err, ErrTooLarge)
	exact := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "exact"}, bytes.NewReader(make([]byte, testMaxBytes))))
	if exact.Size != testMaxBytes {
		t.Fatalf("size %d", exact.Size)
	}
	empty := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "empty"}, strings.NewReader("")))
	if empty.Size != 0 {
		t.Fatalf("empty size %d", empty.Size)
	}

	boom := errors.New("network dropped")
	_, err = f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, io.MultiReader(strings.NewReader("part"), errReader{boom}))
	wantErr(t, err, boom)

	ctx, cancel := context.WithCancel(f.ctx)
	_, err = f.art.Create(ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, &hookReader{hook: cancel, r: strings.NewReader("abc")})
	wantErr(t, err, context.Canceled)
	_, err = f.art.Create(ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, failReader{t})
	wantErr(t, err, context.Canceled)

	if n := f.count(t, "artifacts"); n != 2 {
		t.Fatalf("%d artifacts, want only the two successful ones", n)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestArtifactErrorsHideStoragePaths(t *testing.T) {
	f := setupArtifacts(t)
	x := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, strings.NewReader("gone")))
	_, stream, err := f.art.Open(f.ctx, f.a, "alpha", x.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) || strings.Contains(err.Error(), f.dir) {
		t.Fatalf("closed stream error = %v", err)
	}
	if err := os.Remove(filepath.Join(f.dir, "blobs", "sha256", x.Digest)); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.art.Open(f.ctx, f.a, "alpha", x.ID, 0)
	if !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), f.dir) || strings.Contains(err.Error(), x.Digest) {
		t.Fatalf("err = %v", err)
	}
}

func TestConcurrentArtifactUpdatesConflict(t *testing.T) {
	f := setupArtifacts(t)
	x := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, strings.NewReader("v1")))
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.art.Update(f.ctx, f.b, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, strings.NewReader(fmt.Sprint("v2-", i)))
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		var ce *ConflictError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &ce) && ce.CurrentRevision == 2 && strings.Contains(err.Error(), "Client B"):
		default:
			t.Errorf("unexpected error %v", err)
		}
	}
	if wins != 1 || f.count(t, "artifact_revisions") != 2 {
		t.Fatalf("%d winners, %d revisions", wins, f.count(t, "artifact_revisions"))
	}
}

func TestArtifactRetriesAreIdempotent(t *testing.T) {
	f := setupArtifacts(t)
	in := ArtifactInput{Filename: "r.txt", MediaType: "text/plain"}
	x := must(f.art.Create(f.ctx, f.a, "alpha", "k1", in, strings.NewReader("one")))
	// An equivalent media type spelling is the same request.
	again := must(f.art.Create(f.ctx, f.a, f.p.ID, "k1", ArtifactInput{Filename: "r.txt", MediaType: "TEXT/Plain"}, strings.NewReader("one")))
	if again != x || f.count(t, "artifacts") != 1 {
		t.Fatalf("retry %+v, original %+v, %d artifacts", again, x, f.count(t, "artifacts"))
	}
	for name, retry := range map[string]func() error{
		"bytes": func() error {
			_, err := f.art.Create(f.ctx, f.a, "alpha", "k1", in, strings.NewReader("two"))
			return err
		},
		"filename": func() error {
			_, err := f.art.Create(f.ctx, f.a, "alpha", "k1", ArtifactInput{Filename: "s.txt", MediaType: "text/plain"}, strings.NewReader("one"))
			return err
		},
		"type": func() error {
			_, err := f.art.Create(f.ctx, f.a, "alpha", "k1", ArtifactInput{Filename: "r.txt"}, strings.NewReader("one"))
			return err
		},
		"operation": func() error {
			_, err := f.art.Update(f.ctx, f.a, "alpha", x.ID, "k1", 1, in, strings.NewReader("one"))
			return err
		},
	} {
		if err := retry(); !errors.Is(err, ErrConflict) {
			t.Errorf("%s mismatch: err = %v", name, err)
		}
	}
	// Keys are per principal: client B's k1 is a distinct request.
	if _, err := f.art.Create(f.ctx, f.b, "beta", "k1", in, strings.NewReader("one")); err != nil {
		t.Fatal(err)
	}

	// A retried update replays even after another revision landed.
	y := must(f.art.Update(f.ctx, f.a, "alpha", x.ID, "k2", 1, in, strings.NewReader("two")))
	must(f.art.Update(f.ctx, f.b, "alpha", x.ID, "", 2, in, strings.NewReader("three")))
	retried := must(f.art.Update(f.ctx, f.a, "alpha", x.ID, "k2", 1, in, strings.NewReader("two")))
	if retried.Revision != 2 || retried.CurrentRevision != 3 || retried.Digest != y.Digest {
		t.Fatalf("replayed update %+v", retried)
	}
	if f.count(t, "artifact_revisions") != 3+1 { // alpha r1-r3 plus B's beta artifact
		t.Fatalf("%d revisions", f.count(t, "artifact_revisions"))
	}
}

// A write sets the page in the transaction that records its key, so a retry never undoes a later change.
func TestArtifactRetriesKeepPage(t *testing.T) {
	f := setupArtifacts(t)
	title := " Shared "
	in := ArtifactInput{Filename: "r.txt", Page: PageChange{Visibility: PageUnlisted, Title: &title}}
	write := func(key string, in ArtifactInput) (Artifact, error) {
		return f.art.Create(f.ctx, f.a, "alpha", key, in, strings.NewReader("one"))
	}
	exec := func(query string, args ...any) {
		t.Helper()
		noErr(t, f.svc.db.Write(f.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(f.ctx, query, args...)
			return err
		}))
	}

	// A write whose page fails records nothing, and its retry sets the page.
	exec(`CREATE TRIGGER fail BEFORE UPDATE ON artifact_pages BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	if _, err := write("k", in); err == nil || f.count(t, "artifacts") != 0 || f.count(t, "artifact_idempotency") != 0 {
		t.Fatalf("interrupted write: %v, %d artifacts", err, f.count(t, "artifacts"))
	}
	exec(`DROP TRIGGER fail`)
	events := 0
	f.svc.OnCommit(func(Event) { events++ })
	x := must(write("k", in))
	shared := must(f.art.Page(f.ctx, f.a, "alpha", x.ID))
	if shared.Visibility != PageUnlisted || shared.Title != "Shared" {
		t.Fatalf("page %+v", shared)
	}
	change := must(f.svc.Log(f.ctx, f.owner, "alpha", 0, 1))[0]
	if change.Action != LogPage || change.Title != "r.txt" || change.Author.ID != f.a.ID || !change.Revertible {
		t.Fatalf("log %+v", change)
	}
	noErr(t, f.svc.Revert(f.ctx, f.owner, change.ID))
	private := must(f.art.Page(f.ctx, f.a, "alpha", x.ID))
	if private.Visibility != PagePrivate || private.Key != shared.Key {
		t.Fatalf("reverted page %+v", private)
	}
	replays := func(when string, in ArtifactInput) {
		t.Helper()
		if again := must(write("k", in)); again != x {
			t.Fatalf("%s: retry %+v, original %+v", when, again, x)
		}
		if p := must(f.art.Page(f.ctx, f.a, "alpha", x.ID)); p != private {
			t.Fatalf("%s: a retry changed the page to %+v", when, p)
		}
	}
	replays("same request", in)
	trimmed := "Shared"
	replays("equivalent page", ArtifactInput{Filename: "r.txt", Page: PageChange{Visibility: "public", Title: &trimmed}})
	if events != 2 { // the write and the revert
		t.Fatalf("%d events", events)
	}
	for name, page := range map[string]PageChange{"none": {}, "no title": {Visibility: PageUnlisted}, "private": {Visibility: PagePrivate, Title: &title}} {
		if _, err := write("k", ArtifactInput{Filename: "r.txt", Page: page}); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: a different page under the same key: %v", name, err)
		}
	}

	// Keys recorded up to 0.4.0 have a hash without the page.
	old := sha256.Sum256(fmt.Appendf(nil, `["%s","create","",0,{"filename":"r.txt","media_type":"application/octet-stream"},"%s",3]`, f.p.ID, x.Digest))
	exec(`UPDATE artifact_idempotency SET request_hash = ? WHERE key = 'k'`, old[:])
	replays("key of 0.4.0", in)
	replays("key of 0.4.0 without a page", ArtifactInput{Filename: "r.txt"})

	// A stale update leaves the page alone.
	_, err := f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 2, in, strings.NewReader("two"))
	wantErr(t, err, ErrConflict)
	if p := must(f.art.Page(f.ctx, f.a, "alpha", x.ID)); p != private {
		t.Fatalf("a stale update changed the page to %+v", p)
	}
}

func TestArtifactAccessRevocation(t *testing.T) {
	f := setupArtifacts(t)
	x := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, strings.NewReader("v1")))
	c, _ := f.client(t, "Client C")
	noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, c.ID, AccessRead))
	must(f.art.Get(f.ctx, c, "alpha", x.ID, 0))
	_, err := f.art.Create(f.ctx, c, "alpha", "", ArtifactInput{Filename: "x"}, failReader{t})
	wantErr(t, err, ErrReadOnly)
	_, err = f.art.Update(f.ctx, c, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, failReader{t})
	wantErr(t, err, ErrReadOnly)

	// Writing withdrawn while the bytes stream: nothing is recorded.
	remove := func() {
		if err := f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, AccessRead); err != nil {
			t.Error(err)
		}
	}
	_, err = f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, &hookReader{hook: remove, r: strings.NewReader("v2")})
	wantErr(t, err, ErrReadOnly)

	// Client revocation during a create stream.
	revoke := func() {
		if err := f.svc.RevokeClient(f.ctx, f.owner, f.b.ID); err != nil {
			t.Error(err)
		}
	}
	_, err = f.art.Create(f.ctx, f.b, "beta", "", ArtifactInput{Filename: "y"}, &hookReader{hook: revoke, r: strings.NewReader("y")})
	wantErr(t, err, ErrNotFound)
	_, _, err = f.art.Open(f.ctx, f.b, "alpha", x.ID, 0)
	wantErr(t, err, ErrNotFound)

	if n := f.count(t, "artifact_revisions"); n != 1 {
		t.Fatalf("%d revisions after revoked writes", n)
	}
	// The owner still sees the original revision.
	if _, body := readAll(t, f, f.owner, "alpha", x.ID, 0); body != "v1" {
		t.Fatalf("owner read %q", body)
	}
}

func TestCollectBlobsKeepsEveryReferencedRevision(t *testing.T) {
	f := setupArtifacts(t)
	later := time.Now().Add(blobs.Grace + time.Hour) // every file present is then old enough
	x := must(f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "x"}, strings.NewReader("v1, also in beta")))
	must(f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, strings.NewReader("v2")))
	must(f.art.Create(f.ctx, f.b, "beta", "", ArtifactInput{Filename: "y"}, strings.NewReader("v1, also in beta")))
	// A rejected update stores its bytes but no revision.
	_, err := f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, strings.NewReader("orphan"))
	var ce *ConflictError
	if !errors.As(err, &ce) || f.blobCount(t) != 3 {
		t.Fatalf("%v, %d blobs", err, f.blobCount(t))
	}

	st, err := f.art.CollectBlobs(f.ctx, later)
	if err != nil || st != (blobs.Stats{Blobs: 1, Bytes: int64(len("orphan"))}) {
		t.Fatalf("%+v %v", st, err)
	}
	for rev, want := range map[int]string{1: "v1, also in beta", 2: "v2"} {
		if _, body := readAll(t, f, f.a, "alpha", x.ID, rev); body != want {
			t.Fatalf("revision %d: %q", rev, body)
		}
	}

	// An upload that reuses an old orphan holds the store until its commit.
	_, err = f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, strings.NewReader("reused"))
	if !errors.As(err, &ce) {
		t.Fatal(err)
	}
	var busy error
	y, err := f.art.Create(f.ctx, f.a, "alpha", "", ArtifactInput{Filename: "z"}, &hookReader{
		hook: func() { _, busy = f.art.CollectBlobs(f.ctx, later) },
		r:    strings.NewReader("reused"),
	})
	if err != nil || !errors.Is(busy, blobs.ErrBusy) {
		t.Fatalf("%v, collection during upload: %v", err, busy)
	}
	if st, err := f.art.CollectBlobs(f.ctx, later); err != nil || st != (blobs.Stats{}) {
		t.Fatalf("%+v %v", st, err)
	}
	if _, body := readAll(t, f, f.a, "alpha", y.ID, 1); body != "reused" {
		t.Fatalf("reused blob: %q", body)
	}

	// Without the database nothing is removed.
	_, _ = f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "x"}, strings.NewReader("orphan 2"))
	n := f.blobCount(t)
	f.svc.db.Close()
	if _, err := f.art.CollectBlobs(f.ctx, later); err == nil || f.blobCount(t) != n {
		t.Fatalf("collected without a database: %v, %d of %d blobs left", err, f.blobCount(t), n)
	}
}

// TestArtifactLibrary covers listing, revisions, owner-only history and content with its
// size bound, and that only committed, non-replayed writes are announced.
func TestArtifactLibrary(t *testing.T) {
	f := setupArtifacts(t)
	var events []Event
	f.svc.OnCommit(func(e Event) { events = append(events, e) })
	b, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	big := must(NewArtifacts(f.svc, b, MaxContentBytes+1))
	x := must(big.Create(f.ctx, f.a, f.p.ID, "k", ArtifactInput{Filename: "a.txt"}, strings.NewReader("one")))
	must(big.Create(f.ctx, f.a, f.p.ID, "k", ArtifactInput{Filename: "a.txt"}, strings.NewReader("one")))
	must(big.Update(f.ctx, f.owner, f.p.ID, x.ID, "", 1, ArtifactInput{Filename: "a.txt"}, strings.NewReader(strings.Repeat("x", MaxContentBytes+1))))
	if len(events) != 2 || events[0] != (Event{Kind: "artifacts", ProjectID: f.p.ID, ArtifactID: x.ID, Revision: 1}) || events[1].Revision != 2 {
		t.Fatalf("events: %+v", events)
	}
	if l := must(big.List(f.ctx, f.a, f.p.ID)); len(l) != 1 || l[0].Revision != 2 {
		t.Fatalf("list: %+v", l)
	}
	if l := must(big.List(f.ctx, f.b, f.q.ID)); len(l) != 0 {
		t.Fatalf("other project: %+v", l)
	}
	if r := must(big.Revisions(f.ctx, f.a, f.p.ID, x.ID)); len(r) != 2 || r[0].Author.ID != f.a.ID || r[1].Author.ID != f.owner.ID {
		t.Fatalf("revisions: %+v", r)
	}
	if _, err := big.Revisions(f.ctx, f.b, f.q.ID, x.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revisions through another project: %v", err)
	}
	if _, err := big.History(f.ctx, f.a, f.p.ID, "", 0); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client history: %v", err)
	}
	if h := must(big.History(f.ctx, f.owner, f.p.ID, "", 0)); len(h) != 2 || h[0].Revision != 2 {
		t.Fatalf("history: %+v", h)
	}
	if _, _, err := big.Content(f.ctx, f.a, f.p.ID, x.ID, 1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client content: %v", err)
	}
	if _, data, err := big.Content(f.ctx, f.owner, f.p.ID, x.ID, 1); err != nil || string(data) != "one" {
		t.Fatalf("content: %q %v", data, err)
	}
	if _, _, err := big.Content(f.ctx, f.owner, f.p.ID, x.ID, 0); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize content: %v", err)
	}
}

func TestResolveAttachmentReferences(t *testing.T) {
	f := setupArtifacts(t)
	ref := func(actor Principal, project, r string) (Artifact, error) {
		return f.art.Resolve(f.ctx, actor, project, r)
	}
	sum := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

	x := must(f.art.Create(f.ctx, f.owner, "alpha", "", ArtifactInput{Filename: "photo.png"}, strings.NewReader("v1")))
	x2 := must(f.art.Update(f.ctx, f.owner, "alpha", x.ID, "", 1, ArtifactInput{Filename: "photo.png"}, strings.NewReader("v2")))
	other := must(f.art.Create(f.ctx, f.b, "beta", "", ArtifactInput{Filename: "secret.png"}, strings.NewReader("beta only")))

	// A name follows the current revision; a digest stays on its bytes, even an earlier revision's.
	if got, err := ref(f.owner, "alpha", "attachments/photo.png"); err != nil || got.Revision != 2 || got.ID != x.ID {
		t.Fatalf("by name = %+v, %v", got, err)
	}
	if got, err := ref(f.a, "alpha", "attachments/"+sum("v1")+"/any label.png"); err != nil || got.Revision != 1 || got.Digest != sum("v1") {
		t.Fatalf("by digest = %+v, %v", got, err)
	}
	if got := must(ref(f.owner, "alpha", "attachments/"+x2.Digest+"/photo.png")); got.Revision != 2 {
		t.Fatalf("current digest = r%d", got.Revision)
	}

	// Strictly inside the project, with exact names and canonical digests only.
	for _, r := range []string{"attachments/secret.png", "attachments/" + other.Digest + "/secret.png", "attachments/Photo.png", "attachments/" + sum("none") + "/x.png"} {
		if _, err := ref(f.owner, "alpha", r); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want not found", r, err)
		}
	}
	for _, r := range []string{"photo.png", "/attachments/photo.png", "attachments/", "attachments/../photo.png", "attachments/a/b/photo.png",
		"attachments/" + strings.ToUpper(x2.Digest) + "/photo.png", "https://example.com/attachments/photo.png", "attachments/" + x2.Digest + "/"} {
		if _, err := ref(f.owner, "alpha", r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: err = %v, want invalid", r, err)
		}
	}
	if got, err := ref(f.a, "beta", "attachments/secret.png"); err != nil || got.ID != other.ID {
		t.Errorf("client in another project = %+v, %v", got, err)
	}

	// Two artifacts with the same current name make the name ambiguous; their digests still resolve.
	y := must(f.art.Create(f.ctx, f.owner, "alpha", "", ArtifactInput{Filename: "photo.png"}, strings.NewReader("v3")))
	if _, err := ref(f.owner, "alpha", "attachments/photo.png"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "attachments/<sha256>/photo.png") {
		t.Errorf("ambiguous name: err = %v", err)
	}
	if got := must(ref(f.owner, "alpha", "attachments/"+y.Digest+"/photo.png")); got.ID != y.ID {
		t.Errorf("digest after ambiguity = %s", got.ID)
	}
}

func TestDeleteArtifact(t *testing.T) {
	f := setupArtifacts(t)
	keep := must(f.art.Create(f.ctx, f.owner, "alpha", "", ArtifactInput{Filename: "keep.txt"}, strings.NewReader("same bytes")))
	x := must(f.art.Create(f.ctx, f.a, "alpha", "k", ArtifactInput{Filename: "gone.txt"}, strings.NewReader("same bytes")))
	must(f.art.Update(f.ctx, f.a, "alpha", x.ID, "", 1, ArtifactInput{Filename: "gone.txt"}, strings.NewReader("v2")))
	key := must(f.art.Page(f.ctx, f.owner, "alpha", x.ID)).Key
	// As if a bundle had brought it.
	if err := f.svc.db.Write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO import_projects VALUES (?1, 's', 's', 'S', 't', 't');
			INSERT INTO import_ids VALUES (?1, 'artifact', 'src', ?2), (?1, 'object', 'src', 'other');
			INSERT INTO import_revisions VALUES (?1, 'artifact', 'src', 1, zeroblob(32)), (?1, 'object', 'src', 1, zeroblob(32))`, f.p.ID, x.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	wantErr(t, f.art.Delete(f.ctx, f.a, "alpha", x.ID), ErrForbidden)
	wantErr(t, f.art.Delete(f.ctx, f.owner, "beta", x.ID), ErrNotFound)
	if err := f.art.Delete(f.ctx, f.owner, "alpha", x.ID); err != nil {
		t.Fatal(err)
	}
	wantErr(t, f.art.Delete(f.ctx, f.owner, "alpha", x.ID), ErrNotFound)
	noErr(t, f.svc.Purge(f.ctx, f.owner, x.ID))
	for table, want := range map[string]int{"artifacts": 1, "artifact_revisions": 1, "artifact_pages": 1, "artifact_idempotency": 0, "import_ids": 1, "import_revisions": 1} {
		if n := f.count(t, table); n != want {
			t.Errorf("%s: %d rows, want %d", table, n, want)
		}
	}
	if _, _, err := f.art.OpenPage(f.ctx, f.owner, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("its page still opens: %v", err)
	}
	// The other artifact shares its bytes and keeps them.
	_, rc, err := f.art.Open(f.ctx, f.owner, "alpha", keep.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
}
