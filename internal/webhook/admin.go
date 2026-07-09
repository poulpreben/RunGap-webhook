package webhook

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

// SettingsStore is the persistence the admin endpoint needs. Implemented by
// *store.Store; an interface so the handler can be tested without a database
// (mirrors the Ingester pattern in handler.go).
type SettingsStore interface {
	GetSettings(ctx context.Context) (store.AthleteParams, error)
	UpdateSettings(ctx context.Context, p store.AthleteParams) error
	RecordWeight(ctx context.Context, t time.Time, kg float64) error
	LatestWeight(ctx context.Context) (*float64, *time.Time, error)
}

// AdminHandler serves the athlete settings as an HTML form (for humans) and a
// JSON API (for scripts), guarded by a bearer/basic token. It is only mounted
// when a token is configured (see cmd/rungap-webhook).
type AdminHandler struct {
	DB    SettingsStore
	Token string
	Log   *slog.Logger

	// Now overrides the clock for weight timestamps in tests; nil uses time.Now.
	Now func() time.Time
}

func (h *AdminHandler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *AdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="rungap admin"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodGet:
		h.handleGet(w, r)
	case http.MethodPost, http.MethodPut:
		h.handleUpdate(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// authorized accepts the token either as `Authorization: Bearer <token>` or as
// the password of HTTP Basic auth (any username), compared in constant time.
func (h *AdminHandler) authorized(r *http.Request) bool {
	if h.Token == "" {
		return false
	}
	var provided string
	if _, pass, ok := r.BasicAuth(); ok {
		provided = pass
	} else if auth := r.Header.Get("Authorization"); auth != "" {
		if after, ok := strings.CutPrefix(auth, "Bearer "); ok {
			provided = after
		}
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(h.Token)) == 1
}

// adminView is the JSON/template shape returned by GET.
type adminView struct {
	HRMax            int        `json:"hr_max"`
	HRRest           int        `json:"hr_rest"`
	Sex              string     `json:"sex"`
	VO2maxCorrection float64    `json:"vo2max_correction"`
	TZ               string     `json:"tz"`
	HeightCm         *int       `json:"height_cm"`
	WeightKg         *float64   `json:"weight_kg"`
	WeightMeasuredAt *time.Time `json:"weight_measured_at"`
}

func (h *AdminHandler) view(ctx context.Context) (adminView, error) {
	p, err := h.DB.GetSettings(ctx)
	if err != nil {
		return adminView{}, err
	}
	kg, at, err := h.DB.LatestWeight(ctx)
	if err != nil {
		return adminView{}, err
	}
	return adminView{
		HRMax: p.HRMax, HRRest: p.HRRest, Sex: p.Sex,
		VO2maxCorrection: p.Correction, TZ: p.TZ, HeightCm: p.HeightCm,
		WeightKg: kg, WeightMeasuredAt: at,
	}, nil
}

func (h *AdminHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	v, err := h.view(r.Context())
	if err != nil {
		h.Log.Error("admin get settings", "err", err)
		http.Error(w, "cannot load settings", http.StatusInternalServerError)
		return
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, v)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := adminTmpl.Execute(w, v); err != nil {
		h.Log.Error("admin render", "err", err)
	}
}

func (h *AdminHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	req, err := h.parseUpdate(r)
	if err != nil {
		h.respondErr(w, r, http.StatusBadRequest, err)
		return
	}

	if err := h.DB.UpdateSettings(r.Context(), req.params); err != nil {
		h.respondErr(w, r, http.StatusBadRequest, err)
		return
	}
	if req.weightKg != nil {
		if err := h.DB.RecordWeight(r.Context(), h.now(), *req.weightKg); err != nil {
			h.respondErr(w, r, http.StatusBadRequest, err)
			return
		}
	}

	// Browser form → redirect back to the freshly-rendered form; API → echo JSON.
	if wantsJSON(r) {
		v, err := h.view(r.Context())
		if err != nil {
			http.Error(w, "cannot load settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, v)
		return
	}
	http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
}

type updateReq struct {
	params   store.AthleteParams
	weightKg *float64
}

// updateBody is the JSON payload accepted by PUT/POST. Pointers distinguish
// "omitted" from zero so height/weight can be cleared or left alone.
type updateBody struct {
	HRMax            *int     `json:"hr_max"`
	HRRest           *int     `json:"hr_rest"`
	Sex              *string  `json:"sex"`
	VO2maxCorrection *float64 `json:"vo2max_correction"`
	TZ               *string  `json:"tz"`
	HeightCm         *int     `json:"height_cm"`
	WeightKg         *float64 `json:"weight_kg"`
}

func (h *AdminHandler) parseUpdate(r *http.Request) (updateReq, error) {
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		return parseJSONUpdate(r)
	}
	return parseFormUpdate(r)
}

func parseJSONUpdate(r *http.Request) (updateReq, error) {
	var b updateBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return updateReq{}, fmt.Errorf("invalid JSON body: %w", err)
	}
	if b.HRMax == nil || b.HRRest == nil || b.Sex == nil || b.VO2maxCorrection == nil || b.TZ == nil {
		return updateReq{}, fmt.Errorf("hr_max, hr_rest, sex, vo2max_correction and tz are required")
	}
	req := updateReq{params: store.AthleteParams{
		HRMax: *b.HRMax, HRRest: *b.HRRest, Sex: *b.Sex,
		Correction: *b.VO2maxCorrection, TZ: *b.TZ, HeightCm: b.HeightCm,
	}, weightKg: b.WeightKg}
	return req, nil
}

func parseFormUpdate(r *http.Request) (updateReq, error) {
	if err := r.ParseForm(); err != nil {
		return updateReq{}, fmt.Errorf("invalid form body: %w", err)
	}
	hrMax, err := atoiField(r, "hr_max")
	if err != nil {
		return updateReq{}, err
	}
	hrRest, err := atoiField(r, "hr_rest")
	if err != nil {
		return updateReq{}, err
	}
	corr, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("vo2max_correction")), 64)
	if err != nil {
		return updateReq{}, fmt.Errorf("vo2max_correction must be a number")
	}
	p := store.AthleteParams{
		HRMax: hrMax, HRRest: hrRest,
		Sex: r.FormValue("sex"), Correction: corr, TZ: r.FormValue("tz"),
	}
	if v := strings.TrimSpace(r.FormValue("height_cm")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return updateReq{}, fmt.Errorf("height_cm must be an integer")
		}
		p.HeightCm = &n
	}
	req := updateReq{params: p}
	if v := strings.TrimSpace(r.FormValue("weight_kg")); v != "" {
		kg, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return updateReq{}, fmt.Errorf("weight_kg must be a number")
		}
		req.weightKg = &kg
	}
	return req, nil
}

