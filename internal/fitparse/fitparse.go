// Package fitparse decodes a Garmin FIT activity file into flat domain structs
// that are convenient to persist and to graph in Grafana.
package fitparse

import (
	"bytes"
	"fmt"
	"math"
	"time"

	"github.com/muktihari/fit/decoder"
	"github.com/muktihari/fit/profile/basetype"
	"github.com/muktihari/fit/profile/filedef"
	"github.com/muktihari/fit/profile/mesgdef"
	"github.com/muktihari/fit/profile/typedef"
)

// Activity is the one-row-per-workout summary derived from a FIT Session message.
type Activity struct {
	Sport      string
	SubSport   string
	StartTime  time.Time
	EndTime    time.Time
	ElapsedSec *float64 // wall-clock, includes pauses
	MovingSec  *float64 // timer time, excludes pauses
	DistanceM  *float64
	Calories   *int
	AvgHR      *int
	MaxHR      *int
	AvgPower   *int
	MaxPower   *int
	AvgCadence *int
	AvgSpeedMS *float64
	MaxSpeedMS *float64
	AscentM    *int
	DescentM   *int

	Samples []Sample
	Laps    []Lap
}

// Lap is one FIT Lap message: a watch-recorded segment (auto-lap, manual lap
// button, or a structured-workout interval).
type Lap struct {
	StartTime  time.Time
	ElapsedSec *float64
	MovingSec  *float64
	DistanceM  *float64
	Calories   *int
	AvgHR      *int
	MaxHR      *int
	AvgPower   *int
	MaxPower   *int
	AvgCadence *int
	AvgSpeedMS *float64
	MaxSpeedMS *float64
	AscentM    *int
	DescentM   *int
	Trigger    string
}

// Sample is a single time-series record (typically one per second).
type Sample struct {
	Time         time.Time
	Lat          *float64
	Lng          *float64
	AltitudeM    *float64
	DistanceM    *float64
	HR           *int
	Cadence      *int
	Power        *int
	SpeedMS      *float64
	TemperatureC *int
}

// Result holds every session found in the file. Most activities contain exactly
// one, but multisport files may contain several.
type Result struct {
	Activities []Activity
}

// Parse decodes FIT bytes into one Activity per session.
func Parse(fit []byte) (*Result, error) {
	lis := filedef.NewListener()
	defer lis.Close()

	dec := decoder.New(bytes.NewReader(fit),
		decoder.WithMesgListener(lis),
		decoder.WithBroadcastOnly(),
	)
	if _, err := dec.Decode(); err != nil {
		return nil, fmt.Errorf("decode fit: %w", err)
	}

	act, ok := lis.File().(*filedef.Activity)
	if !ok {
		return nil, fmt.Errorf("fit file is not an Activity file (got %T)", lis.File())
	}

	samples := make([]Sample, 0, len(act.Records))
	for _, r := range act.Records {
		samples = append(samples, recordToSample(r))
	}

	laps := make([]Lap, 0, len(act.Laps))
	for _, l := range act.Laps {
		laps = append(laps, lapToLap(l))
	}

	res := &Result{}
	if len(act.Sessions) == 0 {
		// No session summary present; synthesize a minimal one so the samples
		// are still ingestible.
		a := Activity{Samples: samples, Laps: laps}
		if len(samples) > 0 {
			a.StartTime = samples[0].Time
			a.EndTime = samples[len(samples)-1].Time
		}
		res.Activities = append(res.Activities, a)
		return res, nil
	}

	for i, s := range act.Sessions {
		a := sessionToActivity(s)
		// Attach every sample to the single session; for multisport files we
		// attach all records to the first session (splitting by time range is a
		// later refinement once we see real multisport data).
		if i == 0 {
			a.Samples = samples
			a.Laps = laps
		}
		res.Activities = append(res.Activities, a)
	}
	return res, nil
}

