package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/obra/feedback/internal/model"
)

const maxCaptureSampleBytes = 512 * 1024

// SourcePatch represents partial updates to a source.
type SourcePatch struct {
	Title          *string
	Target         *string
	SearchSort     *string
	Enabled        *bool
	IntervalMinSec *int
	IntervalMaxSec *int
}

// PostFilter scopes queries such as LatestPostUpdatedAt.
type PostFilter struct {
	Platform string
	SourceID int64
}

// GetSetting reads a key from the settings table.
func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get setting %q: %w", key, err)
	}
	return val, true, nil
}

// SetSetting upserts a key/value pair into the settings table.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	now := formatTime(time.Now().UTC())
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, now); err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// ListPlatforms returns all configured platforms ordered by name.
func (s *Store) ListPlatforms(ctx context.Context) ([]model.Platform, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, enabled, status, last_ok_at, last_error, cooldown_until, consecutive_errors, updated_at
		FROM platforms
		ORDER BY name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list platforms: %w", err)
	}
	defer rows.Close()

	var out []model.Platform
	for rows.Next() {
		p, err := scanPlatform(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate platforms: %w", err)
	}
	return out, nil
}

// GetPlatform returns a single platform by name.
func (s *Store) GetPlatform(ctx context.Context, name string) (model.Platform, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT name, enabled, status, last_ok_at, last_error, cooldown_until, consecutive_errors, updated_at
		FROM platforms
		WHERE name = ?
	`, name)
	p, err := scanPlatform(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Platform{}, fmt.Errorf("platform %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return model.Platform{}, fmt.Errorf("get platform %q: %w", name, err)
	}
	return p, nil
}

// SetPlatformEnabled enables or disables capture for a platform.
func (s *Store) SetPlatformEnabled(ctx context.Context, name string, enabled bool) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE platforms SET enabled = ?, updated_at = ? WHERE name = ?
	`, boolToInt(enabled), formatTime(time.Now().UTC()), name)
	if err != nil {
		return fmt.Errorf("set platform %q enabled: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected for platform %q: %w", name, err)
	}
	if n == 0 {
		return fmt.Errorf("platform %q: %w", name, ErrNotFound)
	}
	return nil
}

// UpdatePlatformStatus updates a platform's health status, error info, cooldown, and success timestamp.
func (s *Store) UpdatePlatformStatus(ctx context.Context, name, status, lastErr string, cooldownUntil *time.Time, markSuccess bool) error {
	now := time.Now().UTC()
	nowStr := formatTime(now)
	cd := formatNullTime(cooldownUntil)

	var res sql.Result
	var err error
	if markSuccess {
		res, err = s.db.ExecContext(ctx, `
			UPDATE platforms
			SET status = ?, last_ok_at = ?, last_error = ?, cooldown_until = ?, consecutive_errors = 0, updated_at = ?
			WHERE name = ?
		`, status, nowStr, lastErr, cd, nowStr, name)
	} else {
		inc := 0
		if status != model.StatusPaused {
			inc = 1
		}
		res, err = s.db.ExecContext(ctx, `
			UPDATE platforms
			SET status = ?, last_error = ?, cooldown_until = ?, consecutive_errors = consecutive_errors + ?, updated_at = ?
			WHERE name = ?
		`, status, lastErr, cd, inc, nowStr, name)
	}
	if err != nil {
		return fmt.Errorf("update platform status %q: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected updating platform %q: %w", name, err)
	}
	if n == 0 {
		return fmt.Errorf("platform %q: %w", name, ErrNotFound)
	}
	return nil
}

// ListSources returns sources, optionally filtered by platform name.
func (s *Store) ListSources(ctx context.Context, platform string) ([]model.Source, error) {
	var rows *sql.Rows
	var err error
	if platform == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, platform, kind, title, slug, target, search_sort, enabled,
			       interval_min_sec, interval_max_sec, last_polled_at, next_poll_at,
			       last_error, last_item_count,
			       (SELECT COUNT(*) FROM source_posts sp WHERE sp.source_id = sources.id) AS stored_item_count,
			       created_at, updated_at
			FROM sources
			ORDER BY platform ASC, id ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, platform, kind, title, slug, target, search_sort, enabled,
			       interval_min_sec, interval_max_sec, last_polled_at, next_poll_at,
			       last_error, last_item_count,
			       (SELECT COUNT(*) FROM source_posts sp WHERE sp.source_id = sources.id) AS stored_item_count,
			       created_at, updated_at
			FROM sources
			WHERE platform = ?
			ORDER BY id ASC
		`, platform)
	}
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()

	var out []model.Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sources: %w", err)
	}
	return out, nil
}

// GetSource retrieves a source by ID.
func (s *Store) GetSource(ctx context.Context, id int64) (model.Source, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, platform, kind, title, slug, target, search_sort, enabled,
		       interval_min_sec, interval_max_sec, last_polled_at, next_poll_at,
		       last_error, last_item_count,
		       (SELECT COUNT(*) FROM source_posts sp WHERE sp.source_id = sources.id) AS stored_item_count,
		       created_at, updated_at
		FROM sources
		WHERE id = ?
	`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Source{}, fmt.Errorf("source %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return model.Source{}, fmt.Errorf("get source %d: %w", id, err)
	}
	return src, nil
}

