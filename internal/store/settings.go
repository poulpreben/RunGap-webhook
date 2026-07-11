package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Sane bounds for user-supplied body metrics, used by validation to reject
// obvious typos before they reach the database or the SQL analytics.
const (
	minHeightCm = 50
	maxHeightCm = 260
	minWeightKg = 20
	maxWeightKg = 400
)

// ValidateAthleteParams enforces the athlete-parameter rules shared by the
// /admin endpoint, the MQTT command handler, and the exporter config loader.
// It is the single source of truth for these rules (previously inline in
// config.LoadExporter).
func ValidateAthleteParams(p AthleteParams) error {
	if p.HRMax <= 0 || p.HRRest <= 0 {
		return fmt.Errorf("hr_max and hr_rest are required (positive integers)")
	}
	if p.HRRest >= p.HRMax {
		return fmt.Errorf("hr_rest (%d) must be below hr_max (%d)", p.HRRest, p.HRMax)
	}
	if p.Sex != "male" && p.Sex != "female" {
		return fmt.Errorf("sex must be 'male' or 'female', got %q", p.Sex)
	}
	if p.Correction <= 0 {
		return fmt.Errorf("vo2max_correction must be positive, got %v", p.Correction)
	}
	if strings.TrimSpace(p.TZ) == "" {
		return fmt.Errorf("tz is required")
	}
	if _, err := time.LoadLocation(p.TZ); err != nil {
		return fmt.Errorf("tz %q is not a valid timezone: %w", p.TZ, err)
	}
	if p.HeightCm != nil && (*p.HeightCm < minHeightCm || *p.HeightCm > maxHeightCm) {
		return fmt.Errorf("height_cm must be between %d and %d, got %d", minHeightCm, maxHeightCm, *p.HeightCm)
	}
	return nil
}

// GetSettings loads the single settings row. The row is guaranteed to exist by
// schema.sql (placeholder insert), so this errors only on a real DB failure.
func (s *Store) GetSettings(ctx context.Context) (AthleteParams, error) {
	var p AthleteParams
	err := s.pool.QueryRow(ctx, `
		SELECT hr_max, hr_rest, sex, vo2max_correction, tz, height_cm
		FROM settings WHERE id = 1`).
		Scan(&p.HRMax, &p.HRRest, &p.Sex, &p.Correction, &p.TZ, &p.HeightCm)
	if err != nil {
		return AthleteParams{}, fmt.Errorf("get settings: %w", err)
	}
	return p, nil
}

// UpdateSettings validates and upserts the single settings row, marking it as
// seeded so env can no longer overwrite the user's values on a later restart.
func (s *Store) UpdateSettings(ctx context.Context, p AthleteParams) error {
	p.Sex = strings.ToLower(strings.TrimSpace(p.Sex))
	if err := ValidateAthleteParams(p); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO settings (id, hr_max, hr_rest, sex, vo2max_correction, tz, height_cm, seeded, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, TRUE, now())
		ON CONFLICT (id) DO UPDATE SET
			hr_max = EXCLUDED.hr_max, hr_rest = EXCLUDED.hr_rest, sex = EXCLUDED.sex,
			vo2max_correction = EXCLUDED.vo2max_correction, tz = EXCLUDED.tz,
			height_cm = EXCLUDED.height_cm, seeded = TRUE, updated_at = now()`,
		p.HRMax, p.HRRest, p.Sex, p.Correction, p.TZ, p.HeightCm)
	if err != nil {
		return fmt.Errorf("update settings: %w", err)
	}
	return nil
}

// SeedSettingsFromEnv writes env-provided athlete params into the settings row
// exactly once — only while the row is still the untouched placeholder
// (seeded = false). It is a no-op after any /admin or Home Assistant edit, so
// the UI always wins over env on subsequent restarts. Invalid env is rejected.
func (s *Store) SeedSettingsFromEnv(ctx context.Context, p AthleteParams) error {
	p.Sex = strings.ToLower(strings.TrimSpace(p.Sex))
	if err := ValidateAthleteParams(p); err != nil {
		return fmt.Errorf("seed settings from env: %w", err)
	}
	ct, err := s.pool.Exec(ctx, `
		UPDATE settings SET
			hr_max = $1, hr_rest = $2, sex = $3, vo2max_correction = $4,
			tz = $5, height_cm = $6, seeded = TRUE, updated_at = now()
		WHERE id = 1 AND seeded = FALSE`,
		p.HRMax, p.HRRest, p.Sex, p.Correction, p.TZ, p.HeightCm)
	if err != nil {
		return fmt.Errorf("seed settings from env: %w", err)
	}
	_ = ct // rows affected == 0 simply means already seeded; not an error.
	return nil
}

// RecordWeight appends a dated weight reading (kg) to weight_log. Re-recording
// the same instant overwrites it (idempotent). Values are range-checked.
func (s *Store) RecordWeight(ctx context.Context, t time.Time, kg float64) error {
	if kg < minWeightKg || kg > maxWeightKg {
		return fmt.Errorf("weight_kg must be between %d and %d, got %v", minWeightKg, maxWeightKg, kg)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO weight_log (measured_at, weight_kg) VALUES ($1, $2)
		ON CONFLICT (measured_at) DO UPDATE SET weight_kg = EXCLUDED.weight_kg`,
		t.UTC(), kg)
	if err != nil {
		return fmt.Errorf("record weight: %w", err)
	}
	return nil
}

// LatestWeight returns the most recent weight reading and its timestamp, or
// (nil, nil, nil) when no weight has been recorded yet.
func (s *Store) LatestWeight(ctx context.Context) (*float64, *time.Time, error) {
	var kg float64
	var t time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT weight_kg, measured_at FROM weight_log
		ORDER BY measured_at DESC LIMIT 1`).Scan(&kg, &t)
	switch err {
	case nil:
		return &kg, &t, nil
	case pgx.ErrNoRows:
		return nil, nil, nil
	default:
		return nil, nil, fmt.Errorf("latest weight: %w", err)
	}
}
