package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// The editable settings are exposed to Home Assistant as writable discovery
// entities (number/select/text) on the same "RunGap" device. HA renders proper
// controls; a change is published to the entity's command topic, which the
// exporter validates and writes back to the settings table (or weight_log). All
// current values share one retained state document at <prefix>/state/config,
// alongside a read-only derived BMI value.
const groupConfig = "config"

// cfgEntity describes one writable Home Assistant config entity. Field is the
// logical key used both in the state document and in the command topic.
type cfgEntity struct {
	Platform string // "number", "select", or "text"
	ObjectID string
	Name     string
	Field    string
	Unit     string
	Icon     string
	Min      float64  // number only
	Max      float64  // number only
	Step     float64  // number only
	Options  []string // select only
}

var configEntities = []cfgEntity{
	{Platform: "number", ObjectID: "rungap_cfg_hr_max", Name: "Max heart rate", Field: "hr_max", Unit: "bpm", Icon: "mdi:heart-pulse", Min: 100, Max: 240, Step: 1},
	{Platform: "number", ObjectID: "rungap_cfg_hr_rest", Name: "Resting heart rate", Field: "hr_rest", Unit: "bpm", Icon: "mdi:heart", Min: 30, Max: 120, Step: 1},
	{Platform: "number", ObjectID: "rungap_cfg_height", Name: "Height", Field: "height_cm", Unit: "cm", Icon: "mdi:human-male-height", Min: 50, Max: 260, Step: 1},
	{Platform: "number", ObjectID: "rungap_cfg_vo2max_correction", Name: "VO2max correction", Field: "vo2max_correction", Icon: "mdi:tune", Min: 0.5, Max: 1.5, Step: 0.01},
	{Platform: "number", ObjectID: "rungap_cfg_weight", Name: "Weight", Field: "weight", Unit: "kg", Icon: "mdi:scale-bathroom", Min: 20, Max: 400, Step: 0.1},
	{Platform: "select", ObjectID: "rungap_cfg_sex", Name: "Sex", Field: "sex", Icon: "mdi:human", Options: []string{"male", "female"}},
	{Platform: "text", ObjectID: "rungap_cfg_tz", Name: "Timezone", Field: "tz", Icon: "mdi:map-clock"},
}

// bmiSensor is a read-only derived value published in the same config document.
var bmiSensor = sensor{
	ObjectID: "rungap_bmi", Name: "BMI", Group: groupConfig, Key: "bmi",
	StateClass: "measurement", Unit: "kg/m²", Icon: "mdi:human", Precision: 1,
}

func (e *Exporter) cfgConfigTopic(en cfgEntity) string {
	return fmt.Sprintf("%s/%s/rungap/%s/config", e.opts.DiscoveryPrefix, en.Platform, en.ObjectID)
}

func (e *Exporter) cfgCommandTopic(field string) string {
	return e.opts.TopicPrefix + "/config/" + field + "/set"
}

// cfgCommandFilter is the wildcard the exporter subscribes to for all config
// commands: <prefix>/config/+/set.
func (e *Exporter) cfgCommandFilter() string {
	return e.opts.TopicPrefix + "/config/+/set"
}

