package auth

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestV2SessionPinnedMACAndExpiry(t *testing.T) {
	cfg := Config{Username: "opencode", Password: "pairing fixture: λ"}
	now := time.Unix(1700000000, 987000000)
	// Independent HMAC-SHA256 vector using the pinned Node implementation's
	// password -> label key derivation and unpadded base64url encoding.
	const want = "1702592000.RxYp8E5ioy7qzmepdhR6YTd_DIKsWZG5JLBhO0d7XgE"
	if got := cfg.IssueV2Session(now); got != want {
		t.Fatalf("token=%q want %q", got, want)
	}
	expiry := time.Unix(1702592000, 0)
	if !cfg.VerifyV2Session(want, now) || !cfg.VerifyV2Session(want, expiry.Add(-time.Millisecond)) || cfg.VerifyV2Session(want, expiry) {
		t.Fatal("expiry boundary differs from pinned millisecond check")
	}
	rotated := cfg
	rotated.Password += "rotated"
	if rotated.VerifyV2Session(want, now) {
		t.Fatal("password rotation retained token")
	}
	if (Config{}).IssueV2Session(now) != "" || (Config{}).VerifyV2Session(want, now) {
		t.Fatal("unprotected server issued or accepted token")
	}
	for _, token := range []string{"", "1702592000", want + ".", want + "=", "-" + want, "+" + want, "1e12.bad", "9007199254740992.bad", "18446744073709551616.bad", "1702592000.bad", strings.Replace(want, "1702592000", "1702592001", 1)} {
		if cfg.VerifyV2Session(token, now) {
			t.Errorf("accepted invalid %q", token)
		}
	}
	// JavaScript Number accepts leading zeroes, but the MAC signs their exact spelling.
	leading := "001702592000"
	if !cfg.VerifyV2Session(leading+"."+cfg.signV2Token(v2SessionKey, leading), now) {
		t.Fatal("rejected signed leading-zero expiry")
	}
}

func TestV2BasicSessionPreservesPrecedenceAndV1(t *testing.T) {
	cfg := Config{Username: "opencode", Password: "password"}
	token := cfg.IssueV2Session(time.Now())
	credential := base64.StdEncoding.EncodeToString([]byte("opencode:" + token))
	header := "Basic " + credential
	if !cfg.AuthorizesBasic(header, "") || !cfg.AuthorizesBasic("", credential) {
		t.Fatal("V2 Basic rejected session token")
	}
	wrongUser := base64.StdEncoding.EncodeToString([]byte("someone:" + token))
	if cfg.AuthorizesBasic("Basic "+wrongUser, "") {
		t.Fatal("token bypassed username")
	}
	if cfg.AuthorizesBasic(header, "invalid") {
		t.Fatal("header overrode invalid nonempty query token")
	}
	if cfg.AuthorizesBasic(header, "\n"+credential) || cfg.AuthorizesBasic(header+"\r\n", "") {
		t.Fatal("accepted newline in Basic credential")
	}
	if cfg.authorized("opencode", token) {
		t.Fatal("V1 password check accepted a V2 session")
	}
	password := base64.StdEncoding.EncodeToString([]byte("opencode:password"))
	if !cfg.AuthorizesBasic("Basic "+password, "") {
		t.Fatal("V2 password authentication regressed")
	}
}