func atoiField(r *http.Request, name string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	return n, nil
}

func (h *AdminHandler) respondErr(w http.ResponseWriter, r *http.Request, code int, err error) {
	if wantsJSON(r) {
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	http.Error(w, err.Error(), code)
}

func wantsJSON(r *http.Request) bool {
	if r.URL.Query().Get("format") == "json" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var adminTmpl = template.Must(template.New("admin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>RunGap settings</title>
<style>
 body{font-family:system-ui,sans-serif;max-width:34rem;margin:2rem auto;padding:0 1rem}
 h1{font-size:1.3rem} label{display:block;margin:.8rem 0 .2rem;font-weight:600}
 input,select{width:100%;padding:.5rem;font-size:1rem;box-sizing:border-box}
 fieldset{border:1px solid #ccc;border-radius:.5rem;margin:1rem 0}
 button{margin-top:1.2rem;padding:.6rem 1.2rem;font-size:1rem}
 small{color:#666;font-weight:400}
</style></head><body>
<h1>RunGap athlete settings</h1>
<form method="post" action="">
 <fieldset><legend>Training parameters</legend>
  <label>Max heart rate (bpm)</label>
  <input type="number" name="hr_max" value="{{.HRMax}}" min="1" required>
  <label>Resting heart rate (bpm)</label>
  <input type="number" name="hr_rest" value="{{.HRRest}}" min="1" required>
  <label>Sex <small>(TRIMP weighting)</small></label>
  <select name="sex">
   <option value="male"{{if eq .Sex "male"}} selected{{end}}>male</option>
   <option value="female"{{if eq .Sex "female"}} selected{{end}}>female</option>
  </select>
  <label>VO2max correction factor</label>
  <input type="number" step="any" name="vo2max_correction" value="{{.VO2maxCorrection}}" required>
  <label>Timezone <small>(IANA, e.g. Europe/Copenhagen)</small></label>
  <input type="text" name="tz" value="{{.TZ}}" required>
 </fieldset>
 <fieldset><legend>Body</legend>
  <label>Height (cm) <small>(optional)</small></label>
  <input type="number" name="height_cm" value="{{if .HeightCm}}{{.HeightCm}}{{end}}" min="1">
  <label>Log a weight reading (kg) <small>(optional; recorded with the current time)</small></label>
  <input type="number" step="any" name="weight_kg" placeholder="{{if .WeightKg}}last: {{.WeightKg}}{{else}}none yet{{end}}">
 </fieldset>
 <button type="submit">Save</button>
</form>
</body></html>`))
