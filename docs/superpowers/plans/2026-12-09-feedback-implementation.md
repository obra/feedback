# Feedback Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build and deploy **Feedback**, a standalone single-user Docker container running real headed desktop Chrome (`Xvfb` + `fluxbox` + `x11vnc` + `noVNC`) supervised by a Go CDP daemon + SQLite store that passively captures X, Threads, and LinkedIn feeds/searches and exports maximally rich Atom 1.0, JSON Feed 1.1, and OPML 2.0 feeds.

**Architecture:** Clean modular pure-Go (`CGO_ENABLED=0`) service (`github.com/obra/feedback`) with six cohesive layers: (1) config/models/SQLite/auth, (2) SSRF-safe link unshortener, local media cache, self-thread unroller, and Atom/JSON/OPML exporters, (3) X, Threads, and LinkedIn passive JSON + DOM-fallback adapters, (4) pure-Go CDP WebSocket client, Chrome/Xvfb/noVNC process supervisor, and VNC-aware gentle scheduler with circuit breaker, (5) single-port HTTP server with auth-gated noVNC WebSocket proxy, embedded Admin UI, and CLI, and (6) Debian Bookworm Docker image + Compose + Tailscale HTTPS deployment on `magic-kingdom:8090` / `:8444`.

**Tech Stack:** Go 1.26 (`CGO_ENABLED=0`), `modernc.org/sqlite v1.63.0`, `github.com/gorilla/websocket v1.5.3`, `golang.org/x/crypto v0.59.0`, `golang.org/x/term v0.48.0`, embedded HTML/CSS/JS UI, Debian Bookworm + `tini` + `Xvfb` + `fluxbox` + `x11vnc` + `noVNC` + `websockify` + `google-chrome-stable` (`amd64`) / `chromium` (`arm64`).

**Spec:** `docs/superpowers/specs/2026-12-09-feedback-design.md`

## Global Constraints

- 100% standalone repository at `/home/jesse/git/feedback` (`github.com/obra/feedback`), zero code imports or coupling to `new-feed-reader` / Edition.
- `CGO_ENABLED=0` pure-Go build (`modernc.org/sqlite`); never introduce CGO dependencies.
- Never launch Chrome with `--headless` or `--enable-automation`; `navigator.webdriver` must remain `false`.
- Never expose CDP (`127.0.0.1:9222`), `x11vnc` (`127.0.0.1:5900`), or `websockify` (`127.0.0.1:6080`) outside container loopback; `/vnc/*` must require valid authenticated session cookie + same-origin `Origin` on WebSocket upgrade.
- Feed & media routes (`/feeds/{token}/*`, `/media/{token}/*`) must verify `feed_token` in constant time (`subtle.ConstantTimeCompare`).
- Every external fetch (link unshortener, media cache) must enforce an SSRF-blocking dialer rejecting loopback, RFC1918, CGNAT (`100.64.0.0/10`), link-local, ULA, and metadata IPs (with explicit test transport injection only in tests).
- Strict TDD on every task; all `go test -race -count=1 ./...` tests must run 100% offline with pristine output.
- Zero emdashes in user-facing copy, README, and CHANGELOG.

## Review Focus

1. **VNC human-mode auto-pause & circuit breaker race:** Active `/vnc/websockify` WebSocket must block scheduled navigation immediately and defer Chrome recycle; `401`/`403`/login redirect must trip `needs_login` immediately with zero retry loops and emit a deduplicated `status.atom` alert.
2. **Auth & WebSocket cross-origin boundary:** Unauthenticated requests to `/`, `/browser`, `/api/*`, and `/vnc/websockify` must be rejected (401/redirect), cross-origin WebSocket upgrades to `/vnc/websockify` must return 403, and rotating `feed_token` must immediately return 404/401 on old feed/media URLs.
3. **SSRF & media safety:** Unshortener and media downloader must reject `127.0.0.1`, `169.254.169.254`, `10.0.0.0/8`, `100.64.0.0/10`, redirect hops to private IPs, >10 MB bodies, and non-image MIME types (`text/html`, `image/svg+xml`).
4. **Atom/JSON richness & XSS safety:** Untrusted social text, display names, quoted posts, and URLs must be properly HTML-escaped (`javascript:` / `data:` URLs stripped), resolved outbound URLs placed cleanly in `<content>` and `<link rel="related">`, self-threads unrolled under stable root `<id>`, and `ETag`/`If-None-Match` returning `304 Not Modified`.
5. **Headed Chrome container health:** Real container must start cleanly as non-root `feedback` user, remove stale Chrome `SingletonLock`, expose `chrome_ok: true` on `/api/health`, keep `navigator.webdriver === false`, and serve working `/browser` noVNC.

---

### Task 1: Foundation (`go.mod`, `version`, `config`, `model`, `db`, `auth`)

