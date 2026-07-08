package mqtt

import (
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// statePayloads renders the snapshot into one JSON document per state topic
// group. Every key a discovery config references is always present — null
// when the underlying data is missing, which Home Assistant maps to an
// "unknown" sensor state.
func statePayloads(m *store.Metrics, now time.Time) (map[string][]byte, error) {
	groups := map[string]any{
		groupTrainingLoad: trainingLoadState(m.Load),
		groupShape: map[string]any{
			"vo2max":         round(m.VO2maxShape, 2),
			"marathon_shape": round(m.MarathonShape, 0),
			"race_5k":        round(m.Race5k, 0),
			"race_10k":       round(m.Race10k, 0),
			"race_half":      round(m.RaceHalf, 0),
			"race_marathon":  round(m.RaceMarathon, 0),
		},
		groupLastActivity: lastActivityState(m.Last),
		groupWeekly:       weeklyState(m),
		groupLastBySport:  lastBySportState(m.LastBySport, now),
	}

	payloads := make(map[string][]byte, len(groups))
	for group, doc := range groups {
		b, err := json.Marshal(doc)
		if err != nil {
			return nil, fmt.Errorf("marshal %s state: %w", group, err)
		}
		payloads[group] = b
	}
	return payloads, nil
}

func trainingLoadState(d *store.TrainingLoadDay) map[string]any {
	if d == nil {
		return map[string]any{
			"ctl": nil, "atl": nil, "tsb": nil, "ac_ratio": nil,
			"injury_risk": nil, "rest_days": nil, "easy_trimp": nil,
		}
	}
	return map[string]any{
		"ctl":         roundV(d.CTL, 2),
		"atl":         roundV(d.ATL, 2),
		"tsb":         roundV(d.TSB, 2),
		"ac_ratio":    round(d.ACRatio, 3),
		"injury_risk": round(d.InjuryRisk, 3),
		"rest_days":   roundV(d.RestDays, 1),
		"easy_trimp":  roundV(d.EasyTRIMP, 1),
	}
}

func lastActivityState(a *store.LastActivity) map[string]any {
	doc := map[string]any{
		"sport": nil, "distance_km": nil, "duration_s": nil,
		"pace": nil, "avg_hr": nil, "start_time": nil,
	}
	if a == nil {
		return doc
	}
	doc["sport"] = a.Sport
	doc["distance_km"] = round(a.DistanceKm, 3)
	doc["duration_s"] = round(a.DurationS, 0)
	doc["start_time"] = a.StartTime.Format(time.RFC3339)
	if a.AvgHR != nil {
		doc["avg_hr"] = *a.AvgHR
	}
	if p := paceString(a.DistanceKm, a.DurationS); p != "" {
		doc["pace"] = p
	}
	return doc
}

func weeklyState(m *store.Metrics) map[string]any {
	doc := map[string]any{
		"distance_km": roundV(m.WeekDistanceKm, 2),
		"moving_s":    roundV(m.WeekMovingS, 0),
		"trimp":       roundV(m.TRIMP7d, 1),
		"monotony":    nil,
		"strain":      nil,
	}
	if m.Load != nil {
		doc["monotony"] = round(m.Load.Monotony, 3)
		doc["strain"] = round(m.Load.Strain, 1)
	}
	return doc
}

func lastBySportState(bySport map[string]store.LastActivity, now time.Time) map[string]any {
	doc := make(map[string]any, len(bySport))
	for sport, a := range bySport {
		doc[sportSlug(sport)] = map[string]any{
			"start_time":  a.StartTime.Format(time.RFC3339),
			"days_since":  math.Round(now.Sub(a.StartTime).Hours()/24*10) / 10,
			"distance_km": round(a.DistanceKm, 3),
		}
	}
	return doc
}

// paceString formats average pace as "m:ss" min/km, or "" when undefined.
func paceString(distanceKm, durationS *float64) string {
	if distanceKm == nil || durationS == nil || *distanceKm < 0.1 || *durationS <= 0 {
		return ""
	}
	secPerKm := *durationS / *distanceKm
	total := int(math.Round(secPerKm))
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// round rounds a nullable float to the given decimals, preserving nil (which
// marshals to JSON null).
func round(v *float64, decimals int) any {
	if v == nil {
		return nil
	}
	return roundV(*v, decimals)
}

func roundV(v float64, decimals int) float64 {
	p := math.Pow10(decimals)
	return math.Round(v*p) / p
}
