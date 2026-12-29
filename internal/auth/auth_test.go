package auth

import "testing"

// TestAuthorizedConstantTime exercises the credential comparison directly,
// covering the both-fields-checked behaviour the timing-safe path relies on: a
// username mismatch must not pass just because the password matched, and vice
// versa, and length differences must fail closed without panicking.
func TestAuthorizedConstantTime(t *testing.T) {
	c := Config{Username: "opencode", Password: "secret"}
	cases := []struct {
		user, pass string
		want       bool
	}{
		{"opencode", "secret", true},
		{"opencode", "wrong", false},
		{"intruder", "secret", false},
		{"intruder", "wrong", false},
		{"", "", false},
		{"opencode", "", false},
		{"opencode", "secretsecret", false},
		{"op", "secret", false},
	}
	for _, tc := range cases {
		if got := c.authorized(tc.user, tc.pass); got != tc.want {
			t.Errorf("authorized(%q, %q) = %v, want %v", tc.user, tc.pass, got, tc.want)
		}
	}
}
