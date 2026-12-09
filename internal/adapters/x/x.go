package x

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/model"
)

const (
	loginURL       = "https://x.com/i/flow/login"
	twitterDateFmt = "Mon Jan 02 15:04:05 -0700 2006"
)

var (
	validHandleRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,50}$`)
	digitsOnlyRe  = regexp.MustCompile(`^[0-9]+$`)
	listURLRe     = regexp.MustCompile(`^/i/lists/([0-9]+)(?:/|$)`)
	statusURLRe   = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x\.com|twitter\.com)/[^/]+/status/([0-9]+)`)

	graphqlOps = []string{
		"HomeLatestTimeline",
		"HomeTimeline",
		"NotificationsTimeline",
		"Bookmarks",
		"ListLatestTweetsTimeline",
		"UserTweets",
		"SearchTimeline",
		"TweetDetail",
	}

	reservedProfiles = map[string]bool{
		"i":             true,
		"home":          true,
		"explore":       true,
		"notifications": true,
		"messages":      true,
		"search":        true,
		"settings":      true,
		"compose":       true,
	}
)

// Adapter implements adapters.Adapter for X (formerly Twitter).
type Adapter struct{}

// New returns a new X platform adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Platform() string {
	return model.PlatformX
}

func (a *Adapter) SourceKinds() []string {
	return []string{
		model.KindFollowing,
		model.KindMentions,
		model.KindBookmarks,
		model.KindList,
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
		return "https://x.com/home", nil
	case model.KindMentions:
		return "https://x.com/notifications/mentions", nil
	case model.KindBookmarks:
		return "https://x.com/i/bookmarks", nil
	case model.KindList:
		id, err := parseListID(src.Target)
		if err != nil {
			return "", err
		}
		return "https://x.com/i/lists/" + id, nil
	case model.KindProfile:
		handle, err := parseProfileHandle(src.Target)
		if err != nil {
			return "", err
		}
		return "https://x.com/" + handle, nil
	case model.KindSearch:
		q := strings.TrimSpace(src.Target)
		if q == "" {
			return "", errors.New("x search query cannot be empty")
		}
		sortMode := "live"
		if strings.EqualFold(strings.TrimSpace(src.SearchSort), "top") {
			sortMode = "top"
		}
		return fmt.Sprintf("https://x.com/search?q=%s&src=typed_query&f=%s", url.QueryEscape(q), sortMode), nil
	default:
		return "", fmt.Errorf("unsupported x source kind %q", src.Kind)
	}
}

func (a *Adapter) NeedsSSRData() bool {
	return false
}

func (a *Adapter) PreScrollJS(src model.Source) string {
	if src.Kind != model.KindFollowing {
		return ""
	}
	return `(() => {
  const tabs = document.querySelectorAll('[role="tab"]');
  for (const tab of tabs) {
    const label = (tab.textContent || "").trim();
    if (label === "Following" && tab.getAttribute("aria-selected") !== "true") {
      tab.click();
      return true;
    }
  }
  return false;
})()`
}

