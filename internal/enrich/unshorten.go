package enrich

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/model"
)

const (
	resolveCacheTTL = 30 * 24 * time.Hour
	maxGetBodyBytes = 64 * 1024
	userAgent       = "Feedback/1.0 (+https://github.com/obra/feedback)"
)

var shortenerHosts = map[string]bool{
	"t.co":        true,
	"lnkd.in":     true,
	"bit.ly":      true,
	"buff.ly":     true,
	"ow.ly":       true,
	"tinyurl.com": true,
	"is.gd":       true,
}

var redirectorHosts = map[string]bool{
	"l.threads.net":   true,
	"l.threads.com":   true,
	"l.instagram.com": true,
}

var trackingParams = map[string]bool{
	"fbclid": true,
	"gclid":  true,
	"igsh":   true,
	"igshid": true,
}

// CleanURL unwraps known social redirector wrappers (l.threads.net, l.threads.com,
// l.instagram.com ?u=...), strips common tracking query parameters, and rejects
// non-http/https schemes by returning "".
func CleanURL(rawURL string) string {
	current := strings.TrimSpace(rawURL)
	if current == "" {
		return ""
	}

	var parsed *url.URL
	for i := 0; i < 5; i++ {
		u, err := url.Parse(current)
		if err != nil {
			return ""
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return ""
		}
		if u.Host == "" {
			return ""
		}
		u.Scheme = scheme

		host := strings.ToLower(u.Hostname())
		if redirectorHosts[host] {
			if target := strings.TrimSpace(u.Query().Get("u")); target != "" {
				current = target
				continue
			}
		}

		parsed = u
		break
	}
	if parsed == nil {
		return ""
	}

	if parsed.RawQuery != "" {
		q := parsed.Query()
		host := strings.ToLower(parsed.Hostname())
		isXStatus := (host == "x.com" || host == "www.x.com" || host == "mobile.x.com" ||
			host == "twitter.com" || host == "www.twitter.com" || host == "mobile.twitter.com") &&
			strings.Contains(parsed.Path, "/status/")

		changed := false
		for key := range q {
			lower := strings.ToLower(key)
			if strings.HasPrefix(lower, "utm_") || trackingParams[lower] || (isXStatus && (lower == "s" || lower == "t")) {
				delete(q, key)
				changed = true
			}
		}
		if changed {
			parsed.RawQuery = q.Encode()
			parsed.ForceQuery = false
		}
	}

	return parsed.String()
}

// IsShortener reports whether rawURL uses a known URL shortener domain.
func IsShortener(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	return shortenerHosts[host]
}

// Unshortener cleans and resolves shortened URLs with SQLite caching.
type Unshortener struct {
	store  *db.Store
	client *http.Client
}

// NewUnshortener constructs an Unshortener backed by store and client.
// If client is nil, it uses NewSafeHTTPClient(5 * time.Second).
func NewUnshortener(store *db.Store, client *http.Client) *Unshortener {
	if client == nil {
		client = NewSafeHTTPClient(5 * time.Second)
	}
	return &Unshortener{
		store:  store,
		client: client,
	}
}

// Resolve cleans rawURL and expands shorteners using SQLite cache + HTTP HEAD
// (with a 64KB-capped GET fallback on 405/403/501). Network errors fall back
// cleanly to the cleaned input URL.
func (u *Unshortener) Resolve(ctx context.Context, rawURL string) string {
	cleaned := CleanURL(rawURL)
	if cleaned == "" {
		return ""
	}
	if !IsShortener(cleaned) {
		return cleaned
	}

	if u.store != nil {
		if cached, ok, err := u.store.GetResolvedURL(ctx, cleaned, resolveCacheTTL); err == nil && ok && cached.ResolvedURL != "" {
			if c := CleanURL(cached.ResolvedURL); c != "" {
				return c
			}
			return cleaned
		}
	}

	finalURL, statusCode, ok := u.fetchCanonical(ctx, http.MethodHead, cleaned)
	if ok && (statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusForbidden || statusCode == http.StatusNotImplemented) {
		if getURL, getStatus, getOK := u.fetchCanonical(ctx, http.MethodGet, cleaned); getOK {
			finalURL = getURL
			statusCode = getStatus
		}
	}
	if !ok && finalURL == "" {
		return cleaned
	}

	resolved := CleanURL(finalURL)
	if resolved == "" {
		resolved = cleaned
	}

	if u.store != nil && shouldCacheResolvedStatus(statusCode, resolved, cleaned) {
		_ = u.store.SaveResolvedURL(ctx, model.ResolvedURL{
			ShortURL:    cleaned,
			ResolvedURL: resolved,
			StatusCode:  statusCode,
			ResolvedAt:  time.Now().UTC(),
		})
	}

	return resolved
}

func shouldCacheResolvedStatus(statusCode int, resolved, cleaned string) bool {
	if resolved != cleaned {
		return true
	}
	return (statusCode >= 200 && statusCode < 400) ||
		statusCode == http.StatusNotFound ||
		statusCode == http.StatusGone
}

func (u *Unshortener) fetchCanonical(ctx context.Context, method, target string) (string, int, bool) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return "", 0, false
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := u.client.Do(req)
	if err != nil {
		return "", 0, false
	}
	defer resp.Body.Close()

	if method == http.MethodGet {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxGetBodyBytes))
	}

	final := target
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	return final, resp.StatusCode, true
}
