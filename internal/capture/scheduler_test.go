package capture

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obra/feedback/internal/adapters/all"
	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/media"
	"github.com/obra/feedback/internal/model"
)

type mockTabSession struct {
	mu              sync.Mutex
	closed          bool
	navigatedURLs   []string
	scrollDeltas    []float64
	evalCalls       []string
	cookieQueryURLs []string
	waitQuietHits   int

	pageInfo      cdp.PageInfo
	ssrBlobs      [][]byte
	waitQuietHook func(ctx context.Context, quietFor, maxWait time.Duration) error
	cookiesFn     func(targetURL string) string
	cookies       string
	responses     []cdp.CapturedResponse
	evalHandler   func(js string) (string, error)
	scrollHook    func(call int, deltaY float64) error
	navHook       func(url string) error
}

func (m *mockTabSession) Navigate(ctx context.Context, targetURL string) error {
	m.mu.Lock()
	m.navigatedURLs = append(m.navigatedURLs, targetURL)
	hook := m.navHook
	m.mu.Unlock()
	if hook != nil {
		return hook(targetURL)
	}
	return nil
}

func (m *mockTabSession) WaitNetworkQuiet(ctx context.Context, quietFor, maxWait time.Duration) error {
	m.mu.Lock()
	m.waitQuietHits++
	hook := m.waitQuietHook
	m.mu.Unlock()
	if hook != nil {
		return hook(ctx, quietFor, maxWait)
	}
	return nil
}

func (m *mockTabSession) ScrollWheel(ctx context.Context, deltaY float64) error {
	m.mu.Lock()
	m.scrollDeltas = append(m.scrollDeltas, deltaY)
	call := len(m.scrollDeltas)
	hook := m.scrollHook
	m.mu.Unlock()
	if hook != nil {
		return hook(call, deltaY)
	}
	return nil
}

func (m *mockTabSession) EvalString(ctx context.Context, js string) (string, error) {
	m.mu.Lock()
	m.evalCalls = append(m.evalCalls, js)
	handler := m.evalHandler
	m.mu.Unlock()
	if handler != nil {
		return handler(js)
	}
	return "", nil
}

func (m *mockTabSession) CurrentPageInfo(ctx context.Context) (cdp.PageInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pageInfo, nil
}

func (m *mockTabSession) ExtractSSRBlobs(ctx context.Context) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ssrBlobs, nil
}

func (m *mockTabSession) CookiesForURL(ctx context.Context, targetURL string) (string, error) {
	m.mu.Lock()
	m.cookieQueryURLs = append(m.cookieQueryURLs, targetURL)
	fn := m.cookiesFn
	defer m.mu.Unlock()
	if fn != nil {
		return fn(targetURL), nil
	}
	return m.cookies, nil
}

func (m *mockTabSession) CapturedResponses(ctx context.Context) ([]cdp.CapturedResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]cdp.CapturedResponse, len(m.responses))
	copy(out, m.responses)
	return out, nil
}

func (m *mockTabSession) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

type mockBrowser struct {
	mu          sync.Mutex
	openCount   int
	activeOpens int
	maxOverlap  int
	healthErr   error
	openFn      func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error)
	openedTabs  []*mockTabSession
}

func (b *mockBrowser) HealthCheck(ctx context.Context) error {
	return b.healthErr
}

func (b *mockBrowser) OpenCaptureTab(ctx context.Context, platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
	b.mu.Lock()
	b.openCount++
	b.activeOpens++
	if b.activeOpens > b.maxOverlap {
		b.maxOverlap = b.activeOpens
	}
	fn := b.openFn
	b.mu.Unlock()

	tab, err := fn(platform, matcher)
	if err != nil {
		b.mu.Lock()
		b.activeOpens--
		b.mu.Unlock()
		return nil, err
	}
	mt := tab.(*mockTabSession)
	wrapped := &overlapTrackingTab{mockTabSession: mt, browser: b}
	b.mu.Lock()
	b.openedTabs = append(b.openedTabs, mt)
	b.mu.Unlock()
	return wrapped, nil
}

func (b *mockBrowser) NavigateVisibleTab(ctx context.Context, targetURL string) error {
	return nil
}

type overlapTrackingTab struct {
	*mockTabSession
	browser   *mockBrowser
	closeOnce sync.Once
}

func (o *overlapTrackingTab) Close(ctx context.Context) error {
	o.closeOnce.Do(func() {
		o.browser.mu.Lock()
		o.browser.activeOpens--
		o.browser.mu.Unlock()
	})
	return o.mockTabSession.Close(ctx)
}

