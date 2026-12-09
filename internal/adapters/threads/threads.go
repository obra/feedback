package threads

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/model"
)

const loginURL = "https://www.threads.com/login"

var (
	validHandleRe = regexp.MustCompile(`^[A-Za-z0-9_.]{1,50}$`)
	postURLRe     = regexp.MustCompile(`(?i)^https?://(?:www\.)?threads\.(?:com|net)/@[^/]+/post/([^/?#]+)`)
	destPostRe    = regexp.MustCompile(`(?i)(?:^|/)@([^/?#]+)/post/([^/?#]+)`)
)

// Adapter implements adapters.Adapter for Threads.
type Adapter struct{}

// New returns a new Threads platform adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Platform() string {
	return model.PlatformThreads
}

func (a *Adapter) SourceKinds() []string {
	return []string{
		model.KindFollowing,
		model.KindMentions,
		model.KindReplies,
		model.KindProfile,
		model.KindSearch,
	}
}

func (a *Adapter) LoginURL() string {
	return loginURL
}

func (a *Adapter) TargetURL(src model.Source) (string, error) {
	switch src.Kind {
	case model.KindFollowing:
		return "https://www.threads.com/following", nil
	case model.KindMentions:
		return "https://www.threads.com/activity/mentions", nil
	case model.KindReplies:
		return "https://www.threads.com/activity/replies", nil
	case model.KindProfile:
		handle, err := parseProfileHandle(src.Target)
		if err != nil {
			return "", err
		}
		return "https://www.threads.com/@" + handle, nil
	case model.KindSearch:
		q := strings.TrimSpace(src.Target)
		if q == "" {
			return "", errors.New("threads search query cannot be empty")
		}
		serpType := "default"
		sortMode := strings.ToLower(strings.TrimSpace(src.SearchSort))
		if sortMode == "live" || sortMode == "recent" {
			serpType = "recent"
		}
		return fmt.Sprintf("https://www.threads.com/search?q=%s&serp_type=%s", url.QueryEscape(q), serpType), nil
	default:
		return "", fmt.Errorf("unsupported threads source kind %q", src.Kind)
	}
}

func (a *Adapter) NeedsSSRData() bool {
	return true
}

func (a *Adapter) PreScrollJS(src model.Source) string {
	return ""
}