// GetSourceBySlug retrieves a source by (platform, slug).
func (s *Store) GetSourceBySlug(ctx context.Context, platform, slug string) (model.Source, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, platform, kind, title, slug, target, search_sort, enabled,
		       interval_min_sec, interval_max_sec, last_polled_at, next_poll_at,
		       last_error, last_item_count,
		       (SELECT COUNT(*) FROM source_posts sp WHERE sp.source_id = sources.id) AS stored_item_count,
		       created_at, updated_at
		FROM sources
		WHERE platform = ? AND slug = ?
	`, platform, slug)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Source{}, fmt.Errorf("source %s/%s: %w", platform, slug, ErrNotFound)
	}
	if err != nil {
		return model.Source{}, fmt.Errorf("get source %s/%s: %w", platform, slug, err)
	}
	return src, nil
}

// CreateSource validates and inserts a new source.
func (s *Store) CreateSource(ctx context.Context, src model.Source) (model.Source, error) {
	src.Platform = strings.TrimSpace(src.Platform)
	src.Kind = strings.TrimSpace(src.Kind)
	src.Title = strings.TrimSpace(src.Title)
	src.Slug = strings.TrimSpace(src.Slug)
	src.Target = strings.TrimSpace(src.Target)
	src.SearchSort = strings.TrimSpace(src.SearchSort)

	if src.Platform == "" || src.Kind == "" || src.Title == "" || src.Slug == "" {
		return model.Source{}, errors.New("platform, kind, title, and slug are required")
	}
	if strings.ContainsAny(src.Slug, "/\\?&# \t\r\n") {
		return model.Source{}, fmt.Errorf("invalid source slug %q", src.Slug)
	}
	if src.IntervalMinSec == 0 && src.IntervalMaxSec == 0 {
		src.IntervalMinSec = 900
		src.IntervalMaxSec = 1800
	}
	if src.IntervalMinSec <= 0 || src.IntervalMaxSec < src.IntervalMinSec {
		return model.Source{}, fmt.Errorf("invalid poll interval %d..%d", src.IntervalMinSec, src.IntervalMaxSec)
	}

	nowStr := formatTime(time.Now().UTC())
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO sources (
			platform, kind, title, slug, target, search_sort, enabled,
			interval_min_sec, interval_max_sec, last_polled_at, next_poll_at,
			last_error, last_item_count, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id
	`, src.Platform, src.Kind, src.Title, src.Slug, src.Target, src.SearchSort, boolToInt(src.Enabled),
		src.IntervalMinSec, src.IntervalMaxSec, formatNullTime(src.LastPolledAt), formatNullTime(src.NextPollAt),
		src.LastError, src.LastItemCount, nowStr, nowStr,
	).Scan(&id)
	if err != nil {
		return model.Source{}, fmt.Errorf("create source %s/%s: %w", src.Platform, src.Slug, err)
	}
	return s.GetSource(ctx, id)
}

// UpdateSource applies partial changes to a source.
func (s *Store) UpdateSource(ctx context.Context, id int64, patch SourcePatch) (model.Source, error) {
	cur, err := s.GetSource(ctx, id)
	if err != nil {
		return model.Source{}, err
	}

	if patch.Title != nil {
		cur.Title = strings.TrimSpace(*patch.Title)
	}
	if patch.Target != nil {
		cur.Target = strings.TrimSpace(*patch.Target)
	}
	if patch.SearchSort != nil {
		cur.SearchSort = strings.TrimSpace(*patch.SearchSort)
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}
	if patch.IntervalMinSec != nil {
		cur.IntervalMinSec = *patch.IntervalMinSec
	}
	if patch.IntervalMaxSec != nil {
		cur.IntervalMaxSec = *patch.IntervalMaxSec
	}

	if cur.Title == "" {
		return model.Source{}, errors.New("title cannot be empty")
	}
	if cur.IntervalMinSec <= 0 || cur.IntervalMaxSec < cur.IntervalMinSec {
		return model.Source{}, fmt.Errorf("invalid poll interval %d..%d", cur.IntervalMinSec, cur.IntervalMaxSec)
	}

	nowStr := formatTime(time.Now().UTC())
	if _, err := s.db.ExecContext(ctx, `
		UPDATE sources
		SET title = ?, target = ?, search_sort = ?, enabled = ?, interval_min_sec = ?, interval_max_sec = ?, updated_at = ?
		WHERE id = ?
	`, cur.Title, cur.Target, cur.SearchSort, boolToInt(cur.Enabled), cur.IntervalMinSec, cur.IntervalMaxSec, nowStr, id); err != nil {
		return model.Source{}, fmt.Errorf("update source %d: %w", id, err)
	}
	return s.GetSource(ctx, id)
}

