package store

import (
	"context"
	"log/slog"
	"time"
)

// ListenActivityIngested blocks on a dedicated connection listening for the
// 'activity_ingested' NOTIFY fired by the activities insert trigger (see
// schema.sql), invoking notify() for each notification. It reconnects with
// backoff on connection errors and returns only when ctx is cancelled.
func (s *Store) ListenActivityIngested(ctx context.Context, log *slog.Logger, notify func()) {
	for ctx.Err() == nil {
		if err := s.listenOnce(ctx, notify); err != nil && ctx.Err() == nil {
			log.Warn("notification listener disconnected, retrying", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *Store) listenOnce(ctx context.Context, notify func()) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection has an open LISTEN when this returns; hijack it out of
	// the pool and close it outright rather than releasing it for reuse.
	pgconn := conn.Hijack()
	defer pgconn.Close(context.Background())

	if _, err := pgconn.Exec(ctx, `LISTEN activity_ingested`); err != nil {
		return err
	}
	for {
		if _, err := pgconn.WaitForNotification(ctx); err != nil {
			return err
		}
		notify()
	}
}