func (a *Adapter) MatchResponse(reqURL, mimeType string, status int) bool {
	if status < 200 || status >= 300 {
		return false
	}
	mimeLow := strings.ToLower(strings.TrimSpace(mimeType))
	if mimeLow != "" && !strings.Contains(mimeLow, "json") && !strings.Contains(mimeLow, "javascript") {
		return false
	}
	u, err := url.Parse(reqURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if !isThreadsHost(u.Hostname()) {
		return false
	}
	p := u.Path
	return strings.Contains(p, "/graphql/query") || strings.Contains(p, "/api/graphql")
}

func (a *Adapter) ParseResponse(src model.Source, reqURL string, body []byte) (adapters.ParseResult, error) {
	return parseJSONPayload(body)
}

func (a *Adapter) ParseSSRBlob(src model.Source, blob []byte) (adapters.ParseResult, error) {
	return parseJSONPayload(blob)
}

func (a *Adapter) DetectChallenge(pageURL, title, bodySnippet string) (adapters.ChallengeKind, string) {
	u, err := url.Parse(pageURL)
	if err == nil {
		p := strings.TrimSuffix(strings.ToLower(u.Path), "/")
		if hasPathPrefix(p, "/login") ||
			hasPathPrefix(p, "/accounts/login") ||
			hasPathPrefix(p, "/challenge") {
			return adapters.ChallengeLogin, "threads login or challenge redirect: " + pageURL
		}
	} else {
		lowURL := strings.ToLower(pageURL)
		if strings.Contains(lowURL, "/accounts/login") || strings.Contains(lowURL, "/challenge/") {
			return adapters.ChallengeLogin, "threads login or challenge redirect: " + pageURL
		}
	}

	normTitle := strings.TrimSpace(strings.ToLower(title))
	if strings.HasPrefix(normTitle, "rate limit exceeded") || normTitle == "too many requests" {
		return adapters.ChallengeRateLimited, "threads rate limit detected"
	}
	if strings.HasPrefix(normTitle, "log in to threads") ||
		strings.HasPrefix(normTitle, "log in • threads") ||
		strings.HasPrefix(normTitle, "login • threads") ||
		strings.HasPrefix(normTitle, "log in · threads") ||
		normTitle == "log in to continue" ||
		normTitle == "something went wrong" {
		return adapters.ChallengeLogin, "threads challenge title detected: " + title
	}

	trimmedBody := strings.TrimSpace(bodySnippet)
	if len(trimmedBody) > 0 && len(trimmedBody) < 600 {
		normBody := strings.ToLower(trimmedBody)
		if strings.Contains(normBody, "please wait a few minutes before you try again") ||
			strings.Contains(normBody, "sorry, you are rate limited") {
			return adapters.ChallengeRateLimited, "threads rate limit detected"
		}
		if strings.HasPrefix(normBody, "log in to threads") ||
			strings.HasPrefix(normBody, "log in to continue") ||
			strings.Contains(normBody, "log in with your instagram account") ||
			strings.Contains(normBody, "something went wrong, please try again") ||
			strings.Contains(normBody, "something went wrong. there's an issue") {
			return adapters.ChallengeLogin, "threads challenge interstitial detected"
		}
	}

	return adapters.ChallengeNone, ""
}

func (a *Adapter) DOMFallbackJS(src model.Source) string {
	return `(() => {
  const out = [];
  const seen = new Set();
  const links = document.querySelectorAll('a[href*="/post/"]');
  for (const link of links) {
    const href = link.getAttribute("href") || "";
    const m = href.match(/\/@([^/]+)\/post\/([^/?#]+)/);
    if (!m) continue;
    const code = m[2];
    if (seen.has(code)) continue;
    seen.add(code);
    const card = link.closest('[data-pressable-container="true"], article, div[role="region"]') || link.parentElement;
    if (!card) continue;
    const permalink = "https://www.threads.com/@" + m[1] + "/post/" + code;
    const timeEl = card.querySelector("time[datetime]");
    const publishedAt = timeEl ? (timeEl.getAttribute("datetime") || "") : "";
    const bodyText = (card.innerText || "").trim();
    const media = [];
    for (const img of card.querySelectorAll("img[src]")) {
      if (img.width > 80 || !img.closest('a[href^="/@"]')) {
        media.push({ kind: "image", source_url: img.src, alt_text: img.alt || "" });
      }
    }
    for (const vid of card.querySelectorAll("video[poster]")) {
      if (vid.poster) media.push({ kind: "video_poster", source_url: vid.poster });
    }
    const outbound = [];
    for (const a of card.querySelectorAll('a[href^="http"]')) {
      if (!a.href.includes("threads.com/@") && !a.href.includes("threads.net/@")) {
        outbound.push({ raw_url: a.href, resolved_url: a.href });
      }
    }
    out.push({
      remote_id: code,
      author_handle: m[1],
      author_name: m[1],
      body_text: bodyText,
      permalink: permalink,
      published_at: publishedAt,
      media: media,
      outbound_urls: outbound
    });
  }
  return JSON.stringify(out);
})()`
}

type domPost struct {
	RemoteID         string              `json:"remote_id"`
	AuthorHandle     string              `json:"author_handle"`
	AuthorName       string              `json:"author_name"`
	RepostedByHandle string              `json:"reposted_by_handle"`
	RepostedByName   string              `json:"reposted_by_name"`
	BodyText         string              `json:"body_text"`
	Permalink        string              `json:"permalink"`
	PublishedAt      string              `json:"published_at"`
	Media            []model.MediaRef    `json:"media"`
	OutboundURLs     []model.OutboundURL `json:"outbound_urls"`
}

func (a *Adapter) ParseDOMFallback(src model.Source, rawJSON []byte) ([]model.CapturedPost, error) {
	trimmed := strings.TrimSpace(string(rawJSON))
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var unquoted string
		if err := json.Unmarshal([]byte(trimmed), &unquoted); err == nil {
			trimmed = strings.TrimSpace(unquoted)
		}
	}
	if trimmed == "" {
		return nil, nil
	}

	var items []domPost
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, fmt.Errorf("decode threads dom fallback: %w", err)
	}

	out := make([]model.CapturedPost, 0, len(items))
	seen := make(map[string]struct{})
	for _, it := range items {
		remoteID := strings.TrimSpace(it.RemoteID)
		if remoteID == "" {
			if m := postURLRe.FindStringSubmatch(it.Permalink); len(m) == 2 {
				remoteID = m[1]
			}
		}
		if remoteID == "" {
			continue
		}
		if _, dup := seen[remoteID]; dup {
			continue
		}
		seen[remoteID] = struct{}{}

		handle := strings.TrimPrefix(strings.TrimSpace(it.AuthorHandle), "@")
		permalink := strings.TrimSpace(it.Permalink)
		if permalink == "" && handle != "" {
			permalink = fmt.Sprintf("https://www.threads.com/@%s/post/%s", handle, remoteID)
		}
		authorURL := ""
		if handle != "" {
			authorURL = "https://www.threads.com/@" + handle
		}
		authorName := strings.TrimSpace(it.AuthorName)
		if authorName == "" {
			authorName = handle
		}
		var pubAt time.Time
		if it.PublishedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, it.PublishedAt); err == nil {
				pubAt = t.UTC()
			}
		}
		out = append(out, model.CapturedPost{
			Platform:         model.PlatformThreads,
			RemoteID:         remoteID,
			AuthorHandle:     handle,
			AuthorName:       authorName,
			AuthorURL:        authorURL,
			RepostedByHandle: strings.TrimPrefix(strings.TrimSpace(it.RepostedByHandle), "@"),
			RepostedByName:   strings.TrimSpace(it.RepostedByName),
			BodyText:         it.BodyText,
			Permalink:        permalink,
			PublishedAt:      pubAt,
			Media:            it.Media,
			OutboundURLs:     it.OutboundURLs,
		})
	}
	return out, nil
}

