package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/auth"
	"github.com/obra/feedback/internal/capture"
	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/feeds"
	"github.com/obra/feedback/internal/media"
	"github.com/obra/feedback/internal/model"
	"github.com/obra/feedback/internal/ui"
	"github.com/obra/feedback/internal/version"
)

const (
	maxJSONBodyBytes    = 1 << 20
	loginRateWindow     = 5 * time.Minute
	loginRateMaxErrors  = 5
	loginRateMaxEntries = 2048
	defaultFeedLimit    = 100
	maxFeedLimit        = 500
	maxPreviewLimit     = 250
	defaultEventsLimit  = 50
)

// Supervisor abstracts process supervision operations needed by the HTTP server.
type Supervisor interface {
	ChromeOK(ctx context.Context) bool
	RecycleChrome(ctx context.Context) error
	State() string
}

// Deps supplies all dependencies required by the Feedback HTTP handler.
type Deps struct {
	Config     config.Config
	Store      *db.Store
	Auth       *auth.Manager
	Registry   *adapters.Registry
	Media      *media.Cache
	Scheduler  *capture.Scheduler
	Browser    cdp.Browser
	Supervisor Supervisor
}

// Server implements Feedback's HTTP API, feed/media endpoints, Admin UI, and noVNC proxy.
type Server struct {
	cfg          config.Config
	store        *db.Store
	auth         *auth.Manager
	registry     *adapters.Registry
	media        *media.Cache
	scheduler    *capture.Scheduler
	browser      cdp.Browser
	supervisor   Supervisor
	templates    *ui.Templates
	staticServer http.Handler
	vncProxy     *httputil.ReverseProxy
	loginLimiter *loginRateLimiter
	mux          *http.ServeMux
}

// New constructs Feedback's HTTP handler using Go 1.22+ ServeMux routing.
func New(deps Deps) http.Handler {
	authMgr := deps.Auth
	if authMgr == nil && deps.Store != nil {
		var authErr error
		authMgr, authErr = auth.NewManager(deps.Store, deps.Config)
		if authErr != nil {
			log.Printf("server: init auth manager: %v", authErr)
		}
	}
	reg := deps.Registry
	if reg == nil {
		reg = adapters.NewRegistry()
	}

	tmpl, err := ui.ParseTemplates()
	if err != nil {
		panic("parse embedded UI templates: " + err.Error())
	}
	staticSub, err := ui.StaticFS()
	if err != nil {
		panic("load embedded static FS: " + err.Error())
	}
	vncProxy, vncErr := newVNCHTTPProxy(deps.Config.VNCUpstream)
	if vncErr != nil {
		log.Printf("server: init vnc proxy: %v", vncErr)
	}

	s := &Server{
		cfg:          deps.Config,
		store:        deps.Store,
		auth:         authMgr,
		registry:     reg,
		media:        deps.Media,
		scheduler:    deps.Scheduler,
		browser:      deps.Browser,
		supervisor:   deps.Supervisor,
		templates:    tmpl,
		staticServer: http.StripPrefix("/static/", noDirListing(http.FileServerFS(staticSub))),
		vncProxy:     vncProxy,
		loginLimiter: newLoginRateLimiter(loginRateWindow, loginRateMaxErrors),
		mux:          http.NewServeMux(),
	}
	s.registerRoutes()
	return s.mux
}

