package auth

import (
	"crypto/subtle"
	"encoding/base64"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	defaultUsername = "opencode"
	// BasicChallenge is the exact challenge opencode sends on 401
	// (authorization.ts:11).
	BasicChallenge = `Basic realm="Secure Area"`
)

var basicRe = regexp.MustCompile(`(?i)^Basic\s+(.+)$`)

// Config holds the resolved auth settings for the daemon.
type Config struct {
	Username string
	Password string
}

// Required reports whether auth is active. opencode treats auth as required only
// when the password env var is set and non-empty (auth.ts:24-34).
func (c Config) Required() bool { return c.Password != "" }

// V2FromEnv uses the fixed username of the native V2 server.
func V2FromEnv() Config {
	return Config{Username: defaultUsername, Password: os.Getenv("OPENCODE_PASSWORD")}
}

// authorized reports whether the presented (user, pass) match the configured
// credentials. Unlike opencode's plain `===` compare (auth.ts:30), Opcode42 uses
// crypto/subtle.ConstantTimeCompare so the response time does not leak how many
// leading bytes of the password were correct (plan 13 §"Auth", threat row
// "Timing attacks on password compare"). Both fields are compared
// unconditionally — using `&` rather than `&&` — so a username mismatch does not
// short-circuit and reveal, via timing, whether the username was right.
func (c Config) authorized(user, pass string) bool {
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(c.Username))
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(c.Password))
	return userOK&passOK == 1
}

// AuthorizesBasic checks the V2 Basic credential. A nonempty decoded query
// token takes precedence over the header, and Base64 must contain no newlines.
func (c Config) AuthorizesBasic(header, token string) bool {
	if strings.ContainsAny(header, "\r\n") || strings.ContainsAny(token, "\r\n") {
		return false
	}
	user, pass := basicCredential(header, token)
	passwordOK := c.authorized(user, pass)
	sessionOK := c.VerifyV2Session(pass, time.Now())
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(c.Username)) == 1
	return passwordOK || (userOK && sessionOK)
}

func basicCredential(header, token string) (string, string) {
	if token != "" {
		return decodeCredential(token)
	}
	if m := basicRe.FindStringSubmatch(header); m != nil {
		return decodeCredential(m[1])
	}
	return "", ""
}

// decodeCredential base64-decodes input and splits on the first ':'. A decode
// failure or a missing ':' yields empty credentials (authorization.ts:61-74).
func decodeCredential(input string) (string, string) {
	raw, err := base64.StdEncoding.DecodeString(input)
	if err != nil {
		return "", ""
	}
	s := string(raw)
	i := strings.IndexByte(s, ':')
	if i == -1 {
		return "", ""
	}
	return s[:i], s[i+1:]
}
