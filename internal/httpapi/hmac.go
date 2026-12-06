package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const sha256Prefix = "sha256="

// signatureValid reports whether header carries an HMAC-SHA256 of body under
// secret.
//
// GitHub always sends "sha256=<hex>" so requirePrefix is true there. Vikunja's
// header format varies by version, so its caller accepts the hex with or
// without the prefix.
//
// body must be the bytes as received. Re-encoding parsed JSON changes them and
// the comparison then always fails (SPEC 6).
func signatureValid(body []byte, header, secret string, requirePrefix bool) bool {
	if secret == "" || header == "" {
		return false
	}
	sig := header
	if rest, ok := strings.CutPrefix(header, sha256Prefix); ok {
		sig = rest
	} else if requirePrefix {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	// Constant time: a byte-by-byte compare leaks the prefix length.
	return hmac.Equal(got, mac.Sum(nil))
}