func openCaptureTestStore(t *testing.T) *db.Store {
	t.Helper()
	st, err := db.Open(filepath.Join(t.TempDir(), "feedback.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func makePNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fastTestOptions() Options {
	return Options{
		BaseURL:        "https://feedback.example",
		VNCGracePeriod: 30 * time.Millisecond,
		ScrollMinPause: time.Millisecond,
		ScrollMaxPause: 2 * time.Millisecond,
		ScrollCount:    2,
		TickInterval:   5 * time.Millisecond,
	}
}

func TestSchedulerGlobalPauseAndVNCGracePeriod(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()
	br := &mockBrowser{}

	sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
	if sched.IsGlobalPaused(ctx) || sched.IsPaused(ctx) || sched.IsBusy() {
		t.Fatal("expected scheduler to start unpaused and not busy")
	}

	if err := sched.SetGlobalPaused(ctx, true); err != nil {
		t.Fatalf("SetGlobalPaused(true): %v", err)
	}
	if !sched.IsGlobalPaused(ctx) || !sched.IsPaused(ctx) {
		t.Fatal("expected IsGlobalPaused and IsPaused true")
	}

	// Verify persistence in SQLite across a fresh Scheduler instance.
	sched2 := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
	if !sched2.IsGlobalPaused(ctx) || !sched2.IsPaused(ctx) {
		t.Fatal("expected global_paused setting to persist across Scheduler restarts")
	}
	if err := sched2.SetGlobalPaused(ctx, false); err != nil {
		t.Fatalf("SetGlobalPaused(false): %v", err)
	}
	if sched2.IsPaused(ctx) {
		t.Fatal("expected unpaused after SetGlobalPaused(false)")
	}

	// VNC connect -> paused & busy; TriggerSource rejects cleanly.
	sched2.VNCConnected()
	if sched2.ActiveVNC() != 1 || !sched2.IsBusy() || !sched2.IsPaused(ctx) {
		t.Fatalf("expected activeVNC=1, busy=true, paused=true; got vnc=%d busy=%v paused=%v", sched2.ActiveVNC(), sched2.IsBusy(), sched2.IsPaused(ctx))
	}
	srcs, err := st.ListSources(ctx, model.PlatformX)
	if err != nil || len(srcs) == 0 {
		t.Fatalf("ListSources: %v", err)
	}
	if _, err := sched2.TriggerSource(ctx, srcs[0].ID); err == nil || err.Error() != "capture paused while browser view is open" {
		t.Fatalf("TriggerSource while VNC open err = %v, want %q", err, "capture paused while browser view is open")
	}
	if br.openCount != 0 {
		t.Fatalf("browser should not open tab while VNC active, openCount=%d", br.openCount)
	}

	// Extra disconnect clamps cleanly at 0 and starts grace period.
	sched2.VNCDisconnected()
	sched2.VNCDisconnected()
	if sched2.ActiveVNC() != 0 {
		t.Fatalf("ActiveVNC = %d, want 0 (must not go negative)", sched2.ActiveVNC())
	}
	if sched2.IsBusy() {
		t.Fatal("IsBusy should be false after VNC disconnects when no capture running")
	}
	if !sched2.IsPaused(ctx) {
		t.Fatal("expected IsPaused=true during VNCGracePeriod")
	}

	time.Sleep(40 * time.Millisecond)
	if sched2.IsPaused(ctx) {
		t.Fatal("expected IsPaused=false after VNCGracePeriod expires")
	}
}

func TestSchedulerCaptureEnrichSamplesAndSuccess(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	pngBytes := makePNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short":
			http.Redirect(w, r, "/article?utm_source=x&keep=1", http.StatusFound)
		case "/article":
			w.WriteHeader(http.StatusOK)
		case "/img.png":
			if r.Header.Get("Cookie") != "auth_token=secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/broken.png":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Rewrite link in JSON fixture to point at test server via bit.ly? Note unshortener checks shortenerHosts,
	// and also runs CleanURL on non-shorteners! For shortener HTTP resolution in offline tests without DNS,
	// test CleanURL on l.threads.com + utm_ stripping AND media cookie retry + broken image resilience!
	mediaDir := t.TempDir()
	unshortener := enrich.NewUnshortener(st, srv.Client())
	mediaCache := media.NewCache(st, mediaDir, 10<<20, srv.Client())

	samplePayload := `{
		"data": {
			"home": {
				"home_timeline_urt": {
					"instructions": [{
						"entries": [{
							"entryId": "tweet-999",
							"content": {
								"itemContent": {
									"tweet_results": {
										"result": {
											"rest_id": "999",
											"core": {
												"user_results": {
													"result": {
														"legacy": {
															"screen_name": "alice",
															"name": "Alice"
														}
													}
												}
											},
											"legacy": {
												"id_str": "999",
												"full_text": "Check this post https://t.co/abc",
												"created_at": "Wed Dec 09 01:00:00 +0000 2026",
												"entities": {
													"urls": [{
														"url": "https://t.co/abc",
														"expanded_url": "https://l.threads.com/?u=https%3A%2F%2Fexample.com%2Fstory%3Futm_source%3Dx%26id%3D42",
														"display_url": "example.com/story"
													}]
												},
												"extended_entities": {
													"media": [
														{"type": "photo", "media_url_https": "` + srv.URL + `/img.png", "ext_alt_text": "Chart"},
														{"type": "photo", "media_url_https": "` + srv.URL + `/broken.png", "ext_alt_text": "Broken"}
													]
												}
											}
										}
									}
								}
							}
						}]
					}]
				}
			}
		}
	}`

	var busyDuringScroll atomic.Bool
	var sched *Scheduler
	var tab *mockTabSession

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			tab = &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X", BodySnippet: "Following"},
				cookies:  "auth_token=secret",
				responses: []cdp.CapturedResponse{
					{RequestID: "1", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(`{"data":{}}`)},
					{RequestID: "2", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(`{"data":{}}`)},
					{RequestID: "3", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(`{"data":{}}`)},
					{RequestID: "4", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(samplePayload)},
				},
				scrollHook: func(call int, deltaY float64) error {
					if sched.IsBusy() {
						busyDuringScroll.Store(true)
					}
					return nil
				},
			}
			return tab, nil
		},
	}

	sched = NewScheduler(st, reg, br, unshortener, mediaCache, fastTestOptions())

	xSources, err := st.ListSources(ctx, model.PlatformX)
	if err != nil {
		t.Fatal(err)
	}
	var following model.Source
	for _, s := range xSources {
		if s.Kind == model.KindFollowing {
			following = s
			break
		}
	}

	before := time.Now().UTC()
	count, err := sched.TriggerSource(ctx, following.ID)
	if err != nil {
		t.Fatalf("TriggerSource() error: %v", err)
	}
	if count != 1 {
		t.Fatalf("TriggerSource() count = %d, want 1", count)
	}
	if !busyDuringScroll.Load() {
		t.Error("expected IsBusy() == true during active scroll capture")
	}
	if sched.IsBusy() {
		t.Error("expected IsBusy() == false after capture finished")
	}
	if !tab.closed {
		t.Error("expected capture tab to be closed after visit")
	}
	if len(tab.navigatedURLs) != 1 || tab.navigatedURLs[0] != "https://x.com/home" {
		t.Errorf("navigatedURLs = %v", tab.navigatedURLs)
	}
	if len(tab.evalCalls) == 0 || !strings.Contains(tab.evalCalls[0], "Following") {
		t.Errorf("expected PreScrollJS for X Following tab, got %v", tab.evalCalls)
	}
	if len(tab.scrollDeltas) != 2 {
		t.Errorf("scrollDeltas len = %d, want 2", len(tab.scrollDeltas))
	}
	for _, d := range tab.scrollDeltas {
		if d < 500 || d > 900 {
			t.Errorf("scroll delta %v out of gentle range [500, 900]", d)
		}
	}

	// Verify platform updated to active.
	plat, err := st.GetPlatform(ctx, model.PlatformX)
	if err != nil {
		t.Fatal(err)
	}
	if plat.Status != model.StatusActive || plat.ConsecutiveErrors != 0 || plat.LastOKAt == nil {
		t.Errorf("unexpected platform after success: %+v", plat)
	}

	// Verify source poll timing & item count.
	updatedSrc, err := st.GetSource(ctx, following.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedSrc.LastItemCount != 1 || updatedSrc.LastError != "" || updatedSrc.LastPolledAt == nil || updatedSrc.NextPollAt == nil {
		t.Errorf("unexpected updated source: %+v", updatedSrc)
	}
	nextDelta := updatedSrc.NextPollAt.Sub(*updatedSrc.LastPolledAt)
	minD := time.Duration(updatedSrc.IntervalMinSec) * time.Second
	maxD := time.Duration(updatedSrc.IntervalMaxSec) * time.Second
	if nextDelta < minD || nextDelta > maxD {
		t.Errorf("next poll delta = %v, want in [%v, %v]", nextDelta, minD, maxD)
	}
	_ = before

	// Verify post enrichment (CleanURL unwrapped l.threads.com + stripped utm_source; media cached with cookie retry; broken.png non-fatal).
	posts, err := st.ListPostsBySource(ctx, following.ID, 10)
	if err != nil || len(posts) != 1 {
		t.Fatalf("ListPostsBySource: err=%v len=%d", err, len(posts))
	}
	p := posts[0]
	if len(p.OutboundURLs) != 1 || p.OutboundURLs[0].ResolvedURL != "https://example.com/story?id=42" {
		t.Errorf("OutboundURLs = %+v", p.OutboundURLs)
	}
	if len(p.Media) != 2 {
		t.Fatalf("Media len = %d, want 2", len(p.Media))
	}
	if p.Media[0].LocalSHA256 == "" || p.Media[0].LocalExt != "png" || p.Media[0].MIMEType != "image/png" || p.Media[0].ByteSize != int64(len(pngBytes)) {
		t.Errorf("cached media[0] = %+v", p.Media[0])
	}
	if p.Media[1].LocalSHA256 != "" {
		t.Errorf("broken media[1] should not have LocalSHA256, got %+v", p.Media[1])
	}

	// Verify capture_samples kept only latest 3 samples.
	samples, err := st.ListCaptureSamples(ctx, following.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 3 {
		t.Errorf("capture samples count = %d, want 3", len(samples))
	}
	if !strings.Contains(samples[0].Body, "999") {
		t.Errorf("expected latest sample to be payload 4 containing 999, got %q", samples[0].Body)
	}
}

func TestSchedulerNeedsLoginCircuitBreakerAndZeroRetries(t *testing.T) {
	ctx := context.Background()

	t.Run("page challenge login sets needs_login, deduplicated SystemEvent, zero retries/scrolls", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()
		var lastTab *mockTabSession

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				lastTab = &mockTabSession{
					pageInfo: cdp.PageInfo{
						URL:         "https://x.com/i/flow/login",
						Title:       "Sign in to X",
						BodySnippet: "Sign in to X",
					},
				}
				return lastTab, nil
			},
		}
		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())

		srcs, _ := st.ListSources(ctx, model.PlatformX)
		_, err := sched.TriggerSource(ctx, srcs[0].ID)
		if err == nil {
			t.Fatal("expected error on login challenge")
		}
		if br.openCount != 1 {
			t.Errorf("openCount = %d, want 1 (zero retries)", br.openCount)
		}
		if len(lastTab.scrollDeltas) != 0 {
			t.Errorf("expected zero scrolls after ChallengeLogin, got %v", lastTab.scrollDeltas)
		}
		if len(lastTab.evalCalls) != 0 {
			t.Errorf("expected zero PreScrollJS/DOMFallbackJS eval calls after ChallengeLogin, got %v", lastTab.evalCalls)
		}

		plat, err := st.GetPlatform(ctx, model.PlatformX)
		if err != nil {
			t.Fatal(err)
		}
		if plat.Status != model.StatusNeedsLogin {
			t.Errorf("platform status = %q, want needs_login", plat.Status)
		}

		events, err := st.ListSystemEvents(ctx, 10)
		if err != nil || len(events) != 1 {
			t.Fatalf("events err=%v len=%d", err, len(events))
		}
		if events[0].DedupeKey != "needs_login:x" || events[0].Title != "Log in to X" || events[0].ActionURL != "/browser" {
			t.Errorf("unexpected SystemEvent: %+v", events[0])
		}

		// Trigger again -> SystemEvent should stay deduplicated within 24h.
		_, _ = sched.TriggerSource(ctx, srcs[0].ID)
		events2, _ := st.ListSystemEvents(ctx, 10)
		if len(events2) != 1 {
			t.Errorf("expected deduplicated system events len 1, got %d", len(events2))
		}
	})

	t.Run("HTTP 401/403 triggers needs_login immediately", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()
		var lastTab *mockTabSession

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				lastTab = &mockTabSession{
					pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home"},
					responses: []cdp.CapturedResponse{
						{RequestID: "r401", URL: "https://x.com/i/api/graphql/foo/HomeLatestTimeline", Status: 401, MIMEType: "application/json"},
					},
				}
				return lastTab, nil
			},
		}
		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
		srcs, _ := st.ListSources(ctx, model.PlatformX)
		if _, err := sched.TriggerSource(ctx, srcs[0].ID); err == nil {
			t.Fatal("expected error on 401")
		}
		if len(lastTab.scrollDeltas) != 0 {
			t.Errorf("expected zero scrolls on 401, got %v", lastTab.scrollDeltas)
		}
		plat, _ := st.GetPlatform(ctx, model.PlatformX)
		if plat.Status != model.StatusNeedsLogin {
			t.Errorf("status = %q, want needs_login", plat.Status)
		}
	})

	t.Run("JSON ParseResult ChallengeLogin triggers needs_login", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				return &mockTabSession{
					pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home"},
					responses: []cdp.CapturedResponse{
						{
							RequestID: "rj",
							URL:       "https://x.com/i/api/graphql/foo/HomeLatestTimeline",
							Status:    200,
							MIMEType:  "application/json",
							Body:      []byte(`{"errors":[{"code":32,"message":"Could not authenticate you."}]}`),
						},
					},
				}, nil
			},
		}
		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
		srcs, _ := st.ListSources(ctx, model.PlatformX)
		if _, err := sched.TriggerSource(ctx, srcs[0].ID); err == nil {
			t.Fatal("expected error on JSON error 32")
		}
		plat, _ := st.GetPlatform(ctx, model.PlatformX)
		if plat.Status != model.StatusNeedsLogin {
			t.Errorf("status = %q, want needs_login", plat.Status)
		}
	})
}

