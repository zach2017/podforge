package provisioner

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Auth implements the dashboard's single-admin login.
//
// The admin token (a random secret created at install time) is exchanged for
// a session cookie that is HttpOnly, Secure and SameSite=Strict, so page
// scripts can never read it and other sites can never send it. The cookie is
// an HMAC-signed expiry time: sessions survive a restart of the provisioner
// and need no server-side storage.
//
// For anything beyond a personal cluster, put real identity in front of the
// dashboard (OIDC via oauth2-proxy or an Istio RequestAuthentication) and
// keep this token as a break-glass credential.
type Auth struct {
	tokenDigest [sha256.Size]byte
	key         []byte
	ttl         time.Duration
	secure      bool
	now         func() time.Time

	mu       sync.Mutex
	failures []time.Time
}

const (
	maxLoginFailuresPerMinute = 10
	csrfHeader                = "X-Requested-With"
	csrfValue                 = "podforge"
)

// NewAuth loads the admin token and the session signing key from files
// (mounted from a Secret into the provisioner container only).
func NewAuth(cfg *Config) (*Auth, error) {
	token, err := readSecretFile(cfg.Auth.AdminTokenFile, 16)
	if err != nil {
		return nil, fmt.Errorf("admin token: %w", err)
	}
	key, err := readSecretFile(cfg.Auth.SessionKeyFile, 32)
	if err != nil {
		return nil, fmt.Errorf("session key: %w", err)
	}
	return &Auth{
		tokenDigest: sha256.Sum256([]byte(token)),
		key:         []byte(key),
		ttl:         cfg.Auth.SessionTTL.D(),
		secure:      cfg.Auth.CookieSecure,
		now:         time.Now,
	}, nil
}

func readSecretFile(path string, minLen int) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if len(v) < minLen {
		return "", fmt.Errorf("%s must contain at least %d characters", path, minLen)
	}
	return v, nil
}

func (a *Auth) cookieName() string {
	if a.secure {
		// The __Host- prefix makes browsers refuse the cookie unless it is
		// Secure, host-only and Path=/, so a workspace served from a
		// sub-domain cannot overwrite the dashboard's session.
		return "__Host-podforge-session"
	}
	return "podforge-session"
}

func (a *Auth) sign(payload string) string {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *Auth) newSession() (value string, expires time.Time, err error) {
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", time.Time{}, err
	}
	expires = a.now().Add(a.ttl)
	payload := "v1." + strconv.FormatInt(expires.Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString(nonce[:])
	return payload + "." + a.sign(payload), expires, nil
}

// sessionExpiry returns when the request's session ends, or false when the
// request carries no valid session.
func (a *Auth) sessionExpiry(r *http.Request) (time.Time, bool) {
	c, err := r.Cookie(a.cookieName())
	if err != nil {
		return time.Time{}, false
	}
	i := strings.LastIndexByte(c.Value, '.')
	if i < 0 {
		return time.Time{}, false
	}
	payload, mac := c.Value[:i], c.Value[i+1:]
	if subtle.ConstantTimeCompare([]byte(mac), []byte(a.sign(payload))) != 1 {
		return time.Time{}, false
	}
	parts := strings.Split(payload, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return time.Time{}, false
	}
	unix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	expires := time.Unix(unix, 0)
	return expires, a.now().Before(expires)
}

var errTooManyAttempts = errors.New("too many failed sign-in attempts; wait a minute and try again")

// login checks the admin token and, when it matches, sets the session cookie.
func (a *Auth) login(w http.ResponseWriter, token string) (time.Time, error) {
	a.mu.Lock()
	cutoff := a.now().Add(-time.Minute)
	recent := a.failures[:0]
	for _, t := range a.failures {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	a.failures = recent
	blocked := len(recent) >= maxLoginFailuresPerMinute
	a.mu.Unlock()
	if blocked {
		return time.Time{}, errTooManyAttempts
	}

	digest := sha256.Sum256([]byte(strings.TrimSpace(token)))
	if subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) != 1 {
		a.mu.Lock()
		a.failures = append(a.failures, a.now())
		a.mu.Unlock()
		return time.Time{}, apiError(http.StatusUnauthorized, "the admin token is not correct")
	}
	value, expires, err := a.newSession()
	if err != nil {
		return time.Time{}, err
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName(), Value: value, Path: "/", Expires: expires,
		HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode,
	})
	return expires, nil
}

func (a *Auth) logout(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode,
	})
}

// sameOrigin rejects state-changing requests that a browser could have been
// tricked into sending from another site. Three independent checks:
//   - a custom header, which cross-origin pages cannot add without a CORS
//     preflight (and this API never answers preflights);
//   - Sec-Fetch-Site, set by every current browser and not forgeable by pages;
//   - Origin, which must name the host the request was sent to.
func sameOrigin(r *http.Request) error {
	if r.Header.Get(csrfHeader) != csrfValue {
		return apiError(http.StatusForbidden, "missing %s header", csrfHeader)
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return apiError(http.StatusForbidden, "cross-site request refused")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return apiError(http.StatusForbidden, "cross-origin request refused")
		}
	}
	return nil
}