func parseJSONPayload(raw []byte) (adapters.ParseResult, error) {
	trimmed := stripXSSIPrefix(string(raw))
	if trimmed == "" {
		return adapters.ParseResult{}, nil
	}

	roots, err := decodeThreadsDocuments(trimmed)
	if err != nil {
		return adapters.ParseResult{}, err
	}

	var posts []model.CapturedPost
	seen := make(map[string]struct{})
	addPost := func(p model.CapturedPost, ok bool) {
		if !ok || p.RemoteID == "" {
			return
		}
		if _, dup := seen[p.RemoteID]; dup {
			return
		}
		seen[p.RemoteID] = struct{}{}
		posts = append(posts, p)
	}

	for _, root := range roots {
		walkThreads(root, addPost)
	}

	if len(posts) == 0 {
		for _, root := range roots {
			if rootMap, ok := root.(map[string]any); ok {
				if kind, reason := detectJSONChallenge(rootMap); kind != adapters.ChallengeNone {
					return adapters.ParseResult{
						Challenge: kind,
						Reason:    reason,
					}, nil
				}
			}
		}
	}

	return adapters.ParseResult{Posts: posts}, nil
}

func stripXSSIPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	for _, prefix := range []string{"for (;;);", "for(;;);"} {
		if strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			break
		}
	}
	return trimmed
}

func decodeThreadsDocuments(trimmed string) ([]any, error) {
	var single any
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		return []any{single}, nil
	}

	var decRoots []any
	var decErr error
	dec := json.NewDecoder(strings.NewReader(trimmed))
	for {
		var doc any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			decErr = err
			break
		}
		if doc != nil {
			decRoots = append(decRoots, doc)
		}
	}
	if decErr == nil {
		return decRoots, nil
	}

	var lineRoots []any
	var firstErr error
	for _, line := range strings.Split(trimmed, "\n") {
		cleanLine := stripXSSIPrefix(line)
		if cleanLine == "" {
			continue
		}
		var doc any
		if err := json.Unmarshal([]byte(cleanLine), &doc); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if doc != nil {
			lineRoots = append(lineRoots, doc)
		}
	}
	if len(lineRoots) >= len(decRoots) && len(lineRoots) > 0 {
		return lineRoots, nil
	}
	if len(decRoots) > 0 {
		return decRoots, nil
	}
	if firstErr != nil {
		return nil, fmt.Errorf("decode threads json: %w", firstErr)
	}
	return nil, fmt.Errorf("decode threads json: %w", decErr)
}

