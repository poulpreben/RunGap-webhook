package mqtt

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

type fakePublisher struct {
	mu      sync.Mutex
	topics  []string
	byTopic map[string][]byte
}

func (f *fakePublisher) publish(topic string, qos byte, retained bool, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !retained {
		return errors.New("all exporter publishes must be retained")
	}
	if f.byTopic == nil {
		f.byTopic = map[string][]byte{}
	}
	f.topics = append(f.topics, topic)
	f.byTopic[topic] = payload
	return nil
}

func (f *fakePublisher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.topics)
}

type fakeFetcher struct {
	m   *store.Metrics
	err error
}

func (f *fakeFetcher) FetchMetrics(context.Context, store.AthleteParams) (*store.Metrics, error) {
	return f.m, f.err
}

// fakeSettings is an in-memory Settings implementation for exporter tests.
type fakeSettings struct {
	mu       sync.Mutex
	p        store.AthleteParams
	weightKg *float64
	weightAt *time.Time
	getErr   error
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{p: store.AthleteParams{
		HRMax: 185, HRRest: 50, Sex: "male", Correction: 1.0, TZ: "Europe/Copenhagen",
	}}
}

func (f *fakeSettings) GetSettings(context.Context) (store.AthleteParams, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.p, f.getErr
}

func (f *fakeSettings) UpdateSettings(_ context.Context, p store.AthleteParams) error {
	if err := store.ValidateAthleteParams(p); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.p = p
	return nil
}

func (f *fakeSettings) RecordWeight(_ context.Context, t time.Time, kg float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.weightKg, f.weightAt = &kg, &t
	return nil
}

func (f *fakeSettings) LatestWeight(context.Context) (*float64, *time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.weightKg, f.weightAt, nil
}

func newTestExporter(fetch MetricsFetcher) (*Exporter, *fakePublisher) {
	e, pub, _ := newTestExporterWithSettings(fetch, newFakeSettings())
	return e, pub
}

func newTestExporterWithSettings(fetch MetricsFetcher, settings Settings) (*Exporter, *fakePublisher, *Exporter) {
	e := New(Options{BrokerURL: "tcp://unused:1883", Debounce: 20 * time.Millisecond},
		fetch, settings, slog.Default())
	pub := &fakePublisher{}
	e.pub = pub
	return e, pub, e
}

// discoveryCount is the number of retained discovery configs published for a
// snapshot: metric sensors (static + per-sport) + writable config entities + BMI.
func discoveryCount(m *store.Metrics) int {
	return len(allSensors(m)) + len(configEntities) + 1
}

// batchCount is the total retained messages in one publishAll: discovery +
// availability + metric state groups (5) + the config state document (1).
func batchCount(m *store.Metrics) int {
	return discoveryCount(m) + 1 + 5 + 1
}

func TestPublishAllOrderAndCoverage(t *testing.T) {
	m := &store.Metrics{LastBySport: map[string]store.LastActivity{
		"running": {Sport: "running", StartTime: time.Now()},
	}}
	e, pub := newTestExporter(&fakeFetcher{m: m})

	e.publishAll(context.Background())

	wantSensors := discoveryCount(m)
	wantTotal := batchCount(m) // discovery + availability + 5 metric states + config state
	if pub.count() != wantTotal {
		t.Fatalf("published %d messages, want %d", pub.count(), wantTotal)
	}

	// Discovery configs come first, then availability, then states — so HA
	// knows the entities before their states arrive.
	for i, topic := range pub.topics {
		switch {
		case i < wantSensors:
			if !strings.HasSuffix(topic, "/config") {
				t.Fatalf("message %d = %q, want discovery config", i, topic)
			}
		case i == wantSensors:
			if topic != "rungap/status" {
				t.Fatalf("message %d = %q, want availability", i, topic)
			}
		default:
			if !strings.HasPrefix(topic, "rungap/state/") {
				t.Fatalf("message %d = %q, want state topic", i, topic)
			}
		}
	}
	if string(pub.byTopic["rungap/status"]) != "online" {
		t.Errorf("availability payload = %s", pub.byTopic["rungap/status"])
	}
}

func TestFetchErrorPublishesNothing(t *testing.T) {
	e, pub := newTestExporter(&fakeFetcher{err: errors.New("db down")})
	e.publishAll(context.Background())
	if pub.count() != 0 {
		t.Fatalf("published %d messages after fetch error, want 0", pub.count())
	}
}

func TestTriggerDebounceCoalesces(t *testing.T) {
	m := &store.Metrics{LastBySport: map[string]store.LastActivity{}}
	e, pub := newTestExporter(&fakeFetcher{m: m})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.loop(ctx); close(done) }()

	// A burst of triggers (multi-session FIT file) → one publish batch.
	e.Trigger()
	e.Trigger()
	e.Trigger()
	time.Sleep(100 * time.Millisecond)

	perBatch := batchCount(m)
	if pub.count() != perBatch {
		t.Fatalf("published %d messages, want exactly one batch of %d", pub.count(), perBatch)
	}

	// A later trigger publishes again.
	e.Trigger()
	time.Sleep(100 * time.Millisecond)
	if pub.count() != 2*perBatch {
		t.Fatalf("published %d messages after second trigger, want %d", pub.count(), 2*perBatch)
	}

	cancel()
	<-done
}