func TestSchedulerRateLimitExponentialBackoff(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			return &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home"},
				responses: []cdp.CapturedResponse{
					{RequestID: "r429", URL: "https://x.com/i/api/graphql/foo/HomeLatestTimeline", Status: 429, MIMEType: "application/json"},
				},
			}, nil
		},
	}

	sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
	fixedNow := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
	sched.nowFn = func() time.Time { return fixedNow }

	srcs, _ := st.ListSources(ctx, model.PlatformX)
	srcID := srcs[0].ID

	// Hit 1 (ConsecutiveErrors was 0 -> becomes 1): 30m cooldown, no SystemEvent yet.
	if _, err := sched.TriggerSource(ctx, srcID); err == nil {
		t.Fatal("expected error on 1st 429")
	}
	plat, _ := st.GetPlatform(ctx, model.PlatformX)
	if plat.Status != model.StatusRateLimited || plat.ConsecutiveErrors != 1 {
		t.Fatalf("after 1st 429: %+v", plat)
	}
	if plat.CooldownUntil == nil || !plat.CooldownUntil.Equal(fixedNow.Add(30*time.Minute)) {
		t.Errorf("1st cooldown = %v, want %v", plat.CooldownUntil, fixedNow.Add(30*time.Minute))
	}
	events, _ := st.ListSystemEvents(ctx, 10)
	if len(events) != 0 {
		t.Errorf("expected 0 events on 1st 429, got %d", len(events))
	}

	// Hit 2 (ConsecutiveErrors was 1 -> becomes 2): 2h cooldown AND records SystemEvent.
	if _, err := sched.TriggerSource(ctx, srcID); err == nil {
		t.Fatal("expected error on 2nd 429")
	}
	plat, _ = st.GetPlatform(ctx, model.PlatformX)
	if plat.ConsecutiveErrors != 2 || plat.CooldownUntil == nil || !plat.CooldownUntil.Equal(fixedNow.Add(2*time.Hour)) {
		t.Fatalf("2nd 429 mismatch: %+v", plat)
	}
	events, _ = st.ListSystemEvents(ctx, 10)
	if len(events) != 1 || events[0].Kind != "rate_limited" {
		t.Errorf("expected 1 rate_limited event on 2nd 429, got %+v", events)
	}

	// Hit 3 (ConsecutiveErrors was 2 -> becomes 3): 6h cooldown (capped at 6h).
	if _, err := sched.TriggerSource(ctx, srcID); err == nil {
		t.Fatal("expected error on 3rd 429")
	}
	plat, _ = st.GetPlatform(ctx, model.PlatformX)
	if plat.ConsecutiveErrors != 3 || plat.CooldownUntil == nil || !plat.CooldownUntil.Equal(fixedNow.Add(6*time.Hour)) {
		t.Fatalf("3rd 429 mismatch: %+v", plat)
	}
}

func TestSchedulerThreadsSSRAndDOMFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("Threads extracts SSR blobs", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()

		ssrJSON := []byte(`{
			"thread_items": [{
				"post": {
					"pk": "t123",
					"code": "Cxyz123",
					"user": {"username": "bob", "full_name": "Bob"},
					"caption": {"text": "From SSR blob"},
					"taken_at": 1765240000
				}
			}]
		}`)

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				return &mockTabSession{
					pageInfo: cdp.PageInfo{URL: "https://www.threads.com/following", Title: "Threads"},
					ssrBlobs: [][]byte{ssrJSON},
				}, nil
			},
		}
		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
		srcs, _ := st.ListSources(ctx, model.PlatformThreads)
		count, err := sched.TriggerSource(ctx, srcs[0].ID)
		if err != nil {
			t.Fatalf("TriggerSource() error: %v", err)
		}
		if count != 1 {
			t.Fatalf("count = %d, want 1", count)
		}
		updated, _ := st.GetSource(ctx, srcs[0].ID)
		if updated.LastError != "" {
			t.Errorf("LastError = %q, want empty on SSR success", updated.LastError)
		}
		posts, _ := st.ListPostsBySource(ctx, srcs[0].ID, 10)
		if len(posts) != 1 || posts[0].BodyText != "From SSR blob" {
			t.Errorf("posts = %+v", posts)
		}
	})

	t.Run("DOM fallback runs when zero JSON/SSR posts without setting last_error", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				return &mockTabSession{
					pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X", BodySnippet: "Timeline"},
					evalHandler: func(js string) (string, error) {
						if strings.Contains(js, `article[data-testid="tweet"]`) {
							return `[{"remote_id":"dom-1","author_handle":"carol","author_name":"Carol","body_text":"Fallback tweet","permalink":"https://x.com/carol/status/dom-1","published_at":"2026-12-09T02:00:00Z"}]`, nil
						}
						return "true", nil
					},
				}, nil
			},
		}

		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
		srcs, _ := st.ListSources(ctx, model.PlatformX)
		count, err := sched.TriggerSource(ctx, srcs[0].ID)
		if err != nil {
			t.Fatalf("TriggerSource() error: %v", err)
		}
		if count != 1 {
			t.Fatalf("count = %d, want 1", count)
		}
		updated, _ := st.GetSource(ctx, srcs[0].ID)
		if updated.LastError != "" {
			t.Errorf("LastError = %q, want empty", updated.LastError)
		}
		plat, _ := st.GetPlatform(ctx, model.PlatformX)
		if plat.Status != model.StatusActive {
			t.Errorf("platform status = %q, want active on DOM fallback", plat.Status)
		}
	})

	t.Run("LinkedIn SDUI DOM fallback clears prior last_error and keeps platform Active", func(t *testing.T) {
		st := openCaptureTestStore(t)
		reg := all.NewDefaultRegistry()
		_ = st.SetPlatformEnabled(ctx, model.PlatformLinkedIn, true)
		srcs, _ := st.ListSources(ctx, model.PlatformLinkedIn)
		_ = st.RecordSourcePoll(ctx, srcs[0].ID, time.Now().UTC().Add(-time.Hour), time.Now().UTC(), "using DOM fallback: no JSON payloads matched", 0)

		br := &mockBrowser{
			openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
				return &mockTabSession{
					pageInfo: cdp.PageInfo{URL: "https://www.linkedin.com/feed/?sortBy=date_posted", Title: "Feed | LinkedIn", BodySnippet: "Home"},
					evalHandler: func(js string) (string, error) {
						if strings.Contains(js, `update-card-`) {
							return `[{"remote_id":"urn:li:activity:7534500001","author_handle":"brianelliott","author_name":"Brian Elliott","author_url":"https://www.linkedin.com/in/brianelliott/","body_text":"SDUI captured post","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:7534500001/","published_at":"2h"}]`, nil
						}
						return "[]", nil
					},
				}, nil
			},
		}
		sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
		count, err := sched.TriggerSource(ctx, srcs[0].ID)
		if err != nil {
			t.Fatalf("TriggerSource() error: %v", err)
		}
		if count != 1 {
			t.Fatalf("count = %d, want 1", count)
		}
		updated, _ := st.GetSource(ctx, srcs[0].ID)
		if updated.LastError != "" {
			t.Errorf("LastError = %q, want empty", updated.LastError)
		}
		plat, _ := st.GetPlatform(ctx, model.PlatformLinkedIn)
		if plat.Status != model.StatusActive || plat.LastError != "" {
			t.Errorf("platform = %+v, want active with empty LastError", plat)
		}
	})
}

