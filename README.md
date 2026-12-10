# Feedback

Feedback is a standalone, single-user Docker appliance that runs real desktop Google Chrome in headed mode (`Xvfb` + `fluxbox` + `x11vnc` + `noVNC`), lets you sign in manually to social sites inside a persistent Chrome profile, passively captures your feeds and saved searches over Chrome DevTools Protocol (CDP), and exports rich **Atom 1.0**, **JSON Feed 1.1**, and **OPML 2.0** feeds for any feed reader.

## What Feedback does

- **Real headed desktop Chrome in a container:** Runs `google-chrome-stable` on `amd64` (`chromium` on `arm64`) with a persistent `/data/chrome-profile` volume, no `--headless` flag, no `--enable-automation` flag, and scheduled idle recycling every 18 hours so memory stays bounded.
- **Passive CDP JSON capture (with DOM fallback):** Visits your configured timelines, lists, mentions, bookmarks, profiles, and saved searches on randomized human-like intervals, reads the structured JSON responses Chrome already receives, and falls back to DOM extraction only if a site shifts its GraphQL payload shape.
- **Three built-in v1 platforms:**
  - **X:** Chronological Following, Lists, Mentions, Bookmarks, Profiles, and Live/Top Searches.
  - **Threads:** Following, Mentions/Activity, Profiles, and Keyword Searches.
  - **LinkedIn:** Chronological Recent Home feed, Notifications/Mentions, Profiles/Company pages, and Keyword Content Searches (disabled by default until toggled on, with gentler default intervals).
- **Rich Atom 1.0 and JSON Feed 1.1 output:** Unrolls contiguous self-threads (with a 2-minute settle window for freshly posted items), preserves long-form posts, renders inline quoted posts and repost attribution, unshortens `t.co`/`lnkd.in`/`l.threads.com` outbound URLs (`<link rel="related">` + prominent links in `<content>`), caches expiring CDN images locally with SHA-256 deduplication and LRU eviction, and supports `ETag`/`Last-Modified` (`304 Not Modified`).
- **Human-in-the-loop safety:** Opening the authenticated **Browser** noVNC view automatically pauses all scheduled capture. Any platform `401`/`403`, login redirect, or security checkpoint immediately trips a per-platform circuit breaker (stopping retries) and emits an alert entry into `/feeds/<token>/status.atom` linking directly to `/browser`.
- **Single-port security:** Chrome CDP (`127.0.0.1:9222`), `x11vnc` (`127.0.0.1:5900`), and `websockify` (`127.0.0.1:6080`) bind strictly to container loopback. Only port `8090` is exposed: Admin UI and `/vnc/*` require password session login (plus same-origin checks on WebSocket upgrades), and feed/media URLs require a rotatable random path token.

## Quick start (Docker Compose)

```bash
cp .env.example .env
docker compose up -d --build
```

1. Open `http://<your-host>:8090` and create your admin password on `/setup`.
2. Open **Browser** (`/browser`) and sign in manually to X, Threads, and (optionally) LinkedIn using password + 2FA.
3. Click **Done: Resume capture** (or return to **Dashboard**), enable any platforms/searches you want, and copy your feed URLs or download **OPML** (`/feeds/<token>/all.opml`).

### HTTPS over Tailscale (recommended for HTTPS feed readers & iOS PWAs)

If your feed reader runs over HTTPS (such as Edition on Tailscale HTTPS), put Feedback behind a dedicated Tailscale Serve HTTPS port and set `FEEDBACK_PUBLIC_URL` so cached media URLs use HTTPS and avoid browser mixed-content blocking:

```bash
tailscale serve --bg --https=8444 http://127.0.0.1:8090
```

Set in `.env`:

```env
FEEDBACK_PUBLIC_URL=https://<your-host>.<your-tailnet>.ts.net:8444
```

Then restart Feedback (`docker compose up -d`) and use **Copy Connection URL** on the Dashboard (`/feeds/<token>/sources.json`).

If your feed reader runs in Docker on the **same Linux host** behind `tailscale serve` (such as [Edition](https://github.com/obra/edition)), set `EDITION_ALLOW_PRIVATE_FEEDS=true` in Edition's `.env` and add a local `compose.override.yaml` in Edition (`network_mode: host` and `ports: !reset []`). Because `tailscaled` binds Serve ports specifically to `tailscale0`, default Docker bridge containers on the same Linux host get `connection refused` when dialing the host's own `https://<your-host>.<your-tailnet>.ts.net:8444` port; separate hosts and `0.0.0.0:443` reverse proxies (Caddy, Nginx) need no override.

## Feed URLs

Replace `<token>` with your instance feed token shown on the Dashboard:

- `/feeds/<token>/sources.json` (JSON manifest of all enabled sources for one-step reader connection)
- `/feeds/<token>/all.opml` (OPML 2.0 subscription bundle including status alerts)
- `/feeds/<token>/status.atom` and `.json` (session expiry and health alerts)
- `/feeds/<token>/all.atom` and `.json` (all enabled sources combined)
- `/feeds/<token>/<platform>/all.atom` and `.json` (`x`, `threads`, or `linkedin`)
- `/feeds/<token>/<platform>/<slug>.atom` and `.json` (individual feed, list, profile, or saved search; supports `?limit=1..500`)

## CLI commands

```bash
feedback serve
feedback reset-password [--password-stdin]
feedback version
feedback help
```

## Development

```bash
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -o feedback ./cmd/feedback
```

## License

MIT. See [LICENSE](LICENSE).
