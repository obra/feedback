# Feedback Design Document

**Date:** 2026-12-09
**Status:** Approved by Jesse
**Repository:** `/home/jesse/git/feedback` (`github.com/obra/feedback`, standalone product separate from Edition)

## 1. Intent and Why

Modern social platforms (X, Threads, LinkedIn) have locked down APIs behind paywalls, app reviews, or outright bans on RSS. Existing scrapers break constantly because they rely on headless browsers (flagged by bot detection), brittle cookie extraction, or fragile obfuscated DOM scraping.

**Feedback** is a standalone, single-user, self-hosted container that runs **real desktop Google Chrome in headed mode** inside a virtual desktop (`Xvfb` + `fluxbox` + `x11vnc` + `noVNC`). You log in manually as yourself through a browser-based VNC view (supporting password, TOTP/SMS/email 2FA, and interactive captcha solving) into a persistent Chrome profile volume (`/data/chrome-profile`, which also supports seeding an existing host Chrome profile directory if an account ever requires a hardware key). A lightweight Go daemon connects to Chrome over local Chrome DevTools Protocol (CDP), gently visits your configured timelines, lists, mentions, bookmarks, profiles, and saved searches on randomized human-like intervals, passively intercepts the structured JSON API responses Chrome already receives, caches expiring media locally, unshortens outbound links, stores normalized posts in SQLite, and serves maximally rich **Atom 1.0** and **JSON Feed 1.1** feeds (plus OPML 2.0) that Edition or any feed reader can subscribe to.

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- **One-container self-hosted deployment (`docker compose up -d`):** Runs headed desktop Chrome, virtual display/noVNC, and the Go capture/feed server on a single exposed HTTP port (`0.0.0.0:8090`), fronted on `magic-kingdom` by Tailscale Serve HTTPS (`https://magic-kingdom.trout-rigel.ts.net:8444 -> http://127.0.0.1:8090`) so cached media loads cleanly inside HTTPS feed readers (including iOS PWAs) with zero mixed-content blocking.
- **Real desktop browser identity:** Plain headed `google-chrome-stable` (`amd64`, with `chromium` fallback on `arm64`) with a persistent `/data/chrome-profile` volume, zero `--headless`, zero `--enable-automation`, and `navigator.webdriver === false`.
- **Three first-class v1 platforms:**
  - **X (`x`):** Chronological Following, Lists, Mentions, Bookmarks, Profiles, and Live/Top Searches.
  - **Threads (`threads`):** Following, Mentions/Activity, Profiles, and Keyword Searches.
  - **LinkedIn (`linkedin`):** Chronological Recent Home feed, Notifications/Mentions, Profiles/Company pages, and Keyword Content Searches (disabled by default until explicitly enabled, with extra-conservative pacing).
- **Richest possible Atom 1.0 + JSON Feed 1.1 output:** Self-thread unrolling (with a 2-minute settle window for freshly started self-threads before first emission), full long-form text, inline quoted posts, repost attribution, resolved canonical outbound URLs placed first in `<content type="html">` and emitted as `<link rel="related">`, locally cached media served via `<link rel="enclosure">` and inline `<img>` with alt text, stable entry IDs, `ETag`/`Last-Modified` conditional GET, and one-click `/feeds/<token>/all.opml` export.
- **Session health & human-in-the-loop recovery:** Auto-pauses capture whenever you open the built-in browser VNC view; trips a per-platform circuit breaker immediately on login redirects, `401`/`403`/`429`, or captcha/checkpoint pages; publishes an alert entry into `/feeds/<token>/status.atom` linking directly to the browser login screen.
- **Single-user security:** Password-protected Admin UI + proxied noVNC (no raw unauthenticated VNC or CDP ports exposed); per-instance random bearer path token for feed & media URLs so standard feed readers subscribe cleanly without leaking private timelines on the LAN.
- **Zero coupling to Edition:** 100% standalone product; works with Edition, NetNewsWire, FreshRSS, Miniflux, or any Atom/JSON Feed client.

