package media

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/model"
)

const (
	maxAssetBytes = 10 << 20 // 10 MiB
	mediaUA       = "Feedback/1.0 (+https://github.com/obra/feedback)"
)

var allowedExtensions = map[string]bool{
	"jpg":  true,
	"png":  true,
	"webp": true,
	"gif":  true,
	"avif": true,
}

var allowedExtList = []string{"jpg", "png", "webp", "gif", "avif"}

// Cache downloads, validates, content-addresses, and LRU-prunes social media assets.
type Cache struct {
	store    *db.Store
	dir      string
	maxBytes int64
	client   *http.Client
}

// NewCache creates a local media cache rooted at dir. If client is nil, an
// SSRF-safe HTTP client with a 15-second timeout is used.
func NewCache(store *db.Store, dir string, maxBytes int64, client *http.Client) *Cache {
	if client == nil {
		client = enrich.NewSafeHTTPClient(15 * time.Second)
	} else {
		cloned := *client
		origCheck := cloned.CheckRedirect
		cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			enrich.StripRedirectCredentials(req, via)
			if origCheck != nil {
				return origCheck(req, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		client = &cloned
	}
	absDir := dir
	if dir != "" {
		if resolved, err := filepath.Abs(dir); err == nil {
			absDir = resolved
		}
	}
	return &Cache{
		store:    store,
		dir:      absDir,
		maxBytes: maxBytes,
		client:   client,
	}
}

// FetchAndStore downloads rawURL (retrying once with cookieHeader on 401/403),
// validates image size and sniffed magic bytes, stores the file content-addressed
// under <dir>/<sha[:2]>/<sha>.<ext>, and persists metadata in SQLite.
func (c *Cache) FetchAndStore(ctx context.Context, rawURL string, cookieHeader string) (*model.MediaAsset, error) {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid media URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("unsupported media URL %q", rawURL)
	}
	if c.dir == "" {
		return nil, errors.New("media cache directory is empty")
	}

	if c.store != nil {
		if existing, ok, err := c.store.GetMediaBySourceURL(ctx, trimmed); err == nil && ok {
			if isValidSHA256Hex(existing.SHA256) && allowedExtensions[existing.Ext] {
				if info, statErr := os.Stat(c.assetPath(existing.SHA256, existing.Ext)); statErr == nil && info.Mode().IsRegular() {
					return &existing, nil
				}
			}
		}
	}

	data, status, err := c.download(ctx, trimmed, "")
	if err != nil && (status == http.StatusUnauthorized || status == http.StatusForbidden) && cookieHeader != "" {
		data, _, err = c.download(ctx, trimmed, cookieHeader)
	}
	if err != nil {
		return nil, err
	}

	mimeType, ext, ok := sniffImageType(data)
	if !ok {
		return nil, fmt.Errorf("unsupported or disallowed media type %q", http.DetectContentType(data))
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	if err := c.writeAtomic(shaHex, ext, data); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	asset := model.MediaAsset{
		SHA256:         shaHex,
		SourceURL:      trimmed,
		Ext:            ext,
		MIMEType:       mimeType,
		ByteSize:       int64(len(data)),
		CreatedAt:      now,
		LastAccessedAt: now,
	}
	if c.store != nil {
		if err := c.store.SaveMediaAsset(ctx, asset); err != nil {
			return nil, err
		}
	}
	return &asset, nil
}

// OpenAsset validates a strict 64-char lowercase hex sha256, touches LRU access
// timestamp in SQLite, and returns metadata plus the verified absolute path on disk.
func (c *Cache) OpenAsset(ctx context.Context, sha256Hex string) (*model.MediaAsset, string, error) {
	if !isValidSHA256Hex(sha256Hex) {
		return nil, "", fmt.Errorf("invalid media sha256 %q", sha256Hex)
	}
	if c.dir == "" {
		return nil, "", errors.New("media cache directory is empty")
	}
	if c.store == nil {
		return nil, "", errors.New("media store is nil")
	}

	asset, ok, err := c.store.GetMediaBySHA(ctx, sha256Hex)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", fmt.Errorf("media %s: %w", sha256Hex, db.ErrNotFound)
	}
	if !allowedExtensions[asset.Ext] {
		return nil, "", fmt.Errorf("invalid stored extension %q", asset.Ext)
	}

	p := c.assetPath(sha256Hex, asset.Ext)
	info, err := os.Stat(p)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("media path %q is not a regular file", p)
	}

	if err := c.store.TouchMediaAsset(ctx, sha256Hex); err != nil {
		return nil, "", err
	}
	return &asset, p, nil
}

