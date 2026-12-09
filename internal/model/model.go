package model

import "time"

// Platform names.
const (
	PlatformX        = "x"
	PlatformThreads  = "threads"
	PlatformLinkedIn = "linkedin"
)

// Platform statuses.
const (
	StatusActive      = "active"
	StatusNeedsLogin  = "needs_login"
	StatusRateLimited = "rate_limited"
	StatusPaused      = "paused"
)

// Source kinds.
const (
	KindFollowing = "following"
	KindMentions  = "mentions"
	KindReplies   = "replies"
	KindBookmarks = "bookmarks"
	KindList      = "list"
	KindProfile   = "profile"
	KindSearch    = "search"
)

// Platform represents a supported social platform and its capture health state.
type Platform struct {
	Name              string     `json:"name"`
	Enabled           bool       `json:"enabled"`
	Status            string     `json:"status"`
	LastOKAt          *time.Time `json:"last_ok_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	CooldownUntil     *time.Time `json:"cooldown_until,omitempty"`
	ConsecutiveErrors int        `json:"consecutive_errors"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// Source represents a configured feed, profile, list, or saved search on a platform.
type Source struct {
	ID              int64      `json:"id"`
	Platform        string     `json:"platform"`
	Kind            string     `json:"kind"`
	Title           string     `json:"title"`
	Slug            string     `json:"slug"`
	Target          string     `json:"target"`
	SearchSort      string     `json:"search_sort,omitempty"`
	Enabled         bool       `json:"enabled"`
	IntervalMinSec  int        `json:"interval_min_sec"`
	IntervalMaxSec  int        `json:"interval_max_sec"`
	LastPolledAt    *time.Time `json:"last_polled_at,omitempty"`
	NextPollAt      *time.Time `json:"next_poll_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	LastItemCount   int        `json:"last_item_count"`
	StoredItemCount int        `json:"stored_item_count"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// QuotedPost represents an embedded/quoted social post inside a post.
type QuotedPost struct {
	RemoteID     string        `json:"remote_id,omitempty"`
	AuthorHandle string        `json:"author_handle,omitempty"`
	AuthorName   string        `json:"author_name,omitempty"`
	AuthorURL    string        `json:"author_url,omitempty"`
	BodyText     string        `json:"body_text,omitempty"`
	Permalink    string        `json:"permalink,omitempty"`
	PublishedAt  *time.Time    `json:"published_at,omitempty"`
	Media        []MediaRef    `json:"media,omitempty"`
	OutboundURLs []OutboundURL `json:"outbound_urls,omitempty"`
}

// MediaRef describes an attached image or video poster frame.
type MediaRef struct {
	Kind        string `json:"kind"`
	SourceURL   string `json:"source_url"`
	AltText     string `json:"alt_text,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	LocalSHA256 string `json:"local_sha256,omitempty"`
	LocalExt    string `json:"local_ext,omitempty"`
	MIMEType    string `json:"mime_type,omitempty"`
	ByteSize    int64  `json:"byte_size,omitempty"`
}

// OutboundURL describes a link shared in a post along with its resolved canonical target.
type OutboundURL struct {
	RawURL      string `json:"raw_url"`
	ResolvedURL string `json:"resolved_url"`
	DisplayURL  string `json:"display_url,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// PostMetrics records engagement counts reported by the platform.
type PostMetrics struct {
	Replies   int   `json:"replies,omitempty"`
	Reposts   int   `json:"reposts,omitempty"`
	Likes     int   `json:"likes,omitempty"`
	Quotes    int   `json:"quotes,omitempty"`
	Views     int64 `json:"views,omitempty"`
	Bookmarks int   `json:"bookmarks,omitempty"`
}

// CapturedPost is the raw adapter output before DB upsert and enrichment.
type CapturedPost struct {
	Platform           string        `json:"platform"`
	RemoteID           string        `json:"remote_id"`
	ConversationID     string        `json:"conversation_id,omitempty"`
	InReplyToID        string        `json:"in_reply_to_id,omitempty"`
	InReplyToAuthor    string        `json:"in_reply_to_author,omitempty"`
	ThreadRootRemoteID string        `json:"thread_root_remote_id,omitempty"`
	AuthorHandle       string        `json:"author_handle"`
	AuthorName         string        `json:"author_name"`
	AuthorURL          string        `json:"author_url,omitempty"`
	AuthorAvatarURL    string        `json:"author_avatar_url,omitempty"`
	RepostedByHandle   string        `json:"reposted_by_handle,omitempty"`
	RepostedByName     string        `json:"reposted_by_name,omitempty"`
	BodyText           string        `json:"body_text"`
	BodyHTML           string        `json:"body_html,omitempty"`
	Permalink          string        `json:"permalink"`
	PublishedAt        time.Time     `json:"published_at"`
	OutboundURLs       []OutboundURL `json:"outbound_urls,omitempty"`
	Media              []MediaRef    `json:"media,omitempty"`
	QuotedPost         *QuotedPost   `json:"quoted_post,omitempty"`
	Metrics            PostMetrics   `json:"metrics,omitempty"`
	IsNoteTweet        bool          `json:"is_note_tweet,omitempty"`
	IsReply            bool          `json:"is_reply,omitempty"`
	RawJSON            string        `json:"raw_json,omitempty"`
}

// Post represents a normalized, persisted social post.
type Post struct {
	ID                 int64         `json:"id"`
	Platform           string        `json:"platform"`
	RemoteID           string        `json:"remote_id"`
	ConversationID     string        `json:"conversation_id,omitempty"`
	InReplyToID        string        `json:"in_reply_to_id,omitempty"`
	InReplyToAuthor    string        `json:"in_reply_to_author,omitempty"`
	ThreadRootRemoteID string        `json:"thread_root_remote_id,omitempty"`
	AuthorHandle       string        `json:"author_handle"`
	AuthorName         string        `json:"author_name"`
	AuthorURL          string        `json:"author_url,omitempty"`
	AuthorAvatarURL    string        `json:"author_avatar_url,omitempty"`
	RepostedByHandle   string        `json:"reposted_by_handle,omitempty"`
	RepostedByName     string        `json:"reposted_by_name,omitempty"`
	BodyText           string        `json:"body_text"`
	BodyHTML           string        `json:"body_html,omitempty"`
	Permalink          string        `json:"permalink"`
	PublishedAt        time.Time     `json:"published_at"`
	CapturedAt         time.Time     `json:"captured_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
	OutboundURLs       []OutboundURL `json:"outbound_urls,omitempty"`
	Media              []MediaRef    `json:"media,omitempty"`
	QuotedPost         *QuotedPost   `json:"quoted_post,omitempty"`
	Metrics            PostMetrics   `json:"metrics,omitempty"`
	IsReply            bool          `json:"is_reply,omitempty"`
}

// ResolvedURL caches an unshortened outbound URL.
type ResolvedURL struct {
	ShortURL    string    `json:"short_url"`
	ResolvedURL string    `json:"resolved_url"`
	StatusCode  int       `json:"status_code"`
	Title       string    `json:"title,omitempty"`
	ResolvedAt  time.Time `json:"resolved_at"`
}

// MediaAsset records a locally cached media file metadata entry.
type MediaAsset struct {
	SHA256         string    `json:"sha256"`
	SourceURL      string    `json:"source_url"`
	Ext            string    `json:"ext"`
	MIMEType       string    `json:"mime_type"`
	ByteSize       int64     `json:"byte_size"`
	CreatedAt      time.Time `json:"created_at"`
	LastAccessedAt time.Time `json:"last_accessed_at"`
}

// SystemEvent represents a status or diagnostic alert emitted to status.atom and /debug.
type SystemEvent struct {
	ID        int64     `json:"id"`
	Level     string    `json:"level"`
	Platform  string    `json:"platform,omitempty"`
	Kind      string    `json:"kind"`
	DedupeKey string    `json:"dedupe_key,omitempty"`
	Title     string    `json:"title"`
	Message   string    `json:"message"`
	ActionURL string    `json:"action_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// CaptureSample holds a recent raw JSON payload captured for debugging.
type CaptureSample struct {
	ID         int64     `json:"id"`
	SourceID   int64     `json:"source_id"`
	RequestURL string    `json:"request_url"`
	StatusCode int       `json:"status_code"`
	Body       string    `json:"body"`
	CapturedAt time.Time `json:"captured_at"`
}

// HealthStatus describes the public /api/health JSON payload.
type HealthStatus struct {
	Status           string `json:"status"`
	Version          string `json:"version"`
	DBOK             bool   `json:"db_ok"`
	ChromeOK         bool   `json:"chrome_ok"`
	ActiveVNCClients int64  `json:"active_vnc_clients"`
	Paused           bool   `json:"paused"`
}
