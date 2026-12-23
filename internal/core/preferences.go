package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
)

// Preferences are the owner's display choices, the same in every browser.
type Preferences struct {
	Theme string `json:"theme"` // system, light or dark
	Map   bool   `json:"map"`   // Home shows the map
}

// Preferences returns the owner's choices, or nil if they never made one. Owner only.
func (s *Service) Preferences(ctx context.Context, actor Principal) (*Preferences, error) {
	if !actor.IsOwner() {
		return nil, ErrForbidden
	}
	var raw sql.NullString
	if err := s.db.Read.QueryRowContext(ctx, `SELECT preferences FROM principals WHERE id = ?`, actor.ID).Scan(&raw); err != nil || !raw.Valid {
		return nil, err
	}
	p := &Preferences{}
	return p, json.Unmarshal([]byte(raw.String), p)
}

// SetPreferences replaces the owner's choices. Owner only.
func (s *Service) SetPreferences(ctx context.Context, actor Principal, p Preferences) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	if !slices.Contains([]string{"system", "light", "dark"}, p.Theme) {
		return fmt.Errorf("%w: theme must be system, light or dark", ErrInvalid)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE principals SET preferences = ? WHERE id = ?`, string(raw), actor.ID)
		return err
	})
}
