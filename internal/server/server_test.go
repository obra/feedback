package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/obra/feedback/internal/adapters/all"
	"github.com/obra/feedback/internal/auth"
	"github.com/obra/feedback/internal/capture"
	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/media"
	"github.com/obra/feedback/internal/model"
	"github.com/obra/feedback/internal/server"
	"github.com/obra/feedback/internal/version"
)

type stubSupervisor struct {
	mu           sync.Mutex
	chromeOK     bool
	state        string
	recycleCalls int
	recycleErr   error
}

func (s *stubSupervisor) ChromeOK(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chromeOK
}

func (s *stubSupervisor) RecycleChrome(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recycleCalls++
	return s.recycleErr
}

func (s *stubSupervisor) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == "" {
		return "running"
	}
	return s.state
}

type stubTab struct {
	responses []cdp.CapturedResponse
	pageInfo  cdp.PageInfo
}

func (t *stubTab) Navigate(ctx context.Context, targetURL string) error { return nil }
func (t *stubTab) WaitNetworkQuiet(ctx context.Context, quietFor, maxWait time.Duration) error {
	return nil
}
func (t *stubTab) ScrollWheel(ctx context.Context, deltaY float64) error { return nil }
func (t *stubTab) EvalString(ctx context.Context, js string) (string, error) {
	return "", nil
}
func (t *stubTab) CurrentPageInfo(ctx context.Context) (cdp.PageInfo, error) {
	return t.pageInfo, nil
}
func (t *stubTab) ExtractSSRBlobs(ctx context.Context) ([][]byte, error) { return nil, nil }
func (t *stubTab) CookiesForURL(ctx context.Context, targetURL string) (string, error) {
	return "", nil
}
func (t *stubTab) CapturedResponses(ctx context.Context) ([]cdp.CapturedResponse, error) {
	return t.responses, nil
}
func (t *stubTab) Close(ctx context.Context) error { return nil }

type stubBrowser struct {
	mu          sync.Mutex
	navigated   []string
	navigateErr error
	healthErr   error
	openTabFn   func(platform string) (cdp.TabSession, error)
}

func (b *stubBrowser) HealthCheck(ctx context.Context) error { return b.healthErr }
func (b *stubBrowser) OpenCaptureTab(ctx context.Context, platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
	b.mu.Lock()
	fn := b.openTabFn
	b.mu.Unlock()
	if fn != nil {
		return fn(platform)
	}
	return &stubTab{}, nil
}
func (b *stubBrowser) NavigateVisibleTab(ctx context.Context, targetURL string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.navigated = append(b.navigated, targetURL)
	return b.navigateErr
}

type testEnv struct {
	cfg        config.Config
	store      *db.Store
	authMgr    *auth.Manager
	mediaCache *media.Cache
	scheduler  *capture.Scheduler
	browser    *stubBrowser
	supervisor *stubSupervisor
	handler    http.Handler
}

func newTestEnv(t *testing.T, opts ...func(*config.Config)) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Config{
		Addr:            "127.0.0.1:0",
		DBPath:          filepath.Join(tmp, "feedback.db"),
		MediaDir:        filepath.Join(tmp, "media"),
		ThreadSettleSec: 0,
		VNCUpstream:     "http://127.0.0.1:6080",
	}
	for _, fn := range opts {
		fn(&cfg)
	}

	store, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authMgr, err := auth.NewManager(store, cfg)
	if err != nil {
		t.Fatalf("auth.NewManager: %v", err)
	}

	reg := all.NewDefaultRegistry()
	mediaCache := media.NewCache(store, cfg.MediaDir, 10<<20, nil)
	browser := &stubBrowser{}
	sched := capture.NewScheduler(store, reg, browser, nil, mediaCache, capture.Options{
		ScrollCount:    1,
		ScrollMinPause: time.Millisecond,
		ScrollMaxPause: time.Millisecond,
		VNCGracePeriod: 30 * time.Second,
	})
	sup := &stubSupervisor{chromeOK: true, state: "running"}

	h := server.New(server.Deps{
		Config:     cfg,
		Store:      store,
		Auth:       authMgr,
		Registry:   reg,
		Media:      mediaCache,
		Scheduler:  sched,
		Browser:    browser,
		Supervisor: sup,
	})

	return &testEnv{
		cfg:        cfg,
		store:      store,
		authMgr:    authMgr,
		mediaCache: mediaCache,
		scheduler:  sched,
		browser:    browser,
		supervisor: sup,
		handler:    h,
	}
}

func setupAndLogin(t *testing.T, env *testEnv) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": "correct-horse-battery"})
	req := httptest.NewRequest(http.MethodPost, "http://localhost:8090/api/auth/setup", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup status = %d, body = %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie after setup")
	}
	return cookies[0]
}