// DeleteSource deletes a source by ID.
func (s *Store) DeleteSource(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sources WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete source %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected deleting source %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("source %d: %w", id, ErrNotFound)
	}
	return nil
}

// DueSources returns enabled sources on enabled, active/cooled-down platforms whose next_poll_at <= now.
func (s *Store) DueSources(ctx context.Context, now time.Time) ([]model.Source, error) {
	nowStr := formatTime(now.UTC())
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.platform, s.kind, s.title, s.slug, s.target, s.search_sort, s.enabled,
		       s.interval_min_sec, s.interval_max_sec, s.last_polled_at, s.next_poll_at,
		       s.last_error, s.last_item_count,
		       (SELECT COUNT(*) FROM source_posts sp WHERE sp.source_id = s.id) AS stored_item_count,
		       s.created_at, s.updated_at
		FROM sources s
		JOIN platforms p ON p.name = s.platform
		WHERE p.enabled = 1
		  AND p.status NOT IN (?, ?)
		  AND (p.status != ? OR p.cooldown_until IS NULL OR p.cooldown_until <= ?)
		  AND s.enabled = 1
		  AND (s.next_poll_at IS NULL OR s.next_poll_at <= ?)
		ORDER BY COALESCE(s.next_poll_at, '') ASC, s.id ASC
	`, model.StatusNeedsLogin, model.StatusPaused, model.StatusRateLimited, nowStr, nowStr)
	if err != nil {
		return nil, fmt.Errorf("due sources: %w", err)
	}
	defer rows.Close()

	var out []model.Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due sources: %w", err)
	}
	return out, nil
}

// RecordSourcePoll updates a source's poll timestamps, error, and item count.
func (s *Store) RecordSourcePoll(ctx context.Context, id int64, polledAt, nextPollAt time.Time, lastErr string, itemCount int) error {
	nowStr := formatTime(time.Now().UTC())
	res, err := s.db.ExecContext(ctx, `
		UPDATE sources
		SET last_polled_at = ?, next_poll_at = ?, last_error = ?, last_item_count = ?, updated_at = ?
		WHERE id = ?
	`, formatTime(polledAt.UTC()), formatTime(nextPollAt.UTC()), lastErr, itemCount, nowStr, id)
	if err != nil {
		return fmt.Errorf("record source poll %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected recording poll %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("source %d: %w", id, ErrNotFound)
	}
	return nil
}

// UpsertPost inserts or updates a normalized post keyed by (platform, remote_id).
func (s *Store) UpsertPost(ctx context.Context, p model.Post) (model.Post, error) {
	if p.Platform == "" || p.RemoteID == "" {
		return model.Post{}, errors.New("post platform and remote_id are required")
	}

	now := time.Now().UTC()
	if p.PublishedAt.IsZero() {
		p.PublishedAt = now
	}
	if p.CapturedAt.IsZero() {
		p.CapturedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}

	outbound := p.OutboundURLs
	if outbound == nil {
		outbound = []model.OutboundURL{}
	}
	outboundJSON, err := json.Marshal(outbound)
	if err != nil {
		return model.Post{}, fmt.Errorf("marshal outbound_urls: %w", err)
	}

	media := p.Media
	if media == nil {
		media = []model.MediaRef{}
	}
	mediaJSON, err := json.Marshal(media)
	if err != nil {
		return model.Post{}, fmt.Errorf("marshal media: %w", err)
	}

	var quotedJSON sql.NullString
	if p.QuotedPost != nil {
		b, err := json.Marshal(p.QuotedPost)
		if err != nil {
			return model.Post{}, fmt.Errorf("marshal quoted_post: %w", err)
		}
		quotedJSON = sql.NullString{String: string(b), Valid: true}
	}

	metricsJSON, err := json.Marshal(p.Metrics)
	if err != nil {
		return model.Post{}, fmt.Errorf("marshal metrics: %w", err)
	}

	var id int64
	var capturedStr, updatedStr string
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO posts (
			platform, remote_id, conversation_id, in_reply_to_id, in_reply_to_author, thread_root_remote_id,
			author_handle, author_name, author_url, author_avatar_url,
			reposted_by_handle, reposted_by_name, body_text, body_html, permalink,
			published_at, captured_at, updated_at,
			outbound_urls_json, media_json, quoted_post_json, metrics_json, is_reply
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(platform, remote_id) DO UPDATE SET
			conversation_id = excluded.conversation_id,
			in_reply_to_id = excluded.in_reply_to_id,
			in_reply_to_author = excluded.in_reply_to_author,
			thread_root_remote_id = excluded.thread_root_remote_id,
			author_handle = excluded.author_handle,
			author_name = excluded.author_name,
			author_url = excluded.author_url,
			author_avatar_url = excluded.author_avatar_url,
			reposted_by_handle = excluded.reposted_by_handle,
			reposted_by_name = excluded.reposted_by_name,
			body_text = excluded.body_text,
			body_html = excluded.body_html,
			permalink = excluded.permalink,
			published_at = excluded.published_at,
			updated_at = excluded.updated_at,
			outbound_urls_json = excluded.outbound_urls_json,
			media_json = excluded.media_json,
			quoted_post_json = excluded.quoted_post_json,
			metrics_json = excluded.metrics_json,
			is_reply = excluded.is_reply
		RETURNING id, captured_at, updated_at
	`, p.Platform, p.RemoteID, p.ConversationID, p.InReplyToID, p.InReplyToAuthor, p.ThreadRootRemoteID,
		p.AuthorHandle, p.AuthorName, p.AuthorURL, p.AuthorAvatarURL,
		p.RepostedByHandle, p.RepostedByName, p.BodyText, p.BodyHTML, p.Permalink,
		formatTime(p.PublishedAt), formatTime(p.CapturedAt), formatTime(p.UpdatedAt),
		string(outboundJSON), string(mediaJSON), quotedJSON, string(metricsJSON), boolToInt(p.IsReply),
	).Scan(&id, &capturedStr, &updatedStr)
	if err != nil {
		return model.Post{}, fmt.Errorf("upsert post %s/%s: %w", p.Platform, p.RemoteID, err)
	}

	p.ID = id
	if t, err := parseTime(capturedStr); err == nil {
		p.CapturedAt = t
	}
	if t, err := parseTime(updatedStr); err == nil {
		p.UpdatedAt = t
	}
	return p, nil
}

