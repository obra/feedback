package enrich

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/model"
)

func openEnrichTestStore(t *testing.T) *db.Store {
	t.Helper()
	st, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestValidatePublicIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"10.255.255.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.0.1",
		"192.168.1.100",
		"100.64.0.1",
		"100.127.255.254",
		"169.254.169.254",
		"169.254.0.1",
		"224.0.0.1",
		"239.255.255.250",
		"255.255.255.255",
		"::",
		"::1",
		"fe80::1",
		"febf::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"ff02::1",
		"ff05::2",
		"::ffff:0.0.0.0",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:172.16.5.4",
		"::ffff:192.168.1.1",
		"::ffff:100.64.0.1",
		"::ffff:169.254.169.254",
		"::ffff:224.0.0.1",
		"::127.0.0.1",
		"::169.254.169.254",
		"64:ff9b::127.0.0.1",
		"64:ff9b::10.0.0.1",
	}
	for _, raw := range blocked {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if err := ValidatePublicIP(ip); err == nil {
			t.Errorf("ValidatePublicIP(%s) = nil, want rejection error", raw)
		}
	}

	if err := ValidatePublicIP(nil); err == nil {
		t.Errorf("ValidatePublicIP(nil) = nil, want error")
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"100.63.255.255",
		"100.128.0.1",
		"172.15.255.255",
		"172.32.0.1",
		"2606:2800:220:1:248:1893:25c8:1946",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowed {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if err := ValidatePublicIP(ip); err != nil {
			t.Errorf("ValidatePublicIP(%s) = %v, want nil", raw, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSafeHTTPClientSSRFAndRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeHTTPClient(2 * time.Second)

	// Direct loopback connection must be blocked by DialContext.
	if resp, err := client.Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected SafeHTTPClient to block loopback server %s", srv.URL)
	}

	// Unsupported schemes must be rejected.
	for _, badURL := range []string{"file:///etc/passwd", "javascript:alert(1)", "ftp://example.com/a"} {
		if resp, err := client.Get(badURL); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected SafeHTTPClient to reject %q", badURL)
		}
	}

	// Metadata IP literal must be rejected.
	if resp, err := client.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected SafeHTTPClient to reject metadata IP")
	}

	// Verify CheckRedirect blocks bad schemes, private IPs, and >5 redirect hops.
	redirectTargets := []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://127.0.0.1/secret",
		"http://10.0.0.1/internal",
		"http://169.254.169.254/latest",
		"http://[::ffff:100.64.0.1]/cgnat",
		"http://[fe80::1]/ll",
	}
	for _, target := range redirectTargets {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		prev, _ := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
		if err := client.CheckRedirect(req, []*http.Request{prev}); err == nil {
			t.Errorf("CheckRedirect(%s) = nil, want block", target)
		}
	}

	// 5 hops allowed, 6th hop rejected using mock transport (testing CheckRedirect on client).
	hopClient := NewSafeHTTPClient(2 * time.Second)
	var hops atomic.Int32
	hopClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := hops.Add(1)
		if r.URL.Path == "/final" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       http.NoBody,
				Request:    r,
			}, nil
		}
		if n >= 5 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://public.example/final"}},
				Body:       http.NoBody,
				Request:    r,
			}, nil
		}
		next := "/hop" + string(rune('0'+n))
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://public.example" + next}},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})

	// 5 hops -> 200 OK
	hops.Store(0)
	resp, err := hopClient.Get("https://public.example/start")
	if err != nil {
		t.Fatalf("expected 5 redirect hops to succeed, got err=%v", err)
	}
	_ = resp.Body.Close()

	// 6th hop -> error
	loopClient := NewSafeHTTPClient(2 * time.Second)
	loopClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://public.example/next"}},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})
	if resp, err := loopClient.Get("https://public.example/start"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected >5 redirects to fail")
	}

	// Redirects across domain, subdomain, port, or scheme must strip Cookie & Authorization.
	redirectHeaderCases := []struct {
		name       string
		startURL   string
		nextURL    string
		wantKept   bool
	}{
		{"same origin", "https://cdn.example/a", "https://cdn.example/b", true},
		{"same origin explicit default port", "https://cdn.example:443/a", "https://cdn.example/b", true},
		{"cross domain", "https://example.com/a", "https://other.example/b", false},
		{"subdomain", "https://example.com/a", "https://cdn.example.com/b", false},
		{"cross port", "http://example.com:8080/a", "http://example.com:8081/b", false},
		{"https to http downgrade", "https://example.com/a", "http://example.com/b", false},
	}
	for _, tc := range redirectHeaderCases {
		t.Run(tc.name, func(t *testing.T) {
			origReq, _ := http.NewRequest(http.MethodGet, tc.startURL, nil)
			nextReq, _ := http.NewRequest(http.MethodGet, tc.nextURL, nil)
			nextReq.Header.Set("Cookie", "session=secret")
			nextReq.Header.Set("Authorization", "Bearer tok")

			if err := client.CheckRedirect(nextReq, []*http.Request{origReq}); err != nil {
				t.Fatalf("CheckRedirect(%s -> %s): %v", tc.startURL, tc.nextURL, err)
			}
			gotCookie := nextReq.Header.Get("Cookie")
			gotAuth := nextReq.Header.Get("Authorization")
			if tc.wantKept {
				if gotCookie != "session=secret" || gotAuth != "Bearer tok" {
					t.Errorf("expected headers preserved on same origin, got Cookie=%q Auth=%q", gotCookie, gotAuth)
				}
			} else {
				if gotCookie != "" || gotAuth != "" {
					t.Errorf("expected Cookie/Auth stripped on %s, got Cookie=%q Auth=%q", tc.name, gotCookie, gotAuth)
				}
			}
		})
	}
}

