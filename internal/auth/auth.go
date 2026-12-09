package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
)

const (
	// SessionCookieName is the signed authentication cookie name.
	SessionCookieName = "feedback_session"

	sessionTTL     = 30 * 24 * time.Hour
	minPasswordLen = 8
	maxPasswordLen = 72
)

var (
	// ErrSetupAlreadyComplete is returned if SetupPassword is called when authentication is already configured.
	ErrSetupAlreadyComplete = errors.New("setup already completed")
	// ErrInvalidPasswordLength is returned when a password falls outside bcrypt's 8-72 byte bounds.
	ErrInvalidPasswordLength = errors.New("password must be between 8 and 72 bytes")
)

// Manager handles admin session auth, setup/reset, feed bearer tokens, and WebSocket origin checks.
type Manager struct {
	store           *db.Store
	cfg             config.Config
	envPasswordHash string
	publicURL       *url.URL
	pwMu            sync.Mutex
}

// NewManager creates an auth Manager backed by store and cfg.
func NewManager(store *db.Store, cfg config.Config) (*Manager, error) {
	if store == nil {
		return nil, errors.New("store is required")
	}

	m := &Manager{
		store: store,
		cfg:   cfg,
	}

	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid PublicURL %q", cfg.PublicURL)
		}
		m.publicURL = u
	}

	if cfg.PasswordHash != "" {
		if _, err := bcrypt.Cost([]byte(cfg.PasswordHash)); err != nil {
			return nil, fmt.Errorf("invalid FEEDBACK_PASSWORD_HASH: %w", err)
		}
		m.envPasswordHash = cfg.PasswordHash
	} else if cfg.Password != "" {
		if err := validatePasswordLength(cfg.Password); err != nil {
			return nil, fmt.Errorf("invalid FEEDBACK_PASSWORD: %w", err)
		}
		h, err := bcrypt.GenerateFromPassword([]byte(cfg.Password), bcrypt.DefaultCost)
		if err != nil {
			return nil, fmt.Errorf("hash FEEDBACK_PASSWORD: %w", err)
		}
		m.envPasswordHash = string(h)
	}

	return m, nil
}

// SetupRequired reports whether initial admin password setup is still needed.
func (m *Manager) SetupRequired(ctx context.Context) (bool, error) {
	if m.cfg.AuthDisabled || m.envPasswordHash != "" {
		return false, nil
	}
	h, ok, err := m.store.GetSetting(ctx, "password_hash")
	if err != nil {
		return false, err
	}
	return !ok || strings.TrimSpace(h) == "", nil
}

// SetupPassword sets the initial admin password on first run.
func (m *Manager) SetupPassword(ctx context.Context, pw string) error {
	m.pwMu.Lock()
	defer m.pwMu.Unlock()

	req, err := m.SetupRequired(ctx)
	if err != nil {
		return err
	}
	if !req {
		return ErrSetupAlreadyComplete
	}
	if err := validatePasswordLength(pw); err != nil {
		return err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	return m.store.SetSetting(ctx, "password_hash", string(h))
}

// ResetPassword replaces the stored admin password hash and rotates session_secret to invalidate old cookies.
func (m *Manager) ResetPassword(ctx context.Context, pw string) error {
	m.pwMu.Lock()
	defer m.pwMu.Unlock()

	if err := validatePasswordLength(pw); err != nil {
		return err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	if err := m.store.SetSetting(ctx, "password_hash", string(h)); err != nil {
		return err
	}
	newSecret, err := randomHex(32)
	if err != nil {
		return fmt.Errorf("rotate session secret: %w", err)
	}
	return m.store.SetSetting(ctx, "session_secret", newSecret)
}

// VerifyPassword validates pw against env or DB-configured bcrypt hash.
func (m *Manager) VerifyPassword(ctx context.Context, pw string) (bool, error) {
	if pw == "" || len(pw) > maxPasswordLen {
		return false, nil
	}

	hash := m.envPasswordHash
	if hash == "" {
		dbHash, ok, err := m.store.GetSetting(ctx, "password_hash")
		if err != nil {
			return false, err
		}
		if !ok || strings.TrimSpace(dbHash) == "" {
			return false, nil
		}
		hash = dbHash
	}

	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) || errors.Is(err, bcrypt.ErrPasswordTooLong) {
		return false, nil
	}
	return false, err
}

// IssueSessionCookie writes a signed 30-day HttpOnly session cookie.
func (m *Manager) IssueSessionCookie(w http.ResponseWriter, r *http.Request) error {
	secret, err := m.sessionSecret(r.Context())
	if err != nil {
		return err
	}
	nonce, err := randomHex(16)
	if err != nil {
		return err
	}

	exp := time.Now().UTC().Add(sessionTTL)
	payload := fmt.Sprintf("%d.%s", exp.Unix(), nonce)
	sig := signPayload(secret, payload)
	val := payload + "." + base64.RawURLEncoding.EncodeToString(sig)

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    val,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   int(sessionTTL.Seconds()),
		Expires:  exp,
	})
	return nil
}