func TestSchedulerMidVisitVNCPauseAbortsGracefully(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	var sched *Scheduler
	var tab *mockTabSession

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			tab = &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
				scrollHook: func(call int, deltaY float64) error {
					// Simulate user opening /browser noVNC right after 1st scroll!
					sched.VNCConnected()
					return nil
				},
			}
			return tab, nil
		},
	}

	opts := fastTestOptions()
	opts.ScrollMinPause = 50 * time.Millisecond
	opts.ScrollMaxPause = 60 * time.Millisecond
	sched = NewScheduler(st, reg, br, nil, nil, opts)

	srcs, _ := st.ListSources(ctx, model.PlatformX)
	_, err := sched.TriggerSource(ctx, srcs[0].ID)
	if err == nil || err.Error() != "capture paused while browser view is open" {
		t.Fatalf("expected VNC abort error, got %v", err)
	}
	if !tab.closed {
		t.Error("expected tab closed on mid-visit VNC abort")
	}
	if len(tab.scrollDeltas) != 1 {
		t.Errorf("expected abort after 1st scroll without doing 2nd scroll, got %d scrolls", len(tab.scrollDeltas))
	}
	plat, _ := st.GetPlatform(ctx, model.PlatformX)
	if plat.ConsecutiveErrors != 0 {
		t.Errorf("VNC pause abort should not increment platform ConsecutiveErrors, got %d", plat.ConsecutiveErrors)
	}
}