func TestCleanURLAndIsShortener(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "threads net unwrap and strip utm",
			in:   "https://l.threads.net/?u=https%3A%2F%2Fexample.com%2Farticle%3Futm_source%3Dthreads%26utm_medium%3Dsocial%26id%3D42&e=AT123",
			want: "https://example.com/article?id=42",
		},
		{
			name: "threads com unwrap",
			in:   "https://l.threads.com/?u=https%3A%2F%2Fgo.dev%2Fblog%2Fgo1.26%3Ffbclid%3Dxyz",
			want: "https://go.dev/blog/go1.26",
		},
		{
			name: "instagram unwrap and strip igshid",
			in:   "https://L.INSTAGRAM.COM/?u=https%3A%2F%2Fnews.ycombinator.com%2Fitem%3Fid%3D1%26igshid%3Dabc%26igsh%3Ddef",
			want: "https://news.ycombinator.com/item?id=1",
		},
		{
			name: "strip gclid and fbclid",
			in:   "https://example.org/page?gclid=123&fbclid=456&keep=yes#frag",
			want: "https://example.org/page?keep=yes#frag",
		},
		{
			name: "strip s and t on x status URL",
			in:   "https://x.com/alice/status/123456789?s=20&t=AbCdEfGh&keep=1",
			want: "https://x.com/alice/status/123456789?keep=1",
		},
		{
			name: "strip s and t on twitter status URL",
			in:   "https://twitter.com/bob/status/987654321?s=46&t=xyz",
			want: "https://twitter.com/bob/status/987654321",
		},
		{
			name: "keep s and t on non-status non-x URL",
			in:   "https://youtube.com/watch?v=abc&t=42s&s=1",
			want: "https://youtube.com/watch?v=abc&t=42s&s=1",
		},
		{
			name: "reject javascript scheme",
			in:   "javascript:alert(1)",
			want: "",
		},
		{
			name: "reject wrapped javascript scheme",
			in:   "https://l.threads.net/?u=javascript%3Aalert(1)",
			want: "",
		},
		{
			name: "reject data scheme",
			in:   "data:text/html,<script>alert(1)</script>",
			want: "",
		},
		{
			name: "reject invalid URL",
			in:   "not a url",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanURL(tc.in); got != tc.want {
				t.Errorf("CleanURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	shorteners := []string{
		"https://t.co/abc123",
		"https://lnkd.in/e/xyz",
		"http://bit.ly/3foo",
		"https://buff.ly/bar",
		"https://ow.ly/baz",
		"https://tinyurl.com/qux",
		"https://is.gd/short",
	}
	for _, u := range shorteners {
		if !IsShortener(u) {
			t.Errorf("IsShortener(%q) = false, want true", u)
		}
	}

	nonShorteners := []string{
		"https://example.com/t.co/abc",
		"https://x.com/alice/status/1",
		"javascript:alert(1)",
		"",
	}
	for _, u := range nonShorteners {
		if IsShortener(u) {
			t.Errorf("IsShortener(%q) = true, want false", u)
		}
	}
}

func TestUnshortenerResolveAndCache(t *testing.T) {
	ctx := context.Background()
	st := openEnrichTestStore(t)

	var headCalls atomic.Int32
	var getCalls atomic.Int32
	var rateLimitCalls atomic.Int32
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tco":
			if r.Method == http.MethodHead {
				headCalls.Add(1)
			}
			http.Redirect(w, r, srvURL+"/target?utm_source=x&id=7", http.StatusMovedPermanently)
		case "/nohead":
			if r.Method == http.MethodHead {
				headCalls.Add(1)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			getCalls.Add(1)
			http.Redirect(w, r, srvURL+"/target2?fbclid=123", http.StatusFound)
		case "/bigget":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			getCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			// Write > 64KB to verify client stops reading cleanly without error.
			_, _ = w.Write([]byte(strings.Repeat("x", 128*1024)))
		case "/ratelimit":
			if rateLimitCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			http.Redirect(w, r, srvURL+"/target?id=recovered", http.StatusMovedPermanently)
		case "/timeout":
			if r.URL.RawQuery == "first=1" {
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			http.Redirect(w, r, srvURL+"/target?id=timeout-ok", http.StatusMovedPermanently)
		case "/target", "/target2":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	// Route https://t.co/* and https://bit.ly/* to our local test server cleanly.
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			if r.URL.Host == "t.co" || r.URL.Host == "bit.ly" {
				clone.URL.Scheme = "http"
				clone.URL.Host = strings.TrimPrefix(srvURL, "http://")
			}
			resp, err := srv.Client().Transport.RoundTrip(clone)
			if err == nil && resp != nil && resp.Request == clone {
				resp.Request = r
			}
			return resp, err
		}),
	}

	u := NewUnshortener(st, client)

	// Non-shortener URL is cleaned without network call.
	gotNonShort := u.Resolve(ctx, "https://l.threads.net/?u=https%3A%2F%2Fexample.com%2Fpost%3Futm_campaign%3Dx")
	if gotNonShort != "https://example.com/post" {
		t.Fatalf("Resolve non-shortener = %q, want https://example.com/post", gotNonShort)
	}
	if headCalls.Load() != 0 || getCalls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for non-shortener, got head=%d get=%d", headCalls.Load(), getCalls.Load())
	}

	// Shortener resolved via HEAD and cleaned.
	got1 := u.Resolve(ctx, "https://t.co/tco")
	want1 := srvURL + "/target?id=7"
	if got1 != want1 {
		t.Fatalf("Resolve HEAD redirect = %q, want %q", got1, want1)
	}
	if headCalls.Load() != 1 {
		t.Fatalf("headCalls = %d, want 1", headCalls.Load())
	}

	// Second call must hit SQLite cache with zero extra HTTP calls.
	prevHead := headCalls.Load()
	gotCached := u.Resolve(ctx, "https://t.co/tco")
	if gotCached != want1 {
		t.Fatalf("Resolve cached = %q, want %q", gotCached, want1)
	}
	if headCalls.Load() != prevHead {
		t.Fatalf("expected cache hit with no new HEAD calls, headCalls went %d -> %d", prevHead, headCalls.Load())
	}

	// 405 on HEAD falls back to GET.
	got2 := u.Resolve(ctx, "https://bit.ly/nohead")
	want2 := srvURL + "/target2"
	if got2 != want2 {
		t.Fatalf("Resolve GET fallback = %q, want %q", got2, want2)
	}
	if getCalls.Load() == 0 {
		t.Fatalf("expected GET fallback call on 405")
	}

	// Expired cache (>30d) triggers fresh network lookup.
	if err := st.SaveResolvedURL(ctx, model.ResolvedURL{
		ShortURL:    "https://bit.ly/bigget",
		ResolvedURL: "https://stale.example/old",
		StatusCode:  200,
		ResolvedAt:  time.Now().UTC().Add(-31 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveResolvedURL: %v", err)
	}
	prevGet := getCalls.Load()
	gotBig := u.Resolve(ctx, "https://bit.ly/bigget")
	if gotBig == "https://stale.example/old" || getCalls.Load() == prevGet {
		t.Fatalf("expected stale cache entry to trigger re-resolve, got %q (getCalls=%d)", gotBig, getCalls.Load())
	}

	// Transient 429 must NOT be cached: second attempt must re-resolve to redirected target.
	if got429 := u.Resolve(ctx, "https://t.co/ratelimit"); got429 != "https://t.co/ratelimit" {
		t.Fatalf("Resolve on 429 = %q, want original cleaned URL", got429)
	}
	if _, ok, err := st.GetResolvedURL(ctx, "https://t.co/ratelimit", 24*time.Hour); err != nil || ok {
		t.Fatalf("429 response must not be cached in DB, got ok=%v err=%v", ok, err)
	}
	if gotRecovered := u.Resolve(ctx, "https://t.co/ratelimit"); gotRecovered != srvURL+"/target?id=recovered" {
		t.Fatalf("Resolve after 429 recovery = %q, want %q", gotRecovered, srvURL+"/target?id=recovered")
	}

	// Transient 408 must NOT be cached either.
	if got408 := u.Resolve(ctx, "https://t.co/timeout?first=1"); got408 != "https://t.co/timeout?first=1" {
		t.Fatalf("Resolve on 408 = %q, want cleaned input", got408)
	}
	if _, ok, err := st.GetResolvedURL(ctx, "https://t.co/timeout?first=1", 24*time.Hour); err != nil || ok {
		t.Fatalf("408 response must not be cached in DB, got ok=%v err=%v", ok, err)
	}

	// Network failure falls back safely to cleaned input.
	failClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("network unreachable")
		}),
	}
	failU := NewUnshortener(st, failClient)
	gotFail := failU.Resolve(ctx, "https://ow.ly/down?utm_source=test")
	if gotFail != "https://ow.ly/down" {
		t.Fatalf("Resolve on network failure = %q, want https://ow.ly/down", gotFail)
	}
}