// LinkSourcePost records that a post was observed in a given source.
func (s *Store) LinkSourcePost(ctx context.Context, sourceID, postID int64, seenAt time.Time) error {
	if seenAt.IsZero() {
		seenAt = time.Now().UTC()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO source_posts (source_id, post_id, seen_at)
		VALUES (?, ?, ?)
		ON CONFLICT(source_id, post_id) DO NOTHING
	`, sourceID, postID, formatTime(seenAt.UTC())); err != nil {
		return fmt.Errorf("link source %d post %d: %w", sourceID, postID, err)
	}
	return nil
}

// ListPostsBySource lists posts observed in a source, newest published first.
func (s *Store) ListPostsBySource(ctx context.Context, sourceID int64, limit int) ([]model.Post, error) {
	limit = normalizeLimit(limit, 100)
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.platform, p.remote_id, p.conversation_id, p.in_reply_to_id, p.in_reply_to_author, p.thread_root_remote_id,
		       p.author_handle, p.author_name, p.author_url, p.author_avatar_url,
		       p.reposted_by_handle, p.reposted_by_name, p.body_text, p.body_html, p.permalink,
		       p.published_at, p.captured_at, p.updated_at,
		       p.outbound_urls_json, p.media_json, p.quoted_post_json, p.metrics_json, p.is_reply
		FROM posts p
		JOIN source_posts sp ON sp.post_id = p.id
		WHERE sp.source_id = ?
		ORDER BY p.published_at DESC, p.id DESC
		LIMIT ?
	`, sourceID, limit)
	if err != nil {
		return nil, fmt.Errorf("list posts by source %d: %w", sourceID, err)
	}
	return scanPosts(rows)
}