func doJSONReq(t *testing.T, h http.Handler, method, target string, payload any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPost || method == http.MethodPatch || method == http.MethodDelete {
		req.Header.Set("X-Feedback-Request", "1")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func makeSamplePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 20, G: 110, B: 220, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestHealthEndpoint(t *testing.T) {
	env := newTestEnv(t)

	rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/health", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var hs model.HealthStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &hs); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if hs.Status != "ok" || !hs.DBOK || !hs.ChromeOK || hs.Version != version.Version || hs.ActiveVNCClients != 0 || hs.Paused {
		t.Fatalf("unexpected health status: %+v", hs)
	}

	env.supervisor.mu.Lock()
	env.supervisor.chromeOK = false
	env.supervisor.mu.Unlock()
	env.scheduler.VNCConnected()
	defer env.scheduler.VNCDisconnected()

	rec2 := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/health", nil, nil)
	var hs2 model.HealthStatus
	if err := json.Unmarshal(rec2.Body.Bytes(), &hs2); err != nil {
		t.Fatalf("decode degraded health: %v", err)
	}
	if hs2.Status != "degraded" || !hs2.DBOK || hs2.ChromeOK || hs2.ActiveVNCClients != 1 || !hs2.Paused {
		t.Fatalf("unexpected degraded health: %+v", hs2)
	}
}

func TestSetupLoginLogoutAndRateLimit(t *testing.T) {
	env := newTestEnv(t)

	// Before setup: HTML redirects to /setup, API returns 401.
	rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/", nil, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("unauth / before setup = (%d, %q), want (303, /setup)", rec.Code, rec.Header().Get("Location"))
	}
	recAPI := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/sources", nil, nil)
	if recAPI.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /api/sources = %d, want 401", recAPI.Code)
	}
	recSetupPage := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/setup", nil, nil)
	if recSetupPage.Code != http.StatusOK || !strings.Contains(recSetupPage.Body.String(), "Feedback") {
		t.Fatalf("GET /setup = (%d), want 200 HTML", recSetupPage.Code)
	}

	// Short password rejected.
	recShort := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/auth/setup", map[string]string{"password": "abc"}, nil)
	if recShort.Code != http.StatusBadRequest {
		t.Fatalf("short setup password = %d, want 400", recShort.Code)
	}

	// Valid setup succeeds and issues session cookie.
	cookie := setupAndLogin(t, env)

	// Second setup attempt returns 409 Conflict.
	recSecond := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/auth/setup", map[string]string{"password": "another-valid-pw"}, nil)
	if recSecond.Code != http.StatusConflict {
		t.Fatalf("second setup status = %d, want 409", recSecond.Code)
	}

	// Authenticated dashboard loads cleanly.
	recDash := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/", nil, cookie)
	if recDash.Code != http.StatusOK {
		t.Fatalf("authed / status = %d, want 200", recDash.Code)
	}

	// Logout clears cookie.
	recOut := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/auth/logout", nil, cookie)
	if recOut.Code != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", recOut.Code)
	}
	if len(recOut.Result().Cookies()) == 0 || recOut.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatalf("expected cleared cookie on logout")
	}

	// GET /login renders login page.
	recLoginPage := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/login", nil, nil)
	if recLoginPage.Code != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", recLoginPage.Code)
	}

	// Rate limit on repeated login failures from same IP -> 429.
	saw429 := false
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8090/api/auth/login", strings.NewReader(`{"password":"wrong-password"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.10:4242"
		r := httptest.NewRecorder()
		env.handler.ServeHTTP(r, req)
		if r.Code == http.StatusTooManyRequests {
			saw429 = true
			break
		}
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("unexpected status on bad login attempt %d: %d", i, r.Code)
		}
	}
	if !saw429 {
		t.Fatalf("expected 429 rate limit after repeated login failures")
	}

	// Different IP can still log in cleanly.
	reqOK := httptest.NewRequest(http.MethodPost, "http://localhost:8090/api/auth/login", strings.NewReader(`{"password":"correct-horse-battery"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.RemoteAddr = "198.51.100.11:4242"
	rOK := httptest.NewRecorder()
	env.handler.ServeHTTP(rOK, reqOK)
	if rOK.Code != http.StatusOK || len(rOK.Result().Cookies()) == 0 {
		t.Fatalf("login from clean IP = (%d, cookies=%d), want (200, >=1)", rOK.Code, len(rOK.Result().Cookies()))
	}
}

func TestVNCProxyAuthSameOriginAndLifecycle(t *testing.T) {
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"binary"},
		CheckOrigin:  func(r *http.Request) bool { return true },
	}
	var upstreamConns atomic.Int64
	var receivedEcho sync.WaitGroup
	receivedEcho.Add(1)
	var gotPayload []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vnc.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><body>mock novnc</body></html>"))
			return
		}
		if r.URL.Path == "/websockify" && websocket.IsWebSocketUpgrade(r) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			upstreamConns.Add(1)
			defer func() {
				upstreamConns.Add(-1)
				_ = conn.Close()
			}()
			for {
				mt, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				gotPayload = append([]byte(nil), msg...)
				receivedEcho.Done()
				if err := conn.WriteMessage(mt, append([]byte("echo:"), msg...)); err != nil {
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	env := newTestEnv(t, func(c *config.Config) {
		c.VNCUpstream = upstream.URL
	})
	cookie := setupAndLogin(t, env)

	ts := httptest.NewServer(env.handler)
	defer ts.Close()
	tsURL, _ := url.Parse(ts.URL)

	// 1. Unauthenticated /vnc/websockify and /vnc/vnc.html must return 401.
	for _, path := range []string{"/vnc/vnc.html", "/vnc/websockify"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s status = %d, want 401", path, resp.StatusCode)
		}
	}

	// 2. Authenticated HTTP asset proxy strips /vnc prefix.
	reqHTTP, _ := http.NewRequest(http.MethodGet, ts.URL+"/vnc/vnc.html", nil)
	reqHTTP.AddCookie(cookie)
	respHTTP, err := http.DefaultClient.Do(reqHTTP)
	if err != nil {
		t.Fatalf("authed GET /vnc/vnc.html: %v", err)
	}
	htmlBytes, _ := io.ReadAll(respHTTP.Body)
	_ = respHTTP.Body.Close()
	if respHTTP.StatusCode != http.StatusOK || !strings.Contains(string(htmlBytes), "mock novnc") {
		t.Fatalf("GET /vnc/vnc.html = (%d, %q)", respHTTP.StatusCode, string(htmlBytes))
	}

	// 2b. Authenticated GET /vnc/ redirects to /vnc/vnc.html (avoiding raw websockify directory listing).
	noRedirClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	reqVNCRoot, _ := http.NewRequest(http.MethodGet, ts.URL+"/vnc/", nil)
	reqVNCRoot.AddCookie(cookie)
	respVNCRoot, err := noRedirClient.Do(reqVNCRoot)
	if err != nil {
		t.Fatalf("authed GET /vnc/: %v", err)
	}
	_ = respVNCRoot.Body.Close()
	if respVNCRoot.StatusCode != http.StatusSeeOther || respVNCRoot.Header.Get("Location") != "/vnc/vnc.html" {
		t.Fatalf("GET /vnc/ = (%d, %q), want (303, /vnc/vnc.html)", respVNCRoot.StatusCode, respVNCRoot.Header.Get("Location"))
	}

	// 3. Cross-origin WebSocket upgrade to /vnc/websockify must return 403 Forbidden.
	wsURL := "ws://" + tsURL.Host + "/vnc/websockify"
	dialer := websocket.Dialer{Subprotocols: []string{"binary"}}
	badHeaders := http.Header{}
	badHeaders.Set("Cookie", cookie.Name+"="+cookie.Value)
	badHeaders.Set("Origin", "https://evil.example")
	if conn, resp, err := dialer.Dial(wsURL, badHeaders); err == nil {
		_ = conn.Close()
		t.Fatalf("expected cross-origin WS dial to fail")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin WS dial status = %v, want 403 (err=%v)", resp, err)
	}
	if env.scheduler.ActiveVNC() != 0 {
		t.Fatalf("ActiveVNC = %d after rejected WS, want 0", env.scheduler.ActiveVNC())
	}

	// 4. Same-origin authenticated WebSocket upgrade succeeds, sets ActiveVNC=1, proxies binary frames, and cleans up on close.
	goodHeaders := http.Header{}
	goodHeaders.Set("Cookie", cookie.Name+"="+cookie.Value)
	goodHeaders.Set("Origin", ts.URL)
	wsConn, resp, err := dialer.Dial(wsURL, goodHeaders)
	if err != nil {
		t.Fatalf("same-origin WS dial: %v (resp=%v)", err, resp)
	}
	if wsConn.Subprotocol() != "binary" {
		t.Fatalf("negotiated subprotocol = %q, want binary", wsConn.Subprotocol())
	}
	if env.scheduler.ActiveVNC() != 1 || !env.scheduler.IsPaused(context.Background()) {
		t.Fatalf("while WS open: ActiveVNC=%d Paused=%v, want (1, true)", env.scheduler.ActiveVNC(), env.scheduler.IsPaused(context.Background()))
	}

	if err := wsConn.WriteMessage(websocket.BinaryMessage, []byte("rfb-ping")); err != nil {
		t.Fatalf("ws WriteMessage: %v", err)
	}
	receivedEcho.Wait()
	if string(gotPayload) != "rfb-ping" {
		t.Fatalf("upstream got %q, want rfb-ping", gotPayload)
	}
	mt, echoed, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("ws ReadMessage: %v", err)
	}
	if mt != websocket.BinaryMessage || string(echoed) != "echo:rfb-ping" {
		t.Fatalf("client got (%d, %q), want (Binary, echo:rfb-ping)", mt, echoed)
	}

	_ = wsConn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if env.scheduler.ActiveVNC() == 0 && upstreamConns.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.scheduler.ActiveVNC() != 0 || upstreamConns.Load() != 0 {
		t.Fatalf("after WS close: ActiveVNC=%d upstreamConns=%d, want (0, 0)", env.scheduler.ActiveVNC(), upstreamConns.Load())
	}

	// Grace period keeps scheduler paused until POST /api/resume-vnc clears it.
	if !env.scheduler.IsPaused(context.Background()) {
		t.Fatalf("expected VNC grace period to keep scheduler paused")
	}
	recResume := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/resume-vnc", nil, cookie)
	if recResume.Code != http.StatusOK {
		t.Fatalf("resume-vnc status = %d", recResume.Code)
	}
	if env.scheduler.IsPaused(context.Background()) {
		t.Fatalf("expected scheduler unpaused immediately after /api/resume-vnc")
	}
}

func TestPlatformSourceCRUDValidationAndCapture(t *testing.T) {
	env := newTestEnv(t)
	cookie := setupAndLogin(t, env)

	// Check /api/status initial state.
	recStatus := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/status", nil, cookie)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d", recStatus.Code)
	}
	var statusBody map[string]any
	if err := json.Unmarshal(recStatus.Body.Bytes(), &statusBody); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusBody["feed_token"] == "" || statusBody["version"] != version.Version {
		t.Fatalf("unexpected /api/status fields: %+v", statusBody)
	}

	// Enable LinkedIn and reset_status.
	recPlat := doJSONReq(t, env.handler, http.MethodPatch, "http://localhost:8090/api/platforms/linkedin", map[string]any{
		"enabled":      true,
		"reset_status": true,
	}, cookie)
	if recPlat.Code != http.StatusOK {
		t.Fatalf("PATCH platform = %d, body=%s", recPlat.Code, recPlat.Body.String())
	}
	var updatedPlat model.Platform
	if err := json.Unmarshal(recPlat.Body.Bytes(), &updatedPlat); err != nil {
		t.Fatalf("decode platform: %v", err)
	}
	if !updatedPlat.Enabled || updatedPlat.Status != model.StatusActive {
		t.Fatalf("updated platform = %+v, want enabled & active", updatedPlat)
	}

	// Bad source target rejected by adapter.TargetURL BEFORE DB insert.
	recBadList := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "x",
		"kind":     "list",
		"title":    "Bad List",
		"target":   "not-a-list-id",
	}, cookie)
	if recBadList.Code != http.StatusBadRequest {
		t.Fatalf("bad list target status = %d, want 400 (body=%s)", recBadList.Code, recBadList.Body.String())
	}

	recBadHandle := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "threads",
		"kind":     "profile",
		"title":    "Bad Handle",
		"target":   "invalid/handle",
	}, cookie)
	if recBadHandle.Code != http.StatusBadRequest {
		t.Fatalf("bad profile handle status = %d, want 400", recBadHandle.Code)
	}

	// Valid search source auto-generates slug and persists.
	recCreate := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform":    "x",
		"kind":        "search",
		"title":       "AI Tooling Search",
		"target":      "\"agent harness\" lang:en",
		"search_sort": "live",
	}, cookie)
	if recCreate.Code != http.StatusCreated && recCreate.Code != http.StatusOK {
		t.Fatalf("create source status = %d, body=%s", recCreate.Code, recCreate.Body.String())
	}
	var created model.Source
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created source: %v", err)
	}
	if created.Slug != "ai-tooling-search" || !created.Enabled || created.IntervalMinSec <= 0 {
		t.Fatalf("unexpected created source: %+v", created)
	}

	// Duplicate explicit slug -> 409; auto-slug collision -> -2.
	recDupExplicit := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "x",
		"kind":     "search",
		"title":    "Another Search",
		"slug":     "ai-tooling-search",
		"target":   "rust",
	}, cookie)
	if recDupExplicit.Code != http.StatusConflict {
		t.Fatalf("duplicate explicit slug = %d, want 409", recDupExplicit.Code)
	}

	recAutoCollision := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "x",
		"kind":     "search",
		"title":    "AI Tooling Search",
		"target":   "rust lang:en",
	}, cookie)
	if recAutoCollision.Code != http.StatusCreated {
		t.Fatalf("auto collision create = %d, want 201", recAutoCollision.Code)
	}
	var collided model.Source
	if err := json.Unmarshal(recAutoCollision.Body.Bytes(), &collided); err != nil || collided.Slug != "ai-tooling-search-2" {
		t.Fatalf("collided slug = %+v (err=%v), want ai-tooling-search-2", collided, err)
	}
	_ = doJSONReq(t, env.handler, http.MethodDelete, "http://localhost:8090/api/sources/"+itoa64(collided.ID), nil, cookie)

	// GET /api/sources returns list containing created source.
	recSources := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/sources", nil, cookie)
	if recSources.Code != http.StatusOK || !strings.Contains(recSources.Body.String(), "AI Tooling Search") {
		t.Fatalf("GET /api/sources = (%d, %s)", recSources.Code, recSources.Body.String())
	}

	// PATCH source with invalid target rejected; valid update succeeds.
	recBadPatch := doJSONReq(t, env.handler, http.MethodPatch, "http://localhost:8090/api/sources/"+itoa64(created.ID), map[string]any{
		"target": "",
	}, cookie)
	if recBadPatch.Code != http.StatusBadRequest {
		t.Fatalf("patch empty search target = %d, want 400", recBadPatch.Code)
	}
	recGoodPatch := doJSONReq(t, env.handler, http.MethodPatch, "http://localhost:8090/api/sources/"+itoa64(created.ID), map[string]any{
		"title": "AI Tooling Live",
	}, cookie)
	if recGoodPatch.Code != http.StatusOK {
		t.Fatalf("patch source = %d, body=%s", recGoodPatch.Code, recGoodPatch.Body.String())
	}

	// Trigger capture while VNC is open -> 409 Conflict.
	env.scheduler.VNCConnected()
	recConflict := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources/"+itoa64(created.ID)+"/capture", nil, cookie)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("capture while VNC open = %d, want 409", recConflict.Code)
	}
	env.scheduler.VNCDisconnected()
	env.scheduler.ClearVNCGrace()

	// Enable X platform and trigger capture with mock JSON payload.
	_ = env.store.SetPlatformEnabled(context.Background(), "x", true)
	_ = env.store.UpdatePlatformStatus(context.Background(), "x", model.StatusActive, "", nil, true)
	sampleJSON := `{
	  "data": {
	    "search_by_raw_query": {
	      "search_timeline": {
	        "timeline": {
	          "instructions": [
	            {
	              "type": "TimelineAddEntries",
	              "entries": [
	                {
	                  "entryId": "tweet-777",
	                  "content": {
	                    "entryType": "TimelineTimelineItem",
	                    "itemContent": {
	                      "itemType": "TimelineTweet",
	                      "tweet_results": {
	                        "result": {
	                          "__typename": "Tweet",
	                          "rest_id": "777",
	                          "core": {
	                            "user_results": {
	                              "result": {
	                                "legacy": {
	                                  "screen_name": "jesse",
	                                  "name": "Jesse"
	                                }
	                              }
	                            }
	                          },
	                          "legacy": {
	                            "id_str": "777",
	                            "conversation_id_str": "777",
	                            "created_at": "Wed Dec 09 12:00:00 +0000 2026",
	                            "full_text": "Testing server capture end-to-end"
	                          }
	                        }
	                      }
	                    }
	                  }
	                }
	              ]
	            }
	          ]
	        }
	      }
	    }
	  }
	}`
	env.browser.mu.Lock()
	env.browser.openTabFn = func(platform string) (cdp.TabSession, error) {
		return &stubTab{
			pageInfo: cdp.PageInfo{URL: "https://x.com/search?q=test", Title: "Search / X"},
			responses: []cdp.CapturedResponse{
				{
					RequestID: "r1",
					URL:       "https://x.com/i/api/graphql/abc123/SearchTimeline",
					Status:    200,
					MIMEType:  "application/json",
					Body:      []byte(sampleJSON),
				},
			},
		}, nil
	}
	env.browser.mu.Unlock()

	recCap := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources/"+itoa64(created.ID)+"/capture", nil, cookie)
	if recCap.Code != http.StatusOK {
		t.Fatalf("capture status = %d, body=%s", recCap.Code, recCap.Body.String())
	}
	var capRes struct {
		CapturedCount int `json:"captured_count"`
	}
	if err := json.Unmarshal(recCap.Body.Bytes(), &capRes); err != nil {
		t.Fatalf("decode capture result: %v", err)
	}
	if capRes.CapturedCount != 1 {
		t.Fatalf("captured_count = %d, want 1", capRes.CapturedCount)
	}

	// Capture samples endpoint returns saved sample.
	recSamples := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/samples/"+itoa64(created.ID), nil, cookie)
	if recSamples.Code != http.StatusOK {
		t.Fatalf("GET /api/samples = %d", recSamples.Code)
	}
	var samples []model.CaptureSample
	if err := json.Unmarshal(recSamples.Body.Bytes(), &samples); err != nil || len(samples) != 1 {
		t.Fatalf("samples = %+v (err=%v), want 1", samples, err)
	}

	// Delete source.
	recDel := doJSONReq(t, env.handler, http.MethodDelete, "http://localhost:8090/api/sources/"+itoa64(created.ID), nil, cookie)
	if recDel.Code != http.StatusOK && recDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE source = %d", recDel.Code)
	}
	recAfterDel := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/samples/"+itoa64(created.ID), nil, cookie)
	if recAfterDel.Code != http.StatusNotFound {
		t.Fatalf("samples after delete = %d, want 404", recAfterDel.Code)
	}
}

func TestTokenGatedFeedsMediaOPMLAndRotation(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.PublicURL = "https://magic-kingdom.trout-rigel.ts.net:8444"
	})
	cookie := setupAndLogin(t, env)
	ctx := context.Background()

	// Seed a post + media + event.
	pngBytes := makeSamplePNG(t)
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer assetSrv.Close()

	tmpCache := media.NewCache(env.store, env.cfg.MediaDir, 10<<20, assetSrv.Client())
	asset, err := tmpCache.FetchAndStore(ctx, assetSrv.URL+"/pic.png", "")
	if err != nil {
		t.Fatalf("FetchAndStore test png: %v", err)
	}

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	src, err := env.store.GetSourceBySlug(ctx, "x", "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug x/following: %v", err)
	}
	savedPost, err := env.store.UpsertPost(ctx, model.Post{
		Platform:       "x",
		RemoteID:       "p1",
		ConversationID: "p1",
		AuthorHandle:   "alice",
		AuthorName:     "Alice",
		AuthorURL:      "https://x.com/alice",
		BodyText:       "Part one of thread",
		Permalink:      "https://x.com/alice/status/p1",
		PublishedAt:    t0,
		Media: []model.MediaRef{
			{
				Kind:        "image",
				SourceURL:   asset.SourceURL,
				AltText:     "Diagram",
				LocalSHA256: asset.SHA256,
				LocalExt:    asset.Ext,
				MIMEType:    asset.MIMEType,
				ByteSize:    asset.ByteSize,
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertPost: %v", err)
	}
	_ = env.store.LinkSourcePost(ctx, src.ID, savedPost.ID, t0)

	// Self-reply part two!
	savedReply, err := env.store.UpsertPost(ctx, model.Post{
		Platform:        "x",
		RemoteID:        "p2",
		ConversationID:  "p1",
		InReplyToID:     "p1",
		InReplyToAuthor: "alice",
		AuthorHandle:    "alice",
		AuthorName:      "Alice",
		AuthorURL:       "https://x.com/alice",
		BodyText:        "Part two of thread",
		Permalink:       "https://x.com/alice/status/p2",
		PublishedAt:     t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("UpsertPost reply: %v", err)
	}
	_ = env.store.LinkSourcePost(ctx, src.ID, savedReply.ID, t0.Add(time.Minute))

	_, _ = env.store.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "warn",
		Platform:  "threads",
		Kind:      model.StatusNeedsLogin,
		DedupeKey: "needs_login:threads",
		Title:     "Log in to Threads",
		Message:   "Session expired",
		ActionURL: "/browser",
	})

	tok, err := env.authMgr.FeedToken(ctx)
	if err != nil {
		t.Fatalf("FeedToken: %v", err)
	}

	// Bad token -> 404 (never 401/403).
	for _, p := range []string{
		"/feeds/wrong-token/all.atom",
		"/feeds/wrong-token/all.opml",
		"/feeds/wrong-token/status.atom",
		"/media/wrong-token/" + asset.SHA256 + "." + asset.Ext,
	} {
		r := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+p, nil, nil)
		if r.Code != http.StatusNotFound {
			t.Fatalf("invalid token GET %s = %d, want 404", p, r.Code)
		}
	}

	// Valid Atom feed unrolls thread and returns ETag + Last-Modified + 304 Not Modified.
	atomPath := "/feeds/" + tok + "/all.atom?limit=10"
	recAtom := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+atomPath, nil, nil)
	if recAtom.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, body=%s", atomPath, recAtom.Code, recAtom.Body.String())
	}
	atomBody := recAtom.Body.String()
	if !strings.Contains(atomBody, "Part one of thread") || !strings.Contains(atomBody, "Part two of thread") {
		t.Fatalf("expected unrolled thread parts in Atom feed, got:\n%s", atomBody)
	}
	if !strings.Contains(atomBody, "https://magic-kingdom.trout-rigel.ts.net:8444/media/"+tok+"/"+asset.SHA256+"."+asset.Ext) {
		t.Fatalf("expected PublicURL media enclosure in Atom feed, got:\n%s", atomBody)
	}
	etag := recAtom.Header().Get("ETag")
	if etag == "" || recAtom.Header().Get("Last-Modified") == "" {
		t.Fatalf("missing ETag (%q) or Last-Modified (%q)", etag, recAtom.Header().Get("Last-Modified"))
	}

	req304 := httptest.NewRequest(http.MethodGet, "http://localhost:8090"+atomPath, nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
	}

	// JSON Feed, platform feed, source slug feed, status feed, and OPML all succeed.
	for _, p := range []string{
		"/feeds/" + tok + "/all.json",
		"/feeds/" + tok + "/x/all.atom",
		"/feeds/" + tok + "/x/all.json",
		"/feeds/" + tok + "/x/following.atom",
		"/feeds/" + tok + "/x/following.json",
		"/feeds/" + tok + "/status.atom",
		"/feeds/" + tok + "/status.json",
	} {
		r := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+p, nil, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, body=%s", p, r.Code, r.Body.String())
		}
	}

	recOPML := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/all.opml", nil, nil)
	if recOPML.Code != http.StatusOK {
		t.Fatalf("GET OPML = %d", recOPML.Code)
	}
	var opmlCheck struct {
		XMLName xml.Name `xml:"opml"`
	}
	if err := xml.Unmarshal(recOPML.Body.Bytes(), &opmlCheck); err != nil {
		t.Fatalf("invalid OPML XML: %v", err)
	}
	if !strings.Contains(recOPML.Body.String(), "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/"+tok+"/x/following.atom") {
		t.Fatalf("OPML missing expected source Atom URL:\n%s", recOPML.Body.String())
	}

	// Media endpoint headers + binary content.
	mediaPath := "/media/" + tok + "/" + asset.SHA256 + "." + asset.Ext
	recMedia := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+mediaPath, nil, nil)
	if recMedia.Code != http.StatusOK {
		t.Fatalf("GET media = %d", recMedia.Code)
	}
	if got := recMedia.Header().Get("Content-Type"); got != "image/png" {
		t.Errorf("media Content-Type = %q, want image/png", got)
	}
	if got := recMedia.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := recMedia.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("media Cache-Control = %q", got)
	}
	if !bytes.Equal(recMedia.Body.Bytes(), pngBytes) {
		t.Fatalf("media bytes mismatch")
	}

	// HEAD media succeeds with headers and empty body; wrong extension or unknown source returns 404.
	recMediaHead := doJSONReq(t, env.handler, http.MethodHead, "http://localhost:8090"+mediaPath, nil, nil)
	if recMediaHead.Code != http.StatusOK || recMediaHead.Body.Len() != 0 {
		t.Fatalf("HEAD media = (%d, len=%d)", recMediaHead.Code, recMediaHead.Body.Len())
	}
	recWrongExt := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/media/"+tok+"/"+asset.SHA256+".jpg", nil, nil)
	if recWrongExt.Code != http.StatusNotFound {
		t.Fatalf("wrong media ext = %d, want 404", recWrongExt.Code)
	}
	recMissingFeed := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/x/no-such-slug.atom", nil, nil)
	if recMissingFeed.Code != http.StatusNotFound {
		t.Fatalf("missing source feed = %d, want 404", recMissingFeed.Code)
	}

	// Events API returns seeded event.
	recEvents := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/events", nil, cookie)
	if recEvents.Code != http.StatusOK || !strings.Contains(recEvents.Body.String(), "Log in to Threads") {
		t.Fatalf("GET /api/events = (%d, %s)", recEvents.Code, recEvents.Body.String())
	}

	// Token rotation invalidates old token immediately.
	recRot := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/token/rotate", nil, cookie)
	if recRot.Code != http.StatusOK {
		t.Fatalf("rotate token = %d", recRot.Code)
	}
	var rotBody struct {
		FeedToken string `json:"feed_token"`
	}
	if err := json.Unmarshal(recRot.Body.Bytes(), &rotBody); err != nil || rotBody.FeedToken == "" || rotBody.FeedToken == tok {
		t.Fatalf("unexpected rotate response: %s (err=%v)", recRot.Body.String(), err)
	}

	recOldAfterRot := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+atomPath, nil, nil)
	if recOldAfterRot.Code != http.StatusNotFound {
		t.Fatalf("old token after rotation = %d, want 404", recOldAfterRot.Code)
	}
	recNewAfterRot := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+rotBody.FeedToken+"/all.atom", nil, nil)
	if recNewAfterRot.Code != http.StatusOK {
		t.Fatalf("new token after rotation = %d, want 200", recNewAfterRot.Code)
	}
}

func TestBaseURLFallbackFromForwardedProto(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.PublicURL = ""
	})
	tok, err := env.authMgr.FeedToken(context.Background())
	if err != nil {
		t.Fatalf("FeedToken: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/feeds/"+tok+"/all.opml", nil)
	req.Host = "feedback.example.ts.net:8444"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "https://feedback.example.ts.net:8444/feeds/"+tok+"/all.atom") {
		t.Fatalf("expected derived https base URL in OPML, got:\n%s", rec.Body.String())
	}
}

func TestPauseRecycleBrowserOpenAndUIZeroEmdashes(t *testing.T) {
	env := newTestEnv(t)
	cookie := setupAndLogin(t, env)

	// Global pause toggle.
	recPause := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/pause", map[string]bool{"paused": true}, cookie)
	if recPause.Code != http.StatusOK || !env.scheduler.IsGlobalPaused(context.Background()) {
		t.Fatalf("pause failed: code=%d paused=%v", recPause.Code, env.scheduler.IsGlobalPaused(context.Background()))
	}
	recUnpause := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/pause", map[string]bool{"paused": false}, cookie)
	if recUnpause.Code != http.StatusOK || env.scheduler.IsGlobalPaused(context.Background()) {
		t.Fatalf("unpause failed: code=%d paused=%v", recUnpause.Code, env.scheduler.IsGlobalPaused(context.Background()))
	}

	// Chrome recycle.
	recRec := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/chrome/recycle", nil, cookie)
	if recRec.Code != http.StatusOK {
		t.Fatalf("recycle = %d", recRec.Code)
	}
	env.supervisor.mu.Lock()
	calls := env.supervisor.recycleCalls
	env.supervisor.recycleErr = errors.New("recycle failed")
	env.supervisor.mu.Unlock()
	if calls != 1 {
		t.Fatalf("recycleCalls = %d, want 1", calls)
	}

	// Browser open platform & URL validation.
	recOpenPlat := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/browser/open", map[string]string{"platform": "x"}, cookie)
	if recOpenPlat.Code != http.StatusOK {
		t.Fatalf("open x = %d, body=%s", recOpenPlat.Code, recOpenPlat.Body.String())
	}
	recBadURL := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/browser/open", map[string]string{"url": "javascript:alert(1)"}, cookie)
	if recBadURL.Code != http.StatusBadRequest {
		t.Fatalf("open javascript URL = %d, want 400", recBadURL.Code)
	}
	recGoodURL := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/browser/open", map[string]string{"url": "https://x.com/explore"}, cookie)
	if recGoodURL.Code != http.StatusOK {
		t.Fatalf("open https URL = %d", recGoodURL.Code)
	}

	env.browser.mu.Lock()
	navs := append([]string(nil), env.browser.navigated...)
	env.browser.mu.Unlock()
	if len(navs) != 2 || navs[0] != "https://x.com/i/flow/login" || navs[1] != "https://x.com/explore" {
		t.Fatalf("navigated URLs = %v", navs)
	}

	// Embedded pages and static assets have zero emdashes and render 200.
	for _, p := range []string{"/", "/browser", "/debug", "/static/app.css", "/static/app.js"} {
		r := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+p, nil, cookie)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, r.Code)
		}
		if strings.Contains(r.Body.String(), "—") {
			t.Fatalf("asset %s contains forbidden emdash", p)
		}
	}

	// Verify localhost listener helper works cleanly (unused import guard for net).
	_ = net.IPv4zero
}

func TestAuthDisabledMode(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.AuthDisabled = true
	})

	rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("AuthDisabled GET /api/status = %d, want 200", rec.Code)
	}
	recDash := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/", nil, nil)
	if recDash.Code != http.StatusOK {
		t.Fatalf("AuthDisabled GET / = %d, want 200", recDash.Code)
	}
	recUnknown := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/does-not-exist", nil, nil)
	if recUnknown.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", recUnknown.Code)
	}
}

func TestMutatingAPICSRFProtection(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.PublicURL = "https://magic-kingdom.trout-rigel.ts.net:8444"
	})
	cookie := setupAndLogin(t, env)

	createdRes := doJSONReq(t, env.handler, http.MethodPost, "https://magic-kingdom.trout-rigel.ts.net:8444/api/sources", map[string]any{
		"platform": "x",
		"kind":     "search",
		"title":    "CSRF Target",
		"target":   "golang",
	}, cookie)
	if createdRes.Code != http.StatusCreated {
		t.Fatalf("seed source failed: %d %s", createdRes.Code, createdRes.Body.String())
	}
	var created model.Source
	if err := json.Unmarshal(createdRes.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode source: %v", err)
	}

	mutatingRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/pause", `{"paused":true}`},
		{http.MethodPost, "/api/resume-vnc", ``},
		{http.MethodPost, "/api/token/rotate", ``},
		{http.MethodPost, "/api/chrome/recycle", ``},
		{http.MethodPost, "/api/browser/open", `{"platform":"x"}`},
		{http.MethodPost, "/api/sources", `{"platform":"x","kind":"search","title":"S","target":"go"}`},
		{http.MethodPatch, "/api/sources/" + itoa64(created.ID), `{"title":"Renamed"}`},
		{http.MethodPost, "/api/sources/" + itoa64(created.ID) + "/capture", ``},
		{http.MethodDelete, "/api/sources/" + itoa64(created.ID), ``},
		{http.MethodPatch, "/api/platforms/x", `{"enabled":true}`},
		{http.MethodPost, "/api/auth/logout", ``},
		{http.MethodPost, "/api/auth/login", `{"password":"wrong"}`},
		{http.MethodPost, "/api/auth/setup", `{"password":"new-password"}`},
	}

	// 1. Cross-port Origin https://magic-kingdom.trout-rigel.ts.net against :8444 MUST fail 403.
	for _, rt := range mutatingRoutes {
		req := httptest.NewRequest(rt.method, "https://magic-kingdom.trout-rigel.ts.net:8444"+rt.path, strings.NewReader(rt.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Feedback-Request", "1")
		req.Header.Set("Origin", "https://magic-kingdom.trout-rigel.ts.net")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-port Origin %s %s = %d, want 403 (body=%s)", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}

	// 2. Content-Type: text/plain form-POST without X-Feedback-Request MUST fail 403.
	for _, rt := range mutatingRoutes {
		req := httptest.NewRequest(rt.method, "https://magic-kingdom.trout-rigel.ts.net:8444"+rt.path, strings.NewReader(rt.body))
		req.Header.Set("Content-Type", "text/plain")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("text/plain %s %s = %d, want 403 (body=%s)", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}

	// 3. Sec-Fetch-Site: cross-site / same-site MUST fail 403 even with matching Origin & JSON headers.
	for _, sfs := range []string{"cross-site", "same-site"} {
		req := httptest.NewRequest(http.MethodPost, "https://magic-kingdom.trout-rigel.ts.net:8444/api/pause", strings.NewReader(`{"paused":true}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Feedback-Request", "1")
		req.Header.Set("Origin", "https://magic-kingdom.trout-rigel.ts.net:8444")
		req.Header.Set("Sec-Fetch-Site", sfs)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site=%q = %d, want 403", sfs, rec.Code)
		}
	}

	// 4. Matching PublicURL Origin + Sec-Fetch-Site: same-origin + Content-Type: Application/JSON; charset=utf-8 succeeds.
	reqGood := httptest.NewRequest(http.MethodPost, "https://magic-kingdom.trout-rigel.ts.net:8444/api/pause", strings.NewReader(`{"paused":true}`))
	reqGood.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
	reqGood.Header.Set("Origin", "https://magic-kingdom.trout-rigel.ts.net:8444")
	reqGood.Header.Set("Sec-Fetch-Site", "same-origin")
	reqGood.AddCookie(cookie)
	recGood := httptest.NewRecorder()
	env.handler.ServeHTTP(recGood, reqGood)
	if recGood.Code != http.StatusOK {
		t.Fatalf("same-origin pause = %d, want 200 (body=%s)", recGood.Code, recGood.Body.String())
	}

	// 5. Embedded app.js includes X-Feedback-Request header on POST/PATCH/DELETE.
	recJS := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/static/app.js", nil, cookie)
	if recJS.Code != http.StatusOK || !strings.Contains(recJS.Body.String(), "X-Feedback-Request") {
		t.Fatalf("app.js missing X-Feedback-Request header")
	}
}

