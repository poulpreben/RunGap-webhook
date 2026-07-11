package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestValidateAthleteParams(t *testing.T) {
	valid := AthleteParams{HRMax: 185, HRRest: 50, Sex: "male", Correction: 1.0, TZ: "Europe/Copenhagen"}

	cases := []struct {
		name    string
		mutate  func(*AthleteParams)
		wantErr bool
	}{
		{"valid", func(*AthleteParams) {}, false},
		{"valid with height", func(p *AthleteParams) { p.HeightCm = ptr(180) }, false},
		{"female", func(p *AthleteParams) { p.Sex = "female" }, false},
		{"zero hr_max", func(p *AthleteParams) { p.HRMax = 0 }, true},
		{"zero hr_rest", func(p *AthleteParams) { p.HRRest = 0 }, true},
		{"rest >= max", func(p *AthleteParams) { p.HRRest = 185 }, true},
		{"bad sex", func(p *AthleteParams) { p.Sex = "other" }, true},
		{"zero correction", func(p *AthleteParams) { p.Correction = 0 }, true},
		{"negative correction", func(p *AthleteParams) { p.Correction = -1 }, true},
		{"empty tz", func(p *AthleteParams) { p.TZ = "" }, true},
		{"bad tz", func(p *AthleteParams) { p.TZ = "Mars/Phobos" }, true},
		{"height too small", func(p *AthleteParams) { p.HeightCm = ptr(10) }, true},
		{"height too large", func(p *AthleteParams) { p.HeightCm = ptr(400) }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.mutate(&p)
			err := ValidateAthleteParams(p)
			if tc.wantErr != (err != nil) {
				t.Errorf("ValidateAthleteParams(%+v) err = %v, wantErr = %v", p, err, tc.wantErr)
			}
		})
	}
}

// TestSettingsRoundTrip exercises the settings/weight accessors against a real
// TimescaleDB. It is skipped unless TEST_DATABASE_URL points at one; the schema
// is applied fresh via Migrate.
func TestSettingsRoundTrip(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to a TimescaleDB DSN to run store integration tests")
	}
	ctx := context.Background()
	s, err := New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// Seeding writes once, then is a no-op after a customising edit.
	seed := AthleteParams{HRMax: 200, HRRest: 40, Sex: "female", Correction: 1.1, TZ: "Europe/Oslo"}
	if err := s.SeedSettingsFromEnv(ctx, seed); err != nil {
		t.Fatalf("seed: %v", err)
	}

	want := AthleteParams{HRMax: 190, HRRest: 48, Sex: "male", Correction: 1.0, TZ: "Europe/Copenhagen", HeightCm: ptr(178)}
	if err := s.UpdateSettings(ctx, want); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.HRMax != want.HRMax || got.HRRest != want.HRRest || got.Sex != want.Sex ||
		got.Correction != want.Correction || got.TZ != want.TZ ||
		got.HeightCm == nil || *got.HeightCm != *want.HeightCm {
		t.Errorf("round trip: got %+v, want %+v", got, want)
	}

	// Seeding again must not overwrite the edit (seeded is now true).
	if err := s.SeedSettingsFromEnv(ctx, seed); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	if got, _ := s.GetSettings(ctx); got.HRMax != want.HRMax {
		t.Errorf("seed overwrote edited settings: hr_max = %d", got.HRMax)
	}

	// Weight series: latest wins, and rejects out-of-range.
	t0 := time.Now().UTC().Truncate(time.Second)
	if err := s.RecordWeight(ctx, t0.Add(-24*time.Hour), 74.0); err != nil {
		t.Fatalf("record weight 1: %v", err)
	}
	if err := s.RecordWeight(ctx, t0, 73.2); err != nil {
		t.Fatalf("record weight 2: %v", err)
	}
	if err := s.RecordWeight(ctx, t0, 5); err == nil {
		t.Error("expected out-of-range weight to be rejected")
	}
	kg, at, err := s.LatestWeight(ctx)
	if err != nil {
		t.Fatalf("latest weight: %v", err)
	}
	if kg == nil || *kg != 73.2 || at == nil || !at.Equal(t0) {
		t.Errorf("latest weight = %v @ %v, want 73.2 @ %v", kg, at, t0)
	}
}