// ListPostsByPlatform lists posts for a platform, newest published first.
func (s *Store) ListPostsByPlatform(ctx context.Context, platform string, limit int) ([]model.Post, error) {
	limit = normalizeLimit(limit, 100)
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.platform, p.remote_id, p.conversation_id, p.in_reply_to_id, p.in_reply_to_author, p.thread_root_remote_id,
		       p.author_handle, p.author_name, p.author_url, p.author_avatar_url,
		       p.reposted_by_handle, p.reposted_by_name, p.body_text, p.body_html, p.permalink,
		       p.published_at, p.captured_at, p.updated_at,
		       p.outbound_urls_json, p.media_json, p.quoted_post_json, p.metrics_json, p.is_reply
		FROM posts p
		WHERE p.platform = ?
		  AND EXISTS (
			SELECT 1
			FROM source_posts sp
			JOIN sources s ON s.id = sp.source_id
			JOIN platforms pl ON pl.name = s.platform
			WHERE sp.post_id = p.id
			  AND s.enabled = 1
			  AND pl.enabled = 1
		  )
		ORDER BY p.published_at DESC, p.id DESC
		LIMIT ?
	`, platform, limit)
	if err != nil {
		return nil, fmt.Errorf("list posts by platform %q: %w", platform, err)
	}
	return scanPosts(rows)
}

// ListAllPosts lists posts across all platforms, newest published first.
func (s *Store) ListAllPosts(ctx context.Context, limit int) ([]model.Post, error) {
	limit = normalizeLimit(limit, 100)
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.platform, p.remote_id, p.conversation_id, p.in_reply_to_id, p.in_reply_to_author, p.thread_root_remote_id,
		       p.author_handle, p.author_name, p.author_url, p.author_avatar_url,
		       p.reposted_by_handle, p.reposted_by_name, p.body_text, p.body_html, p.permalink,
		       p.published_at, p.captured_at, p.updated_at,
		       p.outbound_urls_json, p.media_json, p.quoted_post_json, p.metrics_json, p.is_reply
		FROM posts p
		WHERE EXISTS (
			SELECT 1
			FROM source_posts sp
			JOIN sources s ON s.id = sp.source_id
			JOIN platforms pl ON pl.name = s.platform
			WHERE sp.post_id = p.id
			  AND s.enabled = 1
			  AND pl.enabled = 1
		  )
		ORDER BY p.published_at DESC, p.id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list all posts: %w", err)
	}
	return scanPosts(rows)
}

// ListThreadParts returns all posts by authorHandle within conversationID on platform, ordered chronologically.
func (s *Store) ListThreadParts(ctx context.Context, platform, conversationID, authorHandle string) ([]model.Post, error) {
	if conversationID == "" || authorHandle == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, platform, remote_id, conversation_id, in_reply_to_id, in_reply_to_author, thread_root_remote_id,
		       author_handle, author_name, author_url, author_avatar_url,
		       reposted_by_handle, reposted_by_name, body_text, body_html, permalink,
		       published_at, captured_at, updated_at,
		       outbound_urls_json, media_json, quoted_post_json, metrics_json, is_reply
		FROM posts
		WHERE platform = ? AND conversation_id = ? AND author_handle = ?
		ORDER BY published_at ASC, id ASC
	`, platform, conversationID, authorHandle)
	if err != nil {
		return nil, fmt.Errorf("list thread parts %s/%s/%s: %w", platform, conversationID, authorHandle, err)
	}
	return scanPosts(rows)
}

// LatestPostUpdatedAt returns the newest updated_at timestamp matching filter, or zero time when empty.
func (s *Store) LatestPostUpdatedAt(ctx context.Context, filter PostFilter) (time.Time, error) {
	var maxStr sql.NullString
	var err error
	switch {
	case filter.SourceID > 0:
		err = s.db.QueryRowContext(ctx, `
			SELECT MAX(p.updated_at)
			FROM posts p
			JOIN source_posts sp ON sp.post_id = p.id
			WHERE sp.source_id = ?
		`, filter.SourceID).Scan(&maxStr)
	case filter.Platform != "":
		err = s.db.QueryRowContext(ctx, `
			SELECT MAX(updated_at) FROM posts WHERE platform = ?
		`, filter.Platform).Scan(&maxStr)
	default:
		err = s.db.QueryRowContext(ctx, `
			SELECT MAX(updated_at) FROM posts
		`).Scan(&maxStr)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("latest post updated_at: %w", err)
	}
	if !maxStr.Valid || maxStr.String == "" {
		return time.Time{}, nil
	}
	t, err := parseTime(maxStr.String)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse latest updated_at %q: %w", maxStr.String, err)
	}
	return t, nil
}

// CountPosts returns the total persisted posts matching filter (using the same visibility rules as ListPosts* queries).
func (s *Store) CountPosts(ctx context.Context, filter PostFilter) (int, error) {
	var count int
	var err error
	switch {
	case filter.SourceID > 0:
		err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM source_posts WHERE source_id = ?
		`, filter.SourceID).Scan(&count)
	case filter.Platform != "":
		err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM posts p
			WHERE p.platform = ?
			  AND EXISTS (
				SELECT 1
				FROM source_posts sp
				JOIN sources s ON s.id = sp.source_id
				JOIN platforms pl ON pl.name = s.platform
				WHERE sp.post_id = p.id
				  AND s.enabled = 1
				  AND pl.enabled = 1
			  )
		`, filter.Platform).Scan(&count)
	default:
		err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM posts p
			WHERE EXISTS (
				SELECT 1
				FROM source_posts sp
				JOIN sources s ON s.id = sp.source_id
				JOIN platforms pl ON pl.name = s.platform
				WHERE sp.post_id = p.id
				  AND s.enabled = 1
				  AND pl.enabled = 1
			)
		`).Scan(&count)
	}
	if err != nil {
		return 0, fmt.Errorf("count posts: %w", err)
	}
	return count, nil
}

// CountSystemEvents returns the total number of stored system events.
func (s *Store) CountSystemEvents(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM system_events`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count system events: %w", err)
	}
	return count, nil
}

