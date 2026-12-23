package core

import (
	"context"
	"database/sql"
	"time"
)

const (
	lastUsedEvery = 5 * time.Minute  // a client's last use is written this often at most
	lastUsedWait  = 10 * time.Second // then a write still queued is given up
)

// noteUse records that a client's credential was accepted, unless last is recent enough.
// It writes in the background, so that no request waits for the writer or fails with it: a
// write that does not get through is left to a later request.
func (s *Service) noteUse(p Principal, last sql.NullString) {
	if p.Kind != KindClient {
		return
	}
	now := s.now()
	at, due := formatTime(now), formatTime(now.Add(-lastUsedEvery))
	if last.Valid && last.String > due {
		return
	}
	s.useMu.Lock()
	defer s.useMu.Unlock()
	if s.closed || s.noting[p.ID] {
		return
	}
	if s.noting == nil {
		s.noting = map[string]bool{}
	}
	s.noting[p.ID] = true
	s.uses.Add(1)
	go func() {
		defer s.uses.Done()
		ctx, cancel := context.WithTimeout(context.Background(), lastUsedWait)
		defer cancel()
		// No event: the live stream would answer each use with a reload.
		_ = s.db.Write(ctx, func(tx *sql.Tx) error {
			// Checked again: the client may be revoked by now, or the use already written.
			_, err := tx.ExecContext(ctx, `UPDATE principals SET last_used_at = ?
				WHERE id = ? AND revoked_at IS NULL AND (last_used_at IS NULL OR last_used_at <= ?)`, at, p.ID, due)
			return err
		})
		s.useMu.Lock()
		defer s.useMu.Unlock()
		delete(s.noting, p.ID)
	}()
}

// Close waits for the writes still in flight and starts no more. Call it before closing
// the database.
func (s *Service) Close() {
	s.useMu.Lock()
	s.closed = true
	s.useMu.Unlock()
	s.uses.Wait()
}
