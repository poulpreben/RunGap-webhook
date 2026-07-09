// Package mqtt publishes RunGap training metrics to an MQTT broker using
// Home Assistant's MQTT discovery protocol, so all sensors appear
// automatically as one "RunGap" device.
package mqtt

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// State topic group names; each maps to one retained JSON state topic
// <prefix>/state/<group>.
const (
	groupTrainingLoad = "training_load"
	groupShape        = "shape"
	groupLastActivity = "last_activity"
	groupWeekly       = "weekly"
	groupLastBySport  = "last_by_sport"
)

// sensor describes one Home Assistant entity. Key is the JSON path inside the
// group's state payload (dot-separated for nested objects).
type sensor struct {
	ObjectID    string
	Name        string
	Group       string
	Key         string
	DeviceClass string
	StateClass  string
	Unit        string
	Icon        string
	Precision   int // suggested_display_precision; -1 = unset
}

var staticSensors = []sensor{
	{ObjectID: "rungap_ctl", Name: "Fitness (CTL)", Group: groupTrainingLoad, Key: "ctl", StateClass: "measurement", Unit: "TRIMP", Icon: "mdi:chart-bell-curve-cumulative", Precision: 1},
	{ObjectID: "rungap_atl", Name: "Fatigue (ATL)", Group: groupTrainingLoad, Key: "atl", StateClass: "measurement", Unit: "TRIMP", Icon: "mdi:chart-line-variant", Precision: 1},
	{ObjectID: "rungap_tsb", Name: "Form (TSB)", Group: groupTrainingLoad, Key: "tsb", StateClass: "measurement", Unit: "TRIMP", Icon: "mdi:scale-balance", Precision: 1},
	{ObjectID: "rungap_ac_ratio", Name: "Acute:Chronic Ratio", Group: groupTrainingLoad, Key: "ac_ratio", StateClass: "measurement", Icon: "mdi:division", Precision: 2},
	{ObjectID: "rungap_injury_risk", Name: "Injury Risk", Group: groupTrainingLoad, Key: "injury_risk", StateClass: "measurement", Unit: "x", Icon: "mdi:alert-outline", Precision: 2},
	{ObjectID: "rungap_rest_days", Name: "Rest Days Needed", Group: groupTrainingLoad, Key: "rest_days", StateClass: "measurement", Unit: "d", Icon: "mdi:sleep", Precision: 1},
	{ObjectID: "rungap_easy_trimp", Name: "Easy TRIMP Budget", Group: groupTrainingLoad, Key: "easy_trimp", StateClass: "measurement", Unit: "TRIMP", Icon: "mdi:battery-charging", Precision: 0},

	{ObjectID: "rungap_vo2max", Name: "VO2max Shape", Group: groupShape, Key: "vo2max", StateClass: "measurement", Unit: "mL/kg/min", Icon: "mdi:heart-pulse", Precision: 1},
	{ObjectID: "rungap_marathon_shape", Name: "Marathon Shape", Group: groupShape, Key: "marathon_shape", StateClass: "measurement", Unit: "%", Icon: "mdi:run", Precision: 0},
	{ObjectID: "rungap_race_5k", Name: "Predicted 5 km", Group: groupShape, Key: "race_5k", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer-outline", Precision: 0},
	{ObjectID: "rungap_race_10k", Name: "Predicted 10 km", Group: groupShape, Key: "race_10k", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer-outline", Precision: 0},
	{ObjectID: "rungap_race_half", Name: "Predicted Half Marathon", Group: groupShape, Key: "race_half", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer-outline", Precision: 0},
	{ObjectID: "rungap_race_marathon", Name: "Predicted Marathon", Group: groupShape, Key: "race_marathon", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer-outline", Precision: 0},

	{ObjectID: "rungap_last_sport", Name: "Last Activity Sport", Group: groupLastActivity, Key: "sport", Icon: "mdi:run-fast", Precision: -1},
	{ObjectID: "rungap_last_distance", Name: "Last Activity Distance", Group: groupLastActivity, Key: "distance_km", DeviceClass: "distance", StateClass: "measurement", Unit: "km", Icon: "mdi:map-marker-distance", Precision: 2},
	{ObjectID: "rungap_last_duration", Name: "Last Activity Duration", Group: groupLastActivity, Key: "duration_s", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer", Precision: 0},
	{ObjectID: "rungap_last_pace", Name: "Last Activity Avg Pace", Group: groupLastActivity, Key: "pace", Unit: "min/km", Icon: "mdi:speedometer", Precision: -1},
	{ObjectID: "rungap_last_hr", Name: "Last Activity Avg HR", Group: groupLastActivity, Key: "avg_hr", StateClass: "measurement", Unit: "bpm", Icon: "mdi:heart-pulse", Precision: 0},
	{ObjectID: "rungap_last_start", Name: "Last Activity Time", Group: groupLastActivity, Key: "start_time", DeviceClass: "timestamp", Icon: "mdi:clock-outline", Precision: -1},

	{ObjectID: "rungap_week_distance", Name: "7-Day Distance", Group: groupWeekly, Key: "distance_km", DeviceClass: "distance", StateClass: "measurement", Unit: "km", Icon: "mdi:map-marker-distance", Precision: 1},
	{ObjectID: "rungap_week_duration", Name: "7-Day Moving Time", Group: groupWeekly, Key: "moving_s", DeviceClass: "duration", StateClass: "measurement", Unit: "s", Icon: "mdi:timer", Precision: 0},
	{ObjectID: "rungap_week_trimp", Name: "7-Day TRIMP", Group: groupWeekly, Key: "trimp", StateClass: "measurement", Unit: "TRIMP", Icon: "mdi:fire", Precision: 0},
	{ObjectID: "rungap_monotony", Name: "Training Monotony", Group: groupWeekly, Key: "monotony", StateClass: "measurement", Icon: "mdi:sine-wave", Precision: 2},
	{ObjectID: "rungap_strain", Name: "Training Strain", Group: groupWeekly, Key: "strain", StateClass: "measurement", Icon: "mdi:weight-lifter", Precision: 0},
}

// sportSensors returns the three per-sport nudge sensors for one sport slug.
func sportSensors(slug string) []sensor {
	display := sportDisplayName(slug)
	return []sensor{
		{ObjectID: "rungap_last_" + slug + "_start", Name: "Last " + display + " Time", Group: groupLastBySport, Key: slug + ".start_time", DeviceClass: "timestamp", Icon: "mdi:clock-outline", Precision: -1},
		{ObjectID: "rungap_last_" + slug + "_days_since", Name: "Days Since " + display, Group: groupLastBySport, Key: slug + ".days_since", StateClass: "measurement", Unit: "d", Icon: "mdi:calendar-clock", Precision: 1},
		{ObjectID: "rungap_last_" + slug + "_distance", Name: "Last " + display + " Distance", Group: groupLastBySport, Key: slug + ".distance_km", DeviceClass: "distance", StateClass: "measurement", Unit: "km", Icon: "mdi:map-marker-distance", Precision: 2},
	}
}

// allSensors returns the static sensors plus the dynamic per-sport ones for
// every sport present in the snapshot, in stable order.
func allSensors(m *store.Metrics) []sensor {
	sensors := append([]sensor(nil), staticSensors...)
	if m == nil {
		return sensors
	}
	slugs := make([]string, 0, len(m.LastBySport))
	for sport := range m.LastBySport {
		slugs = append(slugs, sportSlug(sport))
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		sensors = append(sensors, sportSensors(slug)...)
	}
	return sensors
}

// sportSlug sanitizes a FIT sport name into a JSON/entity-safe slug:
// lowercase, non-alphanumerics collapsed to single underscores.
func sportSlug(sport string) string {
	var b strings.Builder
	prevUnderscore := true // trims leading separators
	for _, r := range strings.ToLower(sport) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			prevUnderscore = false
		default:
			if !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	return strings.TrimSuffix(b.String(), "_")
}

func sportDisplayName(slug string) string {
	words := strings.Split(slug, "_")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// deviceBlock is the Home Assistant device all RunGap entities share, so they
// group under one "RunGap" device regardless of platform (sensor/number/…).
func deviceBlock() map[string]any {
	return map[string]any{
		"identifiers":  []string{"rungap-webhook"},
		"name":         "RunGap",
		"manufacturer": "rungap-webhook",
		"model":        "MQTT exporter",
	}
}

func (e *Exporter) configTopic(s sensor) string {
	return fmt.Sprintf("%s/sensor/rungap/%s/config", e.opts.DiscoveryPrefix, s.ObjectID)
}

func (e *Exporter) stateTopic(group string) string {
	return e.opts.TopicPrefix + "/state/" + group
}

func (e *Exporter) availabilityTopic() string {
	return e.opts.TopicPrefix + "/status"
}

// discoveryPayload renders the Home Assistant MQTT discovery config for one
// sensor. All sensors share one device block so HA groups them as a single
// "RunGap" device.
func (e *Exporter) discoveryPayload(s sensor) ([]byte, error) {
	cfg := map[string]any{
		"unique_id":             s.ObjectID,
		"object_id":             s.ObjectID,
		"name":                  s.Name,
		"state_topic":           e.stateTopic(s.Group),
		"value_template":        "{{ value_json." + s.Key + " }}",
		"availability_topic":    e.availabilityTopic(),
		"payload_available":     "online",
		"payload_not_available": "offline",
		"device":                deviceBlock(),
	}
	if s.DeviceClass != "" {
		cfg["device_class"] = s.DeviceClass
	}
	if s.StateClass != "" {
		cfg["state_class"] = s.StateClass
	}
	if s.Unit != "" {
		cfg["unit_of_measurement"] = s.Unit
	}
	if s.Icon != "" {
		cfg["icon"] = s.Icon
	}
	if s.Precision >= 0 {
		cfg["suggested_display_precision"] = s.Precision
	}
	return json.Marshal(cfg)
}