func TestLoginRateLimiterXFFTrustAndSpoofing(t *testing.T) {
	env := newTestEnv(t)
	_ = setupAndLogin(t, env)

	postLogin := func(remoteAddr, xff, pw string) int {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8090/api/auth/login", strings.NewReader(`{"password":"`+pw+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Feedback-Request", "1")
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		return rec.Code
	}

	// 1. Docker bridge gateway (172.18.0.1) trusts XFF right-to-left, ignoring spoofed left IP 1.2.3.4 and using 100.64.0.5.
	for i := 0; i < 5; i++ {
		code := postLogin("172.18.0.1:41000", "1.2.3.4, 100.64.0.5", "wrong-pw")
		if code != http.StatusUnauthorized {
			t.Fatalf("attempt %d from 100.64.0.5 via 172.18.0.1 = %d, want 401", i, code)
		}
	}
	// Rotating spoofed leftmost IP while keeping 100.64.0.5 MUST still be rate-limited (429).
	if code := postLogin("172.18.0.1:41001", "9.9.9.9, 100.64.0.5", "wrong-pw"); code != http.StatusTooManyRequests {
		t.Fatalf("6th attempt with rotated spoofed xff[0] = %d, want 429", code)
	}
	// Different real client IP (100.64.0.6) behind same Docker gateway is NOT blocked.
	if code := postLogin("172.18.0.1:41002", "1.2.3.4, 100.64.0.6", "correct-horse-battery"); code != http.StatusOK {
		t.Fatalf("clean client 100.64.0.6 behind 172.18.0.1 = %d, want 200", code)
	}

	// 2. Non-proxy remoteAddr ignores XFF completely even if attacker rotates XFF every request.
	for i := 0; i < 5; i++ {
		code := postLogin("198.51.100.77:5555", "8.8.8."+itoa64(int64(i+1)), "wrong-pw")
		if code != http.StatusUnauthorized {
			t.Fatalf("direct attempt %d = %d, want 401", i, code)
		}
	}
	if code := postLogin("198.51.100.77:5556", "8.8.8.99", "wrong-pw"); code != http.StatusTooManyRequests {
		t.Fatalf("6th direct attempt with rotated XFF = %d, want 429", code)
	}
}

func TestCreateSourceReservedSlugs(t *testing.T) {
	env := newTestEnv(t)
	cookie := setupAndLogin(t, env)

	for _, tc := range []struct {
		title    string
		wantSlug string
	}{
		{title: "All", wantSlug: "feed-all"},
		{title: "Status", wantSlug: "feed-status"},
	} {
		rec := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
			"platform": "x",
			"kind":     "search",
			"title":    tc.title,
			"target":   "golang " + tc.title,
		}, cookie)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %q = %d, body=%s", tc.title, rec.Code, rec.Body.String())
		}
		var src model.Source
		if err := json.Unmarshal(rec.Body.Bytes(), &src); err != nil {
			t.Fatalf("decode source: %v", err)
		}
		if src.Slug != tc.wantSlug {
			t.Fatalf("title %q produced slug %q, want %q", tc.title, src.Slug, tc.wantSlug)
		}
	}

	tok, _ := env.authMgr.FeedToken(context.Background())
	recFeed := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/x/feed-all.atom", nil, nil)
	if recFeed.Code != http.StatusOK {
		t.Fatalf("GET feed-all.atom = %d, want 200", recFeed.Code)
	}
}

func TestRecycleChromeBusyGuard(t *testing.T) {
	env := newTestEnv(t)
	cookie := setupAndLogin(t, env)

	env.scheduler.VNCConnected()
	defer func() {
		env.scheduler.VNCDisconnected()
		env.scheduler.ClearVNCGrace()
	}()

	rec := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/chrome/recycle", nil, cookie)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /api/chrome/recycle while busy = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "chrome recycle unavailable while browser view or capture is active") {
		t.Fatalf("unexpected busy recycle error body: %s", rec.Body.String())
	}
	env.supervisor.mu.Lock()
	calls := env.supervisor.recycleCalls
	env.supervisor.mu.Unlock()
	if calls != 0 {
		t.Fatalf("RecycleChrome called %d times while busy, want 0", calls)
	}
}

func TestCombinedFeedsExcludeDisabledAndDeletedSources(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	tok, err := env.authMgr.FeedToken(ctx)
	if err != nil {
		t.Fatalf("FeedToken: %v", err)
	}

	xFollowing, _ := env.store.GetSourceBySlug(ctx, "x", "following")
	xDisabled, _ := env.store.CreateSource(ctx, model.Source{
		Platform: "x", Kind: "search", Title: "Off", Slug: "off-src", Target: "off", Enabled: false, IntervalMinSec: 900, IntervalMaxSec: 1800,
	})
	xDeleted, _ := env.store.CreateSource(ctx, model.Source{
		Platform: "x", Kind: "search", Title: "Del", Slug: "del-src", Target: "del", Enabled: true, IntervalMinSec: 900, IntervalMaxSec: 1800,
	})
	liFollowing, _ := env.store.GetSourceBySlug(ctx, "linkedin", "following")

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	seed := func(platform, rid, body string, srcID int64) {
		p, err := env.store.UpsertPost(ctx, model.Post{
			Platform: platform, RemoteID: rid, AuthorHandle: "alice", BodyText: body,
			Permalink: "https://example.com/" + rid, PublishedAt: t0,
		})
		if err != nil {
			t.Fatalf("UpsertPost %s: %v", rid, err)
		}
		if err := env.store.LinkSourcePost(ctx, srcID, p.ID, t0); err != nil {
			t.Fatalf("LinkSourcePost %s: %v", rid, err)
		}
	}

	seed("x", "post-enabled", "VISIBLE_POST_TEXT", xFollowing.ID)
	seed("x", "post-disabled-src", "HIDDEN_DISABLED_SOURCE", xDisabled.ID)
	seed("x", "post-deleted-src", "HIDDEN_DELETED_SOURCE", xDeleted.ID)
	seed("linkedin", "post-disabled-plat", "HIDDEN_DISABLED_PLATFORM", liFollowing.ID)

	_ = env.store.DeleteSource(ctx, xDeleted.ID)

	for _, path := range []string{"/feeds/" + tok + "/all.atom", "/feeds/" + tok + "/x/all.atom"} {
		rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090"+path, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "VISIBLE_POST_TEXT") {
			t.Fatalf("%s missing visible post:\n%s", path, body)
		}
		for _, hidden := range []string{"HIDDEN_DISABLED_SOURCE", "HIDDEN_DELETED_SOURCE", "HIDDEN_DISABLED_PLATFORM"} {
			if strings.Contains(body, hidden) {
				t.Fatalf("%s leaked %s:\n%s", path, hidden, body)
			}
		}
	}

	recLI := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/linkedin/all.atom", nil, nil)
	if recLI.Code != http.StatusOK || strings.Contains(recLI.Body.String(), "HIDDEN_DISABLED_PLATFORM") {
		t.Fatalf("disabled platform linkedin/all.atom leaked post: code=%d body=%s", recLI.Code, recLI.Body.String())
	}
}

func TestServerNilGuardsAndInvalidAuthConfig(t *testing.T) {
	tmp := t.TempDir()
	store, err := db.Open(filepath.Join(tmp, "feedback.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. Invalid PublicURL causes auth.NewManager failure; server.New must not panic, and auth endpoints fail safely.
	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	hBadAuth := server.New(server.Deps{
		Store:  store,
		Config: config.Config{PublicURL: "://invalid"},
	})
	if !strings.Contains(logBuf.String(), "init auth manager") {
		t.Fatalf("expected auth init failure logged, got %q", logBuf.String())
	}
	for _, path := range []string{"/api/auth/setup", "/api/auth/login"} {
		rec := doJSONReq(t, hBadAuth, http.MethodPost, "http://localhost:8090"+path, map[string]string{"password": "valid-password-123"}, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST %s with nil auth = %d, want 503", path, rec.Code)
		}
	}

	// 2. Nil scheduler in handlePause returns 503 instead of panicking.
	hNilSched := server.New(server.Deps{
		Store: store,
		Config: config.Config{
			AuthDisabled: true,
		},
	})
	recPause := doJSONReq(t, hNilSched, http.MethodPost, "http://localhost:8090/api/pause", map[string]bool{"paused": true}, nil)
	if recPause.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /api/pause with nil scheduler = %d, want 503", recPause.Code)
	}
	recStatus := doJSONReq(t, hNilSched, http.MethodGet, "http://localhost:8090/api/status", nil, nil)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET /api/status with nil scheduler = %d, want 200", recStatus.Code)
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestPreviewsPageAuthLinksAndZeroEmdashes(t *testing.T) {
	env := newTestEnv(t)

	// Unauthenticated before setup redirects to /setup.
	recBefore := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/previews", nil, nil)
	if recBefore.Code != http.StatusSeeOther || recBefore.Header().Get("Location") != "/setup" {
		t.Fatalf("unauth /previews before setup = (%d, %q), want (303, /setup)", recBefore.Code, recBefore.Header().Get("Location"))
	}

	cookie := setupAndLogin(t, env)

	// Unauthenticated after setup redirects to /login.
	recUnauth := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/previews", nil, nil)
	if recUnauth.Code != http.StatusSeeOther || recUnauth.Header().Get("Location") != "/login" {
		t.Fatalf("unauth /previews after setup = (%d, %q), want (303, /login)", recUnauth.Code, recUnauth.Header().Get("Location"))
	}

	// Authenticated /previews renders HTML with expected controls and zero emdashes.
	recPrev := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/previews", nil, cookie)
	if recPrev.Code != http.StatusOK {
		t.Fatalf("GET /previews = %d, want 200 (body=%s)", recPrev.Code, recPrev.Body.String())
	}
	if got := recPrev.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("GET /previews Cache-Control = %q, want no-store", got)
	}
	prevBody := recPrev.Body.String()
	for _, want := range []string{`href="/previews"`, `id="preview-feed-list"`, `id="preview-limit"`, `value="25"`, `value="100"`, `value="250"`, `Rendered`, `Atom XML`, `JSON Feed`} {
		if !strings.Contains(prevBody, want) {
			t.Errorf("GET /previews missing %q", want)
		}
	}
	if strings.Contains(prevBody, "—") {
		t.Fatalf("GET /previews contains forbidden emdash")
	}

	// Dashboard contains topnav and subscribe-strip preview links.
	recDash := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/", nil, cookie)
	if recDash.Code != http.StatusOK {
		t.Fatalf("GET / = %d", recDash.Code)
	}
	dashBody := recDash.Body.String()
	for _, want := range []string{`href="/previews"`, `/previews?scope=all`, `/previews?scope=status`} {
		if !strings.Contains(dashBody, want) {
			t.Errorf("GET / missing preview link %q", want)
		}
	}

	// Embedded app.js includes platform/source preview links and zero emdashes.
	recJS := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/static/app.js", nil, cookie)
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js = %d", recJS.Code)
	}
	jsBody := recJS.Body.String()
	for _, want := range []string{`/previews?scope=platform&platform=`, `/previews?scope=source&source_id=`, `"replies"`, `Not required for Replies`, `refreshAll(false)`, `stored_item_count`, `stored_total`, `feed_default_limit`, `preview-limit`, ` stored`, `last: `, `entryLabel`, `stored post`, `Feeds serve latest `} {
		if !strings.Contains(jsBody, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	if strings.Contains(jsBody, "—") {
		t.Fatalf("app.js contains forbidden emdash")
	}

	recCSS := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/static/app.css", nil, cookie)
	if recCSS.Code != http.StatusOK || strings.Contains(recCSS.Body.String(), "—") {
		t.Fatalf("app.css check failed: code=%d", recCSS.Code)
	}
}

func TestPreviewAPIAuthValidationAndScopes(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.PublicURL = "https://magic-kingdom.trout-rigel.ts.net:8444"
		c.ThreadSettleSec = 300
	})
	cookie := setupAndLogin(t, env)
	ctx := context.Background()

	// Unauthenticated API request returns 401.
	recUnauth := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/preview?scope=all", nil, nil)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/preview = %d, want 401", recUnauth.Code)
	}

	// Strict query validation -> 400 / 404.
	badCases := []struct {
		query    string
		wantCode int
	}{
		{"", http.StatusBadRequest},
		{"?scope=bogus", http.StatusBadRequest},
		{"?scope=platform", http.StatusBadRequest},
		{"?scope=platform&platform=mastodon", http.StatusBadRequest},
		{"?scope=source", http.StatusBadRequest},
		{"?scope=source&source_id=abc", http.StatusBadRequest},
		{"?scope=source&source_id=0", http.StatusBadRequest},
		{"?scope=source&source_id=999999", http.StatusNotFound},
		{"?scope=all&limit=0", http.StatusBadRequest},
		{"?scope=all&limit=251", http.StatusBadRequest},
		{"?scope=all&limit=abc", http.StatusBadRequest},
	}
	for _, tc := range badCases {
		rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/preview"+tc.query, nil, cookie)
		if rec.Code != tc.wantCode {
			t.Fatalf("GET /api/preview%s = %d, want %d (body=%s)", tc.query, rec.Code, tc.wantCode, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET /api/preview%s Cache-Control = %q, want no-store", tc.query, got)
		}
	}

	// Seed local cached PNG media.
	pngBytes := makeSamplePNG(t)
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer assetSrv.Close()
	cache := media.NewCache(env.store, env.cfg.MediaDir, 10<<20, assetSrv.Client())
	asset, err := cache.FetchAndStore(ctx, assetSrv.URL+"/chart.png", "")
	if err != nil {
		t.Fatalf("FetchAndStore: %v", err)
	}

	srcX, err := env.store.GetSourceBySlug(ctx, "x", "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug x/following: %v", err)
	}
	srcThreads, err := env.store.GetSourceBySlug(ctx, "threads", "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug threads/following: %v", err)
	}
	srcLI, err := env.store.GetSourceBySlug(ctx, "linkedin", "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug linkedin/following: %v", err)
	}
	srcDisabled, err := env.store.CreateSource(ctx, model.Source{
		Platform:       "x",
		Kind:           "search",
		Title:          "Paused X Search",
		Slug:           "paused-x-search",
		Target:         "golang",
		Enabled:        false,
		IntervalMinSec: 900,
		IntervalMaxSec: 1800,
	})
	if err != nil {
		t.Fatalf("CreateSource disabled: %v", err)
	}

	now := time.Now().UTC()
	tThread := now.Add(-1 * time.Hour)
	tThreads := now.Add(-2 * time.Hour)
	tFresh := now.Add(-30 * time.Second)
	tHidden := now.Add(-5 * time.Minute)

	linkPost := func(srcID int64, p model.Post) {
		saved, err := env.store.UpsertPost(ctx, p)
		if err != nil {
			t.Fatalf("UpsertPost %s: %v", p.RemoteID, err)
		}
		if err := env.store.LinkSourcePost(ctx, srcID, saved.ID, p.PublishedAt); err != nil {
			t.Fatalf("LinkSourcePost %s: %v", p.RemoteID, err)
		}
	}

	// 2-part self-thread with cached media, outbound links (including unsafe URLs), and quoted post.
	linkPost(srcX.ID, model.Post{
		Platform:       "x",
		RemoteID:       "t1",
		ConversationID: "t1",
		AuthorHandle:   "alice",
		AuthorName:     "Alice",
		AuthorURL:      "javascript:alert(1)",
		BodyText:       "Thread part one",
		Permalink:      "https://x.com/alice/status/t1",
		PublishedAt:    tThread,
		OutboundURLs: []model.OutboundURL{
			{RawURL: "https://t.co/ok", ResolvedURL: "https://example.com/article", DisplayURL: "example.com/article", Title: "Deep Article"},
			{RawURL: "javascript:evil()", ResolvedURL: "data:text/html,xss", Title: "Bad Link"},
		},
		Media: []model.MediaRef{
			{
				Kind:        "image",
				SourceURL:   asset.SourceURL,
				AltText:     "Chart",
				LocalSHA256: asset.SHA256,
				LocalExt:    asset.Ext,
				MIMEType:    asset.MIMEType,
				ByteSize:    asset.ByteSize,
			},
		},
		QuotedPost: &model.QuotedPost{
			RemoteID:     "q1",
			AuthorHandle: "bob",
			AuthorName:   "Bob",
			AuthorURL:    "javascript:alert(2)",
			BodyText:     "Quoted insight",
			Permalink:    "https://x.com/bob/status/q1",
			OutboundURLs: []model.OutboundURL{
				{ResolvedURL: "https://quoted.example/doc", Title: "Doc"},
				{RawURL: "javascript:q()", Title: "Bad Quoted"},
			},
			Media: []model.MediaRef{
				{
					Kind:        "image",
					SourceURL:   asset.SourceURL,
					AltText:     "Quoted Img",
					LocalSHA256: asset.SHA256,
					LocalExt:    asset.Ext,
					MIMEType:    asset.MIMEType,
					ByteSize:    asset.ByteSize,
				},
			},
		},
		Metrics: model.PostMetrics{Likes: 15, Reposts: 4, Replies: 2},
	})
	linkPost(srcX.ID, model.Post{
		Platform:        "x",
		RemoteID:        "t2",
		ConversationID:  "t1",
		InReplyToID:     "t1",
		InReplyToAuthor: "alice",
		AuthorHandle:    "alice",
		AuthorName:      "Alice",
		AuthorURL:       "https://x.com/alice",
		BodyText:        "Thread part two",
		Permalink:       "https://x.com/alice/status/t2",
		PublishedAt:     tThread.Add(time.Minute),
	})

	// Brand-new single post inside 300s settle window (must appear with settling=true).
	linkPost(srcX.ID, model.Post{
		Platform:         "x",
		RemoteID:         "fresh1",
		AuthorHandle:     "carol",
		AuthorName:       "Carol",
		AuthorURL:        "https://x.com/carol",
		RepostedByHandle: "dave",
		RepostedByName:   "Dave",
		InReplyToAuthor:  "erin",
		IsReply:          true,
		BodyText:         "Fresh settling post",
		Permalink:        "https://x.com/carol/status/fresh1",
		PublishedAt:      tFresh,
	})

	// Threads post (enabled).
	linkPost(srcThreads.ID, model.Post{
		Platform:     "threads",
		RemoteID:     "th1",
		AuthorHandle: "maya",
		AuthorName:   "Maya",
		BodyText:     "Threads hello",
		Permalink:    "https://www.threads.com/@maya/post/th1",
		PublishedAt:  tThreads,
	})

	// Posts from disabled source & disabled platform (excluded from all/platform).
	linkPost(srcDisabled.ID, model.Post{
		Platform:     "x",
		RemoteID:     "dis1",
		AuthorHandle: "off",
		BodyText:     "HIDDEN_DISABLED_SOURCE_POST",
		Permalink:    "https://x.com/off/status/dis1",
		PublishedAt:  tHidden,
	})
	linkPost(srcLI.ID, model.Post{
		Platform:     "linkedin",
		RemoteID:     "li1",
		AuthorHandle: "li",
		BodyText:     "HIDDEN_DISABLED_PLATFORM_POST",
		Permalink:    "https://www.linkedin.com/feed/update/li1",
		PublishedAt:  tHidden,
	})

	// System events for status scope (including unsafe ActionURL).
	_, _ = env.store.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "warn",
		Platform:  "threads",
		Kind:      model.StatusNeedsLogin,
		Title:     "Login needed",
		Message:   "Sign in to Threads",
		ActionURL: "/browser",
	})
	_, _ = env.store.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "info",
		Platform:  "x",
		Kind:      "test",
		Title:     "Bad URL event",
		Message:   "Verify sanitization",
		ActionURL: "javascript:alert(9)",
	})

	tok, err := env.authMgr.FeedToken(ctx)
	if err != nil {
		t.Fatalf("FeedToken: %v", err)
	}

	type previewPayload struct {
		Title            string `json:"title"`
		Subtitle         string `json:"subtitle"`
		Scope            string `json:"scope"`
		AtomURL          string `json:"atom_url"`
		JSONURL          string `json:"json_url"`
		TotalItems       int    `json:"total_items"`
		StoredTotal      int    `json:"stored_total"`
		FeedDefaultLimit int    `json:"feed_default_limit"`
		AtomXML          string `json:"atom_xml"`
		JSONFeed         string `json:"json_feed"`
		Entries          []struct {
			ID            string              `json:"id"`
			Title         string              `json:"title"`
			AuthorName    string              `json:"author_name"`
			AuthorHandle  string              `json:"author_handle"`
			AuthorURL     string              `json:"author_url"`
			Permalink     string              `json:"permalink"`
			Platform      string              `json:"platform"`
			PublishedAt   time.Time           `json:"published_at"`
			UpdatedAt     time.Time           `json:"updated_at"`
			IsThread      bool                `json:"is_thread"`
			PartCount     int                 `json:"part_count"`
			RepostedBy    string              `json:"reposted_by"`
			ReplyToHandle string              `json:"reply_to_handle"`
			BodyParts     []string            `json:"body_parts"`
			OutboundURLs  []model.OutboundURL `json:"outbound_urls"`
			Media         []struct {
				URL     string `json:"url"`
				Kind    string `json:"kind"`
				AltText string `json:"alt_text"`
			} `json:"media"`
			QuotedPost *struct {
				AuthorName   string              `json:"author_name"`
				AuthorHandle string              `json:"author_handle"`
				AuthorURL    string              `json:"author_url"`
				BodyText     string              `json:"body_text"`
				Permalink    string              `json:"permalink"`
				OutboundURLs []model.OutboundURL `json:"outbound_urls"`
				Media        []struct {
					URL     string `json:"url"`
					Kind    string `json:"kind"`
					AltText string `json:"alt_text"`
				} `json:"media"`
			} `json:"quoted_post"`
			Metrics  model.PostMetrics `json:"metrics"`
			Settling bool              `json:"settling"`
		} `json:"entries"`
		Events []model.SystemEvent `json:"events"`
	}

	fetchPreview := func(query string) (previewPayload, string) {
		t.Helper()
		rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/api/preview"+query, nil, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/preview%s = %d, want 200 (body=%s)", query, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET /api/preview%s Cache-Control = %q, want no-store", query, got)
		}
		raw := rec.Body.String()
		if strings.Contains(raw, "javascript:") || strings.Contains(raw, "data:text/html") {
			t.Fatalf("unsafe URL leaked in preview %s:\n%s", query, raw)
		}
		var p previewPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("decode preview %s: %v", query, err)
		}
		var atomCheck struct {
			XMLName xml.Name `xml:"feed"`
			Xmlns   string   `xml:"xmlns,attr"`
			Entries []struct {
				ID string `xml:"id"`
			} `xml:"entry"`
		}
		if err := xml.Unmarshal([]byte(p.AtomXML), &atomCheck); err != nil {
			t.Fatalf("invalid atom_xml in %s: %v\n%s", query, err, p.AtomXML)
		}
		if atomCheck.Xmlns != "http://www.w3.org/2005/Atom" {
			t.Errorf("atom_xml xmlns = %q", atomCheck.Xmlns)
		}
		var jfCheck map[string]any
		if err := json.Unmarshal([]byte(p.JSONFeed), &jfCheck); err != nil {
			t.Fatalf("invalid json_feed in %s: %v", query, err)
		}
		if jfCheck["version"] != "https://jsonfeed.org/version/1.1" {
			t.Errorf("json_feed version = %v", jfCheck["version"])
		}
		return p, raw
	}

	// 1. scope=all
	allPrev, allRaw := fetchPreview("?scope=all")
	if allPrev.Scope != "all" || allPrev.Title != "Feedback" || allPrev.TotalItems != 3 || allPrev.StoredTotal != 4 || allPrev.FeedDefaultLimit != 100 || len(allPrev.Entries) != 3 {
		t.Fatalf("scope=all summary mismatch: scope=%q title=%q total=%d stored=%d def=%d len=%d", allPrev.Scope, allPrev.Title, allPrev.TotalItems, allPrev.StoredTotal, allPrev.FeedDefaultLimit, len(allPrev.Entries))
	}
	allLim1, _ := fetchPreview("?scope=all&limit=1")
	if allLim1.TotalItems != 1 || allLim1.StoredTotal != 4 || allLim1.FeedDefaultLimit != 100 {
		t.Fatalf("scope=all&limit=1 mismatch: total=%d stored=%d def=%d", allLim1.TotalItems, allLim1.StoredTotal, allLim1.FeedDefaultLimit)
	}
	// Max preview limit=250 is accepted cleanly.
	allLim250, _ := fetchPreview("?scope=all&limit=250")
	if allLim250.StoredTotal != 4 {
		t.Fatalf("scope=all&limit=250 StoredTotal = %d, want 4", allLim250.StoredTotal)
	}
	if allPrev.AtomURL != "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/"+tok+"/all.atom" ||
		allPrev.JSONURL != "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/"+tok+"/all.json" {
		t.Fatalf("scope=all feed URLs = (%q, %q)", allPrev.AtomURL, allPrev.JSONURL)
	}
	for _, hidden := range []string{"HIDDEN_DISABLED_SOURCE_POST", "HIDDEN_DISABLED_PLATFORM_POST"} {
		if strings.Contains(allRaw, hidden) {
			t.Fatalf("scope=all leaked %s", hidden)
		}
	}

	// Fresh settling entry first.
	fresh := allPrev.Entries[0]
	if !fresh.Settling || fresh.IsThread || fresh.PartCount != 1 || fresh.RepostedBy == "" || fresh.ReplyToHandle != "erin" {
		t.Fatalf("fresh settling entry mismatch: %+v", fresh)
	}
	if fresh.Media == nil || len(fresh.Media) != 0 || fresh.OutboundURLs == nil || len(fresh.OutboundURLs) != 0 {
		t.Fatalf("expected non-nil empty Media and OutboundURLs slices, got media=%#v urls=%#v", fresh.Media, fresh.OutboundURLs)
	}

	// Unrolled 2-part thread second.
	thread := allPrev.Entries[1]
	if thread.Settling || !thread.IsThread || thread.PartCount != 2 || len(thread.BodyParts) != 2 ||
		thread.BodyParts[0] != "Thread part one" || thread.BodyParts[1] != "Thread part two" {
		t.Fatalf("thread entry mismatch: %+v", thread)
	}
	if thread.AuthorURL != "" {
		t.Errorf("expected unsafe AuthorURL cleared, got %q", thread.AuthorURL)
	}
	if len(thread.OutboundURLs) != 1 || thread.OutboundURLs[0].ResolvedURL != "https://example.com/article" {
		t.Errorf("unexpected outbound_urls: %+v", thread.OutboundURLs)
	}
	wantMediaURL := "/media/" + tok + "/" + asset.SHA256 + "." + asset.Ext
	if len(thread.Media) != 1 || thread.Media[0].URL != wantMediaURL || thread.Media[0].Kind != "image" || thread.Media[0].AltText != "Chart" {
		t.Errorf("unexpected media: %+v (want url=%q)", thread.Media, wantMediaURL)
	}
	if thread.QuotedPost == nil || thread.QuotedPost.BodyText != "Quoted insight" || thread.QuotedPost.AuthorURL != "" ||
		len(thread.QuotedPost.OutboundURLs) != 1 || len(thread.QuotedPost.Media) != 1 || thread.QuotedPost.Media[0].URL != wantMediaURL {
		t.Errorf("unexpected quoted_post: %+v", thread.QuotedPost)
	}
	if thread.Metrics.Likes != 15 || thread.Metrics.Reposts != 4 || thread.Metrics.Replies != 2 {
		t.Errorf("unexpected metrics: %+v", thread.Metrics)
	}

	// 2. scope=platform
	xPrev, xRaw := fetchPreview("?scope=platform&platform=x")
	if xPrev.Scope != "platform" || xPrev.TotalItems != 2 || xPrev.StoredTotal != 3 || xPrev.FeedDefaultLimit != 100 || strings.Contains(xRaw, "Threads hello") || strings.Contains(xRaw, "HIDDEN_DISABLED_SOURCE_POST") {
		t.Fatalf("scope=platform&platform=x mismatch: total=%d raw=%s", xPrev.TotalItems, xRaw)
	}
	if !strings.HasSuffix(xPrev.AtomURL, "/feeds/"+tok+"/x/all.atom") || !strings.HasSuffix(xPrev.JSONURL, "/feeds/"+tok+"/x/all.json") {
		t.Errorf("platform feed URLs = (%q, %q)", xPrev.AtomURL, xPrev.JSONURL)
	}

	liPrev, liRaw := fetchPreview("?scope=platform&platform=linkedin")
	if liPrev.TotalItems != 0 || liPrev.StoredTotal != 0 || len(liPrev.Entries) != 0 || strings.Contains(liRaw, "HIDDEN_DISABLED_PLATFORM_POST") {
		t.Fatalf("disabled platform linkedin leaked posts: %s", liRaw)
	}

	// 3. scope=source (including limit=1 and direct preview of disabled source)
	srcPrev, _ := fetchPreview("?scope=source&source_id=" + itoa64(srcX.ID) + "&limit=1")
	if srcPrev.Scope != "source" || srcPrev.TotalItems != 1 || srcPrev.StoredTotal != 3 || srcPrev.FeedDefaultLimit != 100 || len(srcPrev.Entries) != 1 {
		t.Fatalf("scope=source limit=1 mismatch: total=%d stored=%d len=%d", srcPrev.TotalItems, srcPrev.StoredTotal, len(srcPrev.Entries))
	}
	if !strings.HasSuffix(srcPrev.AtomURL, "/feeds/"+tok+"/x/following.atom") || !strings.HasSuffix(srcPrev.JSONURL, "/feeds/"+tok+"/x/following.json") {
		t.Errorf("source feed URLs = (%q, %q)", srcPrev.AtomURL, srcPrev.JSONURL)
	}

	disPrev, _ := fetchPreview("?scope=source&source_id=" + itoa64(srcDisabled.ID))
	if disPrev.TotalItems != 1 || len(disPrev.Entries) != 1 || disPrev.Entries[0].BodyParts[0] != "HIDDEN_DISABLED_SOURCE_POST" {
		t.Fatalf("direct preview of disabled source mismatch: %+v", disPrev)
	}

	// 4. scope=status
	stPrev, _ := fetchPreview("?scope=status")
	if stPrev.Scope != "status" || stPrev.Title != "Feedback Status" || stPrev.StoredTotal != 2 || stPrev.FeedDefaultLimit != 100 || len(stPrev.Events) != 2 {
		t.Fatalf("scope=status mismatch: scope=%q title=%q stored=%d len=%d", stPrev.Scope, stPrev.Title, stPrev.StoredTotal, len(stPrev.Events))
	}
	if !strings.HasSuffix(stPrev.AtomURL, "/feeds/"+tok+"/status.atom") || !strings.HasSuffix(stPrev.JSONURL, "/feeds/"+tok+"/status.json") {
		t.Errorf("status feed URLs = (%q, %q)", stPrev.AtomURL, stPrev.JSONURL)
	}
	if stPrev.Events[0].ActionURL != "" || stPrev.Events[1].ActionURL != "https://magic-kingdom.trout-rigel.ts.net:8444/browser" {
		t.Errorf("unexpected status event ActionURLs: %+v", stPrev.Events)
	}

	// 5. Creating a threads replies source via API succeeds.
	recReplies := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "threads",
		"kind":     "replies",
		"title":    "Threads Replies Extra",
		"slug":     "replies-extra",
	}, cookie)
	if recReplies.Code != http.StatusCreated {
		t.Fatalf("POST threads replies source = %d, want 201 (body=%s)", recReplies.Code, recReplies.Body.String())
	}

	// 6. Creating a linkedin replies (Comments) source via API succeeds with 900..1800 default intervals,
	// and app.js includes "replies" under linkedin.
	recLIReplies := doJSONReq(t, env.handler, http.MethodPost, "http://localhost:8090/api/sources", map[string]any{
		"platform": "linkedin",
		"kind":     "replies",
		"title":    "LinkedIn Comments Extra",
		"slug":     "comments-extra",
	}, cookie)
	if recLIReplies.Code != http.StatusCreated {
		t.Fatalf("POST linkedin replies source = %d, want 201 (body=%s)", recLIReplies.Code, recLIReplies.Body.String())
	}
	var liReplies model.Source
	if err := json.Unmarshal(recLIReplies.Body.Bytes(), &liReplies); err != nil {
		t.Fatalf("decode linkedin replies source: %v", err)
	}
	if liReplies.IntervalMinSec != 900 || liReplies.IntervalMaxSec != 1800 {
		t.Fatalf("linkedin replies default intervals = (%d, %d), want (900, 1800)", liReplies.IntervalMinSec, liReplies.IntervalMaxSec)
	}

	recJS := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/static/app.js", nil, cookie)
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js = %d", recJS.Code)
	}
	js := recJS.Body.String()
	if !strings.Contains(js, `linkedin: ["following", "mentions", "replies", "profile", "search"]`) {
		t.Errorf("app.js missing replies in PLATFORM_KINDS.linkedin")
	}
	if !strings.Contains(js, `replies: [15, 30]`) {
		t.Errorf("app.js missing replies: [15, 30] in DEFAULT_INTERVALS.linkedin")
	}
}

func TestSourcesManifestEndpoint(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.PublicURL = "https://magic-kingdom.trout-rigel.ts.net:8444/"
	})
	ctx := context.Background()

	tok, err := env.authMgr.FeedToken(ctx)
	if err != nil {
		t.Fatalf("FeedToken: %v", err)
	}

	// Wrong token returns 404.
	recBad := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/wrong-token/sources.json", nil, nil)
	if recBad.Code != http.StatusNotFound {
		t.Fatalf("GET wrong token sources.json = %d, want 404", recBad.Code)
	}

	// Disable threads platform, enable linkedin platform, and disable x/bookmarks source.
	if err := env.store.SetPlatformEnabled(ctx, model.PlatformThreads, false); err != nil {
		t.Fatalf("SetPlatformEnabled threads false: %v", err)
	}
	if err := env.store.SetPlatformEnabled(ctx, model.PlatformLinkedIn, true); err != nil {
		t.Fatalf("SetPlatformEnabled linkedin true: %v", err)
	}
	xBookmarks, err := env.store.GetSourceBySlug(ctx, model.PlatformX, "bookmarks")
	if err != nil {
		t.Fatalf("GetSourceBySlug x/bookmarks: %v", err)
	}
	disabled := false
	if _, err := env.store.UpdateSource(ctx, xBookmarks.ID, db.SourcePatch{Enabled: &disabled}); err != nil {
		t.Fatalf("UpdateSource x/bookmarks: %v", err)
	}

	// Seed 2 posts and a poll timestamp in x/following.
	xFollowing, err := env.store.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug x/following: %v", err)
	}
	t0 := time.Date(2026, 12, 9, 18, 38, 55, 0, time.UTC)
	for _, rid := range []string{"m1", "m2"} {
		p, err := env.store.UpsertPost(ctx, model.Post{
			Platform:     model.PlatformX,
			RemoteID:     rid,
			AuthorHandle: "alice",
			BodyText:     "Post " + rid,
			Permalink:    "https://x.com/alice/status/" + rid,
			PublishedAt:  t0,
		})
		if err != nil {
			t.Fatalf("UpsertPost %s: %v", rid, err)
		}
		if err := env.store.LinkSourcePost(ctx, xFollowing.ID, p.ID, t0); err != nil {
			t.Fatalf("LinkSourcePost %s: %v", rid, err)
		}
	}
	if err := env.store.RecordSourcePoll(ctx, xFollowing.ID, t0, t0.Add(15*time.Minute), "", 2); err != nil {
		t.Fatalf("RecordSourcePoll x/following: %v", err)
	}

	rec := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/sources.json", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sources.json = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	var manifest struct {
		Version   int    `json:"version"`
		Generator string `json:"generator"`
		BaseURL   string `json:"base_url"`
		Sources   []struct {
			ID              int64      `json:"id"`
			Platform        string     `json:"platform"`
			Kind            string     `json:"kind"`
			Title           string     `json:"title"`
			Slug            string     `json:"slug"`
			Enabled         bool       `json:"enabled"`
			StoredItemCount int        `json:"stored_item_count"`
			LastPolledAt    *time.Time `json:"last_polled_at"`
			JSONURL         string     `json:"json_url"`
			AtomURL         string     `json:"atom_url"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode sources.json: %v", err)
	}
	if manifest.Version != 1 {
		t.Errorf("version = %d, want 1", manifest.Version)
	}
	if manifest.Generator != "Feedback" {
		t.Errorf("generator = %q, want Feedback", manifest.Generator)
	}
	if manifest.BaseURL != "https://magic-kingdom.trout-rigel.ts.net:8444" {
		t.Errorf("base_url = %q, want https://magic-kingdom.trout-rigel.ts.net:8444", manifest.BaseURL)
	}

	wantKeys := []string{
		"linkedin/following",
		"linkedin/mentions",
		"linkedin/replies",
		"x/following",
		"x/mentions",
	}
	if len(manifest.Sources) != len(wantKeys) {
		t.Fatalf("len(sources) = %d, want %d: %+v", len(manifest.Sources), len(wantKeys), manifest.Sources)
	}
	for i, src := range manifest.Sources {
		gotKey := src.Platform + "/" + src.Slug
		if gotKey != wantKeys[i] {
			t.Errorf("sources[%d] = %q, want %q", i, gotKey, wantKeys[i])
		}
		if !src.Enabled {
			t.Errorf("sources[%d] (%s) enabled = false, want true", i, gotKey)
		}
		if src.Kind == "" || src.Title == "" || src.ID <= 0 {
			t.Errorf("sources[%d] missing metadata: %+v", i, src)
		}
		wantJSONURL := "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/" + url.PathEscape(tok) + "/" + url.PathEscape(src.Platform) + "/" + url.PathEscape(src.Slug) + ".json"
		wantAtomURL := "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/" + url.PathEscape(tok) + "/" + url.PathEscape(src.Platform) + "/" + url.PathEscape(src.Slug) + ".atom"
		if src.JSONURL != wantJSONURL {
			t.Errorf("sources[%d] json_url = %q, want %q", i, src.JSONURL, wantJSONURL)
		}
		if src.AtomURL != wantAtomURL {
			t.Errorf("sources[%d] atom_url = %q, want %q", i, src.AtomURL, wantAtomURL)
		}
		if gotKey == "x/following" {
			if src.StoredItemCount != 2 {
				t.Errorf("x/following stored_item_count = %d, want 2", src.StoredItemCount)
			}
			if src.LastPolledAt == nil || !src.LastPolledAt.Equal(t0) {
				t.Errorf("x/following last_polled_at = %v, want %v", src.LastPolledAt, t0)
			}
		} else {
			if src.StoredItemCount != 0 {
				t.Errorf("%s stored_item_count = %d, want 0", gotKey, src.StoredItemCount)
			}
			if src.LastPolledAt != nil {
				t.Errorf("%s last_polled_at = %v, want nil", gotKey, src.LastPolledAt)
			}
		}
	}

	// Disabling remaining platforms returns an empty JSON array (never null).
	for _, p := range []string{model.PlatformX, model.PlatformLinkedIn} {
		if err := env.store.SetPlatformEnabled(ctx, p, false); err != nil {
			t.Fatalf("SetPlatformEnabled %s false: %v", p, err)
		}
	}
	recEmpty := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/feeds/"+tok+"/sources.json", nil, nil)
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET empty sources.json = %d, want 200", recEmpty.Code)
	}
	if !strings.Contains(recEmpty.Body.String(), `"sources":[]`) {
		t.Fatalf("expected empty sources array, got %s", recEmpty.Body.String())
	}
}

func TestDashboardCopyConnectionURLButton(t *testing.T) {
	env := newTestEnv(t)
	cookie := setupAndLogin(t, env)

	recDash := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/", nil, cookie)
	if recDash.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", recDash.Code)
	}
	dashBody := recDash.Body.String()
	for _, want := range []string{`id="copy-connection-url"`, `Copy Connection URL`} {
		if !strings.Contains(dashBody, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(dashBody, "—") {
		t.Fatalf("GET / contains forbidden emdash")
	}

	recJS := doJSONReq(t, env.handler, http.MethodGet, "http://localhost:8090/static/app.js", nil, cookie)
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js = %d, want 200", recJS.Code)
	}
	jsBody := recJS.Body.String()
	for _, want := range []string{
		`document.getElementById("copy-connection-url")`,
		`/sources.json`,
	} {
		if !strings.Contains(jsBody, want) {
			t.Errorf("GET /static/app.js missing %q", want)
		}
	}
	if strings.Contains(jsBody, "—") {
		t.Fatalf("GET /static/app.js contains forbidden emdash")
	}
}
