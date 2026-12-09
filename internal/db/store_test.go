package db

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/feedback/internal/model"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "feedback.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return st, path
}

func TestOpenPragmasSeedsAndReopenIdempotence(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)

	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// Verify SQLite pragmas.
	var fk int
	if err := st.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d (err=%v), want 1", fk, err)
	}
	var busy int
	if err := st.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 5000 {
		t.Fatalf("busy_timeout = %d (err=%v), want 5000", busy, err)
	}
	var journal string
	if err := st.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil || strings.ToLower(journal) != "wal" {
		t.Fatalf("journal_mode = %q (err=%v), want wal", journal, err)
	}

	// Verify secrets seeded properly.
	secret, ok, err := st.GetSetting(ctx, "session_secret")
	if err != nil || !ok {
		t.Fatalf("session_secret missing: ok=%v err=%v", ok, err)
	}
	rawSecret, err := hex.DecodeString(secret)
	if err != nil || len(rawSecret) != 32 {
		t.Fatalf("session_secret = %q (len=%d, err=%v), want 32-byte hex", secret, len(rawSecret), err)
	}

	feedTok, ok, err := st.GetSetting(ctx, "feed_token")
	if err != nil || !ok {
		t.Fatalf("feed_token missing: ok=%v err=%v", ok, err)
	}
	rawTok, err := base64.RawURLEncoding.DecodeString(feedTok)
	if err != nil || len(rawTok) != 24 {
		t.Fatalf("feed_token = %q (decoded len=%d, err=%v), want 24-byte raw URL base64", feedTok, len(rawTok), err)
	}

	// Verify platforms seeded.
	platforms, err := st.ListPlatforms(ctx)
	if err != nil {
		t.Fatalf("ListPlatforms: %v", err)
	}
	if len(platforms) != 3 {
		t.Fatalf("len(platforms) = %d, want 3", len(platforms))
	}
	pMap := map[string]model.Platform{}
	for _, p := range platforms {
		pMap[p.Name] = p
	}
	if !pMap[model.PlatformX].Enabled || pMap[model.PlatformX].Status != model.StatusNeedsLogin {
		t.Errorf("unexpected x platform: %+v", pMap[model.PlatformX])
	}
	if !pMap[model.PlatformThreads].Enabled || pMap[model.PlatformThreads].Status != model.StatusNeedsLogin {
		t.Errorf("unexpected threads platform: %+v", pMap[model.PlatformThreads])
	}
	if pMap[model.PlatformLinkedIn].Enabled || pMap[model.PlatformLinkedIn].Status != model.StatusNeedsLogin {
		t.Errorf("unexpected linkedin platform: %+v", pMap[model.PlatformLinkedIn])
	}

	// Verify starter sources seeded.
	allSources, err := st.ListSources(ctx, "")
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	if len(allSources) != 9 {
		t.Fatalf("len(starter sources) = %d, want 9", len(allSources))
	}
	for _, want := range []struct{ p, s string }{
		{model.PlatformX, "following"},
		{model.PlatformX, "mentions"},
		{model.PlatformX, "bookmarks"},
		{model.PlatformThreads, "following"},
		{model.PlatformThreads, "mentions"},
		{model.PlatformThreads, "replies"},
		{model.PlatformLinkedIn, "following"},
		{model.PlatformLinkedIn, "mentions"},
		{model.PlatformLinkedIn, "replies"},
	} {
		src, err := st.GetSourceBySlug(ctx, want.p, want.s)
		if err != nil {
			t.Fatalf("missing starter source %s/%s: %v", want.p, want.s, err)
		}
		if src.Kind != want.s {
			t.Errorf("%s/%s kind = %q, want %q", want.p, want.s, src.Kind, want.s)
		}
	}

	repliesSrc, err := st.GetSourceBySlug(ctx, model.PlatformThreads, "replies")
	if err != nil {
		t.Fatalf("get threads/replies: %v", err)
	}
	if repliesSrc.Title != "Threads Replies" || !repliesSrc.Enabled || repliesSrc.IntervalMinSec != 600 || repliesSrc.IntervalMaxSec != 1200 {
		t.Errorf("unexpected threads/replies starter source: %+v", repliesSrc)
	}

	liRepliesSrc, err := st.GetSourceBySlug(ctx, model.PlatformLinkedIn, "replies")
	if err != nil {
		t.Fatalf("get linkedin/replies: %v", err)
	}
	if liRepliesSrc.Title != "LinkedIn Comments" || !liRepliesSrc.Enabled || liRepliesSrc.IntervalMinSec != 900 || liRepliesSrc.IntervalMaxSec != 1800 {
		t.Errorf("unexpected linkedin/replies starter source: %+v", liRepliesSrc)
	}

	// Delete one starter source and reopen DB to verify idempotence.
	bm, err := st.GetSourceBySlug(ctx, model.PlatformX, "bookmarks")
	if err != nil {
		t.Fatalf("get bookmarks: %v", err)
	}
	if err := st.DeleteSource(ctx, bm.ID); err != nil {
		t.Fatalf("DeleteSource: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close before reopen: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open(%q): %v", path, err)
	}
	defer st2.Close()

	secret2, _, _ := st2.GetSetting(ctx, "session_secret")
	tok2, _, _ := st2.GetSetting(ctx, "feed_token")
	if secret2 != secret || tok2 != feedTok {
		t.Fatalf("secrets changed across reopen")
	}
	if _, err := st2.GetSourceBySlug(ctx, model.PlatformX, "bookmarks"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted starter source came back on reopen: err=%v", err)
	}
}

