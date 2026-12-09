package enrich

import (
	"testing"
	"time"

	"github.com/obra/feedback/internal/model"
)

func TestBuildFeedEntriesThreadUnrollingAndSettleWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	posts := []model.Post{
		// Alice's 3-part self-thread (with mixed-case handle on part 2), supplied out of order.
		{
			ID:                 13,
			Platform:           model.PlatformX,
			RemoteID:           "102",
			ConversationID:     "100",
			InReplyToID:        "101",
			InReplyToAuthor:    "alice",
			ThreadRootRemoteID: "100",
			AuthorHandle:       "alice",
			AuthorName:         "Alice",
			BodyText:           "Part 3",
			Permalink:          "https://x.com/alice/status/102",
			PublishedAt:        t0.Add(2 * time.Minute),
			UpdatedAt:          t0.Add(5 * time.Minute),
			IsReply:            true,
		},
		{
			ID:                 11,
			Platform:           model.PlatformX,
			RemoteID:           "100",
			ConversationID:     "100",
			ThreadRootRemoteID: "100",
			AuthorHandle:       "alice",
			AuthorName:         "Alice",
			BodyText:           "Part 1",
			Permalink:          "https://x.com/alice/status/100",
			PublishedAt:        t0,
			UpdatedAt:          t0,
		},
		{
			ID:                 12,
			Platform:           model.PlatformX,
			RemoteID:           "101",
			ConversationID:     "100",
			InReplyToID:        "100",
			InReplyToAuthor:    "Alice",
			ThreadRootRemoteID: "100",
			AuthorHandle:       "ALICE",
			AuthorName:         "Alice",
			BodyText:           "Part 2",
			Permalink:          "https://x.com/alice/status/101",
			PublishedAt:        t0.Add(1 * time.Minute),
			UpdatedAt:          t0.Add(1 * time.Minute),
			IsReply:            true,
		},
		// Bob's reply to Alice's thread: must stay standalone.
		{
			ID:              14,
			Platform:        model.PlatformX,
			RemoteID:        "103",
			ConversationID:  "100",
			InReplyToID:     "100",
			InReplyToAuthor: "alice",
			AuthorHandle:    "bob",
			AuthorName:      "Bob",
			BodyText:        "Great point!",
			Permalink:       "https://x.com/bob/status/103",
			PublishedAt:     t0.Add(30 * time.Second),
			UpdatedAt:       t0.Add(30 * time.Second),
			IsReply:         true,
		},
		// Alice's reply to Bob inside the same conversation: must NOT merge into Alice's self-thread!
		{
			ID:                 15,
			Platform:           model.PlatformX,
			RemoteID:           "104",
			ConversationID:     "100",
			InReplyToID:        "103",
			InReplyToAuthor:    "bob",
			ThreadRootRemoteID: "100",
			AuthorHandle:       "alice",
			AuthorName:         "Alice",
			BodyText:           "Thanks Bob!",
			Permalink:          "https://x.com/alice/status/104",
			PublishedAt:        t0.Add(90 * time.Second),
			UpdatedAt:          t0.Add(90 * time.Second),
			IsReply:            true,
		},
		// Brand-new standalone post (30s before now): held during 2m settle window, emitted when settle=0.
		{
			ID:           20,
			Platform:     model.PlatformThreads,
			RemoteID:     "200",
			AuthorHandle: "carol",
			AuthorName:   "Carol",
			BodyText:     "Just posted, maybe more coming",
			Permalink:    "https://www.threads.com/@carol/post/200",
			PublishedAt:  t0.Add(9*time.Minute + 30*time.Second),
			UpdatedAt:    t0.Add(9*time.Minute + 30*time.Second),
		},
		// Newer standalone post already >2m old, plus tie-break check with ID 22 vs 21 at same PublishedAt.
		{
			ID:           21,
			Platform:     model.PlatformLinkedIn,
			RemoteID:     "300",
			AuthorHandle: "dave",
			AuthorName:   "Dave",
			BodyText:     "Older ID at same time",
			Permalink:    "https://www.linkedin.com/feed/update/300",
			PublishedAt:  t0.Add(5 * time.Minute),
			UpdatedAt:    t0.Add(5 * time.Minute),
		},
		{
			ID:           22,
			Platform:     model.PlatformLinkedIn,
			RemoteID:     "301",
			AuthorHandle: "eve",
			AuthorName:   "Eve",
			BodyText:     "Higher ID at same time",
			Permalink:    "https://www.linkedin.com/feed/update/301",
			PublishedAt:  t0.Add(5 * time.Minute),
			UpdatedAt:    t0.Add(5 * time.Minute),
		},
	}

	now := t0.Add(10 * time.Minute)
	entries := BuildFeedEntries(posts, now, 2*time.Minute)

	// Expect Carol's 30s-old single post to be held by 2-minute settle window:
	// Remaining entries: Eve(301), Dave(300), Alice reply to Bob(104), Bob reply(103), Alice thread(100..102).
	if len(entries) != 5 {
		t.Fatalf("len(entries) with 2m settle = %d, want 5", len(entries))
	}

	// Verify newest-first ordering and ID desc tie-break.
	wantOrder := []string{"301", "300", "104", "103", "100"}
	for i, wantID := range wantOrder {
		if entries[i].Root.RemoteID != wantID {
			t.Errorf("entries[%d].Root.RemoteID = %q, want %q", i, entries[i].Root.RemoteID, wantID)
		}
	}

	// Inspect Alice's unrolled thread.
	thread := entries[4]
	if !thread.IsThread {
		t.Fatalf("expected thread.IsThread = true")
	}
	if len(thread.Parts) != 3 {
		t.Fatalf("len(thread.Parts) = %d, want 3", len(thread.Parts))
	}
	if thread.Parts[0].RemoteID != "100" || thread.Parts[1].RemoteID != "101" || thread.Parts[2].RemoteID != "102" {
		t.Fatalf("thread parts order = [%s, %s, %s], want [100, 101, 102]",
			thread.Parts[0].RemoteID, thread.Parts[1].RemoteID, thread.Parts[2].RemoteID)
	}
	if !thread.UpdatedAt.Equal(t0.Add(5 * time.Minute)) {
		t.Fatalf("thread.UpdatedAt = %v, want %v", thread.UpdatedAt, t0.Add(5*time.Minute))
	}

	// With settleWindow = 0, Carol's post is emitted immediately at index 0.
	immediate := BuildFeedEntries(posts, now, 0)
	if len(immediate) != 6 || immediate[0].Root.RemoteID != "200" {
		t.Fatalf("with settle=0, got len=%d first=%q, want len=6 first=200", len(immediate), immediate[0].Root.RemoteID)
	}

	// Brand-new multi-part thread (30s old, 2 parts) is emitted immediately even with 2m settle window!
	freshThread := []model.Post{
		{
			ID:             30,
			Platform:       model.PlatformX,
			RemoteID:       "400",
			ConversationID: "400",
			AuthorHandle:   "alice",
			BodyText:       "Fresh thread 1/2",
			PublishedAt:    now.Add(-30 * time.Second),
			UpdatedAt:      now.Add(-30 * time.Second),
		},
		{
			ID:             31,
			Platform:       model.PlatformX,
			RemoteID:       "401",
			ConversationID: "400",
			InReplyToID:    "400",
			AuthorHandle:   "alice",
			BodyText:       "Fresh thread 2/2",
			PublishedAt:    now.Add(-20 * time.Second),
			UpdatedAt:      now.Add(-20 * time.Second),
		},
	}
	freshEntries := BuildFeedEntries(freshThread, now, 2*time.Minute)
	if len(freshEntries) != 1 || !freshEntries[0].IsThread || len(freshEntries[0].Parts) != 2 {
		t.Fatalf("expected fresh multi-part thread to emit immediately, got %+v", freshEntries)
	}

	// Cross-platform posts sharing same RemoteID/ConversationID/AuthorHandle must not merge,
	// and cyclic InReplyToID chains must terminate without looping.
	isolated := []model.Post{
		{
			ID:             40,
			Platform:       model.PlatformX,
			RemoteID:       "900",
			ConversationID: "900",
			AuthorHandle:   "alice",
			BodyText:       "X post",
			PublishedAt:    t0,
		},
		{
			ID:             41,
			Platform:       model.PlatformThreads,
			RemoteID:       "901",
			ConversationID: "900",
			InReplyToID:    "900",
			AuthorHandle:   "alice",
			BodyText:       "Threads post with same conv id",
			PublishedAt:    t0.Add(time.Minute),
		},
		{
			ID:             42,
			Platform:       model.PlatformX,
			RemoteID:       "902",
			ConversationID: "902",
			InReplyToID:    "903",
			AuthorHandle:   "bob",
			PublishedAt:    t0.Add(2 * time.Minute),
		},
		{
			ID:             43,
			Platform:       model.PlatformX,
			RemoteID:       "903",
			ConversationID: "902",
			InReplyToID:    "902",
			AuthorHandle:   "bob",
			PublishedAt:    t0.Add(3 * time.Minute),
		},
	}
	isoEntries := BuildFeedEntries(isolated, now, 0)
	if len(isoEntries) != 4 {
		t.Fatalf("expected 4 isolated entries across platform boundary + cycle, got %d", len(isoEntries))
	}
	for _, e := range isoEntries {
		if e.IsThread || len(e.Parts) != 1 {
			t.Errorf("expected non-merged singleton entry for %s/%s, got %+v", e.Root.Platform, e.Root.RemoteID, e)
		}
	}

	// Leading '@' on AuthorHandle or InReplyToAuthor must still group self-threads cleanly.
	atThread := []model.Post{
		{
			ID:             50,
			Platform:       model.PlatformThreads,
			RemoteID:       "500",
			ConversationID: "500",
			AuthorHandle:   "@alice",
			BodyText:       "Part 1 with @",
			PublishedAt:    t0,
		},
		{
			ID:              51,
			Platform:        model.PlatformThreads,
			RemoteID:        "501",
			ConversationID:  "500",
			InReplyToID:     "500",
			InReplyToAuthor: "Alice",
			AuthorHandle:    "alice",
			BodyText:        "Part 2 without @",
			PublishedAt:     t0.Add(time.Minute),
		},
	}
	atEntries := BuildFeedEntries(atThread, now, 0)
	if len(atEntries) != 1 || !atEntries[0].IsThread || len(atEntries[0].Parts) != 2 {
		t.Fatalf("expected leading-@ handle self-thread to merge into 1 thread of 2 parts, got %+v", atEntries)
	}
}
