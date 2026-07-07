package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// verifyHMAC checks that provided (the value of the signature header) is a valid
// HMAC-SHA256 of body using key.
//
// RunGap does not publish the exact wire encoding of the signature, so we accept
// both hex and base64 (standard and URL-safe) representations and tolerate an
// optional "sha256=" prefix. Comparison is constant-time.
func verifyHMAC(key, body []byte, provided string) bool {
	provided = strings.TrimSpace(provided)
	if provided == "" {
		return false
	}
	// Some senders prefix the scheme, e.g. "sha256=<sig>".
	if i := strings.IndexByte(provided, '='); i >= 0 && strings.EqualFold(provided[:i], "sha256") {
		provided = provided[i+1:]
	}

	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	expected := mac.Sum(nil)

	// Try each decoding of the provided signature; a match on any means valid.
	for _, decoded := range decodeCandidates(provided) {
		if hmac.Equal(decoded, expected) {
			return true
		}
	}
	return false
}

func decodeCandidates(s string) [][]byte {
	var out [][]byte
	if b, err := hex.DecodeString(s); err == nil {
		out = append(out, b)
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		out = append(out, b)
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		out = append(out, b)
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		out = append(out, b)
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		out = append(out, b)
	}
	return out
}
