package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muktihari/fit/encoder"
	"github.com/muktihari/fit/profile/filedef"
	"github.com/muktihari/fit/profile/mesgdef"
	"github.com/muktihari/fit/profile/typedef"

	"github.com/poulpreben/rungap-webhook/internal/storage"
	"github.com/poulpreben/rungap-webhook/internal/store"
)

// --- test doubles ---

type memStorage struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func newMemStorage() *memStorage { return &memStorage{objs: map[string][]byte{}} }

func (m *memStorage) Put(_ context.Context, key string, data []byte, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
	return "mem://" + key, nil
}

func (m *memStorage) Get(_ context.Context, location string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.TrimPrefix(location, "mem://")
	data, ok := m.objs[key]
	if !ok {
		return nil, fmt.Errorf("no object at %s", location)
	}
	return data, nil
}

type memDB struct {
	rows []store.ActivityRow
	next int64
	dup  bool
}

func (d *memDB) InsertActivity(_ context.Context, row store.ActivityRow) (int64, error) {
	if d.dup {
		return 0, store.ErrDuplicate
	}
	d.rows = append(d.rows, row)
	d.next++
	return d.next, nil
}

// --- fixtures ---

func sampleFIT(t *testing.T) []byte {
	t.Helper()
	start := time.Date(2026, 7, 7, 6, 0, 0, 0, time.UTC)
	act := filedef.NewActivity()
	act.FileId = *mesgdef.NewFileId(nil).
		SetType(typedef.FileActivity).
		SetManufacturer(typedef.ManufacturerZwiftByte).
		SetTimeCreated(start)
	act.Sessions = append(act.Sessions, mesgdef.NewSession(nil).
		SetSport(typedef.SportCycling).
		SetStartTime(start).
		SetTotalElapsedTimeScaled(1800).
		SetTotalDistanceScaled(15000))
	act.Records = append(act.Records,
		mesgdef.NewRecord(nil).SetTimestamp(start).SetHeartRate(140).SetPower(200),
		mesgdef.NewRecord(nil).SetTimestamp(start.Add(time.Second)).SetHeartRate(141).SetPower(205),
	)
	var buf bytes.Buffer
	fit := act.ToFIT(nil)
	if err := encoder.New(&buf).Encode(&fit); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return buf.Bytes()
}

func buildMultipart(t *testing.T, fit, meta []byte) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	fw, err := mw.CreateFormFile("fit", "activity.fit")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(fit)

	if meta != nil {
		jw, err := mw.CreateFormFile("metadata", "metadata.json")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = jw.Write(meta)
	}
	_ = mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func sign(key, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func newTestHandler(db Ingester, st storage.Store) *Handler {
	return &Handler{
		Passkey:      []byte("passkey"),
		HMACRequire:  true,
		HMACHeader:   "X-RunGap-HMAC-SHA256",
		MaxBodyBytes: 64 << 20,
		Storage:      st,
		DB:           db,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// --- tests ---

func TestHandlerHappyPath(t *testing.T) {
	fit := sampleFIT(t)
	meta := []byte(`{"source":"Zwift","name":"Morning Ride"}`)
	body, ct := buildMultipart(t, fit, meta)

	db := &memDB{}
	st := newMemStorage()
	h := newTestHandler(db, st)

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set("X-RunGap-HMAC-SHA256", sign(h.Passkey, body))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if len(db.rows) != 1 {
		t.Fatalf("expected 1 ingested activity, got %d", len(db.rows))
	}
	row := db.rows[0]
	if row.Source == nil || *row.Source != "Zwift" {
		t.Errorf("source = %v, want Zwift", row.Source)
	}
	if row.Activity.Sport != "cycling" {
		t.Errorf("sport = %q, want cycling", row.Activity.Sport)
	}
	if len(row.Activity.Samples) != 2 {
		t.Errorf("samples = %d, want 2", len(row.Activity.Samples))
	}
	// Raw FIT + JSON must both have been archived.
	if len(st.objs) != 2 {
		t.Errorf("archived objects = %d, want 2 (fit+json)", len(st.objs))
	}
}

func TestHandlerRejectsBadSignature(t *testing.T) {
	fit := sampleFIT(t)
	body, ct := buildMultipart(t, fit, nil)
	h := newTestHandler(&memDB{}, newMemStorage())

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set("X-RunGap-HMAC-SHA256", sign([]byte("wrong-key"), body))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestHandlerDuplicateReturns200(t *testing.T) {
	fit := sampleFIT(t)
	body, ct := buildMultipart(t, fit, nil)
	h := newTestHandler(&memDB{dup: true}, newMemStorage())

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set("X-RunGap-HMAC-SHA256", sign(h.Passkey, body))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for duplicate", rec.Code)
	}
}

func TestHandlerRejectsNonFIT(t *testing.T) {
	body, ct := buildMultipart(t, []byte("not a fit file at all"), nil)
	h := newTestHandler(&memDB{}, newMemStorage())

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set("X-RunGap-HMAC-SHA256", sign(h.Passkey, body))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when no FIT present", rec.Code)
	}
}
