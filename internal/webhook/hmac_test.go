package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestVerifyHMAC(t *testing.T) {
	key := []byte("my-secret-passkey")
	body := []byte("the raw multipart body bytes")

	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	sum := mac.Sum(nil)

	cases := []struct {
		name string
		sig  string
		want bool
	}{
		{"hex", hex.EncodeToString(sum), true},
		{"base64 std", base64.StdEncoding.EncodeToString(sum), true},
		{"base64 raw", base64.RawStdEncoding.EncodeToString(sum), true},
		{"sha256 prefix", "sha256=" + hex.EncodeToString(sum), true},
		{"whitespace", "  " + hex.EncodeToString(sum) + "\n", true},
		{"wrong", hex.EncodeToString([]byte("not the right digest padding0000")), false},
		{"empty", "", false},
		{"garbage", "!!!not-a-signature!!!", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifyHMAC(key, body, tc.sig); got != tc.want {
				t.Fatalf("verifyHMAC(%q) = %v, want %v", tc.sig, got, tc.want)
			}
		})
	}
}

func TestVerifyHMACWrongKey(t *testing.T) {
	body := []byte("body")
	mac := hmac.New(sha256.New, []byte("key-a"))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	if verifyHMAC([]byte("key-b"), body, sig) {
		t.Fatal("signature from a different key must not verify")
	}
}