func TestSchedulerBackgroundLoopAndSerialization(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	// Disable all starter sources except two X sources so test is tight & predictable.
	allSrcs, err := st.ListSources(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	for i, s := range allSrcs {
		if s.Platform == model.PlatformX && i < 2 {
			continue
		}
		if _, err := st.UpdateSource(ctx, s.ID, db.SourcePatch{Enabled: &disabled}); err != nil {
			t.Fatal(err)
		}
	}

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			time.Sleep(5 * time.Millisecond) // widen overlap window for concurrency assertion
			return &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
			}, nil
		},
	}

	opts := fastTestOptions()
	opts.TickInterval = 5 * time.Millisecond
	sched := NewScheduler(st, reg, br, nil, nil, opts)

	// Mark X active; leave Threads needs_login and LinkedIn disabled.
	if err := st.UpdatePlatformStatus(ctx, model.PlatformX, model.StatusActive, "", nil, true); err != nil {
		t.Fatal(err)
	}

	// Start background scheduler; it should capture only the 2 active due X sources without overlap.
	sched.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		due, err := st.DueSources(ctx, time.Now().UTC())
		if err == nil && len(due) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	sched.Stop()

	due, _ := st.DueSources(ctx, time.Now().UTC())
	if len(due) != 0 {
		t.Fatalf("expected all enabled due sources polled, still due: %d", len(due))
	}

	// Verify parallel TriggerSource calls are strictly serialized across Chrome.
	xSrcs, _ := st.ListSources(ctx, model.PlatformX)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		id := xSrcs[i%2].ID
		go func() {
			defer wg.Done()
			_, _ = sched.TriggerSource(ctx, id)
		}()
	}
	wg.Wait()

	br.mu.Lock()
	maxOverlap := br.maxOverlap
	br.mu.Unlock()
	if maxOverlap > 1 {
		t.Fatalf("maxOverlap = %d, expected strictly serialized capture (<= 1)", maxOverlap)
	}
}