**Files:**
- Create: `go.mod`, `go.sum`, `VERSION` (`2026.12.09`)
- Create: `internal/version/version.go`, `internal/version/version_test.go`
- Create: `internal/config/config.go`, `internal/config/config_test.go`
- Create: `internal/model/model.go`
- Create: `internal/db/migrations/001_init.sql`, `internal/db/db.go`, `internal/db/store.go`, `internal/db/store_test.go`
- Create: `internal/auth/auth.go`, `internal/auth/auth_test.go`

**Interfaces:**
- Produces:
  - `version.Version`, `version.Commit`, `version.String()`, `version.Format(ver, commit string) string`
  - `config.Config`, `config.Load() (config.Config, error)` (env vars: `FEEDBACK_ADDR` default `:8090`, `FEEDBACK_DB_PATH` default `/data/feedback.db`, `FEEDBACK_MEDIA_DIR` default `/data/media`, `FEEDBACK_CHROME_PROFILE_DIR` default `/data/chrome-profile`, `FEEDBACK_PUBLIC_URL`, `FEEDBACK_PASSWORD`, `FEEDBACK_PASSWORD_HASH`, `FEEDBACK_AUTH_DISABLED`, `FEEDBACK_CHROME_CDP_URL` default `http://127.0.0.1:9222`, `FEEDBACK_VNC_UPSTREAM` default `http://127.0.0.1:6080`, `FEEDBACK_CHROME_RECYCLE_HOURS` default `18`, `FEEDBACK_MEDIA_MAX_MB` default `2048`, `FEEDBACK_THREAD_SETTLE_SEC` default `120`, `FEEDBACK_NO_SUPERVISOR` default `false`)
  - `model`: `Platform`, `Source`, `Post`, `QuotedPost`, `MediaRef`, `OutboundURL`, `PostMetrics`, `MediaAsset`, `SystemEvent`, `CaptureSample`, `HealthStatus`
  - `db.Open(path string) (*db.Store, error)` running embedded `001_init.sql`, seeding `x`/`threads`/`linkedin` platforms, starter sources, and random `session_secret` + `feed_token` on first boot; complete typed CRUD methods + `UpsertPost` + `LinkSourcePost` + `ListPosts` + `ListThreadParts` + `SaveCaptureSample` (keeps latest 3 per source) + `RecordSystemEvent` (deduped) + `PruneMediaLRU(maxBytes int64)`
  - `auth.Manager`: `NewManager(store, cfg)`, `SetupRequired()`, `SetupPassword(ctx, pw)`, `VerifyPassword(ctx, pw)`, `ResetPassword(ctx, pw)`, `IssueSessionCookie(w, r)`, `ClearSessionCookie(w, r)`, `IsAuthenticated(r)`, `RequireSession(next)`, `ValidFeedToken(token string) bool`, `RotateFeedToken(ctx) (string, error)`, `SameOriginWebSocket(r *http.Request) bool`

- [ ] **Step 1:** Initialize `go.mod` (`github.com/obra/feedback`, `go 1.26`), write RED unit tests for `version`, `config`, `db`, and `auth`.
- [ ] **Step 2:** Verify RED (`go test ./...` fails before implementation).
- [ ] **Step 3:** Implement `version`, `config`, `model`, `db` (`001_init.sql` + `Store`), and `auth`.
- [ ] **Step 4:** Verify GREEN (`go vet ./... && go test -race -count=1 ./...`).
- [ ] **Step 5:** Commit Task 1.

---

### Task 2: Enrichment, Local Media Cache & Rich Feed Exporters (`enrich`, `media`, `feeds`)

**Files:**
- Create: `internal/enrich/ssrf.go`, `internal/enrich/unshorten.go`, `internal/enrich/unshorten_test.go`
- Create: `internal/enrich/threads.go`, `internal/enrich/threads_test.go`
- Create: `internal/media/cache.go`, `internal/media/cache_test.go`
- Create: `internal/feeds/exporter.go`, `internal/feeds/exporter_test.go`

**Interfaces:**
- Consumes: `internal/model`, `internal/db.Store`.
- Produces:
  - `enrich.NewSafeHTTPClient(timeout time.Duration) *http.Client` (SSRF-blocking dialer + redirect checker)
  - `enrich.Unshortener`: `Resolve(ctx, rawURL string) string`, `CleanURL(rawURL string) string` (unwraps `l.threads.net`/`l.threads.com`/`l.instagram.com`, strips tracking params, caches resolved shorteners in SQLite)
  - `enrich.BuildFeedEntries(posts []model.Post, now time.Time, settleWindow time.Duration) []enrich.FeedEntry` (groups contiguous same-author self-threads under root post, applies settle window on freshly posted root posts)
  - `media.Cache`: `NewCache(store, dir string, maxBytes int64, client *http.Client)`, `FetchAndStore(ctx, rawURL string, cookieHeader string) (*model.MediaAsset, error)`, `OpenAsset(ctx, sha256 string) (*model.MediaAsset, string, error)`, `Prune(ctx) error`
  - `feeds.Exporter`: `RenderAtom(opts FeedOptions, entries []enrich.FeedEntry) ([]byte, string, time.Time, error)` (bytes, ETag, lastModified), `RenderJSONFeed(opts, entries)`, `RenderStatusAtom(opts, events)`, `RenderStatusJSON(opts, events)`, `RenderOPML(baseURL, token string, sources []model.Source) ([]byte, error)`