func sessionToActivity(s *mesgdef.Session) Activity {
	a := Activity{
		Sport:      s.Sport.String(),
		SubSport:   s.SubSport.String(),
		StartTime:  s.StartTime,
		ElapsedSec: scaled(s.TotalElapsedTimeScaled()),
		MovingSec:  scaled(s.TotalTimerTimeScaled()),
		DistanceM:  scaled(s.TotalDistanceScaled()),
		Calories:   u16Int(s.TotalCalories),
		AvgHR:      u8Int(s.AvgHeartRate),
		MaxHR:      u8Int(s.MaxHeartRate),
		AvgPower:   u16Int(s.AvgPower),
		MaxPower:   u16Int(s.MaxPower),
		AvgCadence: u8Int(s.AvgCadence),
		AvgSpeedMS: scaled(s.AvgSpeedScaled()),
		MaxSpeedMS: scaled(s.MaxSpeedScaled()),
		AscentM:    u16Int(s.TotalAscent),
		DescentM:   u16Int(s.TotalDescent),
	}
	if !s.StartTime.IsZero() {
		if sec := a.ElapsedSec; sec != nil {
			a.EndTime = s.StartTime.Add(time.Duration(*sec * float64(time.Second)))
		}
	}
	return a
}

func lapToLap(l *mesgdef.Lap) Lap {
	out := Lap{
		StartTime:  l.StartTime,
		ElapsedSec: scaled(l.TotalElapsedTimeScaled()),
		MovingSec:  scaled(l.TotalTimerTimeScaled()),
		DistanceM:  scaled(l.TotalDistanceScaled()),
		Calories:   u16Int(l.TotalCalories),
		AvgHR:      u8Int(l.AvgHeartRate),
		MaxHR:      u8Int(l.MaxHeartRate),
		AvgPower:   u16Int(l.AvgPower),
		MaxPower:   u16Int(l.MaxPower),
		AvgCadence: u8Int(l.AvgCadence),
		AvgSpeedMS: lapSpeed(l.EnhancedAvgSpeed, l.EnhancedAvgSpeedScaled(), l.AvgSpeedScaled()),
		MaxSpeedMS: lapSpeed(l.EnhancedMaxSpeed, l.EnhancedMaxSpeedScaled(), l.MaxSpeedScaled()),
		AscentM:    u16Int(l.TotalAscent),
		DescentM:   u16Int(l.TotalDescent),
	}
	if l.LapTrigger != typedef.LapTriggerInvalid {
		out.Trigger = l.LapTrigger.String()
	}
	return out
}

// lapSpeed prefers the enhanced (uint32) speed field, like record speeds.
func lapSpeed(enhanced uint32, enhancedScaled, legacyScaled float64) *float64 {
	if enhanced != basetype.Uint32Invalid {
		return scaled(enhancedScaled)
	}
	return scaled(legacyScaled)
}

func recordToSample(r *mesgdef.Record) Sample {
	return Sample{
		Time:         r.Timestamp,
		Lat:          degrees(r.PositionLatDegrees()),
		Lng:          degrees(r.PositionLongDegrees()),
		AltitudeM:    altitude(r),
		DistanceM:    scaled(r.DistanceScaled()),
		HR:           u8Int(r.HeartRate),
		Cadence:      u8Int(r.Cadence),
		Power:        u16Int(r.Power),
		SpeedMS:      speed(r),
		TemperatureC: s8Int(r.Temperature),
	}
}

// altitude prefers the enhanced (uint32) field when present, falling back to the
// legacy uint16 field.
func altitude(r *mesgdef.Record) *float64 {
	if r.EnhancedAltitude != basetype.Uint32Invalid {
		return scaled(r.EnhancedAltitudeScaled())
	}
	return scaled(r.AltitudeScaled())
}

func speed(r *mesgdef.Record) *float64 {
	if r.EnhancedSpeed != basetype.Uint32Invalid {
		return scaled(r.EnhancedSpeedScaled())
	}
	return scaled(r.SpeedScaled())
}

// scaled returns nil when the FIT library signalled an invalid value (NaN).
func scaled(v float64) *float64 {
	if math.IsNaN(v) {
		return nil
	}
	return &v
}

func degrees(v float64) *float64 { return scaled(v) }

func u8Int(v uint8) *int {
	if v == basetype.Uint8Invalid {
		return nil
	}
	n := int(v)
	return &n
}

func u16Int(v uint16) *int {
	if v == basetype.Uint16Invalid {
		return nil
	}
	n := int(v)
	return &n
}

func s8Int(v int8) *int {
	if v == basetype.Sint8Invalid {
		return nil
	}
	n := int(v)
	return &n
}
