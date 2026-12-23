package core

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/LeonardoIz/cellar/internal/store"
)

type fixture struct {
	svc         *Service
	owner, a, b Principal
	ctx         context.Context
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{svc: New(db), ctx: ctx}
	t.Cleanup(f.svc.Close) // before the database closes
	token, err := f.svc.BootstrapOwner(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = must(f.svc.Authenticate(ctx, token))
	f.a, _ = f.client(t, "Client A")
	f.b, _ = f.client(t, "Client B")
	return f
}

func (f *fixture) client(t *testing.T, name string) (Principal, string) {
	t.Helper()
	p, token, err := f.svc.CreateClient(f.ctx, f.owner, name, AccessProjects)
	if err != nil {
		t.Fatal(err)
	}
	return p, token
}

func (f *fixture) project(t *testing.T, slug string) Project {
	t.Helper()
	p, err := f.svc.CreateProject(f.ctx, f.owner, slug, "Project "+slug)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func slugs(ps []Project) []string {
	out := []string{}
	for _, p := range ps {
		out = append(out, p.Slug)
	}
	return out
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestBootstrapIsExplicitAndSingle(t *testing.T) {
	f := setup(t)
	_, err := f.svc.BootstrapOwner(f.ctx, false)
	wantErr(t, err, ErrConflict)

	newToken, err := f.svc.BootstrapOwner(f.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.svc.Authenticate(f.ctx, newToken)
	if err != nil || p.ID != f.owner.ID {
		t.Fatalf("rotated token authenticates as %v, %v", p, err)
	}

	empty := &Service{db: must(store.Open(f.ctx, t.TempDir())), now: f.svc.now}
	defer empty.db.Close()
	_, err = empty.BootstrapOwner(f.ctx, true)
	wantErr(t, err, ErrNotFound)
}

func TestRotationInvalidatesOldOwnerToken(t *testing.T) {
	ctx := context.Background()
	db := must(store.Open(ctx, t.TempDir()))
	defer db.Close()
	svc := New(db)
	old := must(svc.BootstrapOwner(ctx, false))
	must(svc.BootstrapOwner(ctx, true))
	_, err := svc.Authenticate(ctx, old)
	wantErr(t, err, ErrUnauthenticated)
}

func TestAuthenticateRejectsUnknownTokens(t *testing.T) {
	f := setup(t)
	for _, token := range []string{"", "cellar_", "cellar_nope", "Bearer x", "owner"} {
		_, err := f.svc.Authenticate(f.ctx, token)
		wantErr(t, err, ErrUnauthenticated)
	}
}

func TestClientsAreDistinctAndOwnerOnly(t *testing.T) {
	f := setup(t)
	if f.a.ID == f.b.ID || f.a.Kind != KindClient {
		t.Fatalf("clients not distinct: %+v %+v", f.a, f.b)
	}
	uuidv7 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuidv7.MatchString(f.a.ID) {
		t.Fatalf("id %q is not a UUIDv7", f.a.ID)
	}

	_, _, err := f.svc.CreateClient(f.ctx, f.a, "Sneaky", AccessProjects)
	wantErr(t, err, ErrForbidden)
	_, err = f.svc.ListClients(f.ctx, f.a)
	wantErr(t, err, ErrForbidden)
	wantErr(t, f.svc.RevokeClient(f.ctx, f.a, f.b.ID), ErrForbidden)
	_, err = f.svc.CreateProject(f.ctx, f.a, "mine", "Mine")
	wantErr(t, err, ErrForbidden)

	f.project(t, "demo")
	wantErr(t, f.svc.SetClientAccess(f.ctx, f.a, f.a.ID, AccessFull), ErrForbidden)

	clients := must(f.svc.ListClients(f.ctx, f.owner))
	if len(clients) != 2 || clients[0].Name != "Client A" || clients[1].Name != "Client B" {
		t.Fatalf("clients = %+v", clients)
	}
}

// Every active client sees every project, also one created after it connected.
func TestClientsSeeEveryProject(t *testing.T) {
	f := setup(t)
	f.project(t, "harbor-survey")
	f.project(t, "later")
	for _, c := range []Principal{f.owner, f.a, f.b} {
		if got := slugs(must(f.svc.ListProjects(f.ctx, c))); len(got) != 2 {
			t.Fatalf("%s sees %v", c.Name, got)
		}
		must(f.svc.GetProject(f.ctx, c, "later"))
		_, err := f.svc.GetProject(f.ctx, c, "missing")
		wantErr(t, err, ErrNotFound)
	}
}

// Each level allows what it says, from the next call on, whatever Principal the caller holds.
func TestAccessLevels(t *testing.T) {
	f := setup(t)
	p := f.project(t, "demo")
	doc := must(f.svc.CreateObject(f.ctx, f.owner, p.ID, "", Draft{Type: TypeDocument, Title: "Plan"}))
	note := must(f.svc.CreateObject(f.ctx, f.owner, p.ID, "", Draft{Type: TypeNote, Title: "Private"}))
	g := must(f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalContext, Title: "Rules"}))
	for _, x := range []struct {
		access                                 string
		write, globalRead, globalWrite, manage error
	}{
		{AccessRead, ErrReadOnly, nil, ErrReadOnly, ErrNeedsFull},
		{AccessProjects, nil, ErrNoGlobalAccess, ErrNoGlobalAccess, ErrNeedsFull},
		{AccessFull, nil, nil, nil, nil},
		{AccessRead, ErrReadOnly, nil, ErrReadOnly, ErrNeedsFull}, // narrowing applies at once
	} {
		noErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, x.access))
		if c := must(f.svc.ListClients(f.ctx, f.owner))[0]; c.Access != x.access {
			t.Fatalf("listed access %q, want %q", c.Access, x.access)
		}
		check := func(what string, err, want error) {
			t.Helper()
			if want == nil && err != nil || want != nil && !errors.Is(err, want) {
				t.Errorf("%s %s: %v, want %v", x.access, what, err, want)
			}
		}
		_, err := f.svc.GetObject(f.ctx, f.a, p.ID, doc.ID, 0)
		check("read", err, nil)
		_, err = f.svc.GetObject(f.ctx, f.a, p.ID, note.ID, 0)
		check("private note", err, ErrNotFound)
		_, err = f.svc.CreateObject(f.ctx, f.a, p.ID, "", Draft{Type: TypeFinding, Title: "Found"})
		check("create", err, x.write)
		cur := must(f.svc.GetObject(f.ctx, f.owner, p.ID, doc.ID, 0)).Revision
		_, err = f.svc.UpdateObject(f.ctx, f.a, p.ID, doc.ID, "", cur, Draft{Title: "Plan", Body: x.access})
		check("update", err, x.write)
		_, err = f.svc.CreateCanvas(f.ctx, f.a, p.ID, "", "", "Board", Canvas{Version: CanvasVersion})
		check("canvas", err, x.write)
		_, err = f.svc.GetGlobal(f.ctx, f.a, g.ID, 0)
		check("global read", err, x.globalRead)
		_, err = f.svc.CreateGlobal(f.ctx, f.a, "", GlobalDraft{Kind: GlobalContext, Title: "Mine"})
		check("global write", err, x.globalWrite)
		_, err = f.svc.CreateProject(f.ctx, f.a, "mine", "Mine")
		check("create project", err, x.manage)
	}
	for _, bad := range []string{"", "none", "Full"} {
		wantErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.a.ID, bad), ErrInvalid)
		_, _, err := f.svc.CreateClient(f.ctx, f.owner, "X", bad)
		wantErr(t, err, ErrInvalid)
	}
	wantErr(t, f.svc.SetClientAccess(f.ctx, f.owner, "missing", AccessRead), ErrNotFound)
	wantErr(t, f.svc.SetClientAccess(f.ctx, f.owner, f.owner.ID, AccessRead), ErrNotFound)
}

