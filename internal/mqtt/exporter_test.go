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

func newTestExporter(fetch MetricsFetcher) (*Exporter, *fakePublisher) {
	e := New(Options{BrokerURL: "tcp://unused:1883", Debounce: 20 * time.Millisecond},
		fetch, slog.Default())
	pub := &fakePublisher{}
	e.pub = pub
	return e, pub
}

func TestPublishAllOrderAndCoverage(t *testing.T) {
	m := &store.Metrics{LastBySport: map[string]store.LastActivity{
		"running": {Sport: "running", StartTime: time.Now()},
	}}
	e, pub := newTestExporter(&fakeFetcher{m: m})

	e.publishAll(context.Background())

	wantSensors := len(staticSensors) + 3
	wantTotal := wantSensors + 1 + 5 // discovery + availability + 5 state groups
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

	perBatch := len(staticSensors) + 1 + 5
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