func (s *Server) registerRoutes() {
	// Public routes (no session auth).
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /setup", s.handleSetupPage)
	s.mux.Handle("POST /api/auth/setup", s.requireSameOriginAPI(http.HandlerFunc(s.handleSetupAPI)))
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.Handle("POST /api/auth/login", s.requireSameOriginAPI(http.HandlerFunc(s.handleLoginAPI)))
	s.mux.Handle("POST /api/auth/logout", s.requireSameOriginAPI(http.HandlerFunc(s.handleLogoutAPI)))
	s.mux.Handle("GET /static/{file...}", s.staticServer)

	// Token-gated feed & media routes (constant-time token check, 404 on mismatch).
	s.mux.HandleFunc("GET /feeds/{token}/status.atom", s.withFeedToken(s.handleStatusFeed(true)))
	s.mux.HandleFunc("GET /feeds/{token}/status.json", s.withFeedToken(s.handleStatusFeed(false)))
	s.mux.HandleFunc("GET /feeds/{token}/all.atom", s.withFeedToken(s.handleAllFeed(true)))
	s.mux.HandleFunc("GET /feeds/{token}/all.json", s.withFeedToken(s.handleAllFeed(false)))
	s.mux.HandleFunc("GET /feeds/{token}/all.opml", s.withFeedToken(s.handleOPML))
	s.mux.HandleFunc("GET /feeds/{token}/sources.json", s.withFeedToken(s.handleSourcesManifest))
	s.mux.HandleFunc("GET /feeds/{token}/{platform}/all.atom", s.withFeedToken(s.handlePlatformFeed(true)))
	s.mux.HandleFunc("GET /feeds/{token}/{platform}/all.json", s.withFeedToken(s.handlePlatformFeed(false)))
	s.mux.HandleFunc("GET /feeds/{token}/{platform}/{file}", s.withFeedToken(s.handleSourceFeed))
	s.mux.HandleFunc("GET /media/{token}/{filename}", s.withFeedToken(s.handleMedia))

	// Session-gated HTML, API, and noVNC proxy routes.
	protect := func(fn http.HandlerFunc) http.Handler {
		if s.auth == nil {
			return fn
		}
		return s.auth.RequireSession(fn)
	}
	protectMutate := func(fn http.HandlerFunc) http.Handler {
		h := s.requireSameOriginAPI(fn)
		if s.auth == nil {
			return h
		}
		return s.auth.RequireSession(h)
	}

	s.mux.Handle("GET /{$}", protect(s.handleDashboardPage))
	s.mux.Handle("GET /previews", protect(s.handlePreviewsPage))
	s.mux.Handle("GET /browser", protect(s.handleBrowserPage))
	s.mux.Handle("GET /debug", protect(s.handleDebugPage))

	s.mux.Handle("GET /api/status", protect(s.handleStatusAPI))
	s.mux.Handle("GET /api/preview", protect(s.handlePreviewAPI))
	s.mux.Handle("PATCH /api/platforms/{platform}", protectMutate(s.handlePatchPlatform))
	s.mux.Handle("GET /api/sources", protect(s.handleListSources))
	s.mux.Handle("POST /api/sources", protectMutate(s.handleCreateSource))
	s.mux.Handle("PATCH /api/sources/{id}", protectMutate(s.handlePatchSource))
	s.mux.Handle("DELETE /api/sources/{id}", protectMutate(s.handleDeleteSource))
	s.mux.Handle("POST /api/sources/{id}/capture", protectMutate(s.handleCaptureSource))
	s.mux.Handle("POST /api/pause", protectMutate(s.handlePause))
	s.mux.Handle("POST /api/resume-vnc", protectMutate(s.handleResumeVNC))
	s.mux.Handle("POST /api/token/rotate", protectMutate(s.handleRotateToken))
	s.mux.Handle("POST /api/chrome/recycle", protectMutate(s.handleRecycleChrome))
	s.mux.Handle("POST /api/browser/open", protectMutate(s.handleBrowserOpen))
	s.mux.Handle("GET /api/events", protect(s.handleListEvents))
	s.mux.Handle("GET /api/samples/{source_id}", protect(s.handleListSamples))

	s.mux.Handle("/vnc/", protect(s.handleVNCProxy))
	s.mux.Handle("/vnc", protect(s.handleVNCProxy))
}

func (s *Server) sameOriginRequest(r *http.Request) bool {
	if s.auth != nil {
		return s.auth.SameOriginWebSocket(r)
	}
	var pub *url.URL
	if raw := strings.TrimSpace(s.cfg.PublicURL); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			pub = u
		}
	}
	return auth.SameOriginRequest(r, pub)
}

func (s *Server) requireSameOriginAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodPut:
			if len(r.Header.Values("Origin")) > 0 && !s.sameOriginRequest(r) {
				writeJSONError(w, http.StatusForbidden, "forbidden cross-origin request")
				return
			}
			if len(r.Header.Values("Sec-Fetch-Site")) > 0 {
				sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
				if !strings.EqualFold(sfs, "same-origin") && !strings.EqualFold(sfs, "none") {
					writeJSONError(w, http.StatusForbidden, "forbidden cross-site request")
					return
				}
			}
			if !hasJSONContentType(r) && strings.TrimSpace(r.Header.Get("X-Feedback-Request")) != "1" {
				writeJSONError(w, http.StatusForbidden, "forbidden CSRF check")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func hasJSONContentType(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err == nil {
		return mediaType == "application/json"
	}
	base, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(base), "application/json")
}

func (s *Server) chromeOK(ctx context.Context) bool {
	if s.supervisor != nil {
		return s.supervisor.ChromeOK(ctx)
	}
	if s.browser != nil {
		return s.browser.HealthCheck(ctx) == nil
	}
	return false
}

func (s *Server) supervisorState() string {
	if s.supervisor != nil {
		return s.supervisor.State()
	}
	if s.cfg.NoSupervisor {
		return "disabled"
	}
	return "unknown"
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	dbOK := s.store != nil && s.store.Ping(ctx) == nil
	chromeOK := s.chromeOK(ctx)

	var activeVNC int64
	var paused bool
	if s.scheduler != nil {
		activeVNC = s.scheduler.ActiveVNC()
		paused = s.scheduler.IsPaused(ctx)
	}

	status := "ok"
	if !dbOK || !chromeOK {
		status = "degraded"
	}

	writeJSON(w, http.StatusOK, model.HealthStatus{
		Status:           status,
		Version:          version.Version,
		DBOK:             dbOK,
		ChromeOK:         chromeOK,
		ActiveVNCClients: activeVNC,
		Paused:           paused,
	})
}