func TestRevocationIsImmediateAndFinal(t *testing.T) {
	f := setup(t)
	c, token := f.client(t, "Temp")
	p := f.project(t, "demo")
	must(f.svc.Authenticate(f.ctx, token))

	noErr(t, f.svc.RevokeClient(f.ctx, f.owner, c.ID))
	_, err := f.svc.Authenticate(f.ctx, token)
	wantErr(t, err, ErrUnauthenticated)
	// A stale Principal held by an adapter must not keep project access either.
	if got := must(f.svc.ListProjects(f.ctx, c)); len(got) != 0 {
		t.Fatalf("revoked client still lists %v", slugs(got))
	}
	_, err = f.svc.GetProject(f.ctx, c, p.ID)
	wantErr(t, err, ErrNotFound)
	wantErr(t, f.svc.SetClientAccess(f.ctx, f.owner, c.ID, AccessFull), ErrConflict)
	noErr(t, f.svc.RevokeClient(f.ctx, f.owner, c.ID)) // idempotent
	wantErr(t, f.svc.RevokeClient(f.ctx, f.owner, "missing"), ErrNotFound)
	wantErr(t, f.svc.RevokeClient(f.ctx, f.owner, f.owner.ID), ErrNotFound)

	clients := must(f.svc.ListClients(f.ctx, f.owner))
	if clients[2].RevokedAt == nil {
		t.Fatalf("revoked client not marked: %+v", clients[2])
	}
}

func TestInvalidInput(t *testing.T) {
	f := setup(t)
	for _, slug := range []string{"", "Upper", "-lead", "trail-", "has space", "a_b", string(make([]byte, 65))} {
		_, err := f.svc.CreateProject(f.ctx, f.owner, slug, "Name")
		wantErr(t, err, ErrInvalid)
	}
	for _, name := range []string{"", "   ", "tab\tname", string(make([]rune, 201)), "\xff"} {
		_, err := f.svc.CreateProject(f.ctx, f.owner, "ok", name)
		wantErr(t, err, ErrInvalid)
		_, _, err = f.svc.CreateClient(f.ctx, f.owner, name, AccessProjects)
		wantErr(t, err, ErrInvalid)
	}
	f.project(t, "dup")
	_, err := f.svc.CreateProject(f.ctx, f.owner, "dup", "Again")
	wantErr(t, err, ErrConflict)
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
