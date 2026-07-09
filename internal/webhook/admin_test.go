package webhook

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// memSettings is an in-memory SettingsStore for admin handler tests.
type memSettings struct {
	mu       sync.Mutex
	p        store.AthleteParams
	weightKg *float64
	weightAt *time.Time
}

func newMemSettings() *memSettings {
	return &memSettings{p: store.AthleteParams{
		HRMax: 185, HRRest: 50, Sex: "male", Correction: 1.0, TZ: "Europe/Copenhagen",
	}}
}

func (m *memSettings) GetSettings(context.Context) (store.AthleteParams, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.p, nil
}

func (m *memSettings) UpdateSettings(_ context.Context, p store.AthleteParams) error {
	p.Sex = strings.ToLower(strings.TrimSpace(p.Sex))
	if err := store.ValidateAthleteParams(p); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.p = p
	return nil
}

func (m *memSettings) RecordWeight(_ context.Context, t time.Time, kg float64) error {
	if kg <= 0 || kg > 400 {
		return errWeightRange
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.weightKg, m.weightAt = &kg, &t
	return nil
}

func (m *memSettings) LatestWeight(context.Context) (*float64, *time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.weightKg, m.weightAt, nil
}

var errWeightRange = &weightErr{}

type weightErr struct{}

func (*weightErr) Error() string { return "weight out of range" }

const testToken = "s3cr3t-token"

func newAdmin(db SettingsStore) *AdminHandler {
	return &AdminHandler{DB: db, Token: testToken, Log: slog.Default(),
		Now: func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }}
}

func TestAdminUnauthorized(t *testing.T) {
	h := newAdmin(newMemSettings())
	for _, tc := range []struct{ name, auth string }{
		{"none", ""},
		{"wrong bearer", "Bearer nope"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: code = %d, want 401", tc.name, rec.Code)
		}
	}
}

func TestAdminGetJSON(t *testing.T) {
	h := newAdmin(newMemSettings())
	req := httptest.NewRequest(http.MethodGet, "/admin?format=json", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	var v adminView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if v.HRMax != 185 || v.Sex != "male" {
		t.Errorf("view = %+v", v)
	}
}

func TestAdminGetHTML(t *testing.T) {
	h := newAdmin(newMemSettings())
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.SetBasicAuth("admin", testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content-type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `name="hr_max"`) {
		t.Error("form missing hr_max field")
	}
}

func TestAdminPostFormValid(t *testing.T) {
	db := newMemSettings()
	h := newAdmin(db)
	form := url.Values{
		"hr_max": {"190"}, "hr_rest": {"48"}, "sex": {"female"},
		"vo2max_correction": {"1.05"}, "tz": {"Europe/Oslo"},
		"height_cm": {"178"}, "weight_kg": {"72.5"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("admin", testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("code = %d, want 303", rec.Code)
	}
	if db.p.HRMax != 190 || db.p.Sex != "female" || db.p.HeightCm == nil || *db.p.HeightCm != 178 {
		t.Errorf("settings not applied: %+v", db.p)
	}
	if db.weightKg == nil || *db.weightKg != 72.5 {
		t.Errorf("weight not recorded: %v", db.weightKg)
	}
}

func TestAdminPutJSONValid(t *testing.T) {
	db := newMemSettings()
	h := newAdmin(db)
	body := `{"hr_max":195,"hr_rest":45,"sex":"male","vo2max_correction":1.0,"tz":"Europe/Copenhagen","weight_kg":70}`
	req := httptest.NewRequest(http.MethodPut, "/admin", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var v adminView
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	if v.HRMax != 195 || v.WeightKg == nil || *v.WeightKg != 70 {
		t.Errorf("echo = %+v", v)
	}
}

func TestAdminPostInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		form url.Values
	}{
		{"hr_rest ge hr_max", url.Values{"hr_max": {"180"}, "hr_rest": {"185"}, "sex": {"male"}, "vo2max_correction": {"1"}, "tz": {"UTC"}}},
		{"bad sex", url.Values{"hr_max": {"185"}, "hr_rest": {"50"}, "sex": {"other"}, "vo2max_correction": {"1"}, "tz": {"UTC"}}},
		{"bad tz", url.Values{"hr_max": {"185"}, "hr_rest": {"50"}, "sex": {"male"}, "vo2max_correction": {"1"}, "tz": {"Mars/Phobos"}}},
		{"negative correction", url.Values{"hr_max": {"185"}, "hr_rest": {"50"}, "sex": {"male"}, "vo2max_correction": {"-1"}, "tz": {"UTC"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdmin(newMemSettings())
			req := httptest.NewRequest(http.MethodPost, "/admin", strings.NewReader(tc.form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("admin", testToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("code = %d, want 400", rec.Code)
			}
		})
	}
}

func TestAdminMethodNotAllowed(t *testing.T) {
	h := newAdmin(newMemSettings())
	req := httptest.NewRequest(http.MethodDelete, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("code = %d, want 405", rec.Code)
	}
}