- [ ] **Step 1:** Write RED tests for SSRF blocking, URL unwrapping/caching, self-thread unrolling + settle debounce, media caching (MIME/size/SSRF/LRU), and Atom 1.0 / JSON Feed 1.1 / OPML 2.0 / XSS / ETag rendering.
- [ ] **Step 2:** Verify RED.
- [ ] **Step 3:** Implement `internal/enrich`, `internal/media`, and `internal/feeds`.
- [ ] **Step 4:** Verify GREEN (`go vet ./... && go test -race -count=1 ./...`).
- [ ] **Step 5:** Commit Task 2.

---

### Task 3: Platform Adapters for X, Threads, and LinkedIn (`internal/adapters`)

**Files:**
- Create: `internal/adapters/adapter.go`
- Create: `internal/adapters/x/x.go`, `internal/adapters/x/x_test.go`, `internal/adapters/x/testdata/*.json`
- Create: `internal/adapters/threads/threads.go`, `internal/adapters/threads/threads_test.go`, `internal/adapters/threads/testdata/*.json`
- Create: `internal/adapters/linkedin/linkedin.go`, `internal/adapters/linkedin/linkedin_test.go`, `internal/adapters/linkedin/testdata/*.json`

**Interfaces:**
- Consumes: `internal/model`.
- Produces:
  - `adapters.Adapter` interface: `Platform() string`, `SourceKinds() []string`, `TargetURL(src model.Source) (string, error)`, `MatchResponse(url, mime string, status int) bool`, `NeedsSSRData() bool`, `PreScrollJS(src model.Source) string`, `ParseResponse(src model.Source, reqURL string, body []byte) (adapters.ParseResult, error)`, `ParseSSRBlob(src model.Source, blob []byte) (adapters.ParseResult, error)`, `DetectChallenge(pageURL, title, bodySnippet string) (adapters.ChallengeKind, string)`, `DOMFallbackJS(src model.Source) string`, `ParseDOMFallback(src model.Source, rawJSON []byte) ([]model.CapturedPost, error)`
  - `adapters.NewDefaultRegistry() *adapters.Registry` registering `x.New()`, `threads.New()`, `linkedin.New()`.

- [ ] **Step 1:** Create realistic sanitized JSON fixtures and write RED unit tests for `x`, `threads`, and `linkedin` adapters (all source kinds including searches, long posts, self-threads, quotes, reposts, media/alt text, challenge/login wall detection, DOM fallback parsing).
- [ ] **Step 2:** Verify RED.
- [ ] **Step 3:** Implement `adapter.go`, `x`, `threads`, and `linkedin`.
- [ ] **Step 4:** Verify GREEN (`go vet ./... && go test -race -count=1 ./internal/adapters/...`).
- [ ] **Step 5:** Commit Task 3.

---

### Task 4: CDP Client, Chrome/noVNC Process Supervisor & Gentle Capture Scheduler (`cdp`, `supervisor`, `capture`)

**Files:**
- Create: `internal/cdp/client.go`, `internal/cdp/client_test.go`
- Create: `internal/supervisor/supervisor.go`, `internal/supervisor/supervisor_test.go`
- Create: `internal/capture/scheduler.go`, `internal/capture/scheduler_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/model`, `internal/db.Store`, `internal/adapters.Registry`, `internal/enrich.Unshortener`, `internal/media.Cache`.
- Produces:
  - `cdp.Client`: `NewClient(httpEndpoint string)`, `HealthCheck(ctx) error`, `EnsureTab(ctx, key string) (cdp.TabSession, error)`, `NavigateVisibleTab(ctx, rawURL string) error`; `TabSession` interface (`Navigate`, `WaitNetworkQuiet`, `ScrollWheel`, `EvalJSON`, `CookiesForURL`, `CapturedResponses`, `CurrentPageInfo`, `Close`)
  - `supervisor.Supervisor`: `New(cfg, busyFn func() bool)`, `Start(ctx) error`, `Stop(ctx) error`, `ChromeOK(ctx) bool`, `RecycleChrome(ctx) error`, `State() string`
  - `capture.Scheduler`: `NewScheduler(store, reg, cdpClient, unshortener, mediaCache, opts)`, `Start(ctx)`, `Stop()`, `TriggerSource(ctx, sourceID int64) error`, `SetVNCActive(active bool)`, `IsPaused() bool`, `SetGlobalPaused(ctx, paused bool) error`, `ActiveVNC() int64`

