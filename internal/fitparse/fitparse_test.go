package fitparse

import (
	"bytes"
	"testing"
	"time"

	"github.com/muktihari/fit/encoder"
	"github.com/muktihari/fit/profile/filedef"
	"github.com/muktihari/fit/profile/mesgdef"
	"github.com/muktihari/fit/profile/typedef"
)

// buildFIT encodes a minimal but realistic single-session cycling activity.
func buildFIT(t *testing.T) []byte {
	t.Helper()
	start := time.Date(2026, 7, 7, 6, 0, 0, 0, time.UTC)

	fileID := mesgdef.NewFileId(nil).
		SetType(typedef.FileActivity).
		SetManufacturer(typedef.ManufacturerZwiftByte).
		SetTimeCreated(start)

	session := mesgdef.NewSession(nil).
		SetSport(typedef.SportCycling).
		SetStartTime(start).
		SetTotalElapsedTimeScaled(3600).
		SetTotalTimerTimeScaled(3540).
		SetTotalDistanceScaled(30000).
		SetTotalCalories(750).
		SetAvgHeartRate(145).
		SetMaxHeartRate(172).
		SetAvgPower(210).
		SetMaxPower(480).
		SetAvgCadence(88).
		SetAvgSpeedScaled(8.33)

	act := filedef.NewActivity()
	act.FileId = *fileID
	act.Sessions = append(act.Sessions, session)

	for i := 0; i < 2; i++ {
		lap := mesgdef.NewLap(nil).
			SetStartTime(start.Add(time.Duration(i*1800) * time.Second)).
			SetTotalElapsedTimeScaled(1800).
			SetTotalTimerTimeScaled(1770).
			SetTotalDistanceScaled(15000).
			SetAvgHeartRate(uint8(140 + i*10)).
			SetMaxHeartRate(uint8(160 + i*10)).
			SetAvgPower(uint16(200 + i*20)).
			SetAvgSpeedScaled(8.33).
			SetLapTrigger(typedef.LapTriggerDistance)
		act.Laps = append(act.Laps, lap)
	}

	for i := 0; i < 5; i++ {
		rec := mesgdef.NewRecord(nil).
			SetTimestamp(start.Add(time.Duration(i) * time.Second)).
			SetHeartRate(uint8(140 + i)).
			SetPower(uint16(200 + i*5)).
			SetCadence(uint8(85 + i)).
			SetPositionLatDegrees(55.6761).
			SetPositionLongDegrees(12.5683).
			SetSpeedScaled(8.3)
		act.Records = append(act.Records, rec)
	}

	var buf bytes.Buffer
	fit := act.ToFIT(nil)
	if err := encoder.New(&buf).Encode(&fit); err != nil {
		t.Fatalf("encode fit: %v", err)
	}
	return buf.Bytes()
}

func TestParseActivity(t *testing.T) {
	fit := buildFIT(t)

	if !bytes.Equal(fit[8:12], []byte(".FIT")) {
		t.Fatalf("encoded bytes missing FIT magic")
	}

	res, err := Parse(fit)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(res.Activities) != 1 {
		t.Fatalf("expected 1 activity, got %d", len(res.Activities))
	}
	a := res.Activities[0]

	if a.Sport != "cycling" {
		t.Errorf("sport = %q, want cycling", a.Sport)
	}
	if a.AvgHR == nil || *a.AvgHR != 145 {
		t.Errorf("avg hr = %v, want 145", a.AvgHR)
	}
	if a.MaxPower == nil || *a.MaxPower != 480 {
		t.Errorf("max power = %v, want 480", a.MaxPower)
	}
	if a.DistanceM == nil || *a.DistanceM < 29999 || *a.DistanceM > 30001 {
		t.Errorf("distance = %v, want ~30000", a.DistanceM)
	}
	if len(a.Samples) != 5 {
		t.Fatalf("expected 5 samples, got %d", len(a.Samples))
	}

	s0 := a.Samples[0]
	if s0.HR == nil || *s0.HR != 140 {
		t.Errorf("sample0 hr = %v, want 140", s0.HR)
	}
	if s0.Lat == nil || *s0.Lat < 55.67 || *s0.Lat > 55.68 {
		t.Errorf("sample0 lat = %v, want ~55.6761", s0.Lat)
	}
	if s0.Lng == nil || *s0.Lng < 12.56 || *s0.Lng > 12.57 {
		t.Errorf("sample0 lng = %v, want ~12.5683", s0.Lng)
	}
	// Temperature was never set, so it must be null (invalid).
	if s0.TemperatureC != nil {
		t.Errorf("sample0 temperature = %v, want nil", s0.TemperatureC)
	}

	if len(a.Laps) != 2 {
		t.Fatalf("expected 2 laps, got %d", len(a.Laps))
	}
	l1 := a.Laps[1]
	if l1.AvgHR == nil || *l1.AvgHR != 150 {
		t.Errorf("lap1 avg hr = %v, want 150", l1.AvgHR)
	}
	if l1.DistanceM == nil || *l1.DistanceM < 14999 || *l1.DistanceM > 15001 {
		t.Errorf("lap1 distance = %v, want ~15000", l1.DistanceM)
	}
	if l1.MovingSec == nil || *l1.MovingSec != 1770 {
		t.Errorf("lap1 moving = %v, want 1770", l1.MovingSec)
	}
	if l1.Trigger != "distance" {
		t.Errorf("lap1 trigger = %q, want distance", l1.Trigger)
	}
	// Calories were never set on the lap, so they must be null (invalid).
	if l1.Calories != nil {
		t.Errorf("lap1 calories = %v, want nil", l1.Calories)
	}
}