### Non-Goals (v1)
- Multi-user accounts or multi-tenant hosting.
- Write actions (posting, replying, liking, following, or clicking UI controls beyond gentle tab navigation/scrolling and switching X Home to the Following tab when needed).
- Push notifications (all alerts flow through `/feeds/<token>/status.atom` and the Admin UI).
- Automated captcha solving, residential proxy pools, USB/BLE hardware passkey passthrough over VNC, or anti-detect browser forks.
- Bluesky/Mastodon (already have open APIs/RSS) or WhatsApp/Discord/Facebook/Instagram/Substack Notes in v1 (the `Adapter` interface is designed so adding them later is a single self-contained package).
- Direct push into Edition's `POST /api/social/ingest` endpoint (future optional webhook, not built in v1).

### Anti-Goals
- Never hammer a platform in a tight retry loop after a `401`, `403`, `429`, login redirect, or security challenge.
- Never expose Chrome's CDP port (`127.0.0.1:9222`) or raw VNC/websockify ports (`127.0.0.1:5900`, `127.0.0.1:6080`) outside container loopback.
- Never require live credentials or live network access in `go test`; all adapter parsers, thread unrollers, URL unshorteners, media caches, and feed generators must be thoroughly unit-tested offline using sanitized real-shape JSON fixtures.

## 3. Approaches Considered

