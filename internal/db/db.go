package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/obra/feedback/internal/model"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrNotFound is returned when a requested entity does not exist.
var ErrNotFound = errors.New("not found")

// Store manages Feedback's SQLite persistence.
type Store struct {
	db *sql.DB
}

// Open opens or initializes the SQLite database at path, runs migrations, and seeds initial state.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("db path cannot be empty")
	}

	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %q: %w", dir, err)
		}
	}

	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	st := &Store{db: sqlDB}
	if err := st.configurePragmas(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := st.migrate(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := st.seedFirstBoot(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}

	return st, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) configurePragmas(ctx context.Context) error {
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA synchronous = NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("exec %q: %w", p, err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, name := range files {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, name).Scan(&count); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if count > 0 {
			continue
		}

		sqlBytes, err := fs.ReadFile(migrationsFS, "migrations/"+name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, formatTime(time.Now().UTC())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) seedFirstBoot(ctx context.Context) error {
	nowStr := formatTime(time.Now().UTC())

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	platforms := []struct {
		name    string
		enabled int
	}{
		{name: model.PlatformX, enabled: 1},
		{name: model.PlatformThreads, enabled: 1},
		{name: model.PlatformLinkedIn, enabled: 0},
	}
	for _, p := range platforms {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO platforms (name, enabled, status, updated_at)
			VALUES (?, ?, ?, ?)
		`, p.name, p.enabled, model.StatusNeedsLogin, nowStr); err != nil {
			return fmt.Errorf("seed platform %s: %w", p.name, err)
		}
	}

	var seeded string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'starter_sources_seeded'`).Scan(&seeded)
	if errors.Is(err, sql.ErrNoRows) || seeded == "" {
		starter := []struct {
			platform string
			kind     string
			title    string
			slug     string
			minSec   int
			maxSec   int
		}{
			{model.PlatformX, model.KindFollowing, "X Following", "following", 480, 900},
			{model.PlatformX, model.KindMentions, "X Mentions", "mentions", 480, 900},
			{model.PlatformX, model.KindBookmarks, "X Bookmarks", "bookmarks", 480, 900},
			{model.PlatformThreads, model.KindFollowing, "Threads Following", "following", 600, 1200},
			{model.PlatformThreads, model.KindMentions, "Threads Mentions", "mentions", 600, 1200},
			{model.PlatformLinkedIn, model.KindFollowing, "LinkedIn Recent", "following", 1500, 2700},
			{model.PlatformLinkedIn, model.KindMentions, "LinkedIn Mentions", "mentions", 2100, 3600},
		}
		for _, src := range starter {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO sources (platform, kind, title, slug, target, search_sort, enabled, interval_min_sec, interval_max_sec, created_at, updated_at)
				VALUES (?, ?, ?, ?, '', '', 1, ?, ?, ?, ?)
			`, src.platform, src.kind, src.title, src.slug, src.minSec, src.maxSec, nowStr, nowStr); err != nil {
				return fmt.Errorf("seed source %s/%s: %w", src.platform, src.slug, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings (key, value, updated_at)
			VALUES ('starter_sources_seeded', '1', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
		`, nowStr); err != nil {
			return fmt.Errorf("mark starter_sources_seeded: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("check starter_sources_seeded: %w", err)
	}

	var repliesSeeded string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'threads_replies_seeded'`).Scan(&repliesSeeded)
	if errors.Is(err, sql.ErrNoRows) || repliesSeeded == "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO sources (platform, kind, title, slug, target, search_sort, enabled, interval_min_sec, interval_max_sec, created_at, updated_at)
			VALUES (?, ?, ?, ?, '', '', 1, ?, ?, ?, ?)
		`, model.PlatformThreads, model.KindReplies, "Threads Replies", "replies", 600, 1200, nowStr, nowStr); err != nil {
			return fmt.Errorf("seed source threads/replies: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings (key, value, updated_at)
			VALUES ('threads_replies_seeded', '1', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
		`, nowStr); err != nil {
			return fmt.Errorf("mark threads_replies_seeded: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("check threads_replies_seeded: %w", err)
	}

	var liRepliesSeeded string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'linkedin_replies_seeded'`).Scan(&liRepliesSeeded)
	if errors.Is(err, sql.ErrNoRows) || liRepliesSeeded == "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO sources (platform, kind, title, slug, target, search_sort, enabled, interval_min_sec, interval_max_sec, created_at, updated_at)
			VALUES (?, ?, ?, ?, '', '', 1, ?, ?, ?, ?)
		`, model.PlatformLinkedIn, model.KindReplies, "LinkedIn Comments", "replies", 900, 1800, nowStr, nowStr); err != nil {
			return fmt.Errorf("seed source linkedin/replies: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings (key, value, updated_at)
			VALUES ('linkedin_replies_seeded', '1', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
		`, nowStr); err != nil {
			return fmt.Errorf("mark linkedin_replies_seeded: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("check linkedin_replies_seeded: %w", err)
	}

	if err := ensureSecretTx(ctx, tx, "session_secret", nowStr, func() (string, error) {
		return randomHex(32)
	}); err != nil {
		return err
	}
	if err := ensureSecretTx(ctx, tx, "feed_token", nowStr, func() (string, error) {
		return randomURLToken(24)
	}); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit seed tx: %w", err)
	}
	return nil
}

func ensureSecretTx(ctx context.Context, tx *sql.Tx, key, nowStr string, gen func() (string, error)) error {
	var existing string
	err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&existing)
	if err == nil && existing != "" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check setting %s: %w", key, err)
	}
	val, err := gen()
	if err != nil {
		return fmt.Errorf("generate %s: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, val, nowStr); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// formatTime formats t in fixed-width UTC RFC3339Nano so SQLite string sorting matches chronological order.
func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func parseTime(raw string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, raw)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