func TestSchedulerQuotedPostEnrichmentAndNeedsLoginRecovery(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	pngBytes := makePNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer srv.Close()

	mediaCache := media.NewCache(st, t.TempDir(), 10<<20, srv.Client())
	unshortener := enrich.NewUnshortener(st, srv.Client())

	payload := `{
		"data": {
			"home": {
				"home_timeline_urt": {
					"instructions": [{
						"entries": [{
							"entryId": "tweet-quote-1",
							"content": {
								"itemContent": {
									"tweet_results": {
										"result": {
											"rest_id": "q-outer",
											"core": {"user_results": {"result": {"legacy": {"screen_name": "alice", "name": "Alice"}}}},
											"legacy": {
												"id_str": "q-outer",
												"full_text": "Look at this",
												"created_at": "Wed Dec 09 01:00:00 +0000 2026"
											},
											"quoted_status_result": {
												"result": {
													"rest_id": "q-inner",
													"core": {"user_results": {"result": {"legacy": {"screen_name": "bob", "name": "Bob"}}}},
													"legacy": {
														"id_str": "q-inner",
														"full_text": "Original post",
														"created_at": "Wed Dec 09 00:30:00 +0000 2026",
														"entities": {
															"urls": [{
																"url": "https://l.instagram.com/?u=https%3A%2F%2Fexample.org%2Fdoc%3Ffbclid%3D999",
																"expanded_url": "https://l.instagram.com/?u=https%3A%2F%2Fexample.org%2Fdoc%3Ffbclid%3D999"
															}]
														},
														"extended_entities": {
															"media": [{"type": "photo", "media_url_https": "` + srv.URL + `/q.png", "ext_alt_text": "Quoted chart"}]
														}
													}
												}
											}
										}
									}
								}
							}
						}]
					}]
				}
			}
		}
	}`

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			return &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
				responses: []cdp.CapturedResponse{
					{RequestID: "1", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(payload)},
				},
			}, nil
		},
	}

	// Platform starts as needs_login; TriggerSource after login should recover it to active!
	sched := NewScheduler(st, reg, br, unshortener, mediaCache, fastTestOptions())
	srcs, _ := st.ListSources(ctx, model.PlatformX)
	count, err := sched.TriggerSource(ctx, srcs[0].ID)
	if err != nil || count != 1 {
		t.Fatalf("TriggerSource() err=%v count=%d", err, count)
	}

	plat, _ := st.GetPlatform(ctx, model.PlatformX)
	if plat.Status != model.StatusActive || plat.ConsecutiveErrors != 0 {
		t.Errorf("expected platform recovered to active, got %+v", plat)
	}
	posts, _ := st.ListPostsBySource(ctx, srcs[0].ID, 10)
	if len(posts) != 1 || posts[0].QuotedPost == nil {
		t.Fatalf("expected post with QuotedPost, got %+v", posts)
	}
	qp := posts[0].QuotedPost
	if len(qp.OutboundURLs) != 1 || qp.OutboundURLs[0].ResolvedURL != "https://example.org/doc" {
		t.Errorf("QuotedPost.OutboundURLs = %+v", qp.OutboundURLs)
	}
	if len(qp.Media) != 1 || qp.Media[0].LocalSHA256 == "" || qp.Media[0].LocalExt != "png" {
		t.Errorf("QuotedPost.Media = %+v", qp.Media)
	}
}

func TestSchedulerIgnoresThirdPartyStatusChallenges(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	validPayload := `{
		"data": {"home": {"home_timeline_urt": {"instructions": [{"entries": [{
			"entryId": "tweet-ok-1",
			"content": {"itemContent": {"tweet_results": {"result": {
				"rest_id": "ok-1",
				"core": {"user_results": {"result": {"legacy": {"screen_name": "alice", "name": "Alice"}}}},
				"legacy": {"id_str": "ok-1", "full_text": "All good", "created_at": "Wed Dec 09 01:00:00 +0000 2026"}
			}}}}
		}]}]}}}
	}`

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			return &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
				responses: []cdp.CapturedResponse{
					{RequestID: "tp-401", URL: "https://analytics.tracker.example/beacon", Status: 401, MIMEType: "text/plain"},
					{RequestID: "tp-403", URL: "https://fonts.cdn.example/inter.woff2", Status: 403, MIMEType: "font/woff2"},
					{RequestID: "tp-429", URL: "https://telemetry.thirdparty.example/collect", Status: 429, MIMEType: "application/json"},
					{RequestID: "tp-suffix", URL: "https://evil-x.com/pixel", Status: 403, MIMEType: "image/gif"},
					{RequestID: "x-ok", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(validPayload)},
				},
			}, nil
		},
	}

	sched := NewScheduler(st, reg, br, nil, nil, fastTestOptions())
	srcs, _ := st.ListSources(ctx, model.PlatformX)
	count, err := sched.TriggerSource(ctx, srcs[0].ID)
	if err != nil {
		t.Fatalf("third-party 401/403/429 should not fail visit, got err: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	plat, _ := st.GetPlatform(ctx, model.PlatformX)
	if plat.Status != model.StatusActive || plat.ConsecutiveErrors != 0 {
		t.Errorf("platform should be active with 0 errors, got %+v", plat)
	}
	events, _ := st.ListSystemEvents(ctx, 10)
	if len(events) != 0 {
		t.Errorf("expected 0 system events, got %+v", events)
	}
}

func TestSchedulerMediaCookiesScopedPerMediaHost(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	pngBytes := makePNGBytes(t)
	// srvMediaHost simulates a platform media CDN (127.0.0.1) requiring its own CDN cookie.
	srvMediaHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "cdn_tok=media-only" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer srvMediaHost.Close()

	// srvForeignHost simulates an unrelated host (localhost vs 127.0.0.1) checking that NO cookies leak.
	var foreignReceivedCookie string
	srvForeignHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignReceivedCookie = r.Header.Get("Cookie")
		if foreignReceivedCookie != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Force 401 once so MediaCache retries only if cookieHeader != "".
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srvForeignHost.Close()
	foreignURL := strings.Replace(srvForeignHost.URL, "127.0.0.1", "localhost", 1)

	mediaCache := media.NewCache(st, t.TempDir(), 10<<20, srvMediaHost.Client())

	payload := `{
		"data": {"home": {"home_timeline_urt": {"instructions": [{"entries": [{
			"entryId": "tweet-media-scope",
			"content": {"itemContent": {"tweet_results": {"result": {
				"rest_id": "m-1",
				"core": {"user_results": {"result": {"legacy": {"screen_name": "alice", "name": "Alice"}}}},
				"legacy": {
					"id_str": "m-1",
					"full_text": "Scoped cookies",
					"created_at": "Wed Dec 09 01:00:00 +0000 2026",
					"extended_entities": {"media": [
						{"type": "photo", "media_url_https": "` + srvMediaHost.URL + `/1.png"},
						{"type": "photo", "media_url_https": "` + srvMediaHost.URL + `/2.png"},
						{"type": "photo", "media_url_https": "` + foreignURL + `/3.png"}
					]}
				}
			}}}}
		}]}]}}}
	}`

	var lastTab *mockTabSession
	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			lastTab = &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
				cookiesFn: func(u string) string {
					switch {
					case strings.Contains(u, "x.com"):
						return "auth_token=TOP_SECRET_PRIMARY"
					case strings.HasPrefix(u, srvMediaHost.URL):
						return "cdn_tok=media-only"
					default:
						return ""
					}
				},
				responses: []cdp.CapturedResponse{
					{RequestID: "1", URL: "https://x.com/i/api/graphql/abc/HomeLatestTimeline", Status: 200, MIMEType: "application/json", Body: []byte(payload)},
				},
			}
			return lastTab, nil
		},
	}

	sched := NewScheduler(st, reg, br, nil, mediaCache, fastTestOptions())
	srcs, _ := st.ListSources(ctx, model.PlatformX)
	count, err := sched.TriggerSource(ctx, srcs[0].ID)
	if err != nil || count != 1 {
		t.Fatalf("TriggerSource() err=%v count=%d", err, count)
	}

	// Primary targetURL (https://x.com/home) must NEVER be queried for media cookies.
	for _, q := range lastTab.cookieQueryURLs {
		if strings.Contains(q, "x.com") {
			t.Fatalf("CookiesForURL queried primary platform URL %q; cross-host leak risk!", q)
		}
	}
	// srvMediaHost had 2 images on the same host: CookiesForURL must be cached per host (1 query for srvMediaHost, 1 for foreignURL = 2 total).
	if len(lastTab.cookieQueryURLs) != 2 {
		t.Fatalf("cookieQueryURLs = %v (len %d), want 2 (1 per unique media host)", lastTab.cookieQueryURLs, len(lastTab.cookieQueryURLs))
	}
	if foreignReceivedCookie != "" {
		t.Fatalf("foreign media host received cookies %q, want empty", foreignReceivedCookie)
	}

	posts, _ := st.ListPostsBySource(ctx, srcs[0].ID, 10)
	if len(posts) != 1 || len(posts[0].Media) != 3 {
		t.Fatalf("posts media mismatch: %+v", posts)
	}
	if posts[0].Media[0].LocalSHA256 == "" || posts[0].Media[1].LocalSHA256 == "" {
		t.Errorf("expected both srvMediaHost images cached with host-scoped cookie")
	}
}