func walkThreads(v any, addPost func(model.CapturedPost, bool)) {
	switch node := v.(type) {
	case map[string]any:
		if items := asSlice(node["thread_items"]); len(items) > 0 {
			parseThreadItems(items, addPost)
			return
		}
		if isNotificationNode(node) {
			if looksLikeNotification(node) {
				p, ok := parseNotification(node)
				if ok && p.ConversationID == "" {
					p.ConversationID = p.RemoteID
				}
				addPost(p, ok)
			}
			return
		}
		if looksLikePost(node) {
			p, ok := parsePostOrRepost(node)
			if ok && p.ConversationID == "" {
				p.ConversationID = p.RemoteID
			}
			addPost(p, ok)
			return
		}
		keys := make([]string, 0, len(node))
		for k := range node {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walkThreads(node[k], addPost)
		}
	case []any:
		for _, item := range node {
			walkThreads(item, addPost)
		}
	}
}

func isNotificationNode(m map[string]any) bool {
	if asMap(m["ufi_media"]) != nil {
		return true
	}
	if asString(m["__typename"]) == "XDTTextAppNotification" {
		return true
	}
	return strings.TrimSpace(asString(m["notif_name"])) != ""
}

func looksLikeNotification(m map[string]any) bool {
	notifName := strings.ToLower(strings.TrimSpace(asString(m["notif_name"])))
	for _, skip := range []string{"like", "follow", "repost", "impression"} {
		if strings.Contains(notifName, skip) {
			return false
		}
	}
	hasBodyOrSub := strings.TrimSpace(extractNotifText(m["body"])) != "" ||
		strings.TrimSpace(extractNotifText(m["subtitle"])) != ""
	hasIntent := strings.Contains(notifName, "reply") ||
		strings.Contains(notifName, "mention") ||
		strings.Contains(notifName, "quote")

	if asMap(m["ufi_media"]) != nil {
		return hasIntent || hasBodyOrSub
	}
	if notifName != "" && strings.Contains(asString(m["destination"]), "/post/") {
		return hasBodyOrSub || strings.TrimSpace(extractNotifText(m["title"])) != ""
	}
	return false
}

