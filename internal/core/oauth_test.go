package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/store"
)

func TestOAuthTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	db := must(store.Open(ctx, t.TempDir()))
	defer db.Close()
	s := New(db)
	now := time.Now()
	s.now = func() time.Time { return now }
	owner := must(s.Authenticate(ctx, must(s.BootstrapOwner(ctx, false))))
	connect := func() OAuthTokens {
		return must(s.ConnectOAuth(ctx, owner, "app", OAuthApproval{Name: "Agent", Access: AccessProjects}))
	}
	valid := func(token string) bool { _, err := s.AuthenticateMCP(ctx, token); return err == nil }
	count := func(table string) (n int) {
		if err := db.Read.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}

	first := connect()
	if !valid(first.Access) || valid(first.Refresh) {
		t.Fatal("only the access token authenticates")
	}
	// Two processes sharing credentials may refresh at about the same time.
	second := must(s.RefreshOAuth(ctx, "app", first.Refresh))
	third := must(s.RefreshOAuth(ctx, "app", first.Refresh))
	if !valid(second.Access) || !valid(third.Access) {
		t.Fatal("refreshed tokens refused")
	}
	// Later, the used token can only be a copy: the whole grant ends.
	now = now.Add(refreshGrace + time.Second)
	if _, err := s.RefreshOAuth(ctx, "app", first.Refresh); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("replay: %v", err)
	}
	if valid(second.Access) || valid(third.Access) || count("oauth_tokens") != 0 {
		t.Fatal("a replay must end the grant")
	}

	a := connect()
	now = now.Add(OAuthAccessTTL)
	if valid(a.Access) {
		t.Fatal("expired access token accepted")
	}
	a = must(s.RefreshOAuth(ctx, "app", a.Refresh))
	now = now.Add(OAuthRefreshTTL)
	if _, err := s.RefreshOAuth(ctx, "app", a.Refresh); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired refresh: %v", err)
	}
	b := connect() // issuing drops everything expired
	if count("oauth_grants") != 1 || count("oauth_tokens") != 2 {
		t.Fatalf("leftovers: %d grants, %d tokens", count("oauth_grants"), count("oauth_tokens"))
	}

	p := must(s.AuthenticateMCP(ctx, b.Access))
	if err := s.RevokeClient(ctx, owner, p.ID); err != nil {
		t.Fatal(err)
	}
	if valid(b.Access) {
		t.Fatal("revoked client accepted")
	}
	if _, err := s.RefreshOAuth(ctx, "app", b.Refresh); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked refresh: %v", err)
	}
	if _, err := s.CheckOAuthApproval(ctx, owner, OAuthApproval{ClientID: p.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reconnect as revoked: %v", err)
	}
	if _, err := s.ConnectOAuth(ctx, p, "app", OAuthApproval{Name: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client approving: %v", err)
	}
}