func TestThreadsRepliesUpgradeSeedingIdempotence(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)

	// Simulate an existing pre-upgrade DB: starter_sources_seeded='1', no threads/replies row, no threads_replies_seeded setting.
	if replies, err := st.GetSourceBySlug(ctx, model.PlatformThreads, "replies"); err == nil {
		if err := st.DeleteSource(ctx, replies.ID); err != nil {
			t.Fatalf("DeleteSource(replies): %v", err)
		}
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM settings WHERE key = 'threads_replies_seeded'`); err != nil {
		t.Fatalf("delete threads_replies_seeded setting: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen DB -> Threads Replies should be seeded automatically once.
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open(%q): %v", path, err)
	}
	replies2, err := st2.GetSourceBySlug(ctx, model.PlatformThreads, "replies")
	if err != nil {
		_ = st2.Close()
		t.Fatalf("expected threads/replies seeded on upgrade: %v", err)
	}
	if replies2.Kind != "replies" || replies2.Title != "Threads Replies" || !replies2.Enabled || replies2.IntervalMinSec != 600 || replies2.IntervalMaxSec != 1200 {
		t.Errorf("upgraded threads/replies mismatch: %+v", replies2)
	}
	flag, ok, err := st2.GetSetting(ctx, "threads_replies_seeded")
	if err != nil || !ok || flag != "1" {
		t.Errorf("threads_replies_seeded = (%q, %v, %v), want (\"1\", true, nil)", flag, ok, err)
	}

	// Delete threads/replies and reopen -> must NOT recreate it.
	if err := st2.DeleteSource(ctx, replies2.ID); err != nil {
		t.Fatalf("DeleteSource after upgrade: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	st3, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open st3: %v", err)
	}
	defer st3.Close()
	if _, err := st3.GetSourceBySlug(ctx, model.PlatformThreads, "replies"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted threads/replies came back on reopen: err=%v", err)
	}
}

func TestLinkedInRepliesUpgradeSeedingIdempotence(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)

	// Simulate an existing pre-upgrade DB: starter_sources_seeded='1', no linkedin/replies row, no linkedin_replies_seeded setting.
	if replies, err := st.GetSourceBySlug(ctx, model.PlatformLinkedIn, "replies"); err == nil {
		if err := st.DeleteSource(ctx, replies.ID); err != nil {
			t.Fatalf("DeleteSource(linkedin/replies): %v", err)
		}
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM settings WHERE key = 'linkedin_replies_seeded'`); err != nil {
		t.Fatalf("delete linkedin_replies_seeded setting: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen DB -> LinkedIn Comments should be seeded automatically once.
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open(%q): %v", path, err)
	}
	replies2, err := st2.GetSourceBySlug(ctx, model.PlatformLinkedIn, "replies")
	if err != nil {
		_ = st2.Close()
		t.Fatalf("expected linkedin/replies seeded on upgrade: %v", err)
	}
	if replies2.Kind != model.KindReplies || replies2.Title != "LinkedIn Comments" || !replies2.Enabled || replies2.IntervalMinSec != 900 || replies2.IntervalMaxSec != 1800 {
		t.Errorf("upgraded linkedin/replies mismatch: %+v", replies2)
	}
	flag, ok, err := st2.GetSetting(ctx, "linkedin_replies_seeded")
	if err != nil || !ok || flag != "1" {
		t.Errorf("linkedin_replies_seeded = (%q, %v, %v), want (\"1\", true, nil)", flag, ok, err)
	}

	// Delete linkedin/replies and reopen -> must NOT recreate it.
	if err := st2.DeleteSource(ctx, replies2.ID); err != nil {
		t.Fatalf("DeleteSource after upgrade: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	st3, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open st3: %v", err)
	}
	defer st3.Close()
	if _, err := st3.GetSourceBySlug(ctx, model.PlatformLinkedIn, "replies"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted linkedin/replies came back on reopen: err=%v", err)
	}
}