func parseNotification(node map[string]any) (model.CapturedPost, bool) {
	ufiMedia := asMap(node["ufi_media"])
	dest := strings.TrimSpace(asString(node["destination"]))
	var destHandle, destCode string
	if m := destPostRe.FindStringSubmatch(dest); len(m) == 3 {
		destHandle = strings.TrimPrefix(strings.TrimSpace(m[1]), "@")
		destCode = strings.TrimSpace(m[2])
	}

	senderNode := extractFirstSenderNode(node["sender_users"])
	ufiUser := asMap(ufiMedia["user"])

	remoteID := firstNonEmpty(
		asString(ufiMedia["pk"]),
		asString(ufiMedia["code"]),
		asString(node["pk"]),
		asString(node["edge_id"]),
		destCode,
	)
	handle := strings.TrimPrefix(strings.TrimSpace(firstNonEmpty(
		asString(ufiUser["username"]),
		asString(senderNode["username"]),
		destHandle,
	)), "@")
	if remoteID == "" || handle == "" {
		return model.CapturedPost{}, false
	}

	var senderName, senderAvatar string
	senderHandle := strings.TrimPrefix(strings.TrimSpace(asString(senderNode["username"])), "@")
	if senderHandle == "" || strings.EqualFold(senderHandle, handle) {
		senderName = asString(senderNode["full_name"])
		senderAvatar = asString(senderNode["profile_pic_url"])
	}
	name := firstNonEmpty(asString(ufiUser["full_name"]), senderName, handle)
	avatar := firstNonEmpty(asString(ufiUser["profile_pic_url"]), senderAvatar)
	authorURL := "https://www.threads.com/@" + handle

	bodyText := firstNonEmpty(
		extractNotifText(node["body"]),
		extractNotifText(node["subtitle"]),
		extractCaptionText(ufiMedia),
		extractNotifText(node["title"]),
	)

	postSlug := firstNonEmpty(asString(ufiMedia["code"]), destCode, remoteID)
	permalinkHandle := handle
	if ufiMedia == nil && postSlug == destCode && destHandle != "" {
		permalinkHandle = destHandle
	}
	permalink := fmt.Sprintf("https://www.threads.com/@%s/post/%s", permalinkHandle, postSlug)
	pubAt := parseUnixSec(ufiMedia["taken_at"])
	if pubAt.IsZero() {
		pubAt = parseUnixSec(node["timestamp"])
	}

	tpa := asMap(ufiMedia["text_post_app_info"])
	outbound := extractOutboundURLs(tpa)
	media := extractMedia(ufiMedia)
	seenMedia := make(map[string]struct{}, len(media))
	for _, m := range media {
		if m.SourceURL != "" {
			seenMedia[m.SourceURL] = struct{}{}
		}
	}
	for _, item := range asSlice(node["image_list"]) {
		im := asMap(item)
		if im == nil {
			continue
		}
		srcURL := strings.TrimSpace(asString(im["url"]))
		if srcURL == "" {
			continue
		}
		if _, dup := seenMedia[srcURL]; dup {
			continue
		}
		seenMedia[srcURL] = struct{}{}
		media = append(media, model.MediaRef{
			Kind:      "image",
			SourceURL: srcURL,
			AltText:   asString(im["alt_text"]),
			Width:     asInt(im["width"]),
			Height:    asInt(im["height"]),
		})
	}

	var quoted *model.QuotedPost
	if tpa != nil {
		if share := asMap(tpa["share_info"]); share != nil {
			if qpMap := asMap(share["quoted_post"]); qpMap != nil {
				quoted = parseQuotedPost(qpMap, 1)
			}
		}
	}

	var metrics model.PostMetrics
	if ufiMedia != nil {
		metrics.Likes = asInt(ufiMedia["like_count"])
	}
	if tpa != nil {
		metrics.Replies = asInt(tpa["direct_reply_count"])
		metrics.Reposts = asInt(tpa["repost_count"])
		metrics.Quotes = asInt(tpa["quote_count"])
	}

	var convID, inReplyToID, inReplyToAuthor string
	var isReply bool
	if tpa != nil {
		if rootPost := asMap(tpa["root_post"]); rootPost != nil {
			convID = firstNonEmpty(asString(rootPost["pk"]), asString(rootPost["code"]))
		}
		if rta := asMap(tpa["reply_to_author"]); rta != nil {
			inReplyToAuthor = strings.TrimPrefix(asString(rta["username"]), "@")
		}
		inReplyToID = firstNonEmpty(asString(tpa["direct_reply_to_post_id"]), asString(tpa["reply_to_post_id"]))
		if b, ok := tpa["is_reply"].(bool); ok && b {
			isReply = true
		}
	}
	if inReplyToID != "" || strings.Contains(strings.ToLower(asString(node["notif_name"])), "reply") {
		isReply = true
	}

	rawBytes, _ := json.Marshal(node)
	return model.CapturedPost{
		Platform:        model.PlatformThreads,
		RemoteID:        remoteID,
		ConversationID:  convID,
		InReplyToID:     inReplyToID,
		InReplyToAuthor: inReplyToAuthor,
		AuthorHandle:    handle,
		AuthorName:      name,
		AuthorURL:       authorURL,
		AuthorAvatarURL: avatar,
		BodyText:        bodyText,
		Permalink:       permalink,
		PublishedAt:     pubAt,
		OutboundURLs:    outbound,
		Media:           media,
		QuotedPost:      quoted,
		Metrics:         metrics,
		IsReply:         isReply,
		RawJSON:         string(rawBytes),
	}, true
}

func extractFirstSenderNode(v any) map[string]any {
	su := asMap(v)
	if su == nil {
		return nil
	}
	edges := asSlice(su["edges"])
	if len(edges) == 0 {
		return nil
	}
	firstEdge := asMap(edges[0])
	if firstEdge == nil {
		return nil
	}
	return asMap(firstEdge["node"])
}

func extractNotifText(v any) string {
	if m := asMap(v); m != nil {
		return asString(m["text"])
	}
	return asString(v)
}

