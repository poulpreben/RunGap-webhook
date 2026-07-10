// Package store persists parsed activities and samples into TimescaleDB.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/poulpreben/rungap-webhook/internal/fitparse"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	pool *pgxpool.Pool
}

func New(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Store{pool: pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

// Ping verifies database connectivity (used by the health endpoint).
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies the idempotent schema.
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// ErrDuplicate is returned by InsertActivity when the FIT hash already exists.
var ErrDuplicate = errors.New("activity already ingested")

// ActivityRow bundles a parsed activity with the archival/dedup metadata needed
// to persist it.
type ActivityRow struct {
	FitSHA256  string
	Source     *string
	RawFitURI  string
	RawMetaURI string
	Metadata   []byte // raw JSON, may be nil
	Activity   fitparse.Activity
}

// InsertActivity writes the summary row and all of its samples in one
// transaction. Returns ErrDuplicate if this FIT file was already ingested.
func (s *Store) InsertActivity(ctx context.Context, row ActivityRow) (activityID int64, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	a := row.Activity
	err = tx.QueryRow(ctx, `
		INSERT INTO activities (
			fit_sha256, source, sport, sub_sport, start_time, end_time,
			elapsed_s, moving_s, distance_m, calories,
			avg_hr, max_hr, avg_power, max_power, avg_cadence,
			avg_speed_ms, max_speed_ms, ascent_m, descent_m,
			raw_fit_uri, raw_meta_uri, metadata
		) VALUES (
			$1,$2,$3,$4,$5,$6,
			$7,$8,$9,$10,
			$11,$12,$13,$14,$15,
			$16,$17,$18,$19,
			$20,$21,$22
		)
		ON CONFLICT (fit_sha256) DO NOTHING
		RETURNING id`,
		row.FitSHA256, row.Source, nullStr(a.Sport), nullStr(a.SubSport),
		nullTime(a.StartTime), nullTime(a.EndTime),
		a.ElapsedSec, a.MovingSec, a.DistanceM, a.Calories,
		a.AvgHR, a.MaxHR, a.AvgPower, a.MaxPower, a.AvgCadence,
		a.AvgSpeedMS, a.MaxSpeedMS, a.AscentM, a.DescentM,
		nullStr(row.RawFitURI), nullStr(row.RawMetaURI), row.Metadata,
	).Scan(&activityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrDuplicate
	}
	if err != nil {
		return 0, fmt.Errorf("insert activity: %w", err)
	}

	if len(a.Samples) > 0 {
		rows := make([][]any, 0, len(a.Samples))
		for _, sm := range a.Samples {
			if sm.Time.IsZero() {
				continue
			}
			rows = append(rows, []any{
				sm.Time, activityID, sm.Lat, sm.Lng, sm.AltitudeM, sm.DistanceM,
				sm.HR, sm.Cadence, sm.Power, sm.SpeedMS, sm.TemperatureC,
			})
		}
		_, err = tx.CopyFrom(ctx,
			pgx.Identifier{"samples"},
			[]string{"time", "activity_id", "lat", "lng", "altitude_m", "distance_m",
				"hr", "cadence", "power", "speed_ms", "temperature"},
			pgx.CopyFromRows(rows),
		)
		if err != nil {
			return 0, fmt.Errorf("copy samples: %w", err)
		}

		// Aggregate seconds-at-heart-rate so training-load queries don't have
		// to rescan the samples hypertable (see activity_hr_seconds in schema.sql).
		_, err = tx.Exec(ctx, `
			WITH deltas AS (
				SELECT s.hr,
				       LEAST(COALESCE(EXTRACT(EPOCH FROM
				           s.time - lag(s.time) OVER (ORDER BY s.time)
				       ), 1), 30) AS dt_s
				FROM samples s
				WHERE s.activity_id = $1 AND s.hr IS NOT NULL
			)
			INSERT INTO activity_hr_seconds (activity_id, hr, seconds)
			SELECT $1, hr, sum(dt_s) FROM deltas GROUP BY hr`,
			activityID,
		)
		if err != nil {
			return 0, fmt.Errorf("aggregate hr profile: %w", err)
		}

		// Extract fastest 5k/10k/... segments (see activity_best_efforts in schema.sql).
		if _, err = tx.Exec(ctx, `SELECT compute_best_efforts($1)`, activityID); err != nil {
			return 0, fmt.Errorf("compute best efforts: %w", err)
		}
	}

	if err := insertLaps(ctx, tx, activityID, a.Laps); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return activityID, nil
}

func insertLaps(ctx context.Context, tx pgx.Tx, activityID int64, laps []fitparse.Lap) error {
	if len(laps) == 0 {
		return nil
	}
	rows := make([][]any, 0, len(laps))
	for i, l := range laps {
		rows = append(rows, []any{
			activityID, i + 1, nullTime(l.StartTime),
			l.ElapsedSec, l.MovingSec, l.DistanceM, l.Calories,
			l.AvgHR, l.MaxHR, l.AvgPower, l.MaxPower, l.AvgCadence,
			l.AvgSpeedMS, l.MaxSpeedMS, l.AscentM, l.DescentM, nullStr(l.Trigger),
		})
	}
	_, err := tx.CopyFrom(ctx,
		pgx.Identifier{"activity_laps"},
		[]string{"activity_id", "lap", "start_time",
			"elapsed_s", "moving_s", "distance_m", "calories",
			"avg_hr", "max_hr", "avg_power", "max_power", "avg_cadence",
			"avg_speed_ms", "max_speed_ms", "ascent_m", "descent_m", "trigger"},
		pgx.CopyFromRows(rows),
	)
	if err != nil {
		return fmt.Errorf("copy laps: %w", err)
	}
	return nil
}

// LapBackfillCandidate is an activity ingested before lap parsing existed:
// it has an archived FIT but no rows in activity_laps yet.
type LapBackfillCandidate struct {
	ID     int64
	FitURI string
}

// ActivitiesMissingLaps lists first-session activities whose archived FIT has
// not had its laps extracted. Multisport suffix rows ("#1", "#2", ...) are
// skipped: laps attach to the first session, mirroring samples.
func (s *Store) ActivitiesMissingLaps(ctx context.Context) ([]LapBackfillCandidate, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.raw_fit_uri
		FROM activities a
		WHERE a.raw_fit_uri IS NOT NULL
		  AND a.fit_sha256 !~ '#[1-9][0-9]*$'
		  AND NOT EXISTS (SELECT 1 FROM activity_laps l WHERE l.activity_id = a.id)
		ORDER BY a.id`)
	if err != nil {
		return nil, fmt.Errorf("list activities missing laps: %w", err)
	}
	defer rows.Close()
	var out []LapBackfillCandidate
	for rows.Next() {
		var c LapBackfillCandidate
		if err := rows.Scan(&c.ID, &c.FitURI); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// InsertLaps writes laps for one existing activity (backfill path).
func (s *Store) InsertLaps(ctx context.Context, activityID int64, laps []fitparse.Lap) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := insertLaps(ctx, tx, activityID, laps); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