// fieldFromCommandTopic extracts the logical field from <prefix>/config/<field>/set.
func fieldFromCommandTopic(topic string) string {
	parts := strings.Split(topic, "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2]
}

// cfgDiscoveryPayload renders the HA discovery config for one writable entity.
func (e *Exporter) cfgDiscoveryPayload(en cfgEntity) ([]byte, error) {
	cfg := map[string]any{
		"unique_id":             en.ObjectID,
		"object_id":             en.ObjectID,
		"name":                  en.Name,
		"state_topic":           e.stateTopic(groupConfig),
		"value_template":        "{{ value_json." + en.Field + " }}",
		"command_topic":         e.cfgCommandTopic(en.Field),
		"availability_topic":    e.availabilityTopic(),
		"payload_available":     "online",
		"payload_not_available": "offline",
		"entity_category":       "config",
		"device":                deviceBlock(),
	}
	if en.Icon != "" {
		cfg["icon"] = en.Icon
	}
	if en.Unit != "" {
		cfg["unit_of_measurement"] = en.Unit
	}
	switch en.Platform {
	case "number":
		cfg["min"] = en.Min
		cfg["max"] = en.Max
		cfg["step"] = en.Step
		cfg["mode"] = "box"
	case "select":
		cfg["options"] = en.Options
	case "text":
		// nothing extra
	}
	return json.Marshal(cfg)
}

// configState builds the retained state document shared by all config entities
// and the BMI sensor: every current value plus derived BMI (null when unknown).
func (e *Exporter) configState(ctx context.Context, p store.AthleteParams) ([]byte, error) {
	kg, _, err := e.settings.LatestWeight(ctx)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{
		"hr_max":            p.HRMax,
		"hr_rest":           p.HRRest,
		"sex":               p.Sex,
		"vo2max_correction": p.Correction,
		"tz":                p.TZ,
		"height_cm":         nil,
		"weight":            nil,
		"bmi":               bmiValue(kg, p.HeightCm),
	}
	if p.HeightCm != nil {
		doc["height_cm"] = *p.HeightCm
	}
	if kg != nil {
		doc["weight"] = roundV(*kg, 1)
	}
	return json.Marshal(doc)
}

// bmiValue derives BMI from a weight (kg) and height (cm); nil when either is
// missing, matching the weight_bmi SQL view.
func bmiValue(kg *float64, heightCm *int) any {
	if kg == nil || heightCm == nil || *heightCm <= 0 {
		return nil
	}
	h := float64(*heightCm) / 100.0
	return math.Round(*kg/(h*h)*10) / 10
}

// handleConfigCommand applies one HA command: it mutates the addressed field and
// persists it (settings upsert, or a new weight reading), then republishes the
// config state so HA reflects the accepted value. Invalid input is logged and
// dropped, leaving the stored value unchanged.
func (e *Exporter) handleConfigCommand(ctx context.Context, field, payload string) {
	payload = strings.TrimSpace(payload)

	if field == "weight" {
		kg, err := strconv.ParseFloat(payload, 64)
		if err != nil {
			e.log.Warn("ignoring bad weight command", "payload", payload, "err", err)
			return
		}
		if err := e.settings.RecordWeight(ctx, e.now(), kg); err != nil {
			e.log.Warn("ignoring invalid weight command", "err", err)
			return
		}
		e.publishConfigState(ctx)
		return
	}

	p, err := e.settings.GetSettings(ctx)
	if err != nil {
		e.log.Error("config command: load settings", "err", err)
		return
	}
	switch field {
	case "hr_max":
		p.HRMax, err = strconv.Atoi(payload)
	case "hr_rest":
		p.HRRest, err = strconv.Atoi(payload)
	case "height_cm":
		var n int
		n, err = strconv.Atoi(payload)
		p.HeightCm = &n
	case "vo2max_correction":
		p.Correction, err = strconv.ParseFloat(payload, 64)
	case "sex":
		p.Sex = payload
	case "tz":
		p.TZ = payload
	default:
		e.log.Warn("ignoring unknown config command", "field", field)
		return
	}
	if err != nil {
		e.log.Warn("ignoring bad config command", "field", field, "payload", payload, "err", err)
		return
	}
	if err := e.settings.UpdateSettings(ctx, p); err != nil {
		e.log.Warn("ignoring invalid config command", "field", field, "err", err)
		return
	}
	e.publishConfigState(ctx)
}

// publishConfigState fetches current settings and republishes the retained
// config state document. Best-effort; errors are logged.
func (e *Exporter) publishConfigState(ctx context.Context) {
	p, err := e.settings.GetSettings(ctx)
	if err != nil {
		e.log.Error("publish config state: load settings", "err", err)
		return
	}
	payload, err := e.configState(ctx, p)
	if err != nil {
		e.log.Error("publish config state: render", "err", err)
		return
	}
	if err := e.pub.publish(e.stateTopic(groupConfig), 1, true, payload); err != nil {
		e.logPublishErr("state config", err)
	}
}