func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		req, err := s.auth.SetupRequired(r.Context())
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if !req {
			if s.auth.IsAuthenticated(r) {
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
	}
	s.templates.Render(w, http.StatusOK, "setup.html", ui.PageData{
		Title:   "Set up Feedback",
		Page:    "setup",
		Version: version.Version,
		Commit:  version.Commit,
	})
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		req, err := s.auth.SetupRequired(r.Context())
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if req {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		if s.auth.IsAuthenticated(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	}
	s.templates.Render(w, http.StatusOK, "login.html", ui.PageData{
		Title:   "Sign in to Feedback",
		Page:    "login",
		Version: version.Version,
		Commit:  version.Commit,
	})
}

func (s *Server) handleSetupAPI(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth manager not available")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.auth.SetupPassword(r.Context(), body.Password); err != nil {
		switch {
		case errors.Is(err, auth.ErrSetupAlreadyComplete):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.Is(err, auth.ErrInvalidPasswordLength):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to save password")
		}
		return
	}
	if err := s.auth.IssueSessionCookie(w, r); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to issue session cookie")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLoginAPI(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth manager not available")
		return
	}
	ip := clientIP(r)
	if s.loginLimiter.isBlocked(ip) {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginRateWindow.Seconds())))
		writeJSONError(w, http.StatusTooManyRequests, "too many failed login attempts, try again later")
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ok, err := s.auth.VerifyPassword(r.Context(), body.Password)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to verify password")
		return
	}
	if !ok {
		s.loginLimiter.recordFailure(ip)
		writeJSONError(w, http.StatusUnauthorized, "invalid password")
		return
	}

	s.loginLimiter.reset(ip)
	if err := s.auth.IssueSessionCookie(w, r); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to issue session cookie")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogoutAPI(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		s.auth.ClearSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDashboardPage(w http.ResponseWriter, r *http.Request) {
	s.templates.Render(w, http.StatusOK, "dashboard.html", ui.PageData{
		Title:   "Feedback Dashboard",
		Page:    "dashboard",
		Version: version.Version,
		Commit:  version.Commit,
	})
}

func (s *Server) handleBrowserPage(w http.ResponseWriter, r *http.Request) {
	openTarget := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("open")))
	if _, ok := s.registry.Get(openTarget); !ok {
		openTarget = ""
	}
	s.templates.Render(w, http.StatusOK, "browser.html", ui.PageData{
		Title:      "Feedback Live Browser",
		Page:       "browser",
		Version:    version.Version,
		Commit:     version.Commit,
		OpenTarget: openTarget,
	})
}

func (s *Server) handleDebugPage(w http.ResponseWriter, r *http.Request) {
	s.templates.Render(w, http.StatusOK, "debug.html", ui.PageData{
		Title:   "Feedback Diagnostics",
		Page:    "debug",
		Version: version.Version,
		Commit:  version.Commit,
	})
}

func (s *Server) handlePreviewsPage(w http.ResponseWriter, r *http.Request) {
	s.templates.Render(w, http.StatusOK, "previews.html", ui.PageData{Title: "Feedback Previews", Page: "previews", Version: version.Version, Commit: version.Commit})
}
func (s *Server) handlePreviewAPI(w http.ResponseWriter, r *http.Request) {
	payload, status, err := s.buildPreview(r)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}
func (s *Server) buildPreview(r *http.Request) (any, int, error) {
	ctx, q := r.Context(), r.URL.Query()
	scope, limit := strings.ToLower(strings.TrimSpace(q.Get("scope"))), 25
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err != nil || v < 1 || v > maxPreviewLimit {
			return nil, http.StatusBadRequest, errors.New("limit must be between 1 and 250")
		} else {
			limit = v
		}
	}
	var token string
	if s.auth != nil {
		var err error
		if token, err = s.auth.FeedToken(ctx); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to load feed token")
		}
	}
	baseURL, atomURL, jsonURL := resolveBaseURL(r, s.cfg), "", ""
	var posts []model.Post
	var events []model.SystemEvent
	var title, subtitle, feedID, feedPrefix string
	var storedTotal int
	var err error
	switch scope {
	case "status":
		if events, err = s.store.ListSystemEvents(ctx, limit); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to list system events")
		}
		if storedTotal, err = s.store.CountSystemEvents(ctx); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to count system events")
		}
		for i := range events {
			events[i].ActionURL = feeds.ResolveActionURL(baseURL, events[i].ActionURL)
		}
		if events == nil {
			events = []model.SystemEvent{}
		}
		title, subtitle, feedID, feedPrefix = "Feedback Status", "Capture health and login alerts", "urn:feedback:status", "/status"
	case "source":
		id, err := parsePositiveID(q.Get("source_id"))
		if err != nil {
			return nil, http.StatusBadRequest, errors.New("invalid source_id")
		}
		src, err := s.store.GetSource(ctx, id)
		if errors.Is(err, db.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("source not found")
		}
		if err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to load source")
		}
		if posts, err = s.store.ListPostsBySource(ctx, src.ID, limit); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to list posts")
		}
		storedTotal = src.StoredItemCount
		if title = src.Title; title == "" {
			title = platformDisplayName(src.Platform) + " / " + src.Slug
		}
		feedID, feedPrefix = "urn:feedback:source:"+src.Platform+":"+src.Slug, "/"+url.PathEscape(src.Platform)+"/"+url.PathEscape(src.Slug)
	case "platform":
		plat := strings.ToLower(strings.TrimSpace(q.Get("platform")))
		if plat != model.PlatformX && plat != model.PlatformThreads && plat != model.PlatformLinkedIn {
			return nil, http.StatusBadRequest, errors.New("invalid platform")
		}
		if posts, err = s.store.ListPostsByPlatform(ctx, plat, limit); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to list posts")
		}
		if storedTotal, err = s.store.CountPosts(ctx, db.PostFilter{Platform: plat}); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to count posts")
		}
		label := platformDisplayName(plat)
		title, subtitle, feedID, feedPrefix = "Feedback: "+label, "All "+label+" sources", "urn:feedback:platform:"+plat, "/"+url.PathEscape(plat)+"/all"
	case "all":
		if posts, err = s.store.ListAllPosts(ctx, limit); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to list posts")
		}
		if storedTotal, err = s.store.CountPosts(ctx, db.PostFilter{}); err != nil {
			return nil, http.StatusInternalServerError, errors.New("failed to count posts")
		}
		title, subtitle, feedID, feedPrefix = "Feedback", "All captured social feeds", "urn:feedback:all", "/all"
	default:
		return nil, http.StatusBadRequest, errors.New("invalid preview scope")
	}
	if token != "" {
		atomURL, jsonURL = baseURL+"/feeds/"+url.PathEscape(token)+feedPrefix+".atom", baseURL+"/feeds/"+url.PathEscape(token)+feedPrefix+".json"
	}
	aOpts := feeds.FeedOptions{BaseURL: baseURL, FeedToken: token, FeedURL: atomURL, Title: title, Subtitle: subtitle, FeedID: feedID}
	jOpts := aOpts
	jOpts.FeedURL = jsonURL
	res := map[string]any{
		"title":              title,
		"subtitle":           subtitle,
		"scope":              scope,
		"atom_url":           atomURL,
		"json_url":           jsonURL,
		"stored_total":       storedTotal,
		"feed_default_limit": defaultFeedLimit,
	}
	var atomRaw, jsonRaw []byte
	var err1, err2 error
	if scope == "status" {
		atomRaw, _, _, err1 = feeds.RenderStatusAtom(aOpts, events)
		jsonRaw, _, _, err2 = feeds.RenderStatusJSON(jOpts, events)
		res["total_items"], res["events"] = len(events), events
	} else {
		now := time.Now().UTC()
		entries := enrich.BuildFeedEntries(posts, now, 0)
		if len(entries) > limit {
			entries = entries[:limit]
		}
		atomRaw, _, _, err1 = feeds.RenderAtom(aOpts, entries)
		jsonRaw, _, _, err2 = feeds.RenderJSONFeed(jOpts, entries)
		pe := feeds.BuildPreviewEntries(token, entries, now, time.Duration(s.cfg.ThreadSettleSec)*time.Second)
		res["total_items"], res["entries"] = len(pe), pe
	}
	if err1 != nil || err2 != nil {
		return nil, http.StatusInternalServerError, errors.New("render feed error")
	}
	res["atom_xml"], res["json_feed"] = string(atomRaw), string(jsonRaw)
	return res, http.StatusOK, nil
}