// Prune removes least-recently-used assets from SQLite and disk until total
// cached bytes are at or below maxBytes.
func (c *Cache) Prune(ctx context.Context) (int, error) {
	if c.dir == "" {
		return 0, errors.New("media cache directory is empty")
	}
	if c.store == nil || c.maxBytes < 0 {
		return 0, nil
	}
	deleted, err := c.store.PruneMediaLRU(ctx, c.maxBytes)
	if err != nil {
		return 0, err
	}

	for _, sha := range deleted {
		if !isSafeCacheName(sha) {
			continue
		}
		for _, ext := range allowedExtList {
			m := c.assetPath(sha, ext)
			if err := os.Remove(m); err != nil && !errors.Is(err, os.ErrNotExist) {
				return len(deleted), fmt.Errorf("remove pruned media %q: %w", m, err)
			}
		}
	}

	return len(deleted), nil
}

func (c *Cache) download(ctx context.Context, targetURL, cookieHeader string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build media request: %w", err)
	}
	req.Header.Set("User-Agent", mediaUA)
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/gif,*/*;q=0.8")
	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fetch media %q: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("fetch media %q: HTTP %d", targetURL, resp.StatusCode)
	}
	if resp.ContentLength > maxAssetBytes {
		return nil, resp.StatusCode, fmt.Errorf("media %q exceeds %d byte limit", targetURL, maxAssetBytes)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read media %q: %w", targetURL, err)
	}
	if int64(len(data)) > maxAssetBytes {
		return nil, resp.StatusCode, fmt.Errorf("media %q exceeds %d byte limit", targetURL, maxAssetBytes)
	}
	if len(data) == 0 {
		return nil, resp.StatusCode, fmt.Errorf("media %q returned empty body", targetURL)
	}

	return data, resp.StatusCode, nil
}

func (c *Cache) writeAtomic(shaHex, ext string, data []byte) error {
	subdir := filepath.Join(c.dir, shaHex[:2])
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		return fmt.Errorf("mkdir media dir %q: %w", subdir, err)
	}

	finalPath := filepath.Join(subdir, shaHex+"."+ext)
	if info, err := os.Stat(finalPath); err == nil && info.Mode().IsRegular() {
		return nil
	}

	tmp, err := os.CreateTemp(subdir, shaHex+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp media file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp media file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp media file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp media file: %w", err)
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename media file: %w", err)
	}
	return nil
}

func (c *Cache) assetPath(shaHex, ext string) string {
	return filepath.Join(c.dir, shaHex[:2], shaHex+"."+ext)
}

func sniffImageType(data []byte) (mimeType, ext string, ok bool) {
	if len(data) == 0 {
		return "", "", false
	}

	head := data
	if len(head) > 512 {
		head = head[:512]
	}

	detected := http.DetectContentType(head)
	switch detected {
	case "image/jpeg":
		return "image/jpeg", "jpg", true
	case "image/png":
		return "image/png", "png", true
	case "image/gif":
		return "image/gif", "gif", true
	case "image/webp":
		return "image/webp", "webp", true
	}

	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp", "webp", true
	}

	if isAVIF(data) {
		return "image/avif", "avif", true
	}

	return "", "", false
}

func isAVIF(data []byte) bool {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return false
	}
	boxSize := int(binary.BigEndian.Uint32(data[0:4]))
	if boxSize < 12 || boxSize > len(data) {
		boxSize = len(data)
	}
	if boxSize > 64 {
		boxSize = 64
	}
	major := string(data[8:12])
	if major == "avif" || major == "avis" {
		return true
	}
	if major != "mif1" && major != "msf1" {
		return false
	}
	for off := 16; off+4 <= boxSize; off += 4 {
		brand := string(data[off : off+4])
		if brand == "avif" || brand == "avis" {
			return true
		}
	}
	return false
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}

func isSafeCacheName(s string) bool {
	if len(s) < 2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}