- [ ] **Step 1:** Write RED tests for CDP JSON-RPC/passive network capture (against local mock WebSocket server), supervisor lifecycle/stale lock cleanup/idle Chrome recycle, and capture scheduler (serialized visits, VNC auto-pause + grace resume, `needs_login` circuit breaker + `status.atom` alert, `429` exponential backoff, DOM fallback, raw sample storage).
- [ ] **Step 2:** Verify RED.
- [ ] **Step 3:** Implement `internal/cdp`, `internal/supervisor`, and `internal/capture`.
- [ ] **Step 4:** Verify GREEN (`go vet ./... && go test -race -count=1 ./internal/cdp ./internal/supervisor ./internal/capture`).
- [ ] **Step 5:** Commit Task 4.

---

### Task 5: HTTP Server, Auth-Gated noVNC Proxy, Embedded Admin UI & CLI (`server`, `ui`, `cmd/feedback`)

**Files:**
- Create: `internal/ui/embed.go`, `internal/ui/templates/*.html`, `internal/ui/static/app.css`, `internal/ui/static/app.js`
- Create: `internal/server/server.go`, `internal/server/vnc_proxy.go`, `internal/server/server_test.go`
- Create: `cmd/feedback/main.go`, `cmd/feedback/main_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/version`, `internal/db.Store`, `internal/auth.Manager`, `internal/adapters.Registry`, `internal/feeds.Exporter`, `internal/media.Cache`, `internal/capture.Scheduler`, `internal/supervisor.Supervisor`.
- Produces:
  - `server.New(deps) http.Handler` serving all public health, token-gated feed/media/OPML, session-gated Admin UI/API, and auth+same-origin-gated `/vnc/*` HTTP & WebSocket proxy (wired directly to `scheduler.SetVNCActive` / active connection counter).
  - `cmd/feedback`: `feedback serve`, `feedback reset-password [--password-stdin]`, `feedback version` (`--version`, `-v`), `feedback help`.

- [ ] **Step 1:** Write RED tests for HTTP routes (setup, login, unauth rejection, cross-origin `/vnc/websockify` 403, authenticated VNC WebSocket proxy incrementing/decrementing active VNC count, source CRUD + search creation + slug validation, token-gated Atom/JSON/OPML/Media + `304 Not Modified` + token rotation) and CLI subcommands (`version`, `reset-password`, `help`).
- [ ] **Step 2:** Verify RED.
- [ ] **Step 3:** Implement embedded Admin UI (`Setup`, `Login`, `Dashboard`, `Browser`, `Debug`), `internal/server`, and `cmd/feedback`.
- [ ] **Step 4:** Verify GREEN (`go vet ./... && go test -race -count=1 ./...`).
- [ ] **Step 5:** Commit Task 5.

---

### Task 6: Docker Container, Docs, 2-Round Review, Live Deploy & End-to-End Verification

**Files:**
- Create: `Dockerfile`, `compose.yaml`, `.env.example`, `.gitignore`, `.dockerignore`, `Makefile`, `CHANGELOG.md`, `README.md`, `LICENSE`

- [ ] **Step 1:** Create production `Dockerfile` (`golang:1.26-bookworm` -> `debian:bookworm-slim` with `tini`, `xvfb`, `fluxbox`, `x11vnc`, `novnc`, `websockify`, `google-chrome-stable`/`chromium`, non-root `feedback` user), `compose.yaml` (`shm_size: "2gb"`, `0.0.0.0:8090:8090`, `feedback_data:/data`), `.env.example`, `.gitignore`, `.dockerignore`, `Makefile`, `CHANGELOG.md`, `README.md`, `LICENSE`.
- [ ] **Step 2:** Run full `go vet ./... && go test -race -count=1 ./... && CGO_ENABLED=0 go build ./cmd/feedback`.
- [ ] **Step 3:** Run 2 read-only `vertex-arc/gemini-4-hydrogen` whole-repo code reviews, fixing any findings with TDD.
- [ ] **Step 4:** Deploy live container on `magic-kingdom` (`docker compose up -d --build`) and configure Tailscale Serve HTTPS `:8444 -> http://127.0.0.1:8090`; verify real headed Chrome inside container (`navigator.webdriver === false`, `/api/health` -> `chrome_ok: true, db_ok: true`), verify Admin UI + `/browser` noVNC + Atom/JSON/OPML feeds live in Chrome!