func parseThreadItems(items []any, addPost func(model.CapturedPost, bool)) {
	var parsed []model.CapturedPost
	var isRepostItem []bool

	for _, item := range items {
		itemMap := asMap(item)
		if itemMap == nil {
			continue
		}
		postMap := asMap(itemMap["post"])
		if postMap == nil && looksLikePost(itemMap) {
			postMap = itemMap
		}
		if postMap == nil {
			continue
		}
		p, ok := parsePostOrRepost(postMap)
		if !ok {
			continue
		}
		parsed = append(parsed, p)
		isRepostItem = append(isRepostItem, p.RepostedByHandle != "")
	}

	if len(parsed) == 0 {
		return
	}

	rootID := ""
	if !isRepostItem[0] {
		rootID = parsed[0].RemoteID
	}
	for i := range parsed {
		if isRepostItem[i] || isRepostItem[0] {
			if parsed[i].ConversationID == "" {
				parsed[i].ConversationID = parsed[i].RemoteID
			}
			addPost(parsed[i], true)
			continue
		}
		if parsed[i].ConversationID == "" {
			parsed[i].ConversationID = rootID
		}
		if parsed[i].ThreadRootRemoteID == "" && strings.EqualFold(parsed[i].AuthorHandle, parsed[0].AuthorHandle) {
			parsed[i].ThreadRootRemoteID = rootID
		}
		if i > 0 && !isRepostItem[i-1] && parsed[i-1].RemoteID != "" {
			if parsed[i].InReplyToID == "" {
				parsed[i].InReplyToID = parsed[i-1].RemoteID
			}
			if parsed[i].InReplyToAuthor == "" {
				parsed[i].InReplyToAuthor = parsed[i-1].AuthorHandle
			}
			parsed[i].IsReply = true
		}
		addPost(parsed[i], true)
	}
}

func looksLikePost(m map[string]any) bool {
	if firstNonEmpty(asString(m["pk"]), asString(m["code"])) == "" {
		return false
	}
	user := asMap(m["user"])
	if user == nil || strings.TrimSpace(asString(user["username"])) == "" {
		return false
	}
	_, hasCap := m["caption"]
	_, hasTPA := m["text_post_app_info"]
	_, hasTaken := m["taken_at"]
	return hasCap || hasTPA || hasTaken
}

func parsePostOrRepost(postMap map[string]any) (model.CapturedPost, bool) {
	if tpa := asMap(postMap["text_post_app_info"]); tpa != nil {
		if share := asMap(tpa["share_info"]); share != nil {
			if rp := asMap(share["reposted_post"]); rp != nil {
				outerUser := asMap(postMap["user"])
				p, ok := parseSinglePost(rp, 0)
				if !ok {
					return model.CapturedPost{}, false
				}
				if outerUser != nil {
					p.RepostedByHandle = strings.TrimPrefix(asString(outerUser["username"]), "@")
					p.RepostedByName = firstNonEmpty(asString(outerUser["full_name"]), p.RepostedByHandle)
				}
				return p, true
			}
		}
	}
	return parseSinglePost(postMap, 0)
}