func (s *Server) handleStatusAPI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	platforms, err := s.store.ListPlatforms(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list platforms")
		return
	}
	if platforms == nil {
		platforms = []model.Platform{}
	}

	sources, err := s.store.ListSources(ctx, "")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list sources")
		return
	}
	if sources == nil {
		sources = []model.Source{}
	}

	var token string
	if s.auth != nil {
		var terr error
		token, terr = s.auth.FeedToken(ctx)
		if terr != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to load feed token")
			return
		}
	}

	var activeVNC int64
	var globalPaused, paused bool
	if s.scheduler != nil {
		activeVNC = s.scheduler.ActiveVNC()
		globalPaused = s.scheduler.IsGlobalPaused(ctx)
		paused = s.scheduler.IsPaused(ctx)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":            version.Version,
		"commit":             version.Commit,
		"chrome_ok":          s.chromeOK(ctx),
		"supervisor_state":   s.supervisorState(),
		"active_vnc_clients": activeVNC,
		"global_paused":      globalPaused,
		"paused":             paused,
		"feed_token":         token,
		"public_url":         resolveBaseURL(r, s.cfg),
		"platforms":          platforms,
		"sources":            sources,
	})
}

func (s *Server) handlePatchPlatform(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	platform := strings.ToLower(strings.TrimSpace(r.PathValue("platform")))
	if _, err := s.store.GetPlatform(ctx, platform); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "platform not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load platform")
		return
	}

	var body struct {
		Enabled     *bool `json:"enabled"`
		ResetStatus bool  `json:"reset_status"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if body.Enabled != nil {
		if err := s.store.SetPlatformEnabled(ctx, platform, *body.Enabled); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to update platform enabled state")
			return
		}
	}
	if body.ResetStatus {
		if err := s.store.UpdatePlatformStatus(ctx, platform, model.StatusActive, "", nil, true); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to reset platform status")
			return
		}
	}

	updated, err := s.store.GetPlatform(ctx, platform)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load updated platform")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	platform := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))
	sources, err := s.store.ListSources(r.Context(), platform)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list sources")
		return
	}
	if sources == nil {
		sources = []model.Source{}
	}
	writeJSON(w, http.StatusOK, sources)
}

func (s *Server) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Platform       string `json:"platform"`
		Kind           string `json:"kind"`
		Title          string `json:"title"`
		Slug           string `json:"slug"`
		Target         string `json:"target"`
		SearchSort     string `json:"search_sort"`
		IntervalMinSec int    `json:"interval_min_sec"`
		IntervalMaxSec int    `json:"interval_max_sec"`
		Enabled        *bool  `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	adapter, ok := s.registry.Get(platform)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "unsupported platform")
		return
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	title := strings.TrimSpace(req.Title)
	if title == "" {
		writeJSONError(w, http.StatusBadRequest, "title is required")
		return
	}

	target := strings.TrimSpace(req.Target)
	searchSort := strings.TrimSpace(req.SearchSort)

	minSec := req.IntervalMinSec
	maxSec := req.IntervalMaxSec
	if minSec == 0 && maxSec == 0 {
		minSec, maxSec = defaultIntervalFor(platform, kind)
	} else if maxSec == 0 && minSec > 0 {
		maxSec = minSec
	}
	if minSec <= 0 || maxSec < minSec {
		writeJSONError(w, http.StatusBadRequest, "interval_min_sec must be > 0 and <= interval_max_sec")
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	slug := strings.TrimSpace(req.Slug)
	explicitSlug := slug != ""
	if explicitSlug {
		if !isValidSlug(slug) {
			writeJSONError(w, http.StatusBadRequest, "invalid source slug")
			return
		}
		if _, err := s.store.GetSourceBySlug(ctx, platform, slug); err == nil {
			writeJSONError(w, http.StatusConflict, "a source with that slug already exists")
			return
		}
	} else {
		var err error
		slug, err = s.uniqueSlug(ctx, platform, slugify(title, kind))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to allocate source slug")
			return
		}
	}

	candidate := model.Source{
		Platform:       platform,
		Kind:           kind,
		Title:          title,
		Slug:           slug,
		Target:         target,
		SearchSort:     searchSort,
		Enabled:        enabled,
		IntervalMinSec: minSec,
		IntervalMaxSec: maxSec,
	}

	if _, err := adapter.TargetURL(candidate); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	created, err := s.store.CreateSource(ctx, candidate)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeJSONError(w, http.StatusConflict, "source slug already exists")
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handlePatchSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := parsePositiveID(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid source id")
		return
	}

	cur, err := s.store.GetSource(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "source not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load source")
		return
	}

	var req struct {
		Title          *string `json:"title"`
		Target         *string `json:"target"`
		SearchSort     *string `json:"search_sort"`
		Enabled        *bool   `json:"enabled"`
		IntervalMinSec *int    `json:"interval_min_sec"`
		IntervalMaxSec *int    `json:"interval_max_sec"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	candidate := cur
	if req.Title != nil {
		candidate.Title = strings.TrimSpace(*req.Title)
	}
	if req.Target != nil {
		candidate.Target = strings.TrimSpace(*req.Target)
	}
	if req.SearchSort != nil {
		candidate.SearchSort = strings.TrimSpace(*req.SearchSort)
	}
	if req.Enabled != nil {
		candidate.Enabled = *req.Enabled
	}
	if req.IntervalMinSec != nil {
		candidate.IntervalMinSec = *req.IntervalMinSec
	}
	if req.IntervalMaxSec != nil {
		candidate.IntervalMaxSec = *req.IntervalMaxSec
	}

	if candidate.Title == "" {
		writeJSONError(w, http.StatusBadRequest, "title cannot be empty")
		return
	}
	if candidate.IntervalMinSec <= 0 || candidate.IntervalMaxSec < candidate.IntervalMinSec {
		writeJSONError(w, http.StatusBadRequest, "invalid poll interval")
		return
	}

	if req.Target != nil || req.SearchSort != nil {
		adapter, ok := s.registry.Get(candidate.Platform)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "unsupported platform")
			return
		}
		if _, err := adapter.TargetURL(candidate); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	updated, err := s.store.UpdateSource(ctx, id, db.SourcePatch{
		Title:          req.Title,
		Target:         req.Target,
		SearchSort:     req.SearchSort,
		Enabled:        req.Enabled,
		IntervalMinSec: req.IntervalMinSec,
		IntervalMaxSec: req.IntervalMaxSec,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	id, err := parsePositiveID(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid source id")
		return
	}
	if err := s.store.DeleteSource(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "source not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to delete source")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleCaptureSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := parsePositiveID(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid source id")
		return
	}
	if _, err := s.store.GetSource(ctx, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "source not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load source")
		return
	}
	if s.scheduler == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "scheduler not available")
		return
	}
	if s.scheduler.ActiveVNC() > 0 {
		writeJSONError(w, http.StatusConflict, "capture paused while browser view is open")
		return
	}

	count, err := s.scheduler.TriggerSource(ctx, id)
	if err != nil {
		if s.scheduler.ActiveVNC() > 0 || strings.Contains(err.Error(), "browser view is open") {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		if strings.Contains(err.Error(), "is disabled") {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"captured_count": count})
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paused *bool `json:"paused"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Paused == nil {
		writeJSONError(w, http.StatusBadRequest, "paused boolean is required")
		return
	}
	if s.scheduler == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "scheduler not available")
		return
	}
	if err := s.scheduler.SetGlobalPaused(r.Context(), *body.Paused); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to persist pause setting")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"global_paused": *body.Paused,
		"paused":        s.scheduler.IsPaused(r.Context()),
	})
}