func TestSourceStoredItemCountAcrossQueries(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	following, err := st.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("get x/following: %v", err)
	}
	mentions, err := st.GetSourceBySlug(ctx, model.PlatformX, "mentions")
	if err != nil {
		t.Fatalf("get x/mentions: %v", err)
	}

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for i, rid := range []string{"s1", "s2", "s3"} {
		p, err := st.UpsertPost(ctx, model.Post{
			Platform:     model.PlatformX,
			RemoteID:     rid,
			AuthorHandle: "alice",
			BodyText:     "post " + rid,
			Permalink:    "https://x.com/alice/status/" + rid,
			PublishedAt:  t0.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatalf("UpsertPost %s: %v", rid, err)
		}
		if err := st.LinkSourcePost(ctx, following.ID, p.ID, t0); err != nil {
			t.Fatalf("LinkSourcePost following: %v", err)
		}
		if i == 0 {
			if err := st.LinkSourcePost(ctx, mentions.ID, p.ID, t0); err != nil {
				t.Fatalf("LinkSourcePost mentions: %v", err)
			}
		}
	}
	// Last poll saw only 1 item, while DB holds 3 stored posts for following!
	if err := st.RecordSourcePoll(ctx, following.ID, t0, t0.Add(10*time.Minute), "", 1); err != nil {
		t.Fatalf("RecordSourcePoll: %v", err)
	}

	assertStoredCount := func(label string, src model.Source, want int) {
		t.Helper()
		raw, err := json.Marshal(src)
		if err != nil {
			t.Fatalf("marshal %s: %v", label, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal %s: %v", label, err)
		}
		got, ok := m["stored_item_count"].(float64)
		if !ok || int(got) != want {
			t.Fatalf("%s stored_item_count = (%v, ok=%v), want %d (json=%s)", label, m["stored_item_count"], ok, want, string(raw))
		}
	}

	byID, err := st.GetSource(ctx, following.ID)
	if err != nil {
		t.Fatalf("GetSource: %v", err)
	}
	assertStoredCount("GetSource", byID, 3)
	if byID.LastItemCount != 1 || byID.StoredItemCount != 3 {
		t.Fatalf("GetSource counts = (last=%d, stored=%d), want (1, 3)", byID.LastItemCount, byID.StoredItemCount)
	}

	bySlug, err := st.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("GetSourceBySlug: %v", err)
	}
	assertStoredCount("GetSourceBySlug", bySlug, 3)

	listed, err := st.ListSources(ctx, model.PlatformX)
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	for _, s := range listed {
		switch s.Slug {
		case "following":
			assertStoredCount("ListSources(following)", s, 3)
		case "mentions":
			assertStoredCount("ListSources(mentions)", s, 1)
		case "bookmarks":
			assertStoredCount("ListSources(bookmarks)", s, 0)
		}
	}

	if n, err := st.CountPosts(ctx, PostFilter{SourceID: following.ID}); err != nil || n != 3 {
		t.Fatalf("CountPosts(source) = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := st.CountPosts(ctx, PostFilter{Platform: model.PlatformX}); err != nil || n != 3 {
		t.Fatalf("CountPosts(platform) = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := st.CountPosts(ctx, PostFilter{}); err != nil || n != 3 {
		t.Fatalf("CountPosts(all) = (%d, %v), want (3, nil)", n, err)
	}
	_, _ = st.RecordSystemEvent(ctx, model.SystemEvent{Level: "info", Kind: "test", Title: "T", Message: "M"})
	if n, err := st.CountSystemEvents(ctx); err != nil || n != 1 {
		t.Fatalf("CountSystemEvents = (%d, %v), want (1, nil)", n, err)
	}
}

func TestSettingsAndPlatforms(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	if val, ok, err := st.GetSetting(ctx, "missing"); err != nil || ok || val != "" {
		t.Fatalf("GetSetting(missing) = (%q, %v, %v)", val, ok, err)
	}
	if err := st.SetSetting(ctx, "global_paused", "true"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if val, ok, err := st.GetSetting(ctx, "global_paused"); err != nil || !ok || val != "true" {
		t.Fatalf("GetSetting(global_paused) = (%q, %v, %v)", val, ok, err)
	}

	if err := st.SetPlatformEnabled(ctx, model.PlatformLinkedIn, true); err != nil {
		t.Fatalf("SetPlatformEnabled: %v", err)
	}
	li, err := st.GetPlatform(ctx, model.PlatformLinkedIn)
	if err != nil || !li.Enabled {
		t.Fatalf("GetPlatform(linkedin) = %+v err=%v", li, err)
	}
	if err := st.SetPlatformEnabled(ctx, "nonexistent", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetPlatformEnabled(nonexistent) = %v, want ErrNotFound", err)
	}

	cooldown := time.Now().UTC().Add(30 * time.Minute)
	if err := st.UpdatePlatformStatus(ctx, model.PlatformX, model.StatusRateLimited, "429 too many", &cooldown, false); err != nil {
		t.Fatalf("UpdatePlatformStatus error: %v", err)
	}
	x, _ := st.GetPlatform(ctx, model.PlatformX)
	if x.Status != model.StatusRateLimited || x.ConsecutiveErrors != 1 || x.CooldownUntil == nil || x.LastError != "429 too many" {
		t.Fatalf("unexpected x after error: %+v", x)
	}

	if err := st.UpdatePlatformStatus(ctx, model.PlatformX, model.StatusActive, "", nil, true); err != nil {
		t.Fatalf("UpdatePlatformStatus success: %v", err)
	}
	x, _ = st.GetPlatform(ctx, model.PlatformX)
	if x.Status != model.StatusActive || x.ConsecutiveErrors != 0 || x.CooldownUntil != nil || x.LastOKAt == nil || x.LastError != "" {
		t.Fatalf("unexpected x after recovery: %+v", x)
	}
}

func TestSourcesCRUDAndDueScheduling(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	created, err := st.CreateSource(ctx, model.Source{
		Platform:       model.PlatformX,
		Kind:           model.KindSearch,
		Title:          "Go Release Search",
		Slug:           "go-release",
		Target:         "golang 1.26",
		SearchSort:     "live",
		Enabled:        true,
		IntervalMinSec: 900,
		IntervalMaxSec: 1800,
	})
	if err != nil {
		t.Fatalf("CreateSource: %v", err)
	}
	if created.ID == 0 || created.Slug != "go-release" {
		t.Fatalf("unexpected created source: %+v", created)
	}

	// Duplicate slug on same platform must fail.
	if _, err := st.CreateSource(ctx, model.Source{
		Platform:       model.PlatformX,
		Kind:           model.KindSearch,
		Title:          "Dup",
		Slug:           "go-release",
		Target:         "dup",
		Enabled:        true,
		IntervalMinSec: 900,
		IntervalMaxSec: 1800,
	}); err == nil {
		t.Fatalf("expected error on duplicate platform/slug")
	}

	newTitle := "Go 1.26 Search"
	disabled := false
	updated, err := st.UpdateSource(ctx, created.ID, SourcePatch{
		Title:   &newTitle,
		Enabled: &disabled,
	})
	if err != nil {
		t.Fatalf("UpdateSource: %v", err)
	}
	if updated.Title != newTitle || updated.Enabled {
		t.Fatalf("unexpected updated source: %+v", updated)
	}

	// Invalid interval update rejected.
	badMin := 5000
	if _, err := st.UpdateSource(ctx, created.ID, SourcePatch{IntervalMinSec: &badMin}); err == nil {
		t.Fatalf("expected error when min > max")
	}

	// Re-enable for due tests.
	enabled := true
	if _, err := st.UpdateSource(ctx, created.ID, SourcePatch{Enabled: &enabled}); err != nil {
		t.Fatalf("re-enable: %v", err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	// All platforms are needs_login initially, so zero due sources.
	due, err := st.DueSources(ctx, now)
	if err != nil {
		t.Fatalf("DueSources: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("expected 0 due sources while needs_login, got %d", len(due))
	}

	// Activate X.
	if err := st.UpdatePlatformStatus(ctx, model.PlatformX, model.StatusActive, "", nil, true); err != nil {
		t.Fatalf("activate x: %v", err)
	}
	due, err = st.DueSources(ctx, now)
	if err != nil {
		t.Fatalf("DueSources after x active: %v", err)
	}
	if len(due) != 4 { // 3 starter + 1 created
		t.Fatalf("expected 4 due x sources, got %d", len(due))
	}

	// Record poll with next_poll_at in future.
	if err := st.RecordSourcePoll(ctx, created.ID, now, now.Add(15*time.Minute), "", 12); err != nil {
		t.Fatalf("RecordSourcePoll: %v", err)
	}
	got, err := st.GetSource(ctx, created.ID)
	if err != nil || got.LastItemCount != 12 || got.NextPollAt == nil {
		t.Fatalf("GetSource after poll: %+v err=%v", got, err)
	}

	dueSoon, _ := st.DueSources(ctx, now.Add(5*time.Minute))
	for _, s := range dueSoon {
		if s.ID == created.ID {
			t.Fatalf("source %d should not be due before next_poll_at", created.ID)
		}
	}

	dueLater, _ := st.DueSources(ctx, now.Add(16*time.Minute))
	found := false
	for _, s := range dueLater {
		if s.ID == created.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("source %d should be due after next_poll_at", created.ID)
	}

	// Rate limit with cooldown blocks DueSources until cooldown expires.
	cd := now.Add(30 * time.Minute)
	if err := st.UpdatePlatformStatus(ctx, model.PlatformX, model.StatusRateLimited, "429", &cd, false); err != nil {
		t.Fatalf("rate limit x: %v", err)
	}
	if dueDuringCD, _ := st.DueSources(ctx, now.Add(20*time.Minute)); len(dueDuringCD) != 0 {
		t.Fatalf("expected 0 due sources during cooldown, got %d", len(dueDuringCD))
	}
	if dueAfterCD, _ := st.DueSources(ctx, now.Add(31*time.Minute)); len(dueAfterCD) != 4 {
		t.Fatalf("expected 4 due sources after cooldown, got %d", len(dueAfterCD))
	}
}

func TestPostsUpsertLinkListAndThreads(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	following, err := st.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("get x/following: %v", err)
	}
	mentions, err := st.GetSourceBySlug(ctx, model.PlatformX, "mentions")
	if err != nil {
		t.Fatalf("get x/mentions: %v", err)
	}

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	root, err := st.UpsertPost(ctx, model.Post{
		Platform:           model.PlatformX,
		RemoteID:           "1001",
		ConversationID:     "1001",
		ThreadRootRemoteID: "1001",
		AuthorHandle:       "alice",
		AuthorName:         "Alice",
		AuthorURL:          "https://x.com/alice",
		BodyText:           "Thread 1/2",
		Permalink:          "https://x.com/alice/status/1001",
		PublishedAt:        t0,
		OutboundURLs: []model.OutboundURL{
			{RawURL: "https://t.co/abc", ResolvedURL: "https://example.com/post", Title: "Post"},
		},
		Media: []model.MediaRef{
			{Kind: "image", SourceURL: "https://pbs.twimg.com/media/1.jpg", AltText: "chart"},
		},
		QuotedPost: &model.QuotedPost{
			RemoteID:     "900",
			AuthorHandle: "bob",
			AuthorName:   "Bob",
			BodyText:     "Original quote",
			Permalink:    "https://x.com/bob/status/900",
		},
		Metrics: model.PostMetrics{Likes: 5, Reposts: 1},
	})
	if err != nil {
		t.Fatalf("UpsertPost root: %v", err)
	}
	if root.ID == 0 || root.QuotedPost == nil || root.QuotedPost.AuthorHandle != "bob" {
		t.Fatalf("unexpected root post: %+v", root)
	}

	// Re-upsert preserves ID and CapturedAt while updating body and metrics.
	rootUpdated, err := st.UpsertPost(ctx, model.Post{
		Platform:           model.PlatformX,
		RemoteID:           "1001",
		ConversationID:     "1001",
		ThreadRootRemoteID: "1001",
		AuthorHandle:       "alice",
		AuthorName:         "Alice",
		BodyText:           "Thread 1/2 (edited)",
		Permalink:          "https://x.com/alice/status/1001",
		PublishedAt:        t0,
		UpdatedAt:          t0.Add(2 * time.Minute),
		Metrics:            model.PostMetrics{Likes: 20},
	})
	if err != nil {
		t.Fatalf("re-UpsertPost: %v", err)
	}
	if rootUpdated.ID != root.ID || !rootUpdated.CapturedAt.Equal(root.CapturedAt) {
		t.Fatalf("re-upsert changed ID or CapturedAt: before=%+v after=%+v", root, rootUpdated)
	}
	if rootUpdated.Metrics.Likes != 20 || rootUpdated.BodyText != "Thread 1/2 (edited)" {
		t.Fatalf("re-upsert did not update fields: %+v", rootUpdated)
	}

	// Self-reply part 2 + outsider reply (must NOT be in alice's thread parts).
	reply2, err := st.UpsertPost(ctx, model.Post{
		Platform:           model.PlatformX,
		RemoteID:           "1002",
		ConversationID:     "1001",
		InReplyToID:        "1001",
		InReplyToAuthor:    "alice",
		ThreadRootRemoteID: "1001",
		AuthorHandle:       "alice",
		AuthorName:         "Alice",
		BodyText:           "Thread 2/2",
		Permalink:          "https://x.com/alice/status/1002",
		PublishedAt:        t0.Add(1 * time.Minute),
		UpdatedAt:          t0.Add(1 * time.Minute),
		IsReply:            true,
	})
	if err != nil {
		t.Fatalf("UpsertPost reply2: %v", err)
	}
	if _, err := st.UpsertPost(ctx, model.Post{
		Platform:        model.PlatformX,
		RemoteID:        "1003",
		ConversationID:  "1001",
		InReplyToID:     "1001",
		InReplyToAuthor: "alice",
		AuthorHandle:    "carol",
		AuthorName:      "Carol",
		BodyText:        "Nice thread!",
		Permalink:       "https://x.com/carol/status/1003",
		PublishedAt:     t0.Add(30 * time.Second),
		UpdatedAt:       t0.Add(30 * time.Second),
		IsReply:         true,
	}); err != nil {
		t.Fatalf("UpsertPost outsider reply: %v", err)
	}

	if err := st.LinkSourcePost(ctx, following.ID, root.ID, t0); err != nil {
		t.Fatalf("LinkSourcePost 1: %v", err)
	}
	if err := st.LinkSourcePost(ctx, following.ID, root.ID, t0.Add(time.Minute)); err != nil {
		t.Fatalf("LinkSourcePost duplicate: %v", err)
	}
	if err := st.LinkSourcePost(ctx, following.ID, reply2.ID, t0.Add(time.Minute)); err != nil {
		t.Fatalf("LinkSourcePost 2: %v", err)
	}

	bySource, err := st.ListPostsBySource(ctx, following.ID, 10)
	if err != nil || len(bySource) != 2 || bySource[0].RemoteID != "1002" {
		t.Fatalf("ListPostsBySource = %+v err=%v", bySource, err)
	}

	byPlatform, err := st.ListPostsByPlatform(ctx, model.PlatformX, 2)
	if err != nil || len(byPlatform) != 2 {
		t.Fatalf("ListPostsByPlatform len=%d err=%v", len(byPlatform), err)
	}

	all, err := st.ListAllPosts(ctx, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListAllPosts len=%d err=%v", len(all), err)
	}

	parts, err := st.ListThreadParts(ctx, model.PlatformX, "1001", "alice")
	if err != nil || len(parts) != 2 || parts[0].RemoteID != "1001" || parts[1].RemoteID != "1002" {
		t.Fatalf("ListThreadParts = %+v err=%v", parts, err)
	}

	// LatestPostUpdatedAt filters.
	if latest, err := st.LatestPostUpdatedAt(ctx, PostFilter{SourceID: mentions.ID}); err != nil || !latest.IsZero() {
		t.Fatalf("LatestPostUpdatedAt empty source = %v err=%v", latest, err)
	}
	if latest, err := st.LatestPostUpdatedAt(ctx, PostFilter{SourceID: following.ID}); err != nil || !latest.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("LatestPostUpdatedAt following = %v, want %v (err=%v)", latest, t0.Add(2*time.Minute), err)
	}
	if latest, err := st.LatestPostUpdatedAt(ctx, PostFilter{Platform: model.PlatformX}); err != nil || !latest.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("LatestPostUpdatedAt platform = %v, want %v (err=%v)", latest, t0.Add(2*time.Minute), err)
	}
	if latest, err := st.LatestPostUpdatedAt(ctx, PostFilter{}); err != nil || !latest.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("LatestPostUpdatedAt global = %v, want %v (err=%v)", latest, t0.Add(2*time.Minute), err)
	}
}

func TestResolvedURLsAndMediaLRU(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	now := time.Now().UTC()
	if err := st.SaveResolvedURL(ctx, model.ResolvedURL{
		ShortURL:    "https://t.co/fresh",
		ResolvedURL: "https://example.com/fresh",
		StatusCode:  200,
		Title:       "Fresh",
		ResolvedAt:  now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveResolvedURL fresh: %v", err)
	}
	if err := st.SaveResolvedURL(ctx, model.ResolvedURL{
		ShortURL:    "https://t.co/stale",
		ResolvedURL: "https://example.com/stale",
		StatusCode:  200,
		ResolvedAt:  now.Add(-40 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveResolvedURL stale: %v", err)
	}

	gotFresh, ok, err := st.GetResolvedURL(ctx, "https://t.co/fresh", 30*24*time.Hour)
	if err != nil || !ok || gotFresh.ResolvedURL != "https://example.com/fresh" {
		t.Fatalf("GetResolvedURL fresh = (%+v, %v, %v)", gotFresh, ok, err)
	}
	if _, ok, err := st.GetResolvedURL(ctx, "https://t.co/stale", 30*24*time.Hour); err != nil || ok {
		t.Fatalf("expected stale resolved URL miss, got ok=%v err=%v", ok, err)
	}

	tBase := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, a := range []model.MediaAsset{
		{SHA256: "aaa", SourceURL: "https://img/a.jpg", Ext: "jpg", MIMEType: "image/jpeg", ByteSize: 400, CreatedAt: tBase, LastAccessedAt: tBase.Add(1 * time.Minute)},
		{SHA256: "bbb", SourceURL: "https://img/b.jpg", Ext: "jpg", MIMEType: "image/jpeg", ByteSize: 400, CreatedAt: tBase, LastAccessedAt: tBase.Add(2 * time.Minute)},
		{SHA256: "ccc", SourceURL: "https://img/c.jpg", Ext: "jpg", MIMEType: "image/jpeg", ByteSize: 400, CreatedAt: tBase, LastAccessedAt: tBase.Add(3 * time.Minute)},
	} {
		if err := st.SaveMediaAsset(ctx, a); err != nil {
			t.Fatalf("SaveMediaAsset %s: %v", a.SHA256, err)
		}
	}

	if got, ok, err := st.GetMediaBySourceURL(ctx, "https://img/b.jpg"); err != nil || !ok || got.SHA256 != "bbb" {
		t.Fatalf("GetMediaBySourceURL = (%+v, %v, %v)", got, ok, err)
	}

	// Touch "aaa" so it becomes newest (after current time), making "bbb" the oldest.
	if err := st.TouchMediaAsset(ctx, "aaa"); err != nil {
		t.Fatalf("TouchMediaAsset: %v", err)
	}

	deleted, err := st.PruneMediaLRU(ctx, 800)
	if err != nil {
		t.Fatalf("PruneMediaLRU: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "bbb" {
		t.Fatalf("PruneMediaLRU deleted = %v, want [bbb]", deleted)
	}
	if _, ok, _ := st.GetMediaBySHA(ctx, "bbb"); ok {
		t.Fatalf("expected bbb deleted from DB")
	}
	if _, ok, _ := st.GetMediaBySHA(ctx, "aaa"); !ok {
		t.Fatalf("expected touched aaa kept in DB")
	}
}

func TestSystemEventsDedupeAndCaptureSamples(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	now := time.Now().UTC()
	// Old event (>24h ago) with same dedupe key should NOT block a new one.
	ok, err := st.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "warn",
		Platform:  model.PlatformX,
		Kind:      model.StatusNeedsLogin,
		DedupeKey: "needs_login:x",
		Title:     "Old login warning",
		Message:   "old",
		CreatedAt: now.Add(-25 * time.Hour),
	})
	if err != nil || !ok {
		t.Fatalf("RecordSystemEvent old = (%v, %v)", ok, err)
	}

	ok, err = st.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "warn",
		Platform:  model.PlatformX,
		Kind:      model.StatusNeedsLogin,
		DedupeKey: "needs_login:x",
		Title:     "X login required",
		Message:   "Session expired",
		ActionURL: "/browser",
		CreatedAt: now,
	})
	if err != nil || !ok {
		t.Fatalf("RecordSystemEvent new = (%v, %v)", ok, err)
	}

	// Immediate duplicate within 24h must be skipped.
	okDup, err := st.RecordSystemEvent(ctx, model.SystemEvent{
		Level:     "warn",
		Platform:  model.PlatformX,
		Kind:      model.StatusNeedsLogin,
		DedupeKey: "needs_login:x",
		Title:     "X login required again",
		Message:   "Duplicate",
		CreatedAt: now.Add(time.Minute),
	})
	if err != nil || okDup {
		t.Fatalf("expected deduped skip (false, nil), got (%v, %v)", okDup, err)
	}

	events, err := st.ListSystemEvents(ctx, 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("ListSystemEvents = %+v err=%v", events, err)
	}

	src, err := st.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("get x/following: %v", err)
	}

	hugeBody := strings.Repeat("a", 600*1024)
	for i := 1; i <= 5; i++ {
		body := hugeBody
		if i > 1 {
			body = strings.Repeat("b", i)
		}
		if err := st.SaveCaptureSample(ctx, src.ID, "https://x.com/i/api/graphql/...", 200, body); err != nil {
			t.Fatalf("SaveCaptureSample %d: %v", i, err)
		}
	}

	samples, err := st.ListCaptureSamples(ctx, src.ID)
	if err != nil {
		t.Fatalf("ListCaptureSamples: %v", err)
	}
	if len(samples) != 3 {
		t.Fatalf("len(samples) = %d, want 3 latest kept", len(samples))
	}
	if samples[0].Body != "bbbbb" {
		t.Fatalf("newest sample body = %q, want bbbbb", samples[0].Body)
	}

	// Verify 512KB cap explicitly on a huge sample kept as newest.
	if err := st.SaveCaptureSample(ctx, src.ID, "https://x.com/huge", 200, hugeBody); err != nil {
		t.Fatalf("SaveCaptureSample huge: %v", err)
	}
	samples, _ = st.ListCaptureSamples(ctx, src.ID)
	if len(samples[0].Body) > 512*1024 {
		t.Fatalf("sample body length = %d, exceeds 512KB", len(samples[0].Body))
	}
}

func TestListPostsExcludesDisabledSourcesDeletedSourcesAndDisabledPlatforms(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	xFollowing, err := st.GetSourceBySlug(ctx, model.PlatformX, "following")
	if err != nil {
		t.Fatalf("get x/following: %v", err)
	}
	xDisabled, err := st.CreateSource(ctx, model.Source{
		Platform:       model.PlatformX,
		Kind:           model.KindSearch,
		Title:          "Disabled X Search",
		Slug:           "disabled-search",
		Target:         "golang",
		Enabled:        false,
		IntervalMinSec: 900,
		IntervalMaxSec: 1800,
	})
	if err != nil {
		t.Fatalf("CreateSource disabled: %v", err)
	}
	xToDelete, err := st.CreateSource(ctx, model.Source{
		Platform:       model.PlatformX,
		Kind:           model.KindSearch,
		Title:          "Deleted X Search",
		Slug:           "deleted-search",
		Target:         "rust",
		Enabled:        true,
		IntervalMinSec: 900,
		IntervalMaxSec: 1800,
	})
	if err != nil {
		t.Fatalf("CreateSource to delete: %v", err)
	}
	// linkedin is seeded with enabled = 0, while linkedin/following is seeded with enabled = 1.
	liFollowing, err := st.GetSourceBySlug(ctx, model.PlatformLinkedIn, "following")
	if err != nil {
		t.Fatalf("get linkedin/following: %v", err)
	}

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	insertAndLink := func(platform, rid string, offset time.Duration, srcIDs ...int64) {
		p, err := st.UpsertPost(ctx, model.Post{
			Platform:     platform,
			RemoteID:     rid,
			AuthorHandle: "user",
			BodyText:     "body " + rid,
			Permalink:    "https://example.com/" + rid,
			PublishedAt:  t0.Add(offset),
		})
		if err != nil {
			t.Fatalf("UpsertPost %s: %v", rid, err)
		}
		for _, sid := range srcIDs {
			if err := st.LinkSourcePost(ctx, sid, p.ID, t0); err != nil {
				t.Fatalf("LinkSourcePost %s -> %d: %v", rid, sid, err)
			}
		}
	}

	// Linked to enabled source on enabled platform (and also linked to disabled source -> must appear once!).
	insertAndLink(model.PlatformX, "x-enabled", 4*time.Minute, xFollowing.ID, xDisabled.ID)
	// Linked ONLY to disabled source on enabled platform -> excluded.
	insertAndLink(model.PlatformX, "x-disabled-only", 3*time.Minute, xDisabled.ID)
	// Linked ONLY to source that gets deleted -> excluded.
	insertAndLink(model.PlatformX, "x-deleted-only", 2*time.Minute, xToDelete.ID)
	// Linked to enabled source on disabled platform (linkedin) -> excluded.
	insertAndLink(model.PlatformLinkedIn, "li-disabled-plat", 1*time.Minute, liFollowing.ID)
	// Unlinked post -> excluded.
	insertAndLink(model.PlatformX, "x-unlinked", 0)

	if err := st.DeleteSource(ctx, xToDelete.ID); err != nil {
		t.Fatalf("DeleteSource: %v", err)
	}

	all, err := st.ListAllPosts(ctx, 20)
	if err != nil {
		t.Fatalf("ListAllPosts: %v", err)
	}
	if len(all) != 1 || all[0].RemoteID != "x-enabled" {
		t.Fatalf("ListAllPosts = %+v, want only [x-enabled]", all)
	}

	xPosts, err := st.ListPostsByPlatform(ctx, model.PlatformX, 20)
	if err != nil {
		t.Fatalf("ListPostsByPlatform(x): %v", err)
	}
	if len(xPosts) != 1 || xPosts[0].RemoteID != "x-enabled" {
		t.Fatalf("ListPostsByPlatform(x) = %+v, want only [x-enabled]", xPosts)
	}

	liPosts, err := st.ListPostsByPlatform(ctx, model.PlatformLinkedIn, 20)
	if err != nil {
		t.Fatalf("ListPostsByPlatform(linkedin): %v", err)
	}
	if len(liPosts) != 0 {
		t.Fatalf("ListPostsByPlatform(linkedin) = %+v, want empty when platform disabled", liPosts)
	}

	// Enabling LinkedIn platform surfaces li-disabled-plat immediately.
	if err := st.SetPlatformEnabled(ctx, model.PlatformLinkedIn, true); err != nil {
		t.Fatalf("SetPlatformEnabled(linkedin, true): %v", err)
	}
	liPostsAfter, err := st.ListPostsByPlatform(ctx, model.PlatformLinkedIn, 20)
	if err != nil || len(liPostsAfter) != 1 || liPostsAfter[0].RemoteID != "li-disabled-plat" {
		t.Fatalf("ListPostsByPlatform(linkedin) after enable = %+v (err=%v), want [li-disabled-plat]", liPostsAfter, err)
	}
}
