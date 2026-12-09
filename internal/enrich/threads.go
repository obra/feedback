package enrich

import (
	"sort"
	"strings"
	"time"

	"github.com/obra/feedback/internal/model"
)

// FeedEntry represents a standalone post or an unrolled contiguous self-thread.
type FeedEntry struct {
	Root      model.Post
	Parts     []model.Post
	UpdatedAt time.Time
	IsThread  bool
}

type postKey struct {
	platform string
	remoteID string
}

// BuildFeedEntries groups contiguous self-replies onto their root post, keeps
// replies to other authors standalone, applies the settle window for freshly
// published single posts, and orders entries newest-first.
func BuildFeedEntries(posts []model.Post, now time.Time, settleWindow time.Duration) []FeedEntry {
	if len(posts) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	byKey := make(map[postKey]int, len(posts))
	for i, p := range posts {
		k := postKey{platform: p.Platform, remoteID: p.RemoteID}
		if _, exists := byKey[k]; !exists {
			byKey[k] = i
		}
	}

	// rootIdx[i] maps post index i to the slice index of its thread root post.
	rootIdx := make([]int, len(posts))
	for i := range posts {
		rootIdx[i] = findThreadRoot(posts, byKey, i)
	}

	groups := make(map[int][]model.Post)
	rootOrder := make([]int, 0, len(posts))
	for i := range posts {
		r := rootIdx[i]
		if _, seen := groups[r]; !seen {
			rootOrder = append(rootOrder, r)
		}
		groups[r] = append(groups[r], posts[i])
	}

	entries := make([]FeedEntry, 0, len(rootOrder))
	for _, r := range rootOrder {
		rootPost := posts[r]
		parts := groups[r]
		sort.SliceStable(parts, func(i, j int) bool {
			ti, tj := parts[i].PublishedAt, parts[j].PublishedAt
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			// Keep the root post at Parts[0] even on equal timestamps.
			if parts[i].RemoteID == rootPost.RemoteID && parts[j].RemoteID != rootPost.RemoteID {
				return true
			}
			if parts[j].RemoteID == rootPost.RemoteID && parts[i].RemoteID != rootPost.RemoteID {
				return false
			}
			if parts[i].ID != parts[j].ID {
				return parts[i].ID < parts[j].ID
			}
			return parts[i].RemoteID < parts[j].RemoteID
		})

		if settleWindow > 0 && len(parts) == 1 {
			age := now.Sub(rootPost.PublishedAt)
			if age >= 0 && age < settleWindow {
				continue
			}
		}

		updated := maxPostTime(rootPost)
		for _, part := range parts {
			if t := maxPostTime(part); t.After(updated) {
				updated = t
			}
		}

		entries = append(entries, FeedEntry{
			Root:      rootPost,
			Parts:     parts,
			UpdatedAt: updated,
			IsThread:  len(parts) > 1,
		})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		pi, pj := entries[i].Root.PublishedAt, entries[j].Root.PublishedAt
		if !pi.Equal(pj) {
			return pi.After(pj)
		}
		if entries[i].Root.ID != entries[j].Root.ID {
			return entries[i].Root.ID > entries[j].Root.ID
		}
		return entries[i].Root.RemoteID > entries[j].Root.RemoteID
	})

	return entries
}

func findThreadRoot(posts []model.Post, byKey map[postKey]int, start int) int {
	cur := start
	visited := map[int]bool{cur: true}

	for {
		p := posts[cur]
		if p.InReplyToID == "" || p.ConversationID == "" {
			return cur
		}
		if p.InReplyToAuthor != "" && !sameHandle(p.InReplyToAuthor, p.AuthorHandle) {
			return cur
		}

		parentIdx, ok := byKey[postKey{platform: p.Platform, remoteID: p.InReplyToID}]
		if !ok || visited[parentIdx] {
			return cur
		}

		parent := posts[parentIdx]
		if parent.Platform != p.Platform ||
			parent.ConversationID != p.ConversationID ||
			!sameHandle(parent.AuthorHandle, p.AuthorHandle) {
			return cur
		}

		visited[parentIdx] = true
		cur = parentIdx
	}
}

func sameHandle(a, b string) bool {
	return strings.EqualFold(
		strings.TrimPrefix(strings.TrimSpace(a), "@"),
		strings.TrimPrefix(strings.TrimSpace(b), "@"),
	)
}

func maxPostTime(p model.Post) time.Time {
	max := p.PublishedAt
	if p.UpdatedAt.After(max) {
		max = p.UpdatedAt
	}
	return max
}