func (s *Server) handleResumeVNC(w http.ResponseWriter, r *http.Request) {
	if s.scheduler != nil {
		s.scheduler.ClearVNCGrace()
	}
	var active int64
	var paused bool
	if s.scheduler != nil {
		active = s.scheduler.ActiveVNC()
		paused = s.scheduler.IsPaused(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"active_vnc_clients": active,
		"paused":             paused,
	})
}

func (s *Server) handleRotateToken(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth manager not available")
		return
	}
	tok, err := s.auth.RotateFeedToken(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to rotate feed token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"feed_token": tok})
}

func (s *Server) handleRecycleChrome(w http.ResponseWriter, r *http.Request) {
	if s.supervisor == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "supervisor not available")
		return
	}
	if s.scheduler != nil && s.scheduler.IsBusy() {
		writeJSONError(w, http.StatusConflict, "chrome recycle unavailable while browser view or capture is active")
		return
	}
	if err := s.supervisor.RecycleChrome(r.Context()); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"state": s.supervisor.State(),
	})
}

func (s *Server) handleBrowserOpen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Platform string `json:"platform"`
		URL      string `json:"url"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	plat := strings.ToLower(strings.TrimSpace(body.Platform))
	rawURL := strings.TrimSpace(body.URL)

	var targetURL string
	switch {
	case plat != "":
		adapter, ok := s.registry.Get(plat)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "unsupported platform")
			return
		}
		targetURL = adapter.LoginURL()
	case rawURL != "":
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") {
			writeJSONError(w, http.StatusBadRequest, "url must be a valid http or https URL")
			return
		}
		targetURL = u.String()
	default:
		writeJSONError(w, http.StatusBadRequest, "platform or url is required")
		return
	}

	if s.browser == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "cdp browser is not configured")
		return
	}
	if err := s.browser.NavigateVisibleTab(r.Context(), targetURL); err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"url": targetURL,
	})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	limit := parseLimitQuery(r, defaultEventsLimit)
	events, err := s.store.ListSystemEvents(r.Context(), limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list system events")
		return
	}
	if events == nil {
		events = []model.SystemEvent{}
	}
	writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleListSamples(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sourceID, err := parsePositiveID(r.PathValue("source_id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid source id")
		return
	}
	if _, err := s.store.GetSource(ctx, sourceID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "source not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load source")
		return
	}

	samples, err := s.store.ListCaptureSamples(ctx, sourceID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list capture samples")
		return
	}
	if samples == nil {
		samples = []model.CaptureSample{}
	}
	writeJSON(w, http.StatusOK, samples)
}

// withFeedToken validates the bearer path token in constant time and returns 404 when invalid.
func (s *Server) withFeedToken(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if s.auth == nil || !s.auth.ValidFeedToken(r.Context(), token) {
			http.NotFound(w, r)
			return
		}
		next(w, r, token)
	}
}

func (s *Server) handleStatusFeed(isAtom bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, token string) {
		limit := parseLimitQuery(r, defaultFeedLimit)
		events, err := s.store.ListSystemEvents(r.Context(), limit)
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		baseURL := resolveBaseURL(r, s.cfg)
		opts := feeds.FeedOptions{
			BaseURL:   baseURL,
			FeedToken: token,
			FeedURL:   baseURL + r.URL.Path,
			Title:     "Feedback Status",
			Subtitle:  "Capture health and login alerts",
			FeedID:    "urn:feedback:status",
		}
		if isAtom {
			raw, etag, lastMod, err := feeds.RenderStatusAtom(opts, events)
			if err != nil {
				http.Error(w, "render status feed error", http.StatusInternalServerError)
				return
			}
			feeds.WriteConditional(w, r, "application/atom+xml; charset=utf-8", raw, etag, lastMod)
			return
		}
		raw, etag, lastMod, err := feeds.RenderStatusJSON(opts, events)
		if err != nil {
			http.Error(w, "render status json feed error", http.StatusInternalServerError)
			return
		}
		feeds.WriteConditional(w, r, "application/feed+json; charset=utf-8", raw, etag, lastMod)
	}
}

func (s *Server) handleAllFeed(isAtom bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, token string) {
		limit := parseLimitQuery(r, defaultFeedLimit)
		posts, err := s.store.ListAllPosts(r.Context(), limit)
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		s.renderPostsFeed(w, r, token, isAtom, "Feedback", "All captured social feeds", "urn:feedback:all", posts, limit)
	}
}

func (s *Server) handlePlatformFeed(isAtom bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, token string) {
		platform := strings.ToLower(strings.TrimSpace(r.PathValue("platform")))
		if _, err := s.store.GetPlatform(r.Context(), platform); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		limit := parseLimitQuery(r, defaultFeedLimit)
		posts, err := s.store.ListPostsByPlatform(r.Context(), platform, limit)
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		label := platformDisplayName(platform)
		s.renderPostsFeed(w, r, token, isAtom, "Feedback: "+label, "All "+label+" sources", "urn:feedback:platform:"+platform, posts, limit)
	}
}

func (s *Server) handleSourceFeed(w http.ResponseWriter, r *http.Request, token string) {
	platform := strings.ToLower(strings.TrimSpace(r.PathValue("platform")))
	file := r.PathValue("file")

	var slug string
	var isAtom bool
	switch {
	case strings.HasSuffix(file, ".atom"):
		slug = strings.TrimSuffix(file, ".atom")
		isAtom = true
	case strings.HasSuffix(file, ".json"):
		slug = strings.TrimSuffix(file, ".json")
		isAtom = false
	default:
		http.NotFound(w, r)
		return
	}
	if slug == "" {
		http.NotFound(w, r)
		return
	}

	src, err := s.store.GetSourceBySlug(r.Context(), platform, slug)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	limit := parseLimitQuery(r, defaultFeedLimit)
	posts, err := s.store.ListPostsBySource(r.Context(), src.ID, limit)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	title := src.Title
	if title == "" {
		title = platformDisplayName(platform) + " / " + src.Slug
	}
	feedID := "urn:feedback:source:" + src.Platform + ":" + src.Slug
	s.renderPostsFeed(w, r, token, isAtom, title, "", feedID, posts, limit)
}

func (s *Server) renderPostsFeed(w http.ResponseWriter, r *http.Request, token string, isAtom bool, title, subtitle, feedID string, posts []model.Post, limit int) {
	settle := time.Duration(s.cfg.ThreadSettleSec) * time.Second
	entries := enrich.BuildFeedEntries(posts, time.Now().UTC(), settle)
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}

	baseURL := resolveBaseURL(r, s.cfg)
	opts := feeds.FeedOptions{
		BaseURL:   baseURL,
		FeedToken: token,
		FeedURL:   baseURL + r.URL.Path,
		Title:     title,
		Subtitle:  subtitle,
		FeedID:    feedID,
	}

	if isAtom {
		raw, etag, lastMod, err := feeds.RenderAtom(opts, entries)
		if err != nil {
			http.Error(w, "render atom feed error", http.StatusInternalServerError)
			return
		}
		feeds.WriteConditional(w, r, "application/atom+xml; charset=utf-8", raw, etag, lastMod)
		return
	}

	raw, etag, lastMod, err := feeds.RenderJSONFeed(opts, entries)
	if err != nil {
		http.Error(w, "render json feed error", http.StatusInternalServerError)
		return
	}
	feeds.WriteConditional(w, r, "application/feed+json; charset=utf-8", raw, etag, lastMod)
}

func (s *Server) handleOPML(w http.ResponseWriter, r *http.Request, token string) {
	sources, err := s.store.ListSources(r.Context(), "")
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	baseURL := resolveBaseURL(r, s.cfg)
	raw, err := feeds.RenderOPML(baseURL, token, sources)
	if err != nil {
		http.Error(w, "render opml error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

type sourceManifestEntry struct {
	ID              int64      `json:"id"`
	Platform        string     `json:"platform"`
	Kind            string     `json:"kind"`
	Title           string     `json:"title"`
	Slug            string     `json:"slug"`
	Enabled         bool       `json:"enabled"`
	StoredItemCount int        `json:"stored_item_count"`
	LastPolledAt    *time.Time `json:"last_polled_at,omitempty"`
	JSONURL         string     `json:"json_url"`
	AtomURL         string     `json:"atom_url"`
}

type sourcesManifestResponse struct {
	Version   int                   `json:"version"`
	Generator string                `json:"generator"`
	BaseURL   string                `json:"base_url"`
	Sources   []sourceManifestEntry `json:"sources"`
}

func (s *Server) handleSourcesManifest(w http.ResponseWriter, r *http.Request, token string) {
	ctx := r.Context()
	platforms, err := s.store.ListPlatforms(ctx)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	enabledPlatforms := make(map[string]bool, len(platforms))
	for _, p := range platforms {
		enabledPlatforms[p.Name] = p.Enabled
	}

	sources, err := s.store.ListSources(ctx, "")
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].Platform != sources[j].Platform {
			return sources[i].Platform < sources[j].Platform
		}
		return sources[i].ID < sources[j].ID
	})

	base := strings.TrimRight(resolveBaseURL(r, s.cfg), "/")
	escToken := url.PathEscape(token)
	entries := make([]sourceManifestEntry, 0, len(sources))
	for _, src := range sources {
		if !src.Enabled || !enabledPlatforms[src.Platform] {
			continue
		}
		escPlatform := url.PathEscape(src.Platform)
		escSlug := url.PathEscape(src.Slug)
		entries = append(entries, sourceManifestEntry{
			ID:              src.ID,
			Platform:        src.Platform,
			Kind:            src.Kind,
			Title:           src.Title,
			Slug:            src.Slug,
			Enabled:         src.Enabled,
			StoredItemCount: src.StoredItemCount,
			LastPolledAt:    src.LastPolledAt,
			JSONURL:         base + "/feeds/" + escToken + "/" + escPlatform + "/" + escSlug + ".json",
			AtomURL:         base + "/feeds/" + escToken + "/" + escPlatform + "/" + escSlug + ".atom",
		})
	}

	writeJSON(w, http.StatusOK, sourcesManifestResponse{
		Version:   1,
		Generator: "Feedback",
		BaseURL:   base,
		Sources:   entries,
	})
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request, _ string) {
	if s.media == nil {
		http.NotFound(w, r)
		return
	}
	filename := r.PathValue("filename")
	sha, ext, ok := strings.Cut(filename, ".")
	if !ok || !isHexSHA256(sha) || ext == "" {
		http.NotFound(w, r)
		return
	}

	asset, filePath, err := s.media.OpenAsset(r.Context(), sha)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	if !strings.EqualFold(ext, asset.Ext) {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", asset.MIMEType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, filename, asset.CreatedAt, f)
}

func (s *Server) uniqueSlug(ctx context.Context, platform, base string) (string, error) {
	cand := base
	for i := 2; i < 1000; i++ {
		_, err := s.store.GetSourceBySlug(ctx, platform, cand)
		if errors.Is(err, db.ErrNotFound) {
			return cand, nil
		}
		if err != nil {
			return "", err
		}
		cand = base + "-" + strconv.Itoa(i)
	}
	return base + "-" + strconv.FormatInt(time.Now().UTC().UnixNano(), 36), nil
}

func resolveBaseURL(r *http.Request, cfg config.Config) string {
	if pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"); pub != "" {
		return pub
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xfp != "" {
		first := strings.TrimSpace(strings.Split(xfp, ",")[0])
		if strings.EqualFold(first, "https") {
			scheme = "https"
		}
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "127.0.0.1:8090"
	}
	return (&url.URL{Scheme: scheme, Host: host}).String()
}

func parseLimitQuery(r *http.Request, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < 1 {
		return 1
	}
	if v > maxFeedLimit {
		return maxFeedLimit
	}
	return v
}

func parsePositiveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxJSONBodyBytes))
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func noDirListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/static/")
		if p == "" || strings.HasSuffix(p, "/") {
			http.NotFound(w, r)
			return
		}
		if f, err := ui.StaticFS(); err == nil {
			if info, statErr := fs.Stat(f, p); statErr != nil || info.IsDir() {
				http.NotFound(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func defaultIntervalFor(platform, kind string) (int, int) {
	switch platform {
	case model.PlatformX:
		switch kind {
		case model.KindFollowing, model.KindMentions, model.KindBookmarks:
			return 480, 900
		default:
			return 900, 1800
		}
	case model.PlatformThreads:
		switch kind {
		case model.KindFollowing, model.KindMentions, model.KindReplies:
			return 600, 1200
		default:
			return 1200, 2400
		}
	case model.PlatformLinkedIn:
		switch kind {
		case model.KindFollowing:
			return 1500, 2700
		case model.KindReplies:
			return 900, 1800
		default:
			return 2100, 3600
		}
	default:
		return 900, 1800
	}
}

func slugify(title, fallback string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || r == ' ' || r == '\t' || r == '.' || r == '/':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		res = strings.TrimSpace(fallback)
	}
	if res == "" {
		res = "source"
	}
	if res == "all" || res == "status" {
		res = "feed-" + res
	}
	return res
}

func isValidSlug(slug string) bool {
	if slug == "" || slug == "." || slug == ".." || slug == "all" || slug == "status" {
		return false
	}
	if strings.ContainsAny(slug, "/\\?&# \t\r\n") {
		return false
	}
	return true
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func platformDisplayName(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case model.PlatformX:
		return "X"
	case model.PlatformThreads:
		return "Threads"
	case model.PlatformLinkedIn:
		return "LinkedIn"
	default:
		return p
	}
}

func isTrustedProxyAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return false
	}
	if addr.IsLoopback() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 10 {
			return true
		}
		if b[0] == 172 && b[1] >= 16 && b[1] <= 31 {
			return true
		}
		if b[0] == 192 && b[1] == 168 {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
		host = strings.TrimPrefix(host, "[")
		host = strings.TrimSuffix(host, "]")
	}
	remoteAddr, parseErr := netip.ParseAddr(host)
	if parseErr == nil {
		remoteAddr = remoteAddr.Unmap()
		if isTrustedProxyAddr(remoteAddr) {
			if xffValues := r.Header.Values("X-Forwarded-For"); len(xffValues) > 0 {
				parts := strings.Split(strings.Join(xffValues, ","), ",")
				var rightmostValid netip.Addr
				for i := len(parts) - 1; i >= 0; i-- {
					cand := strings.TrimSpace(parts[i])
					if cand == "" {
						continue
					}
					addr, err := netip.ParseAddr(cand)
					if err != nil {
						continue
					}
					addr = addr.Unmap()
					if !rightmostValid.IsValid() {
						rightmostValid = addr
					}
					if !isTrustedProxyAddr(addr) {
						return addr.String()
					}
				}
				if rightmostValid.IsValid() {
					return rightmostValid.String()
				}
			}
		}
		return remoteAddr.String()
	}
	if host == "" {
		return "unknown"
	}
	return host
}

type loginAttempt struct {
	failures    int
	windowStart time.Time
	seq         uint64
}

type loginRateLimiter struct {
	mu          sync.Mutex
	window      time.Duration
	maxFailures int
	maxEntries  int
	nextSeq     uint64
	attempts    map[string]loginAttempt
}

func newLoginRateLimiter(window time.Duration, maxFailures int) *loginRateLimiter {
	return &loginRateLimiter{
		window:      window,
		maxFailures: maxFailures,
		maxEntries:  loginRateMaxEntries,
		attempts:    make(map[string]loginAttempt),
	}
}

func (l *loginRateLimiter) isBlocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	a, ok := l.attempts[ip]
	if !ok {
		return false
	}
	if now.Sub(a.windowStart) > l.window {
		delete(l.attempts, ip)
		return false
	}
	return a.failures >= l.maxFailures
}

func (l *loginRateLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	l.nextSeq++
	seq := l.nextSeq

	if a, ok := l.attempts[ip]; ok {
		if now.Sub(a.windowStart) > l.window {
			l.attempts[ip] = loginAttempt{failures: 1, windowStart: now, seq: seq}
			return
		}
		a.failures++
		l.attempts[ip] = a
		return
	}

	if l.maxEntries > 0 && len(l.attempts) >= l.maxEntries {
		for k, v := range l.attempts {
			if now.Sub(v.windowStart) > l.window {
				delete(l.attempts, k)
			}
		}
		for len(l.attempts) >= l.maxEntries {
			var oldestKey string
			var oldestEntry loginAttempt
			hasOldest := false
			for k, v := range l.attempts {
				if !hasOldest || v.windowStart.Before(oldestEntry.windowStart) || (v.windowStart.Equal(oldestEntry.windowStart) && v.seq < oldestEntry.seq) {
					oldestKey = k
					oldestEntry = v
					hasOldest = true
				}
			}
			if !hasOldest {
				break
			}
			delete(l.attempts, oldestKey)
		}
	}

	l.attempts[ip] = loginAttempt{failures: 1, windowStart: now, seq: seq}
}

func (l *loginRateLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, ip)
}
