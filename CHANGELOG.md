# Changelog

All notable user-facing changes to Feedback are documented here.

## 2026-12-09: Initial Release (v2026.12.09)

### Added
- **Headed desktop Chrome container:** Single Docker container supervising real headed Google Chrome (`Xvfb` + `fluxbox` + `x11vnc` + `noVNC`) with a persistent `/data/chrome-profile` volume, zero `--headless` or `--enable-automation` flags, and scheduled idle Chrome recycling.
- **X, Threads, and LinkedIn passive capture:** Connects over local Chrome DevTools Protocol (CDP) to capture structured timeline, list, mention, bookmark, profile, and saved-search JSON responses (with DOM fallback), unrolling self-threads, unshortening outbound links, and caching expiring media thumbnails locally in `/data/media`.
- **Rich Atom 1.0, JSON Feed 1.1, and OPML 2.0 feeds:** Serves conditional (`ETag`/`Last-Modified`) per-source, per-platform, combined, and session-status (`/feeds/<token>/status.atom`) feeds protected by a rotatable random path token.
- **Auth-gated Admin UI and noVNC console:** Single-user password onboarding (`/setup`), cookie-authenticated Dashboard, live feed **Previews** (`/previews` with Rendered, Atom XML, and JSON Feed views across all feeds), embedded Browser login view (`/browser`) that automatically pauses capture while open, and Diagnostics (`/debug`) with raw capture payload inspection.
