package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obra/feedback/internal/db"
)

func openMediaTestStore(t *testing.T) *db.Store {
	t.Helper()
	st, err := db.Open(filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func makeTestPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("gif.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestFetchAndStoreAllFormatsAndDedupe(t *testing.T) {
	ctx := context.Background()
	st := openMediaTestStore(t)
	mediaDir := t.TempDir()

	pngBytes := makeTestPNG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	jpgBytes := makeTestJPEG(t)
	gifBytes := makeTestGIF(t)
	webpBytes := []byte("RIFF\x1a\x00\x00\x00WEBPVP8 \x0e\x00\x00\x00\x30\x01\x00\x9d\x01\x2a\x01\x00\x01\x00\x02\x00\x34\x25\xa4\x00")
	avifBytes := []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1miafMA1B")
	avifCompatBytes := []byte("\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00mif1avif")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/a.png":
			_, _ = w.Write(pngBytes)
		case "/a.jpg":
			_, _ = w.Write(jpgBytes)
		case "/a.gif":
			_, _ = w.Write(gifBytes)
		case "/a.webp":
			_, _ = w.Write(webpBytes)
		case "/a.avif":
			_, _ = w.Write(avifBytes)
		case "/compat.avif":
			_, _ = w.Write(avifCompatBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cache := NewCache(st, mediaDir, 10<<20, srv.Client())

	cases := []struct {
		path     string
		data     []byte
		wantMIME string
		wantExt  string
	}{
		{"/a.png", pngBytes, "image/png", "png"},
		{"/a.jpg", jpgBytes, "image/jpeg", "jpg"},
		{"/a.gif", gifBytes, "image/gif", "gif"},
		{"/a.webp", webpBytes, "image/webp", "webp"},
		{"/a.avif", avifBytes, "image/avif", "avif"},
		{"/compat.avif", avifCompatBytes, "image/avif", "avif"},
	}

	for _, tc := range cases {
		asset, err := cache.FetchAndStore(ctx, srv.URL+tc.path, "")
		if err != nil {
			t.Fatalf("FetchAndStore(%s): %v", tc.path, err)
		}
		sum := sha256.Sum256(tc.data)
		wantSHA := hex.EncodeToString(sum[:])
		if asset.SHA256 != wantSHA {
			t.Errorf("%s SHA256 = %q, want %q", tc.path, asset.SHA256, wantSHA)
		}
		if asset.MIMEType != tc.wantMIME || asset.Ext != tc.wantExt {
			t.Errorf("%s type = (%q, %q), want (%q, %q)", tc.path, asset.MIMEType, asset.Ext, tc.wantMIME, tc.wantExt)
		}
		if asset.ByteSize != int64(len(tc.data)) {
			t.Errorf("%s ByteSize = %d, want %d", tc.path, asset.ByteSize, len(tc.data))
		}

		expectedPath := filepath.Join(mediaDir, wantSHA[:2], wantSHA+"."+tc.wantExt)
		if diskBytes, err := os.ReadFile(expectedPath); err != nil || !bytes.Equal(diskBytes, tc.data) {
			t.Errorf("%s file on disk mismatch (path=%s err=%v)", tc.path, expectedPath, err)
		}
	}

	// Second FetchAndStore on already-cached URL must NOT re-download.
	prevHits := hits.Load()
	cached, err := cache.FetchAndStore(ctx, srv.URL+"/a.png", "")
	if err != nil {
		t.Fatalf("FetchAndStore cached: %v", err)
	}
	if hits.Load() != prevHits || cached.Ext != "png" {
		t.Fatalf("expected cache hit without HTTP call (hits %d -> %d)", prevHits, hits.Load())
	}

	// If cached file was removed from disk, FetchAndStore re-downloads cleanly.
	sum := sha256.Sum256(pngBytes)
	pngSHA := hex.EncodeToString(sum[:])
	pngPath := filepath.Join(mediaDir, pngSHA[:2], pngSHA+".png")
	if err := os.Remove(pngPath); err != nil {
		t.Fatalf("os.Remove: %v", err)
	}
	if _, err := cache.FetchAndStore(ctx, srv.URL+"/a.png", ""); err != nil {
		t.Fatalf("FetchAndStore after missing disk file: %v", err)
	}
	if hits.Load() != prevHits+1 {
		t.Fatalf("expected re-download when disk file missing")
	}
}

func TestFetchAndStoreCookieRetryAndRejections(t *testing.T) {
	ctx := context.Background()
	st := openMediaTestStore(t)
	mediaDir := t.TempDir()
	pngBytes := makeTestPNG(t, color.RGBA{G: 200, A: 255})

	var authAttempts atomic.Int32
	var noCookieFirst atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/protected.png":
			n := authAttempts.Add(1)
			c := r.Header.Get("Cookie")
			if n == 1 && c == "" {
				noCookieFirst.Store(true)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if c == "auth=secret123" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(pngBytes)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/uncached.png":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pngBytes)
		case "/spoofed-html":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><script>alert(1)</script></html>"))
		case "/spoofed-svg":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09})
		case "/oversized":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			pad := bytes.Repeat([]byte("A"), (10<<20)+100)
			_, _ = w.Write(pad)
		case "/empty":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	cache := NewCache(st, mediaDir, 50<<20, srv.Client())

	// Direct first, then cookie retry on 403.
	asset, err := cache.FetchAndStore(ctx, srv.URL+"/protected.png", "auth=secret123")
	if err != nil {
		t.Fatalf("FetchAndStore protected with cookie retry: %v", err)
	}
	if !noCookieFirst.Load() || authAttempts.Load() != 2 || asset.MIMEType != "image/png" {
		t.Fatalf("expected initial cookieless attempt then cookie retry, noCookieFirst=%v attempts=%d",
			noCookieFirst.Load(), authAttempts.Load())
	}

	// Reject non-http/https schemes and SSRF default client against loopback.
	for _, badURL := range []string{"", "javascript:alert(1)", "data:image/png;base64,AAAA", "file:///etc/passwd"} {
		if _, err := cache.FetchAndStore(ctx, badURL, ""); err == nil {
			t.Errorf("expected error for invalid URL %q", badURL)
		}
	}

	defaultCache := NewCache(st, mediaDir, 50<<20, nil)
	if _, err := defaultCache.FetchAndStore(ctx, srv.URL+"/uncached.png", ""); err == nil {
		t.Fatalf("expected default SSRF-safe client to reject loopback URL")
	}

	// Reject HTML, SVG, octet-stream, empty, and >10MB bodies.
	for _, badPath := range []string{"/spoofed-html", "/spoofed-svg", "/binary", "/oversized", "/empty"} {
		if _, err := cache.FetchAndStore(ctx, srv.URL+badPath, ""); err == nil {
			t.Errorf("expected FetchAndStore(%s) to reject invalid payload", badPath)
		}
	}
}

func TestOpenAssetTraversalAndPruneLRU(t *testing.T) {
	ctx := context.Background()
	st := openMediaTestStore(t)
	mediaDir := t.TempDir()

	img1 := makeTestPNG(t, color.RGBA{R: 1, A: 255})
	img2 := makeTestPNG(t, color.RGBA{R: 2, A: 255})
	img3 := makeTestPNG(t, color.RGBA{R: 3, A: 255})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.png":
			_, _ = w.Write(img1)
		case "/2.png":
			_, _ = w.Write(img2)
		case "/3.png":
			_, _ = w.Write(img3)
		}
	}))
	defer srv.Close()

	// Set maxBytes just big enough for 2 of the tiny PNGs (each ~70 bytes).
	maxBytes := int64(len(img1) + len(img3))
	cache := NewCache(st, mediaDir, maxBytes, srv.Client())

	a1, err := cache.FetchAndStore(ctx, srv.URL+"/1.png", "")
	if err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	a2, err := cache.FetchAndStore(ctx, srv.URL+"/2.png", "")
	if err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	a3, err := cache.FetchAndStore(ctx, srv.URL+"/3.png", "")
	if err != nil {
		t.Fatalf("Fetch 3: %v", err)
	}

	// Reject path traversal and malformed hashes in OpenAsset.
	badSHAs := []string{
		"",
		"../etc/passwd",
		"../../../../etc/passwd",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("g", 64),
		strings.Repeat("A", 64),
		a1.SHA256[:62] + "/.",
	}
	for _, bad := range badSHAs {
		if _, _, err := cache.OpenAsset(ctx, bad); err == nil {
			t.Errorf("OpenAsset(%q) succeeded, want validation error", bad)
		}
	}

	// Touch a1 via OpenAsset so a2 becomes the oldest LRU entry.
	time.Sleep(5 * time.Millisecond)
	gotAsset, absPath, err := cache.OpenAsset(ctx, a1.SHA256)
	if err != nil {
		t.Fatalf("OpenAsset(a1): %v", err)
	}
	if gotAsset.SHA256 != a1.SHA256 || !filepath.IsAbs(absPath) {
		t.Fatalf("OpenAsset = (%+v, %q)", gotAsset, absPath)
	}
	if _, err := os.Stat(absPath); err != nil {
		t.Fatalf("OpenAsset path missing on disk: %v", err)
	}

	// A stale temp file with the evicted asset's SHA prefix must NOT be deleted by Prune.
	staleTmp := filepath.Join(mediaDir, a2.SHA256[:2], a2.SHA256+".99999.tmp")
	if err := os.WriteFile(staleTmp, []byte("tmp"), 0o600); err != nil {
		t.Fatalf("WriteFile stale tmp: %v", err)
	}

	// Empty dir guards on OpenAsset and Prune must fail without evicting DB rows.
	emptyDirCache := NewCache(st, "", maxBytes, srv.Client())
	if _, _, err := emptyDirCache.OpenAsset(ctx, a1.SHA256); err == nil {
		t.Fatalf("expected OpenAsset with empty dir to fail")
	}
	if _, err := emptyDirCache.Prune(ctx); err == nil {
		t.Fatalf("expected Prune with empty dir to fail")
	}

	pruned, err := cache.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("Prune removed %d assets, want 1", pruned)
	}

	// a2 should be removed from both DB and disk, while a1 and a3 remain.
	if _, _, err := cache.OpenAsset(ctx, a2.SHA256); err == nil {
		t.Fatalf("expected pruned asset a2 to fail OpenAsset")
	}
	a2Disk := filepath.Join(mediaDir, a2.SHA256[:2], a2.SHA256+"."+a2.Ext)
	if _, err := os.Stat(a2Disk); !os.IsNotExist(err) {
		t.Fatalf("expected pruned file %s deleted from disk, stat err=%v", a2Disk, err)
	}
	if _, err := os.Stat(staleTmp); err != nil {
		t.Fatalf("expected unrelated tmp file %s preserved during Prune, stat err=%v", staleTmp, err)
	}
	if _, _, err := cache.OpenAsset(ctx, a1.SHA256); err != nil {
		t.Fatalf("expected touched asset a1 retained: %v", err)
	}
	if _, _, err := cache.OpenAsset(ctx, a3.SHA256); err != nil {
		t.Fatalf("expected newest asset a3 retained: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetchAndStoreStripsCookieOnRedirects(t *testing.T) {
	ctx := context.Background()
	st := openMediaTestStore(t)
	pngBytes := makeTestPNG(t, color.RGBA{B: 255, A: 255})

	// Case 1 & 2: Cross-domain and subdomain redirects using a custom client with nil CheckRedirect.
	for _, tc := range []struct {
		name     string
		startURL string
		redirURL string
	}{
		{
			name:     "cross-domain",
			startURL: "https://media.example.com/start.png",
			redirURL: "https://evil.other.test/final.png",
		},
		{
			name:     "subdomain",
			startURL: "https://example.com/start.png",
			redirURL: "https://cdn.example.com/final.png",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mediaDir := t.TempDir()
			var sawCookie atomic.Value
			sawCookie.Store("")
			var step atomic.Int32

			customClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					n := step.Add(1)
					if n == 1 {
						// First cookieless request gets 403 to trigger cookie retry.
						return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody, Request: r}, nil
					}
					if r.URL.String() == tc.startURL {
						return &http.Response{
							StatusCode: http.StatusFound,
							Header:     http.Header{"Location": []string{tc.redirURL}},
							Body:       http.NoBody,
							Request:    r,
						}, nil
					}
					sawCookie.Store(r.Header.Get("Cookie"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       ioNopCloser(bytes.NewReader(pngBytes)),
						Request:    r,
					}, nil
				}),
			}
			cache := NewCache(st, mediaDir, 10<<20, customClient)
			if _, err := cache.FetchAndStore(ctx, tc.startURL, "session=secret"); err != nil {
				t.Fatalf("FetchAndStore(%s): %v", tc.name, err)
			}
			if got := sawCookie.Load().(string); got != "" {
				t.Fatalf("%s redirect leaked Cookie header %q", tc.name, got)
			}
		})
	}

	// Case 3: Cross-port redirect using two real httptest servers on distinct loopback ports.
	t.Run("cross-port", func(t *testing.T) {
		mediaDir := t.TempDir()
		var targetCookie atomic.Value
		targetCookie.Store("")
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetCookie.Store(r.Header.Get("Cookie"))
			_, _ = w.Write(pngBytes)
		}))
		defer targetSrv.Close()

		var startCalls atomic.Int32
		startSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if startCalls.Add(1) == 1 && r.Header.Get("Cookie") == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.Redirect(w, r, targetSrv.URL+"/img.png", http.StatusFound)
		}))
		defer startSrv.Close()

		cache := NewCache(st, mediaDir, 10<<20, startSrv.Client())
		if _, err := cache.FetchAndStore(ctx, startSrv.URL+"/img.png", "session=secret"); err != nil {
			t.Fatalf("FetchAndStore cross-port: %v", err)
		}
		if got := targetCookie.Load().(string); got != "" {
			t.Fatalf("cross-port redirect leaked Cookie header %q", got)
		}
	})

	// Case 4: HTTPS -> HTTP downgrade redirect using real TLS and plain httptest servers.
	t.Run("https-to-http", func(t *testing.T) {
		mediaDir := t.TempDir()
		var plainCookie atomic.Value
		plainCookie.Store("")
		plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainCookie.Store(r.Header.Get("Cookie"))
			_, _ = w.Write(pngBytes)
		}))
		defer plainSrv.Close()

		var tlsCalls atomic.Int32
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tlsCalls.Add(1) == 1 && r.Header.Get("Cookie") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			u, _ := url.Parse(plainSrv.URL + "/downgraded.png")
			http.Redirect(w, r, u.String(), http.StatusFound)
		}))
		defer tlsSrv.Close()

		cache := NewCache(st, mediaDir, 10<<20, tlsSrv.Client())
		if _, err := cache.FetchAndStore(ctx, tlsSrv.URL+"/protected.png", "session=secret"); err != nil {
			t.Fatalf("FetchAndStore https->http: %v", err)
		}
		if got := plainCookie.Load().(string); got != "" {
			t.Fatalf("HTTPS->HTTP downgrade redirect leaked Cookie header %q", got)
		}
	})
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func ioNopCloser(r *bytes.Reader) nopCloser { return nopCloser{r} }
