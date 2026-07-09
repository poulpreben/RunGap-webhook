package mqtt

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// Options configures the exporter. Zero-value defaults are filled in by New.
type Options struct {
	BrokerURL       string // tcp://host:1883, or ssl://host:8883 for TLS
	Username        string
	Password        string
	ClientID        string
	TLSInsecure     bool
	TopicPrefix     string
	DiscoveryPrefix string
	Interval        time.Duration // periodic republish (CTL/ATL decay daily)
	Debounce        time.Duration // coalesce window after an ingest trigger
}

// MetricsFetcher is the slice of *store.Store the exporter needs; tests
// substitute a fake.
type MetricsFetcher interface {
	FetchMetrics(ctx context.Context, p store.AthleteParams) (*store.Metrics, error)
}

// Settings is the athlete-config slice of *store.Store the exporter reads (to
// parameterise the analytics and publish current values) and writes (to apply
// commands from the writable Home Assistant entities).
type Settings interface {
	GetSettings(ctx context.Context) (store.AthleteParams, error)
	UpdateSettings(ctx context.Context, p store.AthleteParams) error
	RecordWeight(ctx context.Context, t time.Time, kg float64) error
	LatestWeight(ctx context.Context) (*float64, *time.Time, error)
}

// publisher abstracts the MQTT publish so unit tests don't need a broker.
type publisher interface {
	publish(topic string, qos byte, retained bool, payload []byte) error
}

type Exporter struct {
	opts     Options
	fetch    MetricsFetcher
	settings Settings
	log      *slog.Logger
	pub      publisher
	trigger  chan struct{}
	now      func() time.Time

	lastParams store.AthleteParams // last good settings, used if a read fails
	haveParams bool
}

func New(opts Options, fetch MetricsFetcher, settings Settings, log *slog.Logger) *Exporter {
	if opts.ClientID == "" {
		opts.ClientID = "rungap-mqtt-exporter"
	}
	if opts.TopicPrefix == "" {
		opts.TopicPrefix = "rungap"
	}
	if opts.DiscoveryPrefix == "" {
		opts.DiscoveryPrefix = "homeassistant"
	}
	if opts.Interval <= 0 {
		opts.Interval = time.Hour
	}
	if opts.Debounce <= 0 {
		opts.Debounce = 3 * time.Second
	}
	return &Exporter{
		opts:     opts,
		fetch:    fetch,
		settings: settings,
		log:      log,
		trigger:  make(chan struct{}, 1),
		now:      time.Now,
	}
}

// Trigger requests a republish (called on each ingest notification). It never
// blocks; pending triggers coalesce.
func (e *Exporter) Trigger() {
	select {
	case e.trigger <- struct{}{}:
	default:
	}
}

// Run connects to the broker and publishes until ctx is cancelled. A broker
// that is down at startup is retried in the background and never fails Run.
func (e *Exporter) Run(ctx context.Context) error {
	co := paho.NewClientOptions().
		AddBroker(e.opts.BrokerURL).
		SetClientID(e.opts.ClientID).
		SetUsername(e.opts.Username).
		SetPassword(e.opts.Password).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5*time.Second).
		SetWill(e.availabilityTopic(), "offline", 1, true)
	if e.opts.TLSInsecure {
		co.SetTLSConfig(&tls.Config{InsecureSkipVerify: true})
	}

	// On every (re)connect: full discovery + availability + state, then
	// subscribe to HA's birth topic so a restarted Home Assistant (or a
	// broker wiped of retained messages) rediscovers everything.
	co.SetOnConnectHandler(func(c paho.Client) {
		e.log.Info("mqtt connected", "broker", e.opts.BrokerURL)
		e.publishAll(ctx)
		t := c.Subscribe(e.opts.DiscoveryPrefix+"/status", 0, func(_ paho.Client, msg paho.Message) {
			if string(msg.Payload()) == "online" {
				e.log.Info("home assistant birth message, republishing")
				e.Trigger()
			}
		})
		t.Wait()
		if t.Error() != nil {
			e.log.Warn("subscribe to ha status failed", "err", t.Error())
		}

		// Subscribe to the writable config entities' command topics so edits
		// made in Home Assistant are validated and written back to the DB.
		ct := c.Subscribe(e.cfgCommandFilter(), 1, func(_ paho.Client, msg paho.Message) {
			e.handleConfigCommand(ctx, fieldFromCommandTopic(msg.Topic()), string(msg.Payload()))
		})
		ct.Wait()
		if ct.Error() != nil {
			e.log.Warn("subscribe to config commands failed", "err", ct.Error())
		}
	})

	client := paho.NewClient(co)
	e.pub = pahoPublisher{client}
	client.Connect() // retries in background; OnConnect does the first publish

	e.loop(ctx)

	// Graceful shutdown: mark unavailable, then disconnect cleanly.
	if client.IsConnectionOpen() {
		_ = e.pub.publish(e.availabilityTopic(), 1, true, []byte("offline"))
	}
	client.Disconnect(250)
	e.log.Info("mqtt exporter stopped")
	return nil
}

