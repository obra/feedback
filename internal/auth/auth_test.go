package auth

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
)

func openAuthStore(t *testing.T) *db.Store {
	t.Helper()
	st, err := db.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSetupVerifyAndResetPassword(t *testing.T) {
	ctx := context.Background()
	st := openAuthStore(t)

	mgr, err := NewManager(st, config.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	req, err := mgr.SetupRequired(ctx)
	if err != nil || !req {
		t.Fatalf("SetupRequired = (%v, %v), want (true, nil)", req, err)
	}

	// Reject short and overlong passwords.
	if err := mgr.SetupPassword(ctx, "short"); err == nil {
		t.Fatalf("expected error for <8 byte password")
	}
	if err := mgr.SetupPassword(ctx, strings.Repeat("a", 73)); err == nil {
		t.Fatalf("expected error for >72 byte password")
	}

	if err := mgr.SetupPassword(ctx, "correct-horse-123"); err != nil {
		t.Fatalf("SetupPassword: %v", err)
	}
	req, err = mgr.SetupRequired(ctx)
	if err != nil || req {
		t.Fatalf("SetupRequired after setup = (%v, %v), want (false, nil)", req, err)
	}

	// Second SetupPassword must be rejected.
	if err := mgr.SetupPassword(ctx, "another-password-123"); err == nil {
		t.Fatalf("expected error on second SetupPassword")
	}

	ok, err := mgr.VerifyPassword(ctx, "correct-horse-123")
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v)", ok, err)
	}
	ok, err = mgr.VerifyPassword(ctx, "wrong-password")
	if err != nil || ok {
		t.Fatalf("VerifyPassword invalid = (%v, %v)", ok, err)
	}

	// Issue a cookie, then reset password and verify old cookie becomes invalid.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "http://localhost:8090/login", nil)
	if err := mgr.IssueSessionCookie(rec, r); err != nil {
		t.Fatalf("IssueSessionCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}

	authedReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/", nil)
	authedReq.AddCookie(cookies[0])
	if !mgr.IsAuthenticated(authedReq) {
		t.Fatalf("expected cookie valid before ResetPassword")
	}

	if err := mgr.ResetPassword(ctx, "new-strong-password"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if mgr.IsAuthenticated(authedReq) {
		t.Fatalf("expected old cookie invalidated after ResetPassword rotated session_secret")
	}

	ok, err = mgr.VerifyPassword(ctx, "new-strong-password")
	if err != nil || !ok {
		t.Fatalf("VerifyPassword after reset = (%v, %v)", ok, err)
	}
	if okOld, _ := mgr.VerifyPassword(ctx, "correct-horse-123"); okOld {
		t.Fatalf("old password should no longer verify")
	}
}

func TestEnvPasswordModesAndAuthDisabled(t *testing.T) {
	ctx := context.Background()

	t.Run("plain env password", func(t *testing.T) {
		st := openAuthStore(t)
		mgr, err := NewManager(st, config.Config{Password: "env-password-123"})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if req, _ := mgr.SetupRequired(ctx); req {
			t.Fatalf("expected SetupRequired false with FEEDBACK_PASSWORD")
		}
		if ok, err := mgr.VerifyPassword(ctx, "env-password-123"); err != nil || !ok {
			t.Fatalf("VerifyPassword = (%v, %v)", ok, err)
		}
	})

	t.Run("invalid env password length", func(t *testing.T) {
		st := openAuthStore(t)
		if _, err := NewManager(st, config.Config{Password: "short"}); err == nil {
			t.Fatalf("expected error for short FEEDBACK_PASSWORD")
		}
	})

	t.Run("bcrypt hash env password", func(t *testing.T) {
		st := openAuthStore(t)
		hash, err := bcrypt.GenerateFromPassword([]byte("hashed-secret-pw"), bcrypt.MinCost)
		if err != nil {
			t.Fatalf("bcrypt: %v", err)
		}
		mgr, err := NewManager(st, config.Config{PasswordHash: string(hash)})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if req, _ := mgr.SetupRequired(ctx); req {
			t.Fatalf("expected SetupRequired false with FEEDBACK_PASSWORD_HASH")
		}
		if ok, err := mgr.VerifyPassword(ctx, "hashed-secret-pw"); err != nil || !ok {
			t.Fatalf("VerifyPassword = (%v, %v)", ok, err)
		}
	})

	t.Run("malformed bcrypt hash rejected", func(t *testing.T) {
		st := openAuthStore(t)
		if _, err := NewManager(st, config.Config{PasswordHash: "not-bcrypt"}); err == nil {
			t.Fatalf("expected error for malformed FEEDBACK_PASSWORD_HASH")
		}
	})

	t.Run("auth disabled", func(t *testing.T) {
		st := openAuthStore(t)
		mgr, err := NewManager(st, config.Config{AuthDisabled: true})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if req, _ := mgr.SetupRequired(ctx); req {
			t.Fatalf("expected SetupRequired false when AuthDisabled")
		}
		r := httptest.NewRequest(http.MethodGet, "http://localhost:8090/api/sources", nil)
		if !mgr.IsAuthenticated(r) {
			t.Fatalf("expected IsAuthenticated true when AuthDisabled")
		}
		called := false
		h := mgr.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if !called || rec.Code != http.StatusOK {
			t.Fatalf("RequireSession when AuthDisabled: called=%v code=%d", called, rec.Code)
		}
	})
}

func TestCookieAttributesAndRequireSession(t *testing.T) {
	ctx := context.Background()
	st := openAuthStore(t)
	mgr, err := NewManager(st, config.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	protected := mgr.RequireSession(next)

	// Unauthenticated API & VNC requests get 401 JSON.
	for _, p := range []string{"/api/sources", "/vnc/websockify"} {
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost:8090"+p, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s status = %d, want 401", p, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s content-type = %q, want application/json", p, rec.Header().Get("Content-Type"))
		}
	}

	// Unauthenticated HTML page redirects to /setup before password set.
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost:8090/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("before setup redirect = (%d, %q), want (303, /setup)", rec.Code, rec.Header().Get("Location"))
	}

	if err := mgr.SetupPassword(ctx, "valid-pass-123"); err != nil {
		t.Fatalf("SetupPassword: %v", err)
	}

	// Unauthenticated HTML page redirects to /login after setup.
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost:8090/browser", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("after setup redirect = (%d, %q), want (303, /login)", rec.Code, rec.Header().Get("Location"))
	}

	// Plain HTTP cookie: HttpOnly, SameSite=Lax, MaxAge=30d, Secure=false.
	recHTTP := httptest.NewRecorder()
	if err := mgr.IssueSessionCookie(recHTTP, httptest.NewRequest(http.MethodPost, "http://localhost:8090/login", nil)); err != nil {
		t.Fatalf("IssueSessionCookie http: %v", err)
	}
	cHTTP := recHTTP.Result().Cookies()[0]
	if !cHTTP.HttpOnly || cHTTP.SameSite != http.SameSiteLaxMode || cHTTP.MaxAge != 30*24*3600 || cHTTP.Secure {
		t.Fatalf("unexpected HTTP cookie attributes: %+v", cHTTP)
	}

	// HTTPS via X-Forwarded-Proto or TLS sets Secure=true.
	recXF := httptest.NewRecorder()
	rXF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/login", nil)
	rXF.Header.Set("X-Forwarded-Proto", "https")
	_ = mgr.IssueSessionCookie(recXF, rXF)
	if !recXF.Result().Cookies()[0].Secure {
		t.Errorf("expected Secure=true with X-Forwarded-Proto: https")
	}

	recTLS := httptest.NewRecorder()
	rTLS := httptest.NewRequest(http.MethodPost, "https://localhost:8444/login", nil)
	rTLS.TLS = &tls.ConnectionState{}
	_ = mgr.IssueSessionCookie(recTLS, rTLS)
	if !recTLS.Result().Cookies()[0].Secure {
		t.Errorf("expected Secure=true with r.TLS != nil")
	}

	// Authenticated request passes through.
	recOK := httptest.NewRecorder()
	rOK := httptest.NewRequest(http.MethodGet, "http://localhost:8090/", nil)
	rOK.AddCookie(cHTTP)
	protected.ServeHTTP(recOK, rOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200", recOK.Code)
	}

	// Tampered cookie rejected.
	badCookie := *cHTTP
	badCookie.Value = badCookie.Value + "tamper"
	rBad := httptest.NewRequest(http.MethodGet, "http://localhost:8090/", nil)
	rBad.AddCookie(&badCookie)
	if mgr.IsAuthenticated(rBad) {
		t.Fatalf("expected tampered cookie rejected")
	}

	// ClearSessionCookie sets MaxAge < 0.
	recClear := httptest.NewRecorder()
	mgr.ClearSessionCookie(recClear, rXF)
	cClear := recClear.Result().Cookies()[0]
	if cClear.MaxAge >= 0 || !cClear.Secure {
		t.Fatalf("unexpected cleared cookie: %+v", cClear)
	}
}

func TestFeedTokenAndSameOriginWebSocket(t *testing.T) {
	ctx := context.Background()
	st := openAuthStore(t)
	mgr, err := NewManager(st, config.Config{
		PublicURL: "https://magic-kingdom.trout-rigel.ts.net:8444",
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	tok, err := mgr.FeedToken(ctx)
	if err != nil || tok == "" {
		t.Fatalf("FeedToken = (%q, %v)", tok, err)
	}
	if !mgr.ValidFeedToken(ctx, tok) {
		t.Fatalf("ValidFeedToken rejected valid token")
	}
	if mgr.ValidFeedToken(ctx, "") || mgr.ValidFeedToken(ctx, "wrong-token") {
		t.Fatalf("ValidFeedToken accepted invalid token")
	}

	tok2, err := mgr.RotateFeedToken(ctx)
	if err != nil || tok2 == "" || tok2 == tok {
		t.Fatalf("RotateFeedToken = (%q, %v), old=%q", tok2, err, tok)
	}
	if mgr.ValidFeedToken(ctx, tok) {
		t.Fatalf("old feed token remained valid after rotation")
	}
	if !mgr.ValidFeedToken(ctx, tok2) {
		t.Fatalf("new feed token rejected")
	}

	wsCases := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{name: "missing origin", host: "localhost:8090", origin: "", want: false},
		{name: "null origin", host: "localhost:8090", origin: "null", want: false},
		{name: "evil origin", host: "localhost:8090", origin: "https://evil.example", want: false},
		{name: "wrong port", host: "localhost:8090", origin: "http://localhost:9999", want: false},
		{name: "matches r.Host", host: "localhost:8090", origin: "http://localhost:8090", want: true},
		{name: "matches PublicURL behind proxy", host: "127.0.0.1:8090", origin: "https://magic-kingdom.trout-rigel.ts.net:8444", want: true},
		{name: "scheme mismatch with PublicURL", host: "127.0.0.1:8090", origin: "http://magic-kingdom.trout-rigel.ts.net:8444", want: false},
	}
	for _, tc := range wsCases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/vnc/websockify", nil)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if got := mgr.SameOriginWebSocket(r); got != tc.want {
				t.Fatalf("SameOriginWebSocket(host=%q, origin=%q) = %v, want %v", tc.host, tc.origin, got, tc.want)
			}
		})
	}
}

func TestSetupPasswordConcurrentAtomicity(t *testing.T) {
	ctx := context.Background()
	st := openAuthStore(t)
	mgr, err := NewManager(st, config.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs <- mgr.SetupPassword(ctx, "concurrent-pw-"+strings.Repeat("x", idx+1))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	var successes, alreadyComplete, unexpected int
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case err == ErrSetupAlreadyComplete:
			alreadyComplete++
		default:
			unexpected++
			t.Errorf("unexpected error from SetupPassword: %v", err)
		}
	}
	if successes != 1 || alreadyComplete != workers-1 || unexpected != 0 {
		t.Fatalf("concurrent SetupPassword results: successes=%d alreadyComplete=%d unexpected=%d, want (1, %d, 0)",
			successes, alreadyComplete, unexpected, workers-1)
	}
}