func parseSinglePost(postMap map[string]any, depth int) (model.CapturedPost, bool) {
	pk := asString(postMap["pk"])
	code := asString(postMap["code"])
	remoteID := firstNonEmpty(pk, code, asString(postMap["id"]))
	if remoteID == "" {
		return model.CapturedPost{}, false
	}

	user := asMap(postMap["user"])
	handle := strings.TrimPrefix(strings.TrimSpace(asString(user["username"])), "@")
	if handle == "" {
		return model.CapturedPost{}, false
	}
	name := firstNonEmpty(asString(user["full_name"]), handle)
	avatar := asString(user["profile_pic_url"])
	authorURL := "https://www.threads.com/@" + handle

	bodyText := extractCaptionText(postMap)
	tpa := asMap(postMap["text_post_app_info"])
	outbound := extractOutboundURLs(tpa)
	media := extractMedia(postMap)

	var quoted *model.QuotedPost
	if depth == 0 && tpa != nil {
		if share := asMap(tpa["share_info"]); share != nil {
			if qpMap := asMap(share["quoted_post"]); qpMap != nil {
				quoted = parseQuotedPost(qpMap, depth+1)
			}
		}
	}

	var metrics model.PostMetrics
	metrics.Likes = asInt(postMap["like_count"])
	if tpa != nil {
		metrics.Replies = asInt(tpa["direct_reply_count"])
		metrics.Reposts = asInt(tpa["repost_count"])
		metrics.Quotes = asInt(tpa["quote_count"])
	}

	var convID, inReplyToID, inReplyToAuthor string
	var isReply bool
	if tpa != nil {
		if rootPost := asMap(tpa["root_post"]); rootPost != nil {
			convID = firstNonEmpty(asString(rootPost["pk"]), asString(rootPost["code"]))
		}
		if rta := asMap(tpa["reply_to_author"]); rta != nil {
			inReplyToAuthor = strings.TrimPrefix(asString(rta["username"]), "@")
		}
		if directID := firstNonEmpty(asString(tpa["direct_reply_to_post_id"]), asString(tpa["reply_to_post_id"])); directID != "" {
			inReplyToID = directID
			isReply = true
		} else if b, ok := tpa["is_reply"].(bool); ok && b {
			isReply = true
		}
	}

	postSlug := firstNonEmpty(code, remoteID)
	permalink := fmt.Sprintf("https://www.threads.com/@%s/post/%s", handle, postSlug)
	pubAt := parseUnixSec(postMap["taken_at"])
	var rawJSON string
	if depth == 0 {
		rawBytes, _ := json.Marshal(postMap)
		rawJSON = string(rawBytes)
	}

	return model.CapturedPost{
		Platform:        model.PlatformThreads,
		RemoteID:        remoteID,
		ConversationID:  convID,
		InReplyToID:     inReplyToID,
		InReplyToAuthor: inReplyToAuthor,
		AuthorHandle:    handle,
		AuthorName:      name,
		AuthorURL:       authorURL,
		AuthorAvatarURL: avatar,
		BodyText:        bodyText,
		Permalink:       permalink,
		PublishedAt:     pubAt,
		OutboundURLs:    outbound,
		Media:           media,
		QuotedPost:      quoted,
		Metrics:         metrics,
		IsReply:         isReply,
		RawJSON:         rawJSON,
	}, true
}

func parseQuotedPost(qpMap map[string]any, depth int) *model.QuotedPost {
	if depth > 1 {
		return nil
	}
	p, ok := parseSinglePost(qpMap, depth)
	if !ok {
		return nil
	}
	var pubPtr *time.Time
	if !p.PublishedAt.IsZero() {
		t := p.PublishedAt
		pubPtr = &t
	}
	return &model.QuotedPost{
		RemoteID:     p.RemoteID,
		AuthorHandle: p.AuthorHandle,
		AuthorName:   p.AuthorName,
		AuthorURL:    p.AuthorURL,
		BodyText:     p.BodyText,
		Permalink:    p.Permalink,
		PublishedAt:  pubPtr,
		Media:        p.Media,
		OutboundURLs: p.OutboundURLs,
	}
}

func extractCaptionText(postMap map[string]any) string {
	if postMap == nil {
		return ""
	}
	if capMap := asMap(postMap["caption"]); capMap != nil {
		if txt := asString(capMap["text"]); txt != "" {
			return txt
		}
	}
	if tpa := asMap(postMap["text_post_app_info"]); tpa != nil {
		if tf := asMap(tpa["text_fragments"]); tf != nil {
			var b strings.Builder
			for _, f := range asSlice(tf["fragments"]) {
				fm := asMap(f)
				if fm != nil {
					b.WriteString(asString(fm["plaintext"]))
				}
			}
			if b.Len() > 0 {
				return b.String()
			}
		}
	}
	return ""
}

func extractOutboundURLs(tpa map[string]any) []model.OutboundURL {
	if tpa == nil {
		return nil
	}
	var out []model.OutboundURL
	seen := make(map[string]struct{})
	addLink := func(rawURL, display, title string) {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return
		}
		resolved := unwrapThreadsLink(rawURL)
		if _, dup := seen[resolved]; dup {
			return
		}
		seen[resolved] = struct{}{}
		out = append(out, model.OutboundURL{
			RawURL:      rawURL,
			ResolvedURL: resolved,
			DisplayURL:  strings.TrimSpace(display),
			Title:       strings.TrimSpace(title),
		})
	}

	if lpa := asMap(tpa["link_preview_attachment"]); lpa != nil {
		addLink(asString(lpa["url"]), asString(lpa["display_url"]), asString(lpa["title"]))
	}
	if tf := asMap(tpa["text_fragments"]); tf != nil {
		for _, f := range asSlice(tf["fragments"]) {
			fm := asMap(f)
			if fm == nil {
				continue
			}
			if lf := asMap(fm["link_fragment"]); lf != nil {
				addLink(asString(lf["uri"]), asString(lf["display_text"]), "")
			}
		}
	}
	return out
}

