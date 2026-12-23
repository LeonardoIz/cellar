package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Lifetimes of the tokens an MCP client gets through OAuth. Each refresh renews both.
const (
	OAuthAccessTTL  = time.Hour
	OAuthRefreshTTL = 30 * 24 * time.Hour

	// refreshGrace lets several processes that share one client's credentials refresh at
	// about the same time. A used refresh token that returns later ends the whole grant.
	refreshGrace = time.Minute

	// Neither starts with tokenPrefix, so Authenticate never accepts one outside MCP.
	accessPrefix  = "cellarat_"
	refreshPrefix = "cellarrt_"
)

// OAuthApproval is what the owner decided for an application: to connect as an existing
// active client, whose access stays as it is, or as a new one with the given level.
type OAuthApproval struct {
	ClientID string `json:"client_id,omitempty"`
	Name     string `json:"name,omitempty"`
	Access   string `json:"access,omitempty"`
}

// OAuthTokens are shown to the application once; only their hashes are stored.
type OAuthTokens struct{ Access, Refresh string }

// CheckOAuthApproval validates an approval before a code is issued for it.
func (s *Service) CheckOAuthApproval(ctx context.Context, actor Principal, a OAuthApproval) (OAuthApproval, error) {
	if !actor.IsOwner() {
		return a, ErrForbidden
	}
	if a.ClientID != "" {
		if a.Name != "" || a.Access != "" {
			return a, fmt.Errorf("%w: an existing client keeps its name and access", ErrInvalid)
		}
		return a, activeClient(ctx, s.db.Read, a.ClientID)
	}
	a.Name = strings.TrimSpace(a.Name)
	if err := validName(a.Name); err != nil {
		return a, err
	}
	return a, validAccess(a.Access)
}

func activeClient(ctx context.Context, q querier, id string) error {
	var revoked sql.NullString
	err := q.QueryRowContext(ctx, `SELECT revoked_at FROM principals WHERE id = ? AND kind = 'client'`, id).Scan(&revoked)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: client %q", ErrNotFound, id)
	case err == nil && revoked.Valid:
		return fmt.Errorf("%w: client %q is revoked", ErrConflict, id)
	}
	return err
}

// ConnectOAuth carries out a checked approval for app: it creates the client with its
// access, or finds the existing one, and issues the first tokens, all or nothing.
func (s *Service) ConnectOAuth(ctx context.Context, actor Principal, app string, a OAuthApproval) (OAuthTokens, error) {
	if !actor.IsOwner() {
		return OAuthTokens{}, ErrForbidden
	}
	var out OAuthTokens
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		now := s.timestamp()
		principal := a.ClientID
		if principal != "" {
			if err := activeClient(ctx, tx, principal); err != nil {
				return err
			}
		} else {
			var err error
			if principal, err = newID(); err != nil {
				return err
			}
			// The column needs a token hash; nobody ever sees this token.
			_, hash, err := newToken(tokenPrefix)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, name, access, token_hash, created_at) VALUES (?, 'client', ?, ?, ?, ?)`,
				principal, a.Name, a.Access, hash, now); err != nil {
				return err
			}
		}
		grant, err := newID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants (id, principal_id, app, created_at) VALUES (?, ?, ?, ?)`,
			grant, principal, app, now); err != nil {
			return err
		}
		out, err = s.issueOAuth(ctx, tx, grant)
		return err
	})
	if err != nil {
		return OAuthTokens{}, err
	}
	if a.ClientID == "" {
		s.publish(Event{Kind: "clients"})
	}
	return out, nil
}

// issueOAuth adds an access and a refresh token to a grant and drops whatever has expired.
func (s *Service) issueOAuth(ctx context.Context, tx *sql.Tx, grant string) (OAuthTokens, error) {
	now := s.now()
	access, accessHash, err := newToken(accessPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	refresh, refreshHash, err := newToken(refreshPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_tokens (hash, grant_id, kind, expires_at) VALUES (?, ?, 'access', ?), (?, ?, 'refresh', ?)`,
		accessHash, grant, formatTime(now.Add(OAuthAccessTTL)), refreshHash, grant, formatTime(now.Add(OAuthRefreshTTL))); err != nil {
		return OAuthTokens{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE expires_at <= ?`, formatTime(now)); err != nil {
		return OAuthTokens{}, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM oauth_grants WHERE NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.grant_id = oauth_grants.id)`)
	return OAuthTokens{Access: access, Refresh: refresh}, err
}

// RefreshOAuth replaces a refresh token issued to app. It returns ErrUnauthenticated for a
// token that is unknown, expired, another application's or of a revoked client.
func (s *Service) RefreshOAuth(ctx context.Context, app, token string) (OAuthTokens, error) {
	if !strings.HasPrefix(token, refreshPrefix) {
		return OAuthTokens{}, ErrUnauthenticated
	}
	var out OAuthTokens
	refused := false // the transaction still commits: a replay deletes the grant
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		now, hash := s.now(), hashToken(token)
		var grant string
		var used sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT g.id, t.used_at FROM oauth_tokens t
			JOIN oauth_grants g ON g.id = t.grant_id JOIN principals p ON p.id = g.principal_id
			WHERE t.hash = ? AND t.kind = 'refresh' AND t.expires_at > ? AND g.app = ? AND p.revoked_at IS NULL`,
			hash, formatTime(now), app).Scan(&grant, &used)
		if errors.Is(err, sql.ErrNoRows) {
			refused = true
			return nil
		}
		if err != nil {
			return err
		}
		if used.Valid && used.String <= formatTime(now.Add(-refreshGrace)) {
			refused = true
			_, err := tx.ExecContext(ctx, `DELETE FROM oauth_grants WHERE id = ?`, grant)
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET used_at = coalesce(used_at, ?) WHERE hash = ?`, formatTime(now), hash); err != nil {
			return err
		}
		out, err = s.issueOAuth(ctx, tx, grant)
		return err
	})
	if err == nil && refused {
		err = ErrUnauthenticated
	}
	return out, err
}

// AuthenticateMCP resolves a bearer token for the MCP endpoint: an owner or client token,
// or an access token issued through OAuth, which is valid there only. Like Authenticate, it
// reads the database on every call.
func (s *Service) AuthenticateMCP(ctx context.Context, token string) (Principal, error) {
	if !strings.HasPrefix(token, accessPrefix) {
		return s.Authenticate(ctx, token)
	}
	var used sql.NullString
	p, err := s.scanPrincipal(s.db.Read.QueryRowContext(ctx, `SELECT p.id, p.kind, p.name, p.access, p.created_at, p.revoked_at, p.last_used_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id JOIN principals p ON p.id = g.principal_id
		WHERE t.hash = ? AND t.kind = 'access' AND t.expires_at > ? AND p.revoked_at IS NULL`, hashToken(token), s.timestamp()), &used)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err == nil {
		s.noteUse(p, used)
	}
	return p, err
}