// loop is the publish scheduler: hourly ticker plus debounced triggers.
func (e *Exporter) loop(ctx context.Context) {
	ticker := time.NewTicker(e.opts.Interval)
	defer ticker.Stop()
	var debounce <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.publishAll(ctx)
		case <-e.trigger:
			if debounce == nil {
				debounce = time.After(e.opts.Debounce)
			}
		case <-debounce:
			debounce = nil
			e.publishAll(ctx)
		}
	}
}

// publishAll reads the current athlete settings, fetches a metrics snapshot, and
// publishes: discovery configs (metric sensors + writable config entities + the
// derived BMI sensor), availability, then all state topics (metric groups + the
// shared config document). Errors are logged, never fatal — the next trigger or
// tick retries.
func (e *Exporter) publishAll(ctx context.Context) {
	p, err := e.currentParams(ctx)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("load settings failed", "err", err)
		}
		return
	}

	m, err := e.fetch.FetchMetrics(ctx, p)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("fetch metrics failed", "err", err)
		}
		return
	}

	// Discovery: metric sensors, then the writable config entities, then BMI.
	for _, s := range allSensors(m) {
		payload, err := e.discoveryPayload(s)
		if err != nil {
			e.log.Error("render discovery config failed", "sensor", s.ObjectID, "err", err)
			return
		}
		if err := e.pub.publish(e.configTopic(s), 1, true, payload); err != nil {
			e.logPublishErr("discovery", err)
			return
		}
	}
	for _, en := range configEntities {
		payload, err := e.cfgDiscoveryPayload(en)
		if err != nil {
			e.log.Error("render config entity discovery failed", "entity", en.ObjectID, "err", err)
			return
		}
		if err := e.pub.publish(e.cfgConfigTopic(en), 1, true, payload); err != nil {
			e.logPublishErr("config discovery", err)
			return
		}
	}
	if payload, err := e.discoveryPayload(bmiSensor); err != nil {
		e.log.Error("render bmi discovery failed", "err", err)
		return
	} else if err := e.pub.publish(e.configTopic(bmiSensor), 1, true, payload); err != nil {
		e.logPublishErr("bmi discovery", err)
		return
	}

	if err := e.pub.publish(e.availabilityTopic(), 1, true, []byte("online")); err != nil {
		e.logPublishErr("availability", err)
		return
	}

	states, err := statePayloads(m, e.now())
	if err != nil {
		e.log.Error("render state failed", "err", err)
		return
	}
	for group, payload := range states {
		if err := e.pub.publish(e.stateTopic(group), 1, true, payload); err != nil {
			e.logPublishErr("state "+group, err)
			return
		}
	}

	cfgState, err := e.configState(ctx, p)
	if err != nil {
		e.log.Error("render config state failed", "err", err)
		return
	}
	if err := e.pub.publish(e.stateTopic(groupConfig), 1, true, cfgState); err != nil {
		e.logPublishErr("state config", err)
		return
	}

	e.log.Info("published metrics", "sensors", len(allSensors(m)))
}

// currentParams reads the athlete settings, falling back to the last good value
// if the read fails so a transient DB hiccup doesn't blank the sensors.
func (e *Exporter) currentParams(ctx context.Context) (store.AthleteParams, error) {
	p, err := e.settings.GetSettings(ctx)
	if err != nil {
		if e.haveParams {
			e.log.Warn("using last-known settings after read error", "err", err)
			return e.lastParams, nil
		}
		return store.AthleteParams{}, err
	}
	e.lastParams = p
	e.haveParams = true
	return p, nil
}

func (e *Exporter) logPublishErr(what string, err error) {
	e.log.Warn("mqtt publish failed, will retry next cycle", "what", what, "err", err)
}

type pahoPublisher struct {
	client paho.Client
}

func (p pahoPublisher) publish(topic string, qos byte, retained bool, payload []byte) error {
	t := p.client.Publish(topic, qos, retained, payload)
	if !t.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("publish to %s timed out", topic)
	}
	return t.Error()
}
