package mqtt

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

func testExporter() *Exporter {
	return New(Options{BrokerURL: "tcp://unused:1883"}, nil, nil, slog.Default())
}

func TestDiscoveryPayloads(t *testing.T) {
	e := testExporter()
	m := &store.Metrics{LastBySport: map[string]store.LastActivity{
		"running": {Sport: "running", StartTime: time.Now()},
	}}

	sensors := allSensors(m)
	if want := len(staticSensors) + 3; len(sensors) != want {
		t.Fatalf("sensor count = %d, want %d", len(sensors), want)
	}

	seen := map[string]bool{}
	for _, s := range sensors {
		if seen[s.ObjectID] {
			t.Errorf("duplicate object id %q", s.ObjectID)
		}
		seen[s.ObjectID] = true

		topic := e.configTopic(s)
		if !strings.HasPrefix(topic, "homeassistant/sensor/rungap/") || !strings.HasSuffix(topic, "/config") {
			t.Errorf("config topic %q has wrong shape", topic)
		}

		raw, err := e.discoveryPayload(s)
		if err != nil {
			t.Fatalf("discoveryPayload(%s): %v", s.ObjectID, err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("payload for %s is not JSON: %v", s.ObjectID, err)
		}

		if cfg["unique_id"] != s.ObjectID {
			t.Errorf("%s: unique_id = %v", s.ObjectID, cfg["unique_id"])
		}
		if got := cfg["state_topic"]; got != "rungap/state/"+s.Group {
			t.Errorf("%s: state_topic = %v", s.ObjectID, got)
		}
		if got := cfg["value_template"]; got != "{{ value_json."+s.Key+" }}" {
			t.Errorf("%s: value_template = %v", s.ObjectID, got)
		}
		if got := cfg["availability_topic"]; got != "rungap/status" {
			t.Errorf("%s: availability_topic = %v", s.ObjectID, got)
		}
		dev, ok := cfg["device"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing device block", s.ObjectID)
		}
		ids, _ := dev["identifiers"].([]any)
		if len(ids) != 1 || ids[0] != "rungap-webhook" {
			t.Errorf("%s: device identifiers = %v, want [rungap-webhook]", s.ObjectID, ids)
		}
	}

	// Spot-check a per-sport sensor references the nested key.
	raw, err := e.discoveryPayload(sportSensors("running")[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "value_json.running.days_since") {
		t.Errorf("per-sport template missing nested key: %s", raw)
	}
}

func TestSportSlug(t *testing.T) {
	for in, want := range map[string]string{
		"running":         "running",
		"Trail Running":   "trail_running",
		"e-bike (indoor)": "e_bike_indoor",
		"CYCLING":         "cycling",
	} {
		if got := sportSlug(in); got != want {
			t.Errorf("sportSlug(%q) = %q, want %q", in, got, want)
		}
	}
	if got := sportDisplayName("trail_running"); got != "Trail Running" {
		t.Errorf("sportDisplayName = %q", got)
	}
}
