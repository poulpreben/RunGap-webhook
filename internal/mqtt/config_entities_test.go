package mqtt

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestConfigEntityDiscovery(t *testing.T) {
	e := testExporter()
	byField := map[string]cfgEntity{}
	for _, en := range configEntities {
		byField[en.Field] = en
	}

	// number entity carries min/max/step and a command topic.
	hrMax := byField["hr_max"]
	raw, err := e.cfgDiscoveryPayload(hrMax)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("payload not JSON: %v", err)
	}
	if cfg["command_topic"] != "rungap/config/hr_max/set" {
		t.Errorf("command_topic = %v", cfg["command_topic"])
	}
	if cfg["state_topic"] != "rungap/state/config" {
		t.Errorf("state_topic = %v", cfg["state_topic"])
	}
	if cfg["value_template"] != "{{ value_json.hr_max }}" {
		t.Errorf("value_template = %v", cfg["value_template"])
	}
	for _, k := range []string{"min", "max", "step"} {
		if _, ok := cfg[k]; !ok {
			t.Errorf("number entity missing %q", k)
		}
	}
	if topic := e.cfgConfigTopic(hrMax); !strings.HasPrefix(topic, "homeassistant/number/rungap/") {
		t.Errorf("number config topic = %q", topic)
	}

	// select entity carries options.
	raw, _ = e.cfgDiscoveryPayload(byField["sex"])
	_ = json.Unmarshal(raw, &cfg)
	opts, _ := cfg["options"].([]any)
	if len(opts) != 2 {
		t.Errorf("sex options = %v", cfg["options"])
	}
	if topic := e.cfgConfigTopic(byField["sex"]); !strings.HasPrefix(topic, "homeassistant/select/rungap/") {
		t.Errorf("select config topic = %q", topic)
	}

	// All entities share the single RunGap device.
	dev, _ := cfg["device"].(map[string]any)
	ids, _ := dev["identifiers"].([]any)
	if len(ids) != 1 || ids[0] != "rungap-webhook" {
		t.Errorf("device identifiers = %v", ids)
	}
}

func TestFieldFromCommandTopic(t *testing.T) {
	for topic, want := range map[string]string{
		"rungap/config/hr_max/set":    "hr_max",
		"rungap/config/tz/set":        "tz",
		"rungap/config/height_cm/set": "height_cm",
	} {
		if got := fieldFromCommandTopic(topic); got != want {
			t.Errorf("fieldFromCommandTopic(%q) = %q, want %q", topic, got, want)
		}
	}
}

func TestHandleConfigCommand(t *testing.T) {
	ctx := context.Background()

	t.Run("valid static param persists and republishes", func(t *testing.T) {
		fs := newFakeSettings()
		e, pub, _ := newTestExporterWithSettings(&fakeFetcher{}, fs)
		e.handleConfigCommand(ctx, "hr_max", "190")
		if fs.p.HRMax != 190 {
			t.Errorf("hr_max = %d, want 190", fs.p.HRMax)
		}
		if pub.byTopic["rungap/state/config"] == nil {
			t.Error("expected config state republish")
		}
	})

	t.Run("invalid value is dropped", func(t *testing.T) {
		fs := newFakeSettings() // hr_max 185
		e, _, _ := newTestExporterWithSettings(&fakeFetcher{}, fs)
		e.handleConfigCommand(ctx, "hr_rest", "300") // >= hr_max → invalid
		if fs.p.HRRest != 50 {
			t.Errorf("hr_rest changed to %d on invalid command", fs.p.HRRest)
		}
	})

	t.Run("weight command records a reading", func(t *testing.T) {
		fs := newFakeSettings()
		e, pub, _ := newTestExporterWithSettings(&fakeFetcher{}, fs)
		e.handleConfigCommand(ctx, "weight", "72.4")
		if fs.weightKg == nil || *fs.weightKg != 72.4 {
			t.Errorf("weight = %v, want 72.4", fs.weightKg)
		}
		if pub.byTopic["rungap/state/config"] == nil {
			t.Error("expected config state republish after weight")
		}
	})

	t.Run("bmi derived in config state", func(t *testing.T) {
		fs := newFakeSettings()
		h := 180
		fs.p.HeightCm = &h
		e, _, _ := newTestExporterWithSettings(&fakeFetcher{}, fs)
		e.handleConfigCommand(ctx, "weight", "81.0") // BMI = 81 / 1.8^2 = 25.0
		raw, err := e.configState(ctx, fs.p)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		if got, ok := doc["bmi"].(float64); !ok || got != 25.0 {
			t.Errorf("bmi = %v, want 25.0", doc["bmi"])
		}
	})

	t.Run("unknown field is ignored", func(t *testing.T) {
		fs := newFakeSettings()
		e, _, _ := newTestExporterWithSettings(&fakeFetcher{}, fs)
		e.handleConfigCommand(ctx, "nonsense", "1") // must not panic or persist
	})
}

func TestBMIValue(t *testing.T) {
	kg := 80.0
	h := 200
	if got := bmiValue(&kg, &h); got != 20.0 {
		t.Errorf("bmiValue = %v, want 20.0", got)
	}
	if got := bmiValue(nil, &h); got != nil {
		t.Errorf("bmiValue(nil weight) = %v, want nil", got)
	}
	if got := bmiValue(&kg, nil); got != nil {
		t.Errorf("bmiValue(nil height) = %v, want nil", got)
	}
}
