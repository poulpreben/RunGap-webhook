package webhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/fitparse"
	"github.com/poulpreben/rungap-webhook/internal/storage"
	"github.com/poulpreben/rungap-webhook/internal/store"
)

// Ingester persists a parsed activity. Implemented by *store.Store; an interface
// so the handler can be tested without a live database.
type Ingester interface {
	InsertActivity(ctx context.Context, row store.ActivityRow) (int64, error)
}

type Handler struct {
	Passkey      []byte
	HMACRequire  bool
	HMACHeader   string
	MaxBodyBytes int64
	Debug        bool

	Storage storage.Store
	DB      Ingester
	Log     *slog.Logger
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()

	// 1. Buffer the full raw body — needed both for HMAC and multipart parsing.
	body, err := io.ReadAll(io.LimitReader(r.Body, h.MaxBodyBytes))
	if err != nil {
		h.Log.Error("read body", "err", err)
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}

	if h.Debug {
		h.Log.Info("request received",
			"remote", r.RemoteAddr,
			"content_type", r.Header.Get("Content-Type"),
			"content_length", len(body),
			"headers", flattenHeaders(r.Header),
		)
	}

	// 2. Authenticate.
	if h.HMACRequire {
		sig := r.Header.Get(h.HMACHeader)
		if !verifyHMAC(h.Passkey, body, sig) {
			h.Log.Warn("HMAC verification failed", "header", h.HMACHeader, "present", sig != "")
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
	}

	// 3. Parse the multipart payload.
	parts, err := h.parseMultipart(r.Header.Get("Content-Type"), body)
	if err != nil {
		h.Log.Error("parse multipart", "err", err)
		http.Error(w, "cannot parse multipart body", http.StatusBadRequest)
		return
	}

	if h.fitBytes(parts) == nil {
		h.Log.Error("no FIT part found in request", "field_names", parts.fieldNames())
		http.Error(w, "no FIT file in request", http.StatusBadRequest)
		return
	}

	if err := h.ingest(ctx, parts); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			h.Log.Info("duplicate activity ignored")
			w.WriteHeader(http.StatusOK) // idempotent success so RunGap does not retry
			return
		}
		h.Log.Error("ingest failed", "err", err)
		http.Error(w, "ingest failed", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// part is one decoded multipart section.
type part struct {
	FieldName   string
	FileName    string
	ContentType string
	Data        []byte
}

type parsedParts []part

func (p parsedParts) fieldNames() []string {
	out := make([]string, 0, len(p))
	for _, x := range p {
		out = append(out, x.FieldName)
	}
	return out
}

func (h *Handler) parseMultipart(contentType string, body []byte) (parsedParts, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, fmt.Errorf("parse content-type %q: %w", contentType, err)
	}
	boundary, ok := params["boundary"]
	if !ok || mediaType != "multipart/form-data" {
		return nil, fmt.Errorf("expected multipart/form-data with boundary, got %q", mediaType)
	}

	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var parts parsedParts
	for {
		mp, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("next part: %w", err)
		}
		data, err := io.ReadAll(mp)
		if err != nil {
			return nil, fmt.Errorf("read part %q: %w", mp.FormName(), err)
		}
		p := part{
			FieldName:   mp.FormName(),
			FileName:    mp.FileName(),
			ContentType: mp.Header.Get("Content-Type"),
			Data:        data,
		}
		parts = append(parts, p)
		if h.Debug {
			h.Log.Info("multipart part",
				"field", p.FieldName, "filename", p.FileName,
				"content_type", p.ContentType, "bytes", len(p.Data),
				"looks_like_fit", isFIT(p.Data), "looks_like_json", isJSON(p),
			)
		}
	}
	return parts, nil
}

// fitBytes returns the first part that looks like a FIT file (by magic bytes),
// falling back to a .fit filename.
func (h *Handler) fitBytes(parts parsedParts) []byte {
	for _, p := range parts {
		if isFIT(p.Data) {
			return p.Data
		}
	}
	return nil
}

// metaBytes returns the raw metadata JSON if any part looks like JSON.
func (h *Handler) metaBytes(parts parsedParts) []byte {
	for _, p := range parts {
		if isJSON(p) {
			return p.Data
		}
	}
	return nil
}

func (h *Handler) ingest(ctx context.Context, parts parsedParts) error {
	fit := h.fitBytes(parts)
	meta := h.metaBytes(parts)

	sum := sha256.Sum256(fit)
	shaHex := hex.EncodeToString(sum[:])

	// Archive raw payloads first, always — so even an unparseable file is kept
	// for inspection.
	now := time.Now().UTC()
	base := fmt.Sprintf("raw/%s/%d-%s", now.Format("2006/01/02"), now.UnixNano(), shaHex[:8])
	fitURI, err := h.Storage.Put(ctx, base+".fit", fit, "application/octet-stream")
	if err != nil {
		return fmt.Errorf("archive fit: %w", err)
	}
	var metaURI string
	if meta != nil {
		metaURI, err = h.Storage.Put(ctx, base+".json", meta, "application/json")
		if err != nil {
			return fmt.Errorf("archive metadata: %w", err)
		}
	}

	// Parse.
	res, err := fitparse.Parse(fit)
	if err != nil {
		return fmt.Errorf("parse fit (raw archived at %s): %w", fitURI, err)
	}
	if len(res.Activities) == 0 {
		return fmt.Errorf("fit contained no activities (raw archived at %s)", fitURI)
	}

	source := extractSource(meta)

	for i, a := range res.Activities {
		row := store.ActivityRow{
			// Multisport files yield several sessions from one FIT; suffix the
			// dedup hash so each session gets its own row.
			FitSHA256:  fitDedupKey(shaHex, i, len(res.Activities)),
			Source:     source,
			RawFitURI:  fitURI,
			RawMetaURI: metaURI,
			Metadata:   meta,
			Activity:   a,
		}
		id, err := h.DB.InsertActivity(ctx, row)
		if err != nil {
			return err
		}
		h.Log.Info("activity ingested",
			"id", id, "sport", a.Sport, "start", a.StartTime,
			"samples", len(a.Samples), "distance_m", deref(a.DistanceM),
			"source", derefStr(source),
		)
	}
	return nil
}

func fitDedupKey(sha string, idx, total int) string {
	if total <= 1 {
		return sha
	}
	return fmt.Sprintf("%s#%d", sha, idx)
}

// extractSource makes a best-effort guess at the originating app from the
// RunGap metadata. The exact schema is unknown, so we probe common keys and
// simply return nil if none match.
func extractSource(meta []byte) *string {
	if len(meta) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(meta, &m); err != nil {
		return nil
	}
	for _, k := range []string{"source", "sourceApp", "sourceName", "app", "application", "activitySource", "origin"} {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return &s
			}
		}
	}
	return nil
}

// isFIT reports whether b starts with a valid FIT header (".FIT" magic at
// offset 8).
func isFIT(b []byte) bool {
	return len(b) >= 12 && bytes.Equal(b[8:12], []byte(".FIT"))
}

func isJSON(p part) bool {
	if p.ContentType == "application/json" {
		return true
	}
	trimmed := bytes.TrimSpace(p.Data)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return false
	}
	return json.Valid(trimmed)
}

func flattenHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func derefStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