1. **Go daemon + headed desktop Chrome + Xvfb/noVNC + pure-Go SQLite in one Docker container (selected by Jesse):**
   - Single static Go binary (`CGO_ENABLED=0`, `modernc.org/sqlite`, `gorilla/websocket`) supervises `Xvfb`, `fluxbox`, `x11vnc`, `websockify`, and `google-chrome-stable`, connects directly to Chrome over loopback CDP WebSocket, and serves the Admin UI, auth-gated noVNC WebSocket proxy, media cache, and Atom/JSON feeds on one port (`8090`).
   - *Why chosen:* Minimal memory overhead (~30 MB daemon alongside Chrome's ~1.5-2.5 GB), zero Node/Python runtime fragility, matches Edition's exact operational style on `magic-kingdom`.
2. **TypeScript/Node + Playwright over CDP + headed Chrome/noVNC + SQLite:**
   - Same container shape, using Playwright's `connectOverCDP` and `page.on('response')`.
   - *Trade-off:* Slightly nicer JS/DOM helper ergonomics when tweaking adapters, at the cost of extra Node RAM next to Chrome and heavier npm dependency churn. Not selected.

## 4. Architecture

```mermaid
flowchart LR
  User[Jesse Browser over Tailscale HTTPS :8444] -->|Cookie Auth| GoServer[Feedback Go Server :8090]
  Reader[Edition / Any Atom Reader] -->|GET /feeds/token/*.atom + /media/token/*| GoServer
  GoServer -->|Auth-gated WS proxy| Websockify[websockify 127.0.0.1:6080]
  Websockify --> X11VNC[x11vnc 127.0.0.1:5900]
  X11VNC --> Xvfb[Xvfb :99 + fluxbox]
  Xvfb --> Chrome[Headed Google Chrome /data/chrome-profile]
  GoServer -->|Loopback CDP 127.0.0.1:9222| Chrome
  GoServer --> SQLite[(SQLite /data/feedback.db)]
  GoServer --> Media[(Local Media Cache /data/media)]
```

### 4.1 Container & Process Supervision
- Base image: `debian:bookworm-slim` with `tini` as PID 1, `xvfb`, `fluxbox`, `x11vnc`, `novnc`, `websockify`, `fonts-liberation`, `fonts-noto-color-emoji`, `ca-certificates`, `dbus-x11`, and official `google-chrome-stable` on `amd64` (`chromium` fallback on `arm64`). Runs as non-root `feedback` user (`uid 1000`) owning `/data`.
- `compose.yaml` sets `shm_size: "2gb"`, mounts a persistent named volume `feedback_data:/data` (`/data/feedback.db`, `/data/chrome-profile`, `/data/media`), exposes `0.0.0.0:${FEEDBACK_PORT:-8090}:8090`, and sets `restart: unless-stopped`.
- The Go supervisor (`internal/supervisor`) launches and monitors child processes in order:
  1. `Xvfb :99 -screen 0 1440x960x24 -ac +extension GLX +render -noreset`
  2. `fluxbox` (minimal window manager so Chrome maximizes cleanly and popup/2FA dialogs are usable)
  3. `x11vnc -display :99 -rfbport 5900 -listen 127.0.0.1 -forever -shared -nopw` (loopback-only inside container; only reachable via Go's authenticated `/vnc/websockify` proxy)
  4. `websockify --web /usr/share/novnc 127.0.0.1:6080 127.0.0.1:5900`
  5. `google-chrome-stable --user-data-dir=/data/chrome-profile --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --window-size=1440,960 --window-position=0,0 --no-first-run --no-default-browser-check --disable-dev-shm-usage --disable-background-timer-throttling --disable-renderer-backgrounding about:blank` (cleaning stale `SingletonLock` / `SingletonCookie` / `SingletonSocket` on startup).
- **Scheduled Chrome recycle:** Every `FEEDBACK_CHROME_RECYCLE_HOURS` (default `18` hours), once no capture visit is running and `activeVNC == 0`, the supervisor gracefully shuts down Chrome (`SIGTERM`, wait up to 10s), waits 2s, and restarts Chrome with the same persistent `/data/chrome-profile`.

### 4.2 Authentication & Network Security
- **Admin UI, API & noVNC (`/`, `/browser`, `/debug`, `/api/*`, `/vnc/*`):**
  - Protected by single-user password authentication:
    - On first boot with no password env var (`FEEDBACK_PASSWORD` / `FEEDBACK_PASSWORD_HASH`), `/setup` requires creating an admin password (bcrypt hash stored in SQLite `settings`, plus auto-generated 32-byte HMAC session signing key).
    - Login sets an `HttpOnly`, `SameSite=Lax` signed cookie (`Secure` when accessed over HTTPS / `X-Forwarded-Proto: https`).
    - `/vnc/*` (both static noVNC files and `/vnc/websockify` WebSocket upgrade) requires a valid authenticated session cookie AND checks same-origin `Origin` on WebSocket upgrades.
    - `FEEDBACK_AUTH_DISABLED=true` opts out of auth strictly for local dev/testing.
- **Feed & Media Endpoints (`/feeds/{token}/*`, `/media/{token}/*`):**
  - On first boot, Feedback generates a 24-byte URL-safe random `feed_token` stored in SQLite `settings` (rotatable anytime from the Admin UI, invalidating old URLs immediately).
  - Constant-time token comparison (`subtle.ConstantTimeCompare`) protects `/feeds/{token}/*` and `/media/{token}/*`.
  - `GET /api/health` is public (returns `status`, `version`, `db_ok`, `chrome_ok`, `active_vnc_clients`, `paused` — zero user data or tokens).

### 4.3 CDP Passive Capture Engine & Scheduler
- **CDP client (`internal/cdp`):** Connects directly to `http://127.0.0.1:9222/json/version` -> WebSocket CDP endpoint using `gorilla/websocket` (no ChromeDriver, no Selenium, no `--enable-automation`).
- **Tab ownership:** Maintains one reusable background capture tab per platform (`about:blank` when idle), leaving interactive login tabs undisturbed when Jesse uses `/browser`.
- **Human-mode auto-pause:** The `/vnc/websockify` proxy tracks `activeVNC atomic.Int64`. Whenever `activeVNC > 0`, the scheduler pauses immediately and resumes cleanly 30 seconds after the last VNC client disconnects (or immediately via "Resume Capture").
- **Serialized per-platform gentle pacing:**
  - Global capture mutex ensures at most one visit runs across Chrome at a time, with next-run timestamps jittered uniformly within `[interval_min_sec, interval_max_sec]`.
  - Default intervals (editable per source):
    - **X:** `following` / `mentions` / `bookmarks`: `8-15 min`; `list` / `profile` / `search`: `15-30 min`.
    - **Threads:** `following` / `mentions`: `10-20 min`; `profile` / `search`: `20-40 min`.
    - **LinkedIn (disabled by default until toggled on):** `following` (Recent): `25-45 min`; `mentions` / `profile` / `search`: `35-60 min`.
- **Capture Visit Lifecycle:**
  1. Attach CDP session to platform's capture tab and enable `Network` + `Page` domains.
  2. Passively record matching response `requestId`s (`adapter.MatchResponse(url, mime, status)`).
  3. Navigate to `adapter.TargetURL(src)` and wait for initial load + network quiet (up to 15s).
  4. Check `adapter.DetectChallenge(currentURL, pageTitle, bodyTextSnippet)` and captured HTTP statuses (`401`/`403`/`429`):
     - Login wall or captcha/checkpoint: mark platform `needs_login`, emit deduplicated alert in `system_events` (`/feeds/{token}/status.atom`) linking to `/browser`, and abort with zero retries.
     - `429` rate limit: mark platform `rate_limited` with exponential backoff (`30m -> 2h -> 6h`, capped at 6h), emit `system_events` alert after consecutive hits, and abort.
  5. Optional adapter pre-scroll hook (e.g., verify X Home is on the "Following" tab instead of "For you").
  6. Perform 1-2 gentle randomized wheel scrolls (`Input.dispatchMouseEvent` `mouseWheel`, delta 500-900px, pause 2-5s).
  7. Fetch response bodies via `Network.getResponseBody` plus any SSR `<script type="application/json" data-sjs>` blobs requested by the adapter.
  8. Run `adapter.ParseResponse(...)` and store up to 3 most recent sanitized raw JSON samples per source in `capture_samples` (capped at 512 KB each).
  9. If zero JSON payloads yielded posts and no challenge was detected, run `adapter.DOMFallbackJS(src)` via `Runtime.evaluate` as a soft fallback and record a non-fatal warning on `sources.last_error`.
  10. Run enrichment (link unshortening, media caching, self-thread unrolling) and upsert posts into SQLite.

### 4.4 Platform Adapters (v1)
All adapters implement one clean `Adapter` interface (`internal/adapters/adapter.go`):
- **X (`internal/adapters/x`):** `following`, `mentions`, `bookmarks`, `list`, `profile`, `search` (`f=live` or `f=top`). Parses `HomeLatestTimeline`, `NotificationsTimeline`, `Bookmarks`, `ListLatestTweetsTimeline`, `UserTweets`, `SearchTimeline`, and `/notifications/all.json`; handles `note_tweet` long posts, `entities.urls[].expanded_url`, `quoted_status_result`, `retweeted_status_result`, `conversation_id_str`, media + `ext_alt_text`, video poster frames, and metrics.
- **Threads (`internal/adapters/threads`):** `following`, `mentions`, `profile`, `search` (`threads.com` / `threads.net`). Parses `/graphql/query`, `/api/graphql`, and SSR `<script type="application/json" data-sjs>` payloads; unwraps `l.threads.com`/`l.threads.net` redirect links, handles quoted posts, reposts, carousels, video posters, and self-threads.
- **LinkedIn (`internal/adapters/linkedin`):** `following` (`?sortBy=date_posted`), `mentions` (`/notifications/`), `profile`, `search` (`sortBy="date_posted"`). Parses `/voyager/api/graphql`, `/voyager/api/feed/updates`, and `/voyager/api/voyagerFeedDash*` by resolving normalized `included` URN entity graphs (actor, commentary, reshare, article cards, images/documents); unshortens `lnkd.in` links; strict checkpoint/authwall detection.

### 4.5 Enrichment: Link Unshortening, Media Cache & Self-Thread Unrolling
- **Link Unshortener (`internal/enrich/unshorten.go`):** Unwraps redirector query params (`l.threads.net`, `l.threads.com`, `l.instagram.com`), strips tracking params (`utm_*`, `fbclid`), resolves shorteners (`t.co`, `lnkd.in`, `bit.ly`, `buff.ly`, `ow.ly`) with 5s timeout, max 5 redirects, SSRF-blocking dialer (rejecting loopback, RFC1918, CGNAT, link-local, ULA, metadata IPs), and 30-day SQLite `resolved_urls` cache.
- **Local Media Cache (`internal/media`):** Downloads post images & video poster frames (forwarding Chrome cookies for the platform domain on 401/403), enforces 10 MB per-asset cap, sniffed `image/jpeg|png|webp|gif|avif` only, SSRF-blocking dialer, SHA-256 content-addressed files under `/data/media/<ab>/<sha256>.<ext>`, and configurable LRU disk cap (`FEEDBACK_MEDIA_MAX_MB`, default `2048` MB).
- **Self-Thread Unroller (`internal/enrich/threads.go`):** Groups contiguous self-replies from the same author within `conversation_id` under the root post (`thread_root_remote_id`), rendering one coherent Atom entry keeping the root's stable `<id>` and bumping `<updated>`. Uses a short 2-minute settle window (`FEEDBACK_THREAD_SETTLE_SEC`, default `120`s, configurable to `0` in tests) for freshly posted root items that have a recent reply window so even feed readers using `ON CONFLICT DO NOTHING` capture complete multi-part threads cleanly.

### 4.6 SQLite Schema (`internal/db`)
Pure-Go `modernc.org/sqlite` (`CGO_ENABLED=0`, `WAL`, `busy_timeout=5000`, `foreign_keys=ON`), embedded migration `001_init.sql`:
- `settings`, `platforms`, `sources`, `posts`, `source_posts`, `resolved_urls`, `media_assets`, `system_events`, `capture_samples`.
- Seeds `x` (enabled=1), `threads` (enabled=1), `linkedin` (enabled=0), initial status `needs_login`, default starter sources (`following`, `mentions`, `bookmarks` on X; `following`, `mentions` on Threads; `following`, `mentions` on LinkedIn), and random `session_secret` + `feed_token` on first boot.

### 4.7 Rich Feed Export (`internal/feeds`)
Absolute URLs use `FEEDBACK_PUBLIC_URL` (falling back to request `X-Forwarded-Proto`/`Host`).
- **Routes:** `/feeds/{token}/status.{atom,json}`, `/feeds/{token}/{platform}/{slug}.{atom,json}`, `/feeds/{token}/{platform}/all.{atom,json}`, `/feeds/{token}/all.{atom,json}`, `/feeds/{token}/all.opml`, `/media/{token}/{sha256}.{ext}`.
- **Atom 1.0 Richness:** Stable `<id>` (`urn:feedback:{platform}:{remote_id}`), `<link rel="alternate">` to post URL, `<link rel="related">` for every resolved outbound URL, `<link rel="enclosure">` for cached media, `<author>` with display name + handle + profile URL, `<category>` tags, and sanitized `<content type="html">` placing resolved outbound article links prominently, full unrolled thread text, cached `<img>` gallery with alt text, semantic `<blockquote>` for quoted posts, and quiet metadata footer (keeping platform author/video links on the platform host). Supports `ETag` and `Last-Modified` (`304 Not Modified`).
- **JSON Feed 1.1 (`.json`):** Mirrors all fields cleanly plus `external_url` (primary resolved outbound link) and `_feedback` structured metadata.

### 4.8 Single-User Admin Web UI (Embedded Go Templates + Vanilla JS)
Served directly from the Go binary (`//go:embed`, zero Node.js build step): Setup, Login, Dashboard (Platform health cards, Sources & Searches CRUD, copy Atom/JSON/OPML links, Capture Now, Global Pause), Browser view (`/browser` embedding noVNC with `"Capture paused while browser view is open"`, quick-jump `Open X` / `Open Threads` / `Open LinkedIn`, and `Resume Capture`), and Debug view (`/debug` with recent events, raw JSON sample inspector, token rotation, and Chrome recycle).

### 4.9 Deployment & Edition Integration (`magic-kingdom`)
- Feedback runs at `0.0.0.0:8090` in Docker, fronted by Tailscale Serve HTTPS (`tailscale serve --bg --https=8444 http://127.0.0.1:8090` -> `FEEDBACK_PUBLIC_URL=https://magic-kingdom.trout-rigel.ts.net:8444`) so Edition on `https://magic-kingdom.trout-rigel.ts.net` loads cached Feedback images with zero mixed-content errors on macOS and iOS Safari/PWA.
- To subscribe Edition to Feedback on `magic-kingdom`, set `EDITION_ALLOW_PRIVATE_FEEDS=true` in Edition's `.env` and import `https://magic-kingdom.trout-rigel.ts.net:8444/feeds/<token>/all.opml` (or individual `.atom` URLs) in Edition's Manage Feeds modal.

## 5. Verification Strategy
- Offline `go test -race -count=1 ./...` covering DB/migrations, auth/WebSocket origin security, SSRF-safe unshortener, media cache/LRU, self-thread unroller + settle window, Atom 1.0/JSON Feed 1.1/OPML 2.0 XML/HTML/ETag generation, all 3 platform adapters against sanitized real-shape JSON fixtures, mock-CDP capture/VNC-pause/circuit-breaker scheduler, HTTP API/UI, and CLI.
- Live Docker verification on `magic-kingdom`: `docker compose up -d --build`, confirm headed Chrome (`navigator.webdriver === false`, `/api/health` -> `chrome_ok: true, db_ok: true`), Tailscale HTTPS `:8444`, live Chrome audit of Setup/Dashboard/Browser noVNC, and valid Atom/JSON/OPML output.