func unwrapThreadsLink(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	h := strings.ToLower(u.Hostname())
	if h == "l.threads.com" || h == "l.threads.net" || h == "l.instagram.com" {
		if target := strings.TrimSpace(u.Query().Get("u")); target != "" {
			if tu, err := url.Parse(target); err == nil && (tu.Scheme == "http" || tu.Scheme == "https") {
				return target
			}
		}
	}
	return rawURL
}

func extractMedia(postMap map[string]any) []model.MediaRef {
	fallbackAlt := asString(postMap["accessibility_caption"])
	if carousel := asSlice(postMap["carousel_media"]); len(carousel) > 0 {
		var out []model.MediaRef
		for _, item := range carousel {
			cm := asMap(item)
			if cm == nil {
				continue
			}
			alt := firstNonEmpty(asString(cm["accessibility_caption"]), fallbackAlt)
			if ref, ok := extractSingleMediaItem(cm, alt); ok {
				out = append(out, ref)
			}
		}
		return out
	}
	if ref, ok := extractSingleMediaItem(postMap, fallbackAlt); ok {
		return []model.MediaRef{ref}
	}
	return nil
}

func extractSingleMediaItem(m map[string]any, alt string) (model.MediaRef, bool) {
	iv2 := asMap(m["image_versions2"])
	if iv2 == nil {
		return model.MediaRef{}, false
	}
	candidates := asSlice(iv2["candidates"])
	if len(candidates) == 0 {
		return model.MediaRef{}, false
	}
	first := asMap(candidates[0])
	if first == nil {
		return model.MediaRef{}, false
	}
	srcURL := asString(first["url"])
	if srcURL == "" {
		return model.MediaRef{}, false
	}
	kind := "image"
	if len(asSlice(m["video_versions"])) > 0 || asInt(m["media_type"]) == 2 {
		kind = "video_poster"
	}
	return model.MediaRef{
		Kind:      kind,
		SourceURL: srcURL,
		AltText:   alt,
		Width:     asInt(first["width"]),
		Height:    asInt(first["height"]),
	}, true
}

func detectJSONChallenge(root map[string]any) (adapters.ChallengeKind, string) {
	if reqLogin, _ := root["require_login"].(bool); reqLogin {
		return adapters.ChallengeLogin, "threads require_login response"
	}
	if status := strings.ToLower(asString(root["status"])); status == "fail" {
		msg := strings.ToLower(asString(root["message"]))
		if strings.Contains(msg, "wait") || strings.Contains(msg, "rate") {
			return adapters.ChallengeRateLimited, firstNonEmpty(asString(root["message"]), "threads rate limited")
		}
		if strings.Contains(msg, "login") || strings.Contains(msg, "checkpoint") {
			return adapters.ChallengeLogin, firstNonEmpty(asString(root["message"]), "threads login required")
		}
	}
	return adapters.ChallengeNone, ""
}

func parseProfileHandle(target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", errors.New("threads profile handle cannot be empty")
	}
	if strings.Contains(t, "://") {
		u, err := url.Parse(t)
		if err != nil || !isThreadsHost(u.Hostname()) {
			return "", fmt.Errorf("invalid threads profile url %q", target)
		}
		seg := strings.Trim(u.Path, "/")
		if idx := strings.IndexByte(seg, '/'); idx >= 0 {
			seg = seg[:idx]
		}
		t = seg
	}
	t = strings.TrimPrefix(t, "@")
	if t == "." || t == ".." || !validHandleRe.MatchString(t) {
		return "", fmt.Errorf("invalid threads profile handle %q", target)
	}
	return t, nil
}

func isThreadsHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "threads.com" || strings.HasSuffix(h, ".threads.com") ||
		h == "threads.net" || strings.HasSuffix(h, ".threads.net")
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func parseUnixSec(v any) time.Time {
	sec := asInt64(v)
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return ""
	}
}

func asInt(v any) int {
	return int(asInt64(v))
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err == nil {
			return n
		}
		return 0
	default:
		return 0
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