// GetResolvedURL looks up a cached unshortened URL if it is newer than maxAge.
func (s *Store) GetResolvedURL(ctx context.Context, shortURL string, maxAge time.Duration) (model.ResolvedURL, bool, error) {
	var r model.ResolvedURL
	var resolvedStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT short_url, resolved_url, status_code, title, resolved_at
		FROM resolved_urls
		WHERE short_url = ?
	`, shortURL).Scan(&r.ShortURL, &r.ResolvedURL, &r.StatusCode, &r.Title, &resolvedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ResolvedURL{}, false, nil
	}
	if err != nil {
		return model.ResolvedURL{}, false, fmt.Errorf("get resolved url %q: %w", shortURL, err)
	}
	t, err := parseTime(resolvedStr)
	if err != nil {
		return model.ResolvedURL{}, false, fmt.Errorf("parse resolved_at %q: %w", resolvedStr, err)
	}
	r.ResolvedAt = t
	if maxAge > 0 && time.Since(r.ResolvedAt) > maxAge {
		return model.ResolvedURL{}, false, nil
	}
	return r, true, nil
}

// SaveResolvedURL upserts an unshortened URL entry.
func (s *Store) SaveResolvedURL(ctx context.Context, r model.ResolvedURL) error {
	if r.ResolvedAt.IsZero() {
		r.ResolvedAt = time.Now().UTC()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO resolved_urls (short_url, resolved_url, status_code, title, resolved_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(short_url) DO UPDATE SET
			resolved_url = excluded.resolved_url,
			status_code = excluded.status_code,
			title = excluded.title,
			resolved_at = excluded.resolved_at
	`, r.ShortURL, r.ResolvedURL, r.StatusCode, r.Title, formatTime(r.ResolvedAt)); err != nil {
		return fmt.Errorf("save resolved url %q: %w", r.ShortURL, err)
	}
	return nil
}

// GetMediaBySourceURL finds cached media metadata by original source URL.
func (s *Store) GetMediaBySourceURL(ctx context.Context, sourceURL string) (model.MediaAsset, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT sha256, source_url, ext, mime_type, byte_size, created_at, last_accessed_at
		FROM media_assets
		WHERE source_url = ?
		ORDER BY last_accessed_at DESC
		LIMIT 1
	`, sourceURL)
	return scanMediaAsset(row)
}

// GetMediaBySHA finds cached media metadata by SHA-256 hex digest.
func (s *Store) GetMediaBySHA(ctx context.Context, sha string) (model.MediaAsset, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT sha256, source_url, ext, mime_type, byte_size, created_at, last_accessed_at
		FROM media_assets
		WHERE sha256 = ?
	`, sha)
	return scanMediaAsset(row)
}