// ClearSessionCookie deletes the session cookie from the browser.
func (m *Manager) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	})
}

// IsAuthenticated checks whether the request has a valid signed session cookie (or auth is disabled).
func (m *Manager) IsAuthenticated(r *http.Request) bool {
	if m.cfg.AuthDisabled {
		return true
	}
	c, err := r.Cookie(SessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}

	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 || parts[1] == "" {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	nowUnix := time.Now().UTC().Unix()
	if expUnix <= nowUnix || expUnix-nowUnix > int64(sessionTTL.Seconds())+60 {
		return false
	}

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}

	secret, err := m.sessionSecret(r.Context())
	if err != nil {
		return false
	}
	wantSig := signPayload(secret, parts[0]+"."+parts[1])
	return hmac.Equal(gotSig, wantSig)
}

// RequireSession protects routes behind cookie auth, returning 401 JSON for /api/* and /vnc/* and redirecting HTML pages.
func (m *Manager) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.IsAuthenticated(r) {
			next.ServeHTTP(w, r)
			return
		}

		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || p == "/api" || strings.HasPrefix(p, "/vnc/") || p == "/vnc" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"authentication required"}` + "\n"))
			return
		}

		setupReq, err := m.SetupRequired(r.Context())
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		target := "/login"
		if setupReq {
			target = "/setup"
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
}

// FeedToken returns the current feed/media bearer token.
func (m *Manager) FeedToken(ctx context.Context) (string, error) {
	tok, ok, err := m.store.GetSetting(ctx, "feed_token")
	if err != nil {
		return "", err
	}
	if ok && tok != "" {
		return tok, nil
	}
	return m.RotateFeedToken(ctx)
}

// RotateFeedToken generates and persists a new random 24-byte URL-safe feed token, invalidating the prior one.
func (m *Manager) RotateFeedToken(ctx context.Context) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate feed token: %w", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	if err := m.store.SetSetting(ctx, "feed_token", tok); err != nil {
		return "", err
	}
	return tok, nil
}

// ValidFeedToken verifies token against the stored feed_token in constant time.
func (m *Manager) ValidFeedToken(ctx context.Context, token string) bool {
	if token == "" {
		return false
	}
	expected, ok, err := m.store.GetSetting(ctx, "feed_token")
	if err != nil || !ok || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

// SameOriginWebSocket verifies that the request Origin header is present and matches r.Host or PublicURL.
func (m *Manager) SameOriginWebSocket(r *http.Request) bool {
	var pub *url.URL
	if m != nil {
		pub = m.publicURL
	}
	return SameOriginRequest(r, pub)
}

// SameOriginRequest verifies that the request Origin header is present and matches r.Host or publicURL.
func SameOriginRequest(r *http.Request, publicURL *url.URL) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}

	if publicURL != nil {
		if strings.EqualFold(u.Scheme, publicURL.Scheme) && hostsMatch(u.Scheme, u.Host, publicURL.Host) {
			return true
		}
	}

	if r.Host != "" {
		reqScheme := "http"
		if isHTTPS(r) {
			reqScheme = "https"
		}
		if strings.EqualFold(u.Scheme, reqScheme) && hostsMatch(u.Scheme, u.Host, r.Host) {
			return true
		}
	}

	return false
}

func (m *Manager) sessionSecret(ctx context.Context) ([]byte, error) {
	raw, ok, err := m.store.GetSetting(ctx, "session_secret")
	if err != nil {
		return nil, err
	}
	if !ok || raw == "" {
		hexStr, err := randomHex(32)
		if err != nil {
			return nil, err
		}
		if err := m.store.SetSetting(ctx, "session_secret", hexStr); err != nil {
			return nil, err
		}
		raw = hexStr
	}
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) == 0 {
		return nil, errors.New("corrupt session_secret")
	}
	return b, nil
}

func signPayload(secret []byte, payload string) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func validatePasswordLength(pw string) error {
	if len(pw) < minPasswordLen || len(pw) > maxPasswordLen {
		return ErrInvalidPasswordLength
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if xfp == "" {
		return false
	}
	first := strings.TrimSpace(strings.Split(xfp, ",")[0])
	return strings.EqualFold(first, "https")
}

func hostsMatch(scheme, a, b string) bool {
	return normalizeHostPort(scheme, a) == normalizeHostPort(scheme, b)
}

func normalizeHostPort(scheme, hostport string) string {
	hostport = strings.ToLower(strings.TrimSpace(hostport))
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		h = hostport
		switch strings.ToLower(scheme) {
		case "https":
			p = "443"
		default:
			p = "80"
		}
	}
	return net.JoinHostPort(h, p)
}
