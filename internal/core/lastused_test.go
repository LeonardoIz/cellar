package core

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestLastUsed(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	f.svc.now = func() time.Time { return now }
	events := 0
	client, token := f.client(t, "Agent")
	idle, _ := f.client(t, "Idle")
	f.svc.OnCommit(func(Event) { events++ })

	lastUsed := func(id string) *time.Time {
		t.Helper()
		f.svc.uses.Wait()
		for _, c := range must(f.svc.ListClients(f.ctx, f.owner)) {
			if c.ID == id {
				return c.LastUsedAt
			}
		}
		t.Fatalf("client %s is not listed", id)
		return nil
	}
	check := func(want time.Time) {
		t.Helper()
		if got := lastUsed(client.ID); got == nil || !got.Equal(want) {
			t.Fatalf("last used %v, want %v", got, want)
		}
	}

	if got := lastUsed(client.ID); got != nil {
		t.Fatalf("before any use: %v", got)
	}
	first := now
	if p := must(f.svc.Authenticate(f.ctx, token)); p.LastUsedAt != nil {
		t.Fatalf("the caller learns it: %v", p.LastUsedAt)
	}
	check(first)
	now = first.Add(lastUsedEvery - time.Second)
	must(f.svc.AuthenticateMCP(f.ctx, token))
	check(first)
	now = first.Add(lastUsedEvery)
	must(f.svc.AuthenticateMCP(f.ctx, token))
	check(now)

	tokens := must(f.svc.ConnectOAuth(f.ctx, f.owner, "app", OAuthApproval{ClientID: client.ID}))
	now = now.Add(time.Hour - time.Minute)
	if _, err := f.svc.Authenticate(f.ctx, tokens.Access); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("OAuth token outside MCP: %v", err)
	}
	if got := lastUsed(client.ID); got.Equal(now) {
		t.Fatal("a refused token counted as use")
	}
	must(f.svc.AuthenticateMCP(f.ctx, tokens.Access))
	check(now)
	if got := lastUsed(idle.ID); got != nil {
		t.Fatalf("unused client: %v", got)
	}

	used := now
	if err := f.svc.RevokeClient(f.ctx, f.owner, client.ID); err != nil {
		t.Fatal(err)
	}
	events = 0
	now = now.Add(time.Hour)
	if _, err := f.svc.Authenticate(f.ctx, token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked: %v", err)
	}
	check(used)

	var owner sql.NullString
	if err := f.svc.db.Read.QueryRowContext(f.ctx, `SELECT last_used_at FROM principals WHERE kind = 'owner'`).Scan(&owner); err != nil || owner.Valid {
		t.Fatalf("owner: %v %v", owner, err)
	}
	if events != 0 {
		t.Fatalf("%d events", events)
	}
}

// A request neither waits for the writer nor fails with it.
func TestLastUsedWithBusyWriter(t *testing.T) {
	f := setup(t)
	client, token := f.client(t, "Agent")
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error)
	go func() {
		done <- f.svc.db.Write(f.ctx, func(*sql.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	for range 3 {
		must(f.svc.Authenticate(f.ctx, token))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.svc.Close()
	var got sql.NullString
	if err := f.svc.db.Read.QueryRowContext(f.ctx, `SELECT last_used_at FROM principals WHERE id = ?`, client.ID).Scan(&got); err != nil || !got.Valid {
		t.Fatalf("not written by the time Close returned: %v %v", got, err)
	}
	must(f.svc.Authenticate(f.ctx, token)) // still accepted after Close
}
