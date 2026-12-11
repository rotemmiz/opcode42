package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// V2SessionTTL matches the pinned V2 pairing session lifetime.
const V2SessionTTL = 30 * 24 * time.Hour

const v2SessionKey = "opencode-session-v1"
const maxV2SessionExpiry = uint64(9007199254740991) // JavaScript Number.MAX_SAFE_INTEGER.

// IssueV2Session signs an expiry with a password-derived, domain-separated key.
// An unprotected server cannot mint a pairing session.
func (c Config) IssueV2Session(now time.Time) string {
	if !c.Required() {
		return ""
	}
	expires := strconv.FormatInt(now.Unix()+int64(V2SessionTTL/time.Second), 10)
	return expires + "." + c.signV2Session(expires)
}

// VerifyV2Session accepts the exact signed expiry spelling, including leading
// zeroes, and rejects tokens at the expiry millisecond. Rotating the server
// password revokes all previously issued sessions.
func (c Config) VerifyV2Session(token string, now time.Time) bool {
	if !c.Required() {
		return false
	}
	expires, signature, found := strings.Cut(token, ".")
	if !found || expires == "" || strings.ContainsRune(signature, '.') {
		return false
	}
	for i := range len(expires) {
		if expires[i] < '0' || expires[i] > '9' {
			return false
		}
	}
	seconds, err := strconv.ParseUint(expires, 10, 64)
	if err != nil || seconds > maxV2SessionExpiry || float64(seconds)*1000 <= float64(now.UnixMilli()) {
		return false
	}
	return hmac.Equal([]byte(signature), []byte(c.signV2Session(expires)))
}

func (c Config) signV2Session(expires string) string {
	derive := hmac.New(sha256.New, []byte(c.Password))
	_, _ = derive.Write([]byte(v2SessionKey))
	sign := hmac.New(sha256.New, derive.Sum(nil))
	_, _ = sign.Write([]byte(expires))
	return base64.RawURLEncoding.EncodeToString(sign.Sum(nil))
}
