package mqtt

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

func fp(v float64) *float64 { return &v }
func ip(v int) *int         { return &v }

func TestStatePayloadsFull(t *testing.T) {
	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	start := now.Add(-36 * time.Hour) // 1.5 days ago
	m := &store.Metrics{
		Load: &store.TrainingLoadDay{
			CTL: 45.678, ATL: 60.123, TSB: -14.445,
			ACRatio: fp(1.3161), Monotony: fp(0.71), Strain: fp(890.4),
			RestDays: 3.2, EasyTRIMP: 12.6,
		},
		TRIMP7d:       420.9,
		VO2maxShape:   fp(52.34),
		MarathonShape: fp(63),
		Race5k:        fp(1234.6),
		RaceMarathon:  fp(12345.4),
		Last: &store.LastActivity{
			Sport: "running", DistanceKm: fp(10), DurationS: fp(3240),
			AvgHR: ip(152), StartTime: start,
		},
		LastBySport: map[string]store.LastActivity{
			"running":       {Sport: "running", DistanceKm: fp(10), StartTime: start},
			"Trail Running": {Sport: "Trail Running", DistanceKm: fp(21.1), StartTime: now.Add(-96 * time.Hour)},
		},
		WeekDistanceKm: 54.32,
		WeekMovingS:    18000,
	}

	payloads, err := statePayloads(m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 5 {
		t.Fatalf("got %d groups, want 5", len(payloads))
	}

	var load map[string]any
	if err := json.Unmarshal(payloads[groupTrainingLoad], &load); err != nil {
		t.Fatal(err)
	}
	if load["ctl"] != 45.68 || load["ac_ratio"] != 1.316 {
		t.Errorf("training_load rounding: ctl=%v ac_ratio=%v", load["ctl"], load["ac_ratio"])
	}

	var shape map[string]any
	if err := json.Unmarshal(payloads[groupShape], &shape); err != nil {
		t.Fatal(err)
	}
	if shape["race_5k"] != 1235.0 {
		t.Errorf("race_5k = %v, want 1235", shape["race_5k"])
	}
	if shape["race_10k"] != nil || shape["race_half"] != nil {
		t.Errorf("missing races should be null: 10k=%v half=%v", shape["race_10k"], shape["race_half"])
	}

	var last map[string]any
	if err := json.Unmarshal(payloads[groupLastActivity], &last); err != nil {
		t.Fatal(err)
	}
	if last["pace"] != "5:24" {
		t.Errorf("pace = %v, want 5:24", last["pace"])
	}
	if last["start_time"] != start.Format(time.RFC3339) {
		t.Errorf("start_time = %v", last["start_time"])
	}

	var bySport map[string]map[string]any
	if err := json.Unmarshal(payloads[groupLastBySport], &bySport); err != nil {
		t.Fatal(err)
	}
	if bySport["running"]["days_since"] != 1.5 {
		t.Errorf("running days_since = %v, want 1.5", bySport["running"]["days_since"])
	}
	if bySport["trail_running"]["days_since"] != 4.0 {
		t.Errorf("trail_running days_since = %v, want 4", bySport["trail_running"]["days_since"])
	}

	var weekly map[string]any
	if err := json.Unmarshal(payloads[groupWeekly], &weekly); err != nil {
		t.Fatal(err)
	}
	if weekly["trimp"] != 420.9 || weekly["monotony"] != 0.71 {
		t.Errorf("weekly: trimp=%v monotony=%v", weekly["trimp"], weekly["monotony"])
	}
}

func TestStatePayloadsEmptyDB(t *testing.T) {
	payloads, err := statePayloads(&store.Metrics{LastBySport: map[string]store.LastActivity{}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	var load map[string]any
	if err := json.Unmarshal(payloads[groupTrainingLoad], &load); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ctl", "atl", "tsb", "ac_ratio", "injury_risk", "rest_days", "easy_trimp"} {
		v, present := load[key]
		if !present || v != nil {
			t.Errorf("empty-db training_load[%s] = %v (present=%v), want explicit null", key, v, present)
		}
	}

	var last map[string]any
	if err := json.Unmarshal(payloads[groupLastActivity], &last); err != nil {
		t.Fatal(err)
	}
	if last["sport"] != nil || last["pace"] != nil {
		t.Errorf("empty-db last_activity should be all null: %v", last)
	}

	if string(payloads[groupLastBySport]) != "{}" {
		t.Errorf("empty-db last_by_sport = %s, want {}", payloads[groupLastBySport])
	}
}

func TestPaceString(t *testing.T) {
	if p := paceString(fp(10), fp(3240)); p != "5:24" {
		t.Errorf("pace = %q, want 5:24", p)
	}
	if p := paceString(fp(0.05), fp(60)); p != "" {
		t.Errorf("tiny distance should give no pace, got %q", p)
	}
	if p := paceString(nil, fp(60)); p != "" {
		t.Errorf("nil distance should give no pace, got %q", p)
	}
}