func TestSchedulerMidVisitVNCInterruptsWaitNetworkQuiet(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()

	var sched *Scheduler
	var tab *mockTabSession

	br := &mockBrowser{
		openFn: func(platform string, matcher func(url, mime string, status int) bool) (cdp.TabSession, error) {
			tab = &mockTabSession{
				pageInfo: cdp.PageInfo{URL: "https://x.com/home", Title: "Home / X"},
				waitQuietHook: func(wctx context.Context, quietFor, maxWait time.Duration) error {
					go func() {
						time.Sleep(15 * time.Millisecond)
						sched.VNCConnected()
					}()
					select {
					case <-wctx.Done():
						return wctx.Err()
					case <-time.After(5 * time.Second):
						return nil
					}
				},
			}
			return tab, nil
		},
	}

	sched = NewScheduler(st, reg, br, nil, nil, fastTestOptions())
	srcs, _ := st.ListSources(ctx, model.PlatformX)

	start := time.Now()
	_, err := sched.TriggerSource(ctx, srcs[0].ID)
	elapsed := time.Since(start)

	if err == nil || err.Error() != "capture paused while browser view is open" {
		t.Fatalf("TriggerSource() err = %v, want %q", err, "capture paused while browser view is open")
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("VNCConnected did not cancel WaitNetworkQuiet promptly; took %v", elapsed)
	}
	if !tab.closed {
		t.Error("expected capture tab closed after VNC interruption")
	}
}

func TestSchedulerClearVNCGraceSuppressesDelayedDisconnect(t *testing.T) {
	ctx := context.Background()
	st := openCaptureTestStore(t)
	reg := all.NewDefaultRegistry()
	br := &mockBrowser{}

	opts := fastTestOptions()
	opts.VNCGracePeriod = 30 * time.Second
	sched := NewScheduler(st, reg, br, nil, nil, opts)

	now := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	sched.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	sched.VNCConnected()
	sched.ClearVNCGrace()
	advance(150 * time.Millisecond)
	sched.VNCDisconnected()

	if sched.IsPaused(ctx) {
		t.Fatalf("expected IsPaused=false when VNCDisconnected completes shortly after ClearVNCGrace")
	}

	// Opening a new VNC session after ClearVNCGrace resets suppression so disconnect grace works again.
	advance(1 * time.Second)
	sched.VNCConnected()
	advance(500 * time.Millisecond)
	sched.VNCDisconnected()
	if !sched.IsPaused(ctx) {
		t.Fatalf("expected IsPaused=true after fresh VNCConnected/VNCDisconnected cycle")
	}
}
