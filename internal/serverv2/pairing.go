package serverv2

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	whatwgurl "github.com/nlnwa/whatwg-url/url"

	"github.com/rotemmiz/opcode42/internal/auth"
)

const (
	pairingLifetime = 5 * time.Minute
	pairingCapacity = 1000
	pairingPrefix   = "/auth/connect/"
)

type pairingRoutes struct {
	config auth.Config
	mu     sync.Mutex
	codes  map[string]time.Time
}

func (p *pairingRoutes) issue(w http.ResponseWriter, _ *http.Request) {
	var random [16]byte
	_, _ = rand.Read(random[:])
	code := base64.RawURLEncoding.EncodeToString(random[:])
	p.mu.Lock()
	now := time.Now()
	var oldest string
	for existing, expires := range p.codes {
		if !now.Before(expires) {
			delete(p.codes, existing)
			continue
		}
		if oldest == "" || expires.Before(p.codes[oldest]) {
			oldest = existing
		}
	}
	if len(p.codes) >= pairingCapacity {
		delete(p.codes, oldest)
	}
	p.codes[code] = now.Add(pairingLifetime)
	p.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Code      string `json:"code"`
		ExpiresIn int    `json:"expires_in"`
	}{code, int(pairingLifetime / time.Second)})
}

func (p *pairingRoutes) redeem(w http.ResponseWriter, r *http.Request) {
	code, _ := url.PathUnescape(chi.URLParam(r, "code"))
	p.mu.Lock()
	expires := p.codes[code]
	delete(p.codes, code)
	p.mu.Unlock()
	browser := strings.Contains(r.Header.Get("Accept"), "text/html")
	token := ""
	now := time.Now()
	if now.Before(expires) {
		token = p.config.IssueV2Session(now)
	}
	if token == "" {
		if browser {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "This pairing link expired or was already used. Run `opencode pair` to get a new one.")
			return
		}
		writeJSON(w, http.StatusUnauthorized, apiError{Tag: "UnauthorizedError", Message: "Pairing link expired or already used"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !browser {
		writeJSON(w, http.StatusOK, struct {
			Token string `json:"token"`
		}{token})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName(r.Host), Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(auth.V2SessionTTL / time.Second)})
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusFound)
}

func isPairingConnect(r *http.Request) bool {
	code, found := strings.CutPrefix(strings.TrimRight(r.URL.EscapedPath(), "/"), pairingPrefix)
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && found && code != "" && !strings.ContainsRune(code, '/')
}

func sessionCookieName(host string) string {
	parsed, err := whatwgurl.Parse("http://" + host)
	if err == nil && parsed.Port() != "" {
		return "opencode_session_" + parsed.Port()
	}
	return "opencode_session"
}

func authorizesSessionCookie(config auth.Config, r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookieName(r.Host))
	if err != nil {
		return false
	}
	if value, present := combinedHeaderValue(r.Header, "Origin"); present {
		origin, err := whatwgurl.Parse(value)
		if r.Host == "" || err != nil || origin.Host() != r.Host {
			return false
		}
	}
	return config.VerifyV2Session(cookie.Value, time.Now())
}
