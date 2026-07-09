package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// AthleteParams are the query-time inputs to the SQL analytics functions
// (the same values the Grafana dashboards pass as template variables).
type AthleteParams struct {
	HRMax      int
	HRRest     int
	Sex        string  // "male" or "female"
	Correction float64 // VO2max calibration factor
	TZ         string
	HeightCm   *int // nullable context only; not consumed by the SQL functions
}

// TrainingLoadDay is one row of training_load(); pointer fields are nullable
// in SQL (undefined until enough history exists).
type TrainingLoadDay struct {
	Day        time.Time
	TRIMP      float64
	ATL        float64
	CTL        float64
	TSB        float64
	RestDays   float64
	EasyTRIMP  float64
	ACRatio    *float64
	Monotony   *float64
	Strain     *float64
	InjuryRisk *float64
}

// LastActivity summarizes the most recent workout (overall or per sport).
type LastActivity struct {
	Sport      string
	DistanceKm *float64
	DurationS  *float64
	AvgHR      *int
	StartTime  time.Time
}

// Metrics is a point-in-time snapshot of everything the MQTT exporter
// publishes. Fields are nil (or zero) when the database has no data yet.
type Metrics struct {
	Load    *TrainingLoadDay // latest day
	TRIMP7d float64          // sum of the last 7 daily TRIMP values

	VO2maxShape   *float64
	MarathonShape *float64
	Race5k        *float64 // Daniels-model predicted seconds
	Race10k       *float64
	RaceHalf      *float64
	RaceMarathon  *float64

	Last        *LastActivity
	LastBySport map[string]LastActivity

	WeekDistanceKm float64
	WeekMovingS    float64
}

// FetchMetrics computes the current snapshot by calling the SQL analytics
// functions. An empty database yields a Metrics with nil fields, not an error.
func (s *Store) FetchMetrics(ctx context.Context, p AthleteParams) (*Metrics, error) {
	m := &Metrics{LastBySport: map[string]LastActivity{}}

	rows, err := s.pool.Query(ctx, `
		SELECT day, trimp, atl, ctl, tsb, ac_ratio, monotony, strain,
		       injury_risk, rest_days, easy_trimp
		FROM training_load($1, $2, $3, $4)
		ORDER BY day DESC LIMIT 7`,
		p.HRMax, p.HRRest, p.Sex, p.TZ)
	if err != nil {
		return nil, fmt.Errorf("training_load: %w", err)
	}
	days, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TrainingLoadDay, error) {
		var d TrainingLoadDay
		err := row.Scan(&d.Day, &d.TRIMP, &d.ATL, &d.CTL, &d.TSB,
			&d.ACRatio, &d.Monotony, &d.Strain, &d.InjuryRisk,
			&d.RestDays, &d.EasyTRIMP)
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("training_load scan: %w", err)
	}
	if len(days) > 0 {
		m.Load = &days[0]
		for _, d := range days {
			m.TRIMP7d += d.TRIMP
		}
	}

	err = s.pool.QueryRow(ctx, `
		SELECT shape FROM vo2max_shape($1, $2, 30, $3)
		ORDER BY day DESC LIMIT 1`,
		p.HRMax, p.Correction, p.TZ).Scan(&m.VO2maxShape)
	if err != nil && err != pgx.ErrNoRows {
		return nil, fmt.Errorf("vo2max_shape: %w", err)
	}

	// marathon_shape returns a scalar even with no data (0), but is only
	// meaningful once a VO2max shape exists.
	if m.VO2maxShape != nil {
		err = s.pool.QueryRow(ctx, `SELECT marathon_shape($1, $2, $3)`,
			p.HRMax, p.Correction, p.TZ).Scan(&m.MarathonShape)
		if err != nil {
			return nil, fmt.Errorf("marathon_shape: %w", err)
		}
	}

	rows, err = s.pool.Query(ctx, `
		SELECT distance_km, daniels FROM race_prognosis_all($1, $2, $3)
		WHERE distance_km IN (5, 10, 21.0975, 42.195) AND daniels IS NOT NULL`,
		p.HRMax, p.Correction, p.TZ)
	if err != nil {
		return nil, fmt.Errorf("race_prognosis_all: %w", err)
	}
	for rows.Next() {
		var dist, secs float64
		if err := rows.Scan(&dist, &secs); err != nil {
			rows.Close()
			return nil, fmt.Errorf("race_prognosis_all scan: %w", err)
		}
		v := secs
		switch dist {
		case 5:
			m.Race5k = &v
		case 10:
			m.Race10k = &v
		case 21.0975:
			m.RaceHalf = &v
		case 42.195:
			m.RaceMarathon = &v
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("race_prognosis_all rows: %w", err)
	}

	var last LastActivity
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(sport, 'unknown'), distance_m / 1000.0,
		       COALESCE(moving_s, elapsed_s), avg_hr, start_time
		FROM activities WHERE start_time IS NOT NULL
		ORDER BY start_time DESC LIMIT 1`).
		Scan(&last.Sport, &last.DistanceKm, &last.DurationS, &last.AvgHR, &last.StartTime)
	switch err {
	case nil:
		m.Last = &last
	case pgx.ErrNoRows:
	default:
		return nil, fmt.Errorf("last activity: %w", err)
	}

	rows, err = s.pool.Query(ctx, `
		SELECT DISTINCT ON (sport) sport, distance_m / 1000.0,
		       COALESCE(moving_s, elapsed_s), avg_hr, start_time
		FROM activities
		WHERE sport IS NOT NULL AND start_time IS NOT NULL
		ORDER BY sport, start_time DESC`)
	if err != nil {
		return nil, fmt.Errorf("last by sport: %w", err)
	}
	for rows.Next() {
		var a LastActivity
		if err := rows.Scan(&a.Sport, &a.DistanceKm, &a.DurationS, &a.AvgHR, &a.StartTime); err != nil {
			rows.Close()
			return nil, fmt.Errorf("last by sport scan: %w", err)
		}
		m.LastBySport[a.Sport] = a
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("last by sport rows: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(sum(distance_m), 0) / 1000.0,
		       COALESCE(sum(COALESCE(moving_s, elapsed_s)), 0)
		FROM activities WHERE start_time >= now() - interval '7 days'`).
		Scan(&m.WeekDistanceKm, &m.WeekMovingS)
	if err != nil {
		return nil, fmt.Errorf("weekly totals: %w", err)
	}

	return m, nil
}