func (a *Adapter) MatchResponse(reqURL, mimeType string, status int) bool {
	if status < 200 || status >= 300 {
		return false
	}
	if !strings.Contains(strings.ToLower(mimeType), "json") {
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
	if !isXHost(u.Hostname()) {
		return false
	}
	p := u.Path
	if p == "/i/api/2/notifications/all.json" || p == "/i/api/2/notifications/mentions.json" {
		return true
	}
	if strings.Contains(p, "/i/api/graphql/") {
		for _, op := range graphqlOps {
			if strings.Contains(p, op) {
				return true
			}
		}
	}
	return false
}

func (a *Adapter) ParseResponse(src model.Source, reqURL string, body []byte) (adapters.ParseResult, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return adapters.ParseResult{}, nil
	}

	var rootAny any
	if err := json.Unmarshal(body, &rootAny); err != nil {
		return adapters.ParseResult{}, fmt.Errorf("decode x json: %w", err)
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

	topMaps := collectTopMaps(rootAny)
	for _, m := range topMaps {
		if _, hasGlobal := m["globalObjects"]; hasGlobal {
			for _, p := range parseNotificationsV2(m) {
				addPost(p, true)
			}
		}
	}

	walkGraphQL(rootAny, func(node map[string]any) {
		p, ok := parseGraphQLTweetResult(node)
		addPost(p, ok)
	})

	if len(posts) == 0 {
		for _, m := range topMaps {
			if kind, reason := detectJSONErrors(m); kind != adapters.ChallengeNone {
				return adapters.ParseResult{
					Challenge: kind,
					Reason:    reason,
				}, nil
			}
		}
	}

	return adapters.ParseResult{Posts: posts}, nil
}

func (a *Adapter) ParseSSRBlob(src model.Source, blob []byte) (adapters.ParseResult, error) {
	return adapters.ParseResult{}, nil
}

func (a *Adapter) DetectChallenge(pageURL, title, bodySnippet string) (adapters.ChallengeKind, string) {
	u, err := url.Parse(pageURL)
	if err == nil {
		lowHost := strings.ToLower(u.Hostname())
		p := strings.TrimSuffix(strings.ToLower(u.Path), "/")
		if strings.Contains(lowHost, "arkoselabs") ||
			hasPathPrefix(p, "/login") ||
			hasPathPrefix(p, "/i/flow/login") ||
			hasPathPrefix(p, "/account/access") ||
			hasPathPrefix(p, "/account/login_challenge") {
			return adapters.ChallengeLogin, "x login or access redirect: " + pageURL
		}
	} else {
		lowURL := strings.ToLower(pageURL)
		if strings.Contains(lowURL, "/i/flow/login") ||
			strings.Contains(lowURL, "/account/access") ||
			strings.Contains(lowURL, "/account/login_challenge") ||
			strings.Contains(lowURL, "arkoselabs") {
			return adapters.ChallengeLogin, "x login or access redirect: " + pageURL
		}
	}

	normTitle := strings.TrimSpace(strings.ToLower(title))
	if strings.HasPrefix(normTitle, "rate limit exceeded") || normTitle == "too many requests" {
		return adapters.ChallengeRateLimited, "x rate limit exceeded"
	}
	if strings.HasPrefix(normTitle, "sign in to x") ||
		strings.HasPrefix(normTitle, "log in to x") ||
		normTitle == "something went wrong" ||
		normTitle == "verify your identity" ||
		normTitle == "unlock your account" ||
		normTitle == "account locked" {
		return adapters.ChallengeLogin, "x challenge title detected: " + title
	}

	trimmedBody := strings.TrimSpace(bodySnippet)
	if len(trimmedBody) > 0 && len(trimmedBody) < 600 {
		normBody := strings.ToLower(trimmedBody)
		if strings.HasPrefix(normBody, "rate limit exceeded") ||
			strings.Contains(normBody, "sorry, you are rate limited") ||
			strings.Contains(normBody, "you have exceeded your rate limit") ||
			strings.Contains(normBody, "rate limit exceeded. please wait") {
			return adapters.ChallengeRateLimited, "x rate limit exceeded"
		}
		for _, phrase := range []string{
			"something went wrong. try reloading",
			"enter your phone number or email",
			"enter your phone, email, or username",
			"your account has been locked",
			"complete this puzzle to verify",
			"arkoselabs",
		} {
			if strings.Contains(normBody, phrase) {
				return adapters.ChallengeLogin, "x challenge detected: " + phrase
			}
		}
		if strings.HasPrefix(normBody, "sign in to x") || strings.HasPrefix(normBody, "log in to x") {
			return adapters.ChallengeLogin, "x login interstitial detected"
		}
	}

	return adapters.ChallengeNone, ""
}

func (a *Adapter) DOMFallbackJS(src model.Source) string {
	return `(() => {
  const articles = document.querySelectorAll('article[data-testid="tweet"]');
  const out = [];
  for (const art of articles) {
    let permalink = "";
    let remoteId = "";
    let authorHandle = "";
    for (const a of art.querySelectorAll('a[href*="/status/"]')) {
      const href = a.getAttribute("href") || "";
      const m = href.match(/^(?:https?:\/\/(?:www\.|mobile\.)?(?:x\.com|twitter\.com))?\/([^/]+)\/status\/(\d+)(?:$|[/?#])/i);
      if (m) {
        authorHandle = m[1];
        remoteId = m[2];
        permalink = "https://x.com/" + m[1] + "/status/" + m[2];
        break;
      }
    }
    if (!remoteId) continue;
    const nameEl = art.querySelector('[data-testid="User-Name"]');
    const authorName = nameEl ? (nameEl.innerText || "").split("\n")[0].trim() : authorHandle;
    const textEl = art.querySelector('[data-testid="tweetText"]');
    const bodyText = textEl ? (textEl.innerText || "").trim() : "";
    const timeEl = art.querySelector("time[datetime]");
    const publishedAt = timeEl ? (timeEl.getAttribute("datetime") || "") : "";
    const socialEl = art.querySelector('[data-testid="socialContext"]');
    const socialText = socialEl ? (socialEl.innerText || "").trim() : "";
    let repostedBy = "";
    if (/reposted|retweeted/i.test(socialText)) {
      repostedBy = socialText.replace(/\s*(reposted|retweeted)\s*$/i, "").trim();
    }
    const media = [];
    for (const img of art.querySelectorAll('[data-testid="tweetPhoto"] img')) {
      if (img.src) media.push({ kind: "image", source_url: img.src, alt_text: img.alt || "" });
    }
    for (const vid of art.querySelectorAll("video[poster]")) {
      if (vid.poster) media.push({ kind: "video_poster", source_url: vid.poster });
    }
    const outbound = [];
    for (const lnk of art.querySelectorAll('[data-testid="tweetText"] a[href^="http"], [data-testid="card.wrapper"] a[href^="http"]')) {
      outbound.push({ raw_url: lnk.href, resolved_url: lnk.href });
    }
    out.push({
      remote_id: remoteId,
      author_handle: authorHandle,
      author_name: authorName,
      reposted_by_name: repostedBy,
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

type domTweet struct {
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

	var items []domTweet
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, fmt.Errorf("decode x dom fallback: %w", err)
	}

	out := make([]model.CapturedPost, 0, len(items))
	seen := make(map[string]struct{})
	for _, it := range items {
		remoteID := strings.TrimSpace(it.RemoteID)
		if remoteID == "" {
			if m := statusURLRe.FindStringSubmatch(it.Permalink); len(m) == 2 {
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
			permalink = fmt.Sprintf("https://x.com/%s/status/%s", handle, remoteID)
		}
		authorURL := ""
		if handle != "" {
			authorURL = "https://x.com/" + handle
		}
		authorName := strings.TrimSpace(it.AuthorName)
		if authorName == "" {
			authorName = handle
		}
		pubAt := parseXTime(it.PublishedAt)
		out = append(out, model.CapturedPost{
			Platform:         model.PlatformX,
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

func parseListID(target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", errors.New("x list target cannot be empty")
	}
	if digitsOnlyRe.MatchString(t) {
		return t, nil
	}
	u, err := url.Parse(t)
	if err == nil && (u.Host == "" || isXHost(u.Hostname())) {
		p := "/" + strings.TrimPrefix(u.Path, "/")
		if m := listURLRe.FindStringSubmatch(p); len(m) == 2 {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("invalid x list target %q", target)
}

func parseProfileHandle(target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", errors.New("x profile handle cannot be empty")
	}
	if strings.Contains(t, "://") {
		u, err := url.Parse(t)
		if err != nil || !isXHost(u.Hostname()) {
			return "", fmt.Errorf("invalid x profile url %q", target)
		}
		seg := strings.Trim(u.Path, "/")
		if idx := strings.IndexByte(seg, '/'); idx >= 0 {
			seg = seg[:idx]
		}
		t = seg
	}
	t = strings.TrimPrefix(t, "@")
	if !validHandleRe.MatchString(t) || reservedProfiles[strings.ToLower(t)] {
		return "", fmt.Errorf("invalid x profile handle %q", target)
	}
	return t, nil
}

func isXHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "x.com" || strings.HasSuffix(h, ".x.com") ||
		h == "twitter.com" || strings.HasSuffix(h, ".twitter.com")
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func collectTopMaps(v any) []map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return []map[string]any{x}
	case []any:
		var out []map[string]any
		for _, item := range x {
			if m := asMap(item); m != nil {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func walkGraphQL(v any, emit func(map[string]any)) {
	switch node := v.(type) {
	case map[string]any:
		if _, isPromoted := node["promotedMetadata"]; isPromoted {
			return
		}
		if entryID, _ := node["entryId"].(string); strings.HasPrefix(entryID, "promoted-tweet-") {
			return
		}
		for _, key := range []string{"tweet_results", "tweetResult"} {
			if tr, ok := node[key].(map[string]any); ok {
				if res, ok := tr["result"].(map[string]any); ok {
					emit(res)
				}
				return
			}
		}
		for _, val := range node {
			walkGraphQL(val, emit)
		}
	case []any:
		for _, item := range node {
			walkGraphQL(item, emit)
		}
	}
}

func unwrapTweet(node map[string]any) map[string]any {
	cur := node
	for i := 0; i < 6 && cur != nil; i++ {
		typename, _ := cur["__typename"].(string)
		switch typename {
		case "TweetTombstone", "TweetUnavailable":
			return nil
		case "TweetWithVisibilityResults":
			inner, _ := cur["tweet"].(map[string]any)
			cur = inner
			continue
		}
		if inner, ok := cur["tweet"].(map[string]any); ok && cur["legacy"] == nil && cur["rest_id"] == nil {
			cur = inner
			continue
		}
		return cur
	}
	return cur
}

func parseGraphQLTweetResult(raw map[string]any) (model.CapturedPost, bool) {
	tweet := unwrapTweet(raw)
	if tweet == nil {
		return model.CapturedPost{}, false
	}
	legacy := asMap(tweet["legacy"])
	if legacy == nil {
		return model.CapturedPost{}, false
	}

	rtWrap := asMap(legacy["retweeted_status_result"])
	if rtWrap == nil {
		rtWrap = asMap(tweet["retweeted_status_result"])
	}
	if rtWrap != nil {
		if rtRes := asMap(rtWrap["result"]); rtRes != nil {
			retweeterHandle, retweeterName, _, _ := extractGraphQLUser(tweet)
			post, ok := buildGraphQLTweet(rtRes)
			if !ok {
				return model.CapturedPost{}, false
			}
			post.RepostedByHandle = retweeterHandle
			post.RepostedByName = retweeterName
			return post, true
		}
	}

	return buildGraphQLTweet(tweet)
}

func buildGraphQLTweet(raw map[string]any) (model.CapturedPost, bool) {
	tweet := unwrapTweet(raw)
	if tweet == nil {
		return model.CapturedPost{}, false
	}
	legacy := asMap(tweet["legacy"])
	if legacy == nil {
		return model.CapturedPost{}, false
	}

	remoteID := firstNonEmpty(asString(tweet["rest_id"]), asString(legacy["id_str"]))
	if remoteID == "" {
		return model.CapturedPost{}, false
	}

	handle, name, authorURL, avatarURL := extractGraphQLUser(tweet)
	if handle == "" {
		return model.CapturedPost{}, false
	}

	bodyText, isNote, noteURLs := extractBodyAndNoteURLs(tweet, legacy)

	var quoted *model.QuotedPost
	var quotePermalinkExpanded string
	if qpPerm := asMap(legacy["quoted_status_permalink"]); qpPerm != nil {
		quotePermalinkExpanded = asString(qpPerm["expanded"])
	}
	qWrap := asMap(tweet["quoted_status_result"])
	if qWrap == nil {
		qWrap = asMap(legacy["quoted_status_result"])
	}
	if qWrap != nil {
		if qRes := asMap(qWrap["result"]); qRes != nil {
			quoted = parseGraphQLQuoted(qRes)
		}
	}

	quotedID := ""
	if quoted != nil {
		quotedID = quoted.RemoteID
	}

	var outbound []model.OutboundURL
	outbound = appendURLSet(outbound, noteURLs, quotedID, quotePermalinkExpanded)
	if entities := asMap(legacy["entities"]); entities != nil {
		outbound = appendURLSet(outbound, asSlice(entities["urls"]), quotedID, quotePermalinkExpanded)
	}

	media := extractGraphQLMedia(legacy)
	metrics := extractGraphQLMetrics(tweet, legacy)

	inReplyToID := asString(legacy["in_reply_to_status_id_str"])
	inReplyToAuthor := asString(legacy["in_reply_to_screen_name"])
	convID := asString(legacy["conversation_id_str"])
	publishedAt := parseXTime(asString(legacy["created_at"]))

	rawBytes, _ := json.Marshal(tweet)

	return model.CapturedPost{
		Platform:        model.PlatformX,
		RemoteID:        remoteID,
		ConversationID:  convID,
		InReplyToID:     inReplyToID,
		InReplyToAuthor: inReplyToAuthor,
		AuthorHandle:    handle,
		AuthorName:      name,
		AuthorURL:       authorURL,
		AuthorAvatarURL: avatarURL,
		BodyText:        bodyText,
		Permalink:       fmt.Sprintf("https://x.com/%s/status/%s", handle, remoteID),
		PublishedAt:     publishedAt,
		OutboundURLs:    outbound,
		Media:           media,
		QuotedPost:      quoted,
		Metrics:         metrics,
		IsNoteTweet:     isNote,
		IsReply:         inReplyToID != "",
		RawJSON:         string(rawBytes),
	}, true
}

func parseGraphQLQuoted(raw map[string]any) *model.QuotedPost {
	tweet := unwrapTweet(raw)
	if tweet == nil {
		return nil
	}
	legacy := asMap(tweet["legacy"])
	if legacy == nil {
		return nil
	}
	remoteID := firstNonEmpty(asString(tweet["rest_id"]), asString(legacy["id_str"]))
	handle, name, authorURL, _ := extractGraphQLUser(tweet)
	if remoteID == "" && handle == "" {
		return nil
	}
	bodyText, _, noteURLs := extractBodyAndNoteURLs(tweet, legacy)

	var outbound []model.OutboundURL
	outbound = appendURLSet(outbound, noteURLs, "", "")
	if entities := asMap(legacy["entities"]); entities != nil {
		outbound = appendURLSet(outbound, asSlice(entities["urls"]), "", "")
	}

	permalink := ""
	if handle != "" && remoteID != "" {
		permalink = fmt.Sprintf("https://x.com/%s/status/%s", handle, remoteID)
	}
	var pubPtr *time.Time
	if pub := parseXTime(asString(legacy["created_at"])); !pub.IsZero() {
		pubPtr = &pub
	}

	return &model.QuotedPost{
		RemoteID:     remoteID,
		AuthorHandle: handle,
		AuthorName:   name,
		AuthorURL:    authorURL,
		BodyText:     bodyText,
		Permalink:    permalink,
		PublishedAt:  pubPtr,
		Media:        extractGraphQLMedia(legacy),
		OutboundURLs: outbound,
	}
}

func extractGraphQLUser(tweet map[string]any) (handle, name, authorURL, avatarURL string) {
	core := asMap(tweet["core"])
	if core == nil {
		return "", "", "", ""
	}
	ur := asMap(core["user_results"])
	if ur == nil {
		return "", "", "", ""
	}
	res := asMap(ur["result"])
	if res == nil {
		return "", "", "", ""
	}
	userLegacy := asMap(res["legacy"])
	userCore := asMap(res["core"])
	avatar := asMap(res["avatar"])

	handle = firstNonEmpty(asString(userLegacy["screen_name"]), asString(userCore["screen_name"]))
	handle = strings.TrimPrefix(handle, "@")
	name = firstNonEmpty(asString(userLegacy["name"]), asString(userCore["name"]), handle)
	avatarURL = firstNonEmpty(asString(userLegacy["profile_image_url_https"]), asString(avatar["image_url"]))
	if handle != "" {
		authorURL = "https://x.com/" + handle
	}
	return handle, name, authorURL, avatarURL
}

func extractBodyAndNoteURLs(tweet, legacy map[string]any) (string, bool, []any) {
	if note := asMap(tweet["note_tweet"]); note != nil {
		if ntr := asMap(note["note_tweet_results"]); ntr != nil {
			if res := asMap(ntr["result"]); res != nil {
				if noteText := asString(res["text"]); noteText != "" {
					var noteURLs []any
					if es := asMap(res["entity_set"]); es != nil {
						noteURLs = asSlice(es["urls"])
					}
					return html.UnescapeString(noteText), true, noteURLs
				}
			}
		}
	}
	txt := firstNonEmpty(asString(legacy["full_text"]), asString(legacy["text"]))
	return html.UnescapeString(txt), false, nil
}

func appendURLSet(existing []model.OutboundURL, rawList []any, quotedID, quotePermalinkExpanded string) []model.OutboundURL {
	seen := make(map[string]struct{}, len(existing))
	for _, u := range existing {
		key := firstNonEmpty(u.ResolvedURL, u.RawURL)
		if key != "" {
			seen[key] = struct{}{}
		}
	}
	for _, item := range rawList {
		m := asMap(item)
		if m == nil {
			continue
		}
		rawURL := asString(m["url"])
		expanded := asString(m["expanded_url"])
		display := asString(m["display_url"])
		resolved := firstNonEmpty(expanded, rawURL)
		if resolved == "" {
			continue
		}
		if isQuotedSelfLink(resolved, quotedID, quotePermalinkExpanded) {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		existing = append(existing, model.OutboundURL{
			RawURL:      firstNonEmpty(rawURL, resolved),
			ResolvedURL: resolved,
			DisplayURL:  display,
		})
	}
	return existing
}

func isQuotedSelfLink(candidate, quotedID, quotePermalinkExpanded string) bool {
	if quotedID == "" && quotePermalinkExpanded == "" {
		return false
	}
	cleanCand := strings.TrimSuffix(strings.SplitN(candidate, "?", 2)[0], "/")
	if quotePermalinkExpanded != "" {
		cleanPerm := strings.TrimSuffix(strings.SplitN(quotePermalinkExpanded, "?", 2)[0], "/")
		if strings.EqualFold(cleanCand, cleanPerm) {
			return true
		}
	}
	if quotedID != "" {
		if m := statusURLRe.FindStringSubmatch(cleanCand); len(m) == 2 && m[1] == quotedID {
			return true
		}
	}
	return false
}

func extractGraphQLMedia(legacy map[string]any) []model.MediaRef {
	var rawMedia []any
	if ext := asMap(legacy["extended_entities"]); ext != nil {
		rawMedia = asSlice(ext["media"])
	}
	if len(rawMedia) == 0 {
		if ent := asMap(legacy["entities"]); ent != nil {
			rawMedia = asSlice(ent["media"])
		}
	}
	if len(rawMedia) == 0 {
		return nil
	}
	var out []model.MediaRef
	for _, item := range rawMedia {
		m := asMap(item)
		if m == nil {
			continue
		}
		srcURL := firstNonEmpty(asString(m["media_url_https"]), asString(m["media_url"]))
		if srcURL == "" {
			continue
		}
		mType := asString(m["type"])
		kind := "image"
		if mType == "video" || mType == "animated_gif" {
			kind = "video_poster"
		}
		w, h := extractMediaDims(m)
		out = append(out, model.MediaRef{
			Kind:      kind,
			SourceURL: srcURL,
			AltText:   asString(m["ext_alt_text"]),
			Width:     w,
			Height:    h,
		})
	}
	return out
}

func extractMediaDims(m map[string]any) (int, int) {
	if orig := asMap(m["original_info"]); orig != nil {
		w := asInt(orig["width"])
		h := asInt(orig["height"])
		if w > 0 || h > 0 {
			return w, h
		}
	}
	if sizes := asMap(m["sizes"]); sizes != nil {
		if large := asMap(sizes["large"]); large != nil {
			return asInt(large["w"]), asInt(large["h"])
		}
	}
	return 0, 0
}

func extractGraphQLMetrics(tweet, legacy map[string]any) model.PostMetrics {
	var viewsCount int64
	if views := asMap(tweet["views"]); views != nil {
		viewsCount = asInt64(views["count"])
	}
	return model.PostMetrics{
		Replies:   asInt(legacy["reply_count"]),
		Reposts:   asInt(legacy["retweet_count"]),
		Likes:     asInt(legacy["favorite_count"]),
		Quotes:    asInt(legacy["quote_count"]),
		Bookmarks: asInt(legacy["bookmark_count"]),
		Views:     viewsCount,
	}
}

func parseNotificationsV2(root map[string]any) []model.CapturedPost {
	goMap := asMap(root["globalObjects"])
	if goMap == nil {
		return nil
	}
	tweetsMap := asMap(goMap["tweets"])
	usersMap := asMap(goMap["users"])
	if len(tweetsMap) == 0 {
		return nil
	}

	consumed := make(map[string]struct{})
	for _, rawTweet := range tweetsMap {
		if tm := asMap(rawTweet); tm != nil {
			if rtID := asString(tm["retweeted_status_id_str"]); rtID != "" {
				consumed[rtID] = struct{}{}
			}
			if qID := asString(tm["quoted_status_id_str"]); qID != "" {
				consumed[qID] = struct{}{}
			}
		}
	}

	var orderedIDs []string
	collectV2TimelineIDs(root["timeline"], &orderedIDs)
	if len(orderedIDs) == 0 {
		for id := range tweetsMap {
			if _, skip := consumed[id]; !skip {
				orderedIDs = append(orderedIDs, id)
			}
		}
		sort.Strings(orderedIDs)
	}

	var posts []model.CapturedPost
	seen := make(map[string]struct{})
	for _, id := range orderedIDs {
		tObj := asMap(tweetsMap[id])
		if tObj == nil {
			continue
		}
		p, ok := buildV2Tweet(tObj, tweetsMap, usersMap, make(map[string]bool), 0)
		if !ok || p.RemoteID == "" {
			continue
		}
		if _, dup := seen[p.RemoteID]; dup {
			continue
		}
		seen[p.RemoteID] = struct{}{}
		posts = append(posts, p)
	}
	return posts
}

func collectV2TimelineIDs(v any, out *[]string) {
	switch node := v.(type) {
	case map[string]any:
		if tweetRef := asMap(node["tweet"]); tweetRef != nil {
			if id := asString(tweetRef["id"]); id != "" {
				*out = append(*out, id)
				return
			}
		}
		for _, val := range node {
			collectV2TimelineIDs(val, out)
		}
	case []any:
		for _, item := range node {
			collectV2TimelineIDs(item, out)
		}
	}
}

func buildV2Tweet(tObj, tweetsMap, usersMap map[string]any, visited map[string]bool, depth int) (model.CapturedPost, bool) {
	if tObj == nil || depth > 2 {
		return model.CapturedPost{}, false
	}
	remoteID := firstNonEmpty(asString(tObj["id_str"]), asString(tObj["id"]))
	if remoteID != "" {
		if visited[remoteID] {
			return model.CapturedPost{}, false
		}
		visited[remoteID] = true
		defer delete(visited, remoteID)
	}

	if rtID := asString(tObj["retweeted_status_id_str"]); rtID != "" {
		if origObj := asMap(tweetsMap[rtID]); origObj != nil {
			retweeter := asMap(usersMap[asString(tObj["user_id_str"])])
			p, ok := buildV2Tweet(origObj, tweetsMap, usersMap, visited, depth+1)
			if !ok {
				return model.CapturedPost{}, false
			}
			if retweeter != nil {
				p.RepostedByHandle = strings.TrimPrefix(asString(retweeter["screen_name"]), "@")
				p.RepostedByName = firstNonEmpty(asString(retweeter["name"]), p.RepostedByHandle)
			}
			return p, true
		}
	}

	if remoteID == "" {
		return model.CapturedPost{}, false
	}
	userObj := asMap(usersMap[asString(tObj["user_id_str"])])
	handle := strings.TrimPrefix(asString(userObj["screen_name"]), "@")
	if handle == "" {
		return model.CapturedPost{}, false
	}
	name := firstNonEmpty(asString(userObj["name"]), handle)
	avatar := asString(userObj["profile_image_url_https"])

	var quoted *model.QuotedPost
	qID := asString(tObj["quoted_status_id_str"])
	if qID != "" && depth == 0 {
		if qObj := asMap(tweetsMap[qID]); qObj != nil {
			if qp, ok := buildV2Tweet(qObj, tweetsMap, usersMap, visited, depth+1); ok {
				pub := qp.PublishedAt
				quoted = &model.QuotedPost{
					RemoteID:     qp.RemoteID,
					AuthorHandle: qp.AuthorHandle,
					AuthorName:   qp.AuthorName,
					AuthorURL:    qp.AuthorURL,
					BodyText:     qp.BodyText,
					Permalink:    qp.Permalink,
					PublishedAt:  &pub,
					Media:        qp.Media,
					OutboundURLs: qp.OutboundURLs,
				}
			}
		}
	}

	var outbound []model.OutboundURL
	if ent := asMap(tObj["entities"]); ent != nil {
		outbound = appendURLSet(outbound, asSlice(ent["urls"]), qID, "")
	}
	inReplyToID := asString(tObj["in_reply_to_status_id_str"])
	bodyText := html.UnescapeString(firstNonEmpty(asString(tObj["full_text"]), asString(tObj["text"])))
	var rawJSON string
	if depth == 0 {
		rawBytes, _ := json.Marshal(tObj)
		rawJSON = string(rawBytes)
	}

	return model.CapturedPost{
		Platform:        model.PlatformX,
		RemoteID:        remoteID,
		ConversationID:  asString(tObj["conversation_id_str"]),
		InReplyToID:     inReplyToID,
		InReplyToAuthor: asString(tObj["in_reply_to_screen_name"]),
		AuthorHandle:    handle,
		AuthorName:      name,
		AuthorURL:       "https://x.com/" + handle,
		AuthorAvatarURL: avatar,
		BodyText:        bodyText,
		Permalink:       fmt.Sprintf("https://x.com/%s/status/%s", handle, remoteID),
		PublishedAt:     parseXTime(asString(tObj["created_at"])),
		OutboundURLs:    outbound,
		Media:           extractGraphQLMedia(tObj),
		QuotedPost:      quoted,
		Metrics: model.PostMetrics{
			Replies:   asInt(tObj["reply_count"]),
			Reposts:   asInt(tObj["retweet_count"]),
			Likes:     asInt(tObj["favorite_count"]),
			Quotes:    asInt(tObj["quote_count"]),
			Bookmarks: asInt(tObj["bookmark_count"]),
		},
		IsReply: inReplyToID != "",
		RawJSON: rawJSON,
	}, true
}

func detectJSONErrors(root map[string]any) (adapters.ChallengeKind, string) {
	errs := asSlice(root["errors"])
	for _, item := range errs {
		m := asMap(item)
		if m == nil {
			continue
		}
		code := asInt(m["code"])
		msg := asString(m["message"])
		low := strings.ToLower(msg)
		if code == 88 || strings.Contains(low, "rate limit") || strings.Contains(low, "too many requests") {
			return adapters.ChallengeRateLimited, firstNonEmpty(msg, "x api rate limit exceeded")
		}
		if code == 32 || code == 64 || code == 239 || code == 326 ||
			strings.Contains(low, "authenticate") ||
			strings.Contains(low, "login") ||
			strings.Contains(low, "suspended") ||
			strings.Contains(low, "locked") {
			return adapters.ChallengeLogin, firstNonEmpty(msg, "x authentication required")
		}
	}
	return adapters.ChallengeNone, ""
}

func parseXTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{twitterDateFmt, time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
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