// SaveMediaAsset inserts or updates cached media metadata.
func (s *Store) SaveMediaAsset(ctx context.Context, a model.MediaAsset) error {
	now := time.Now().UTC()
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.LastAccessedAt.IsZero() {
		a.LastAccessedAt = now
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO media_assets (sha256, source_url, ext, mime_type, byte_size, created_at, last_accessed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO UPDATE SET
			source_url = excluded.source_url,
			ext = excluded.ext,
			mime_type = excluded.mime_type,
			byte_size = excluded.byte_size,
			last_accessed_at = excluded.last_accessed_at
	`, a.SHA256, a.SourceURL, a.Ext, a.MIMEType, a.ByteSize, formatTime(a.CreatedAt), formatTime(a.LastAccessedAt)); err != nil {
		return fmt.Errorf("save media asset %q: %w", a.SHA256, err)
	}
	return nil
}

// TouchMediaAsset updates last_accessed_at for a cached media asset.
func (s *Store) TouchMediaAsset(ctx context.Context, sha string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE media_assets SET last_accessed_at = ? WHERE sha256 = ?
	`, formatTime(time.Now().UTC()), sha); err != nil {
		return fmt.Errorf("touch media asset %q: %w", sha, err)
	}
	return nil
}

// PruneMediaLRU deletes least-recently-accessed media rows until total bytes <= maxBytes and returns deleted sha256s.
func (s *Store) PruneMediaLRU(ctx context.Context, maxBytes int64) ([]string, error) {
	if maxBytes < 0 {
		return nil, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin prune media tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(byte_size), 0) FROM media_assets`).Scan(&total); err != nil {
		return nil, fmt.Errorf("sum media bytes: %w", err)
	}
	if total <= maxBytes {
		return nil, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT sha256, byte_size
		FROM media_assets
		ORDER BY last_accessed_at ASC, sha256 ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query media lru: %w", err)
	}

	var toDelete []string
	for rows.Next() && total > maxBytes {
		var sha string
		var sz int64
		if err := rows.Scan(&sha, &sz); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan media lru: %w", err)
		}
		toDelete = append(toDelete, sha)
		total -= sz
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate media lru: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close media lru rows: %w", err)
	}

	for _, sha := range toDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE sha256 = ?`, sha); err != nil {
			return nil, fmt.Errorf("delete media asset %q: %w", sha, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit prune media tx: %w", err)
	}
	return toDelete, nil
}

// RecordSystemEvent inserts a system event, deduplicating matching DedupeKey within 24 hours.
// Returns (true, nil) if recorded or (false, nil) if skipped as a duplicate.
func (s *Store) RecordSystemEvent(ctx context.Context, ev model.SystemEvent) (bool, error) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if ev.Level == "" {
		ev.Level = "info"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin system event tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if ev.DedupeKey != "" {
		cutoff := formatTime(ev.CreatedAt.UTC().Add(-24 * time.Hour))
		var existing int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM system_events WHERE dedupe_key = ? AND created_at >= ?
		`, ev.DedupeKey, cutoff).Scan(&existing); err != nil {
			return false, fmt.Errorf("check system event dedupe: %w", err)
		}
		if existing > 0 {
			return false, nil
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO system_events (level, platform, kind, dedupe_key, title, message, action_url, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, ev.Level, ev.Platform, ev.Kind, ev.DedupeKey, ev.Title, ev.Message, ev.ActionURL, formatTime(ev.CreatedAt)); err != nil {
		return false, fmt.Errorf("insert system event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit system event tx: %w", err)
	}
	return true, nil
}

// ListSystemEvents returns newest system events first.
func (s *Store) ListSystemEvents(ctx context.Context, limit int) ([]model.SystemEvent, error) {
	limit = normalizeLimit(limit, 100)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, level, platform, kind, dedupe_key, title, message, action_url, created_at
		FROM system_events
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list system events: %w", err)
	}
	defer rows.Close()

	var out []model.SystemEvent
	for rows.Next() {
		var ev model.SystemEvent
		var createdStr string
		if err := rows.Scan(&ev.ID, &ev.Level, &ev.Platform, &ev.Kind, &ev.DedupeKey, &ev.Title, &ev.Message, &ev.ActionURL, &createdStr); err != nil {
			return nil, fmt.Errorf("scan system event: %w", err)
		}
		t, err := parseTime(createdStr)
		if err != nil {
			return nil, fmt.Errorf("parse system event time %q: %w", createdStr, err)
		}
		ev.CreatedAt = t
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate system events: %w", err)
	}
	return out, nil
}

// SaveCaptureSample stores a raw response sample truncated to 512KB and keeps only the latest 3 samples per source.
func (s *Store) SaveCaptureSample(ctx context.Context, sourceID int64, reqURL string, statusCode int, body string) error {
	body = truncateUTF8Bytes(body, maxCaptureSampleBytes)
	nowStr := formatTime(time.Now().UTC())

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin capture sample tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO capture_samples (source_id, request_url, status_code, body, captured_at)
		VALUES (?, ?, ?, ?, ?)
	`, sourceID, reqURL, statusCode, body, nowStr); err != nil {
		return fmt.Errorf("insert capture sample: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM capture_samples
		WHERE source_id = ?
		  AND id NOT IN (
			SELECT id FROM capture_samples
			WHERE source_id = ?
			ORDER BY captured_at DESC, id DESC
			LIMIT 3
		  )
	`, sourceID, sourceID); err != nil {
		return fmt.Errorf("trim capture samples: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit capture sample tx: %w", err)
	}
	return nil
}

// ListCaptureSamples returns recent capture samples, filtered by sourceID when > 0.
func (s *Store) ListCaptureSamples(ctx context.Context, sourceID int64) ([]model.CaptureSample, error) {
	var rows *sql.Rows
	var err error
	if sourceID > 0 {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, source_id, request_url, status_code, body, captured_at
			FROM capture_samples
			WHERE source_id = ?
			ORDER BY captured_at DESC, id DESC
		`, sourceID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, source_id, request_url, status_code, body, captured_at
			FROM capture_samples
			ORDER BY captured_at DESC, id DESC
			LIMIT 50
		`)
	}
	if err != nil {
		return nil, fmt.Errorf("list capture samples: %w", err)
	}
	defer rows.Close()

	var out []model.CaptureSample
	for rows.Next() {
		var cs model.CaptureSample
		var capturedStr string
		if err := rows.Scan(&cs.ID, &cs.SourceID, &cs.RequestURL, &cs.StatusCode, &cs.Body, &capturedStr); err != nil {
			return nil, fmt.Errorf("scan capture sample: %w", err)
		}
		t, err := parseTime(capturedStr)
		if err != nil {
			return nil, fmt.Errorf("parse capture sample time %q: %w", capturedStr, err)
		}
		cs.CapturedAt = t
		out = append(out, cs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate capture samples: %w", err)
	}
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPlatform(row rowScanner) (model.Platform, error) {
	var p model.Platform
	var enabled int
	var lastOK, cooldown sql.NullString
	var updatedStr string
	if err := row.Scan(&p.Name, &enabled, &p.Status, &lastOK, &p.LastError, &cooldown, &p.ConsecutiveErrors, &updatedStr); err != nil {
		return model.Platform{}, err
	}
	p.Enabled = enabled != 0
	var err error
	if p.LastOKAt, err = parseNullTime(lastOK); err != nil {
		return model.Platform{}, err
	}
	if p.CooldownUntil, err = parseNullTime(cooldown); err != nil {
		return model.Platform{}, err
	}
	if p.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return model.Platform{}, err
	}
	return p, nil
}

func scanSource(row rowScanner) (model.Source, error) {
	var src model.Source
	var enabled int
	var lastPolled, nextPoll sql.NullString
	var createdStr, updatedStr string
	if err := row.Scan(
		&src.ID, &src.Platform, &src.Kind, &src.Title, &src.Slug, &src.Target, &src.SearchSort, &enabled,
		&src.IntervalMinSec, &src.IntervalMaxSec, &lastPolled, &nextPoll,
		&src.LastError, &src.LastItemCount, &src.StoredItemCount, &createdStr, &updatedStr,
	); err != nil {
		return model.Source{}, err
	}
	src.Enabled = enabled != 0
	var err error
	if src.LastPolledAt, err = parseNullTime(lastPolled); err != nil {
		return model.Source{}, err
	}
	if src.NextPollAt, err = parseNullTime(nextPoll); err != nil {
		return model.Source{}, err
	}
	if src.CreatedAt, err = parseTime(createdStr); err != nil {
		return model.Source{}, err
	}
	if src.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return model.Source{}, err
	}
	return src, nil
}

func scanPosts(rows *sql.Rows) ([]model.Post, error) {
	defer rows.Close()
	var out []model.Post
	for rows.Next() {
		var p model.Post
		var pubStr, capStr, updStr string
		var outboundJSON, mediaJSON, metricsJSON string
		var quotedJSON sql.NullString
		var isReply int
		if err := rows.Scan(
			&p.ID, &p.Platform, &p.RemoteID, &p.ConversationID, &p.InReplyToID, &p.InReplyToAuthor, &p.ThreadRootRemoteID,
			&p.AuthorHandle, &p.AuthorName, &p.AuthorURL, &p.AuthorAvatarURL,
			&p.RepostedByHandle, &p.RepostedByName, &p.BodyText, &p.BodyHTML, &p.Permalink,
			&pubStr, &capStr, &updStr,
			&outboundJSON, &mediaJSON, &quotedJSON, &metricsJSON, &isReply,
		); err != nil {
			return nil, fmt.Errorf("scan post: %w", err)
		}
		var err error
		if p.PublishedAt, err = parseTime(pubStr); err != nil {
			return nil, err
		}
		if p.CapturedAt, err = parseTime(capStr); err != nil {
			return nil, err
		}
		if p.UpdatedAt, err = parseTime(updStr); err != nil {
			return nil, err
		}
		if outboundJSON != "" {
			if err := json.Unmarshal([]byte(outboundJSON), &p.OutboundURLs); err != nil {
				return nil, fmt.Errorf("unmarshal outbound_urls for post %d: %w", p.ID, err)
			}
		}
		if mediaJSON != "" {
			if err := json.Unmarshal([]byte(mediaJSON), &p.Media); err != nil {
				return nil, fmt.Errorf("unmarshal media for post %d: %w", p.ID, err)
			}
		}
		if quotedJSON.Valid && quotedJSON.String != "" {
			var qp model.QuotedPost
			if err := json.Unmarshal([]byte(quotedJSON.String), &qp); err != nil {
				return nil, fmt.Errorf("unmarshal quoted_post for post %d: %w", p.ID, err)
			}
			p.QuotedPost = &qp
		}
		if metricsJSON != "" {
			if err := json.Unmarshal([]byte(metricsJSON), &p.Metrics); err != nil {
				return nil, fmt.Errorf("unmarshal metrics for post %d: %w", p.ID, err)
			}
		}
		p.IsReply = isReply != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate posts: %w", err)
	}
	return out, nil
}

func scanMediaAsset(row rowScanner) (model.MediaAsset, bool, error) {
	var a model.MediaAsset
	var createdStr, accessedStr string
	err := row.Scan(&a.SHA256, &a.SourceURL, &a.Ext, &a.MIMEType, &a.ByteSize, &createdStr, &accessedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MediaAsset{}, false, nil
	}
	if err != nil {
		return model.MediaAsset{}, false, fmt.Errorf("scan media asset: %w", err)
	}
	if a.CreatedAt, err = parseTime(createdStr); err != nil {
		return model.MediaAsset{}, false, err
	}
	if a.LastAccessedAt, err = parseTime(accessedStr); err != nil {
		return model.MediaAsset{}, false, err
	}
	return a, true, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func normalizeLimit(limit, def int) int {
	if limit <= 0 {
		return def
	}
	return limit
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.ToValidUTF8(s[:n], "")
}
