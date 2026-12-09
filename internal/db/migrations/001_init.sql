CREATE TABLE IF NOT EXISTS settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS platforms (
    name TEXT PRIMARY KEY,
    enabled INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL DEFAULT 'needs_login',
    last_ok_at TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    cooldown_until TEXT,
    consecutive_errors INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sources (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    platform TEXT NOT NULL REFERENCES platforms(name) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    title TEXT NOT NULL,
    slug TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '',
    search_sort TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    interval_min_sec INTEGER NOT NULL,
    interval_max_sec INTEGER NOT NULL,
    last_polled_at TEXT,
    next_poll_at TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    last_item_count INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(platform, slug)
);

CREATE INDEX IF NOT EXISTS idx_sources_due
    ON sources(enabled, next_poll_at);

CREATE TABLE IF NOT EXISTS posts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    platform TEXT NOT NULL REFERENCES platforms(name) ON DELETE CASCADE,
    remote_id TEXT NOT NULL,
    conversation_id TEXT NOT NULL DEFAULT '',
    in_reply_to_id TEXT NOT NULL DEFAULT '',
    in_reply_to_author TEXT NOT NULL DEFAULT '',
    thread_root_remote_id TEXT NOT NULL DEFAULT '',
    author_handle TEXT NOT NULL,
    author_name TEXT NOT NULL DEFAULT '',
    author_url TEXT NOT NULL DEFAULT '',
    author_avatar_url TEXT NOT NULL DEFAULT '',
    reposted_by_handle TEXT NOT NULL DEFAULT '',
    reposted_by_name TEXT NOT NULL DEFAULT '',
    body_text TEXT NOT NULL DEFAULT '',
    body_html TEXT NOT NULL DEFAULT '',
    permalink TEXT NOT NULL DEFAULT '',
    published_at TEXT NOT NULL,
    captured_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    outbound_urls_json TEXT NOT NULL DEFAULT '[]',
    media_json TEXT NOT NULL DEFAULT '[]',
    quoted_post_json TEXT,
    metrics_json TEXT NOT NULL DEFAULT '{}',
    is_reply INTEGER NOT NULL DEFAULT 0,
    UNIQUE(platform, remote_id)
);

CREATE INDEX IF NOT EXISTS idx_posts_platform_published
    ON posts(platform, published_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_posts_published
    ON posts(published_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_posts_thread
    ON posts(platform, conversation_id, author_handle, published_at ASC, id ASC);

CREATE TABLE IF NOT EXISTS source_posts (
    source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    seen_at TEXT NOT NULL,
    PRIMARY KEY (source_id, post_id)
);

CREATE INDEX IF NOT EXISTS idx_source_posts_post
    ON source_posts(post_id);

CREATE TABLE IF NOT EXISTS resolved_urls (
    short_url TEXT PRIMARY KEY,
    resolved_url TEXT NOT NULL,
    status_code INTEGER NOT NULL DEFAULT 0,
    title TEXT NOT NULL DEFAULT '',
    resolved_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS media_assets (
    sha256 TEXT PRIMARY KEY,
    source_url TEXT NOT NULL,
    ext TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    byte_size INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    last_accessed_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_media_assets_source_url
    ON media_assets(source_url);

CREATE INDEX IF NOT EXISTS idx_media_assets_lru
    ON media_assets(last_accessed_at ASC, sha256 ASC);

CREATE TABLE IF NOT EXISTS system_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    level TEXT NOT NULL,
    platform TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    dedupe_key TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    message TEXT NOT NULL,
    action_url TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_system_events_dedupe
    ON system_events(dedupe_key, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_system_events_created
    ON system_events(created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS capture_samples (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    request_url TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    body TEXT NOT NULL,
    captured_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_capture_samples_source
    ON capture_samples(source_id, captured_at DESC, id DESC);
