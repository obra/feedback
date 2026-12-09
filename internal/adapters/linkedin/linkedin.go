package linkedin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/model"
)

const loginURL = "https://www.linkedin.com/login"

var (
	validSlugRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	activityURNRe = regexp.MustCompile(`urn:li:(?:activity|ugcPost|share):[0-9]+`)
	textURLRe     = regexp.MustCompile(`https?://[^\s<>"'\]]+`)
	relTimeRe     = regexp.MustCompile(`(?i)\b(\d+)\s*(yr|mo|s|m|h|d|w)\b`)
)

// Adapter implements adapters.Adapter for LinkedIn.
type Adapter struct{}

// New returns a new LinkedIn platform adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Platform() string {
	return model.PlatformLinkedIn
}

func (a *Adapter) SourceKinds() []string {
	return []string{
		model.KindFollowing,
		model.KindMentions,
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
		return "https://www.linkedin.com/feed/?sortBy=date_posted", nil
	case model.KindMentions:
		return "https://www.linkedin.com/notifications/", nil
	case model.KindProfile:
		return parseProfileTarget(src.Target)
	case model.KindSearch:
		q := strings.TrimSpace(src.Target)
		if q == "" {
			return "", errors.New("linkedin search query cannot be empty")
		}
		return fmt.Sprintf("https://www.linkedin.com/search/results/content/?keywords=%s&sortBy=%%22date_posted%%22", url.QueryEscape(q)), nil
	default:
		return "", fmt.Errorf("unsupported linkedin source kind %q", src.Kind)
	}
}

func (a *Adapter) NeedsSSRData() bool {
	return false
}

func (a *Adapter) PreScrollJS(src model.Source) string {
	return ""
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
	if !isLinkedInHost(u.Hostname()) {
		return false
	}
	p := u.Path
	return strings.HasPrefix(p, "/voyager/api/graphql") ||
		strings.HasPrefix(p, "/voyager/api/feed/updates") ||
		strings.HasPrefix(p, "/voyager/api/voyagerFeedDash") ||
		strings.HasPrefix(p, "/voyager/api/identity/dash/")
}

func (a *Adapter) ParseResponse(src model.Source, reqURL string, body []byte) (adapters.ParseResult, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return adapters.ParseResult{}, nil
	}

	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return adapters.ParseResult{}, fmt.Errorf("decode linkedin json: %w", err)
	}

	urnMap := make(map[string]map[string]any)
	included := asSlice(root["included"])
	for _, item := range included {
		m := asMap(item)
		if m == nil {
			continue
		}
		if urn := firstNonEmpty(asString(m["entityUrn"]), asString(m["urn"])); urn != "" {
			urnMap[urn] = m
		}
	}

	reshareTargets := make(map[string]bool)
	for _, item := range included {
		m := asMap(item)
		if m == nil {
			continue
		}
		if targetURN := asString(m["*resharedUpdate"]); targetURN != "" {
			reshareTargets[targetURN] = true
		}
		if inner := asMap(m["resharedUpdate"]); inner != nil {
			if innerURN := firstNonEmpty(asString(inner["entityUrn"]), asString(inner["urn"])); innerURN != "" {
				reshareTargets[innerURN] = true
			}
		}
	}

	var candidates []map[string]any
	seenEntityURNs := make(map[string]bool)

	var topRefs []string
	collectElementURNs(root["data"], &topRefs)
	for _, urn := range topRefs {
		if m, ok := urnMap[urn]; ok && !seenEntityURNs[urn] {
			seenEntityURNs[urn] = true
			candidates = append(candidates, m)
		}
	}

	for _, item := range asSlice(root["elements"]) {
		if m := asMap(item); m != nil && looksLikeUpdate(m) {
			candidates = append(candidates, m)
		}
	}
	collectInlineUpdates(root["data"], &candidates)

	var posts []model.CapturedPost
	seenPostID := make(map[string]struct{})
	now := time.Now().UTC()
	collectPosts := func(items []map[string]any) {
		for _, cand := range items {
			p, ok := parseUpdate(cand, urnMap, now, map[string]bool{})
			if !ok || p.RemoteID == "" {
				continue
			}
			if _, dup := seenPostID[p.RemoteID]; dup {
				continue
			}
			seenPostID[p.RemoteID] = struct{}{}
			posts = append(posts, p)
		}
	}
	collectPosts(candidates)

	if len(posts) == 0 {
		var fallback []map[string]any
		for _, item := range included {
			m := asMap(item)
			if m == nil || !looksLikeUpdate(m) {
				continue
			}
			urn := firstNonEmpty(asString(m["entityUrn"]), asString(m["urn"]))
			if urn != "" && (seenEntityURNs[urn] || reshareTargets[urn]) {
				continue
			}
			if urn != "" {
				seenEntityURNs[urn] = true
			}
			fallback = append(fallback, m)
		}
		collectPosts(fallback)
	}

	if len(posts) == 0 {
		if kind, reason := detectJSONChallenge(root); kind != adapters.ChallengeNone {
			return adapters.ParseResult{
				Challenge: kind,
				Reason:    reason,
			}, nil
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
		p := strings.TrimSuffix(strings.ToLower(u.Path), "/")
		if hasPathPrefix(p, "/login") ||
			hasPathPrefix(p, "/uas/login") ||
			hasPathPrefix(p, "/authwall") ||
			hasPathPrefix(p, "/checkpoint") {
			return adapters.ChallengeLogin, "linkedin login or checkpoint redirect: " + pageURL
		}
	} else {
		lowURL := strings.ToLower(pageURL)
		if strings.Contains(lowURL, "/checkpoint/") ||
			strings.Contains(lowURL, "/uas/login") ||
			strings.Contains(lowURL, "/authwall") {
			return adapters.ChallengeLogin, "linkedin login or checkpoint redirect: " + pageURL
		}
	}

	normTitle := strings.TrimSpace(strings.ToLower(title))
	if normTitle == "too many requests" || strings.HasPrefix(normTitle, "rate limit exceeded") {
		return adapters.ChallengeRateLimited, "linkedin rate limit detected"
	}
	if normTitle == "sign in" ||
		strings.HasPrefix(normTitle, "sign in |") ||
		strings.HasPrefix(normTitle, "sign in to linkedin") ||
		strings.Contains(normTitle, "linkedin login") ||
		strings.HasPrefix(normTitle, "security verification") ||
		normTitle == "authwall" {
		return adapters.ChallengeLogin, "linkedin challenge title detected: " + title
	}

	trimmedBody := strings.TrimSpace(bodySnippet)
	if len(trimmedBody) > 0 && len(trimmedBody) < 600 {
		normBody := strings.ToLower(trimmedBody)
		if strings.Contains(normBody, "http 429 too many requests") ||
			strings.HasPrefix(normBody, "too many requests") ||
			strings.Contains(normBody, "you have exceeded the maximum number of requests") ||
			strings.Contains(normBody, "sorry, you are rate limited") {
			return adapters.ChallengeRateLimited, "linkedin rate limit detected"
		}
		if strings.Contains(normBody, "let's do a quick security check") ||
			strings.Contains(normBody, "please complete a security verification") ||
			strings.HasPrefix(normBody, "security verification") ||
			strings.HasPrefix(normBody, "sign in to view") ||
			strings.HasPrefix(normBody, "sign in to linkedin") {
			return adapters.ChallengeLogin, "linkedin challenge interstitial detected"
		}
	}

	return adapters.ChallengeNone, ""
}

func (a *Adapter) DOMFallbackJS(src model.Source) string {
	return `(() => {
  const nodes = document.querySelectorAll('[data-urn^="urn:li:activity:"], [data-id^="urn:li:activity:"]');
  const out = [];
  const seen = new Set();
  for (const el of nodes) {
    const urn = el.getAttribute("data-urn") || el.getAttribute("data-id") || "";
    if (!urn || seen.has(urn)) continue;
    seen.add(urn);
    const actorLink = el.querySelector('a[href*="/in/"], a[href*="/company/"]');
    const authorURL = actorLink ? actorLink.href.split("?")[0] : "";
    let authorHandle = "";
    const hm = authorURL.match(/\/(?:in|company)\/([^/?#]+)/);
    if (hm) authorHandle = hm[1];
    const actorNameEl = el.querySelector('.update-components-actor__name span[aria-hidden="true"], .feed-shared-actor__name');
    const authorName = actorNameEl ? (actorNameEl.innerText || "").trim() : authorHandle;
    const textEl = el.querySelector('.update-components-text, .feed-shared-update-v2__description');
    const bodyText = textEl ? (textEl.innerText || "").trim() : "";
    const timeEl = el.querySelector('.update-components-actor__sub-description span[aria-hidden="true"], time');
    const publishedAt = timeEl ? (timeEl.getAttribute("datetime") || (timeEl.innerText || "").trim()) : "";
    const media = [];
    for (const img of el.querySelectorAll('.update-components-image img[src], .feed-shared-image img[src]')) {
      media.push({ kind: "image", source_url: img.src, alt_text: img.alt || "" });
    }
    for (const vid of el.querySelectorAll("video[poster]")) {
      if (vid.poster) media.push({ kind: "video_poster", source_url: vid.poster });
    }
    const outbound = [];
    for (const a of el.querySelectorAll('.update-components-article a[href^="http"], .update-components-text a[href^="http"]')) {
      outbound.push({ raw_url: a.href, resolved_url: a.href });
    }
    out.push({
      remote_id: urn,
      author_handle: authorHandle,
      author_name: authorName,
      author_url: authorURL,
      body_text: bodyText,
      permalink: "https://www.linkedin.com/feed/update/" + urn + "/",
      published_at: publishedAt,
      media: media,
      outbound_urls: outbound
    });
  }
  return JSON.stringify(out);
})()`
}

type domUpdate struct {
	RemoteID         string              `json:"remote_id"`
	AuthorHandle     string              `json:"author_handle"`
	AuthorName       string              `json:"author_name"`
	AuthorURL        string              `json:"author_url"`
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

	var items []domUpdate
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, fmt.Errorf("decode linkedin dom fallback: %w", err)
	}

	now := time.Now().UTC()
	out := make([]model.CapturedPost, 0, len(items))
	seen := make(map[string]struct{})
	for _, it := range items {
		urn := strings.TrimSpace(it.RemoteID)
		if urn == "" {
			urn = extractActivityURN(it.Permalink)
		}
		if urn == "" {
			continue
		}
		if _, dup := seen[urn]; dup {
			continue
		}
		seen[urn] = struct{}{}

		handle := strings.TrimSpace(it.AuthorHandle)
		if handle == "" && it.AuthorURL != "" {
			handle = extractSlugFromAuthorURL(it.AuthorURL)
		}
		authorName := firstNonEmpty(strings.TrimSpace(it.AuthorName), handle)
		permalink := strings.TrimSpace(it.Permalink)
		if permalink == "" {
			permalink = fmt.Sprintf("https://www.linkedin.com/feed/update/%s/", urn)
		}
		pubAt := parseFlexibleTime(it.PublishedAt, now)

		out = append(out, model.CapturedPost{
			Platform:         model.PlatformLinkedIn,
			RemoteID:         urn,
			AuthorHandle:     handle,
			AuthorName:       authorName,
			AuthorURL:        strings.TrimSpace(it.AuthorURL),
			RepostedByHandle: strings.TrimSpace(it.RepostedByHandle),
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

func parseProfileTarget(target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", errors.New("linkedin profile target cannot be empty")
	}
	if strings.Contains(t, "://") {
		u, err := url.Parse(t)
		if err != nil || !isLinkedInHost(u.Hostname()) {
			return "", fmt.Errorf("invalid linkedin profile url %q", target)
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 && (parts[0] == "in" || parts[0] == "company") {
			slug := parts[1]
			if !isValidSlug(slug) {
				return "", fmt.Errorf("invalid linkedin slug %q", slug)
			}
			if parts[0] == "company" {
				return "https://www.linkedin.com/company/" + slug + "/posts/", nil
			}
			return "https://www.linkedin.com/in/" + slug + "/recent-activity/all/", nil
		}
		return "", fmt.Errorf("unsupported linkedin profile path %q", u.Path)
	}

	t = strings.Trim(t, "/")
	if strings.HasPrefix(t, "company/") {
		slug := strings.SplitN(strings.TrimPrefix(t, "company/"), "/", 2)[0]
		if !isValidSlug(slug) {
			return "", fmt.Errorf("invalid linkedin company slug %q", slug)
		}
		return "https://www.linkedin.com/company/" + slug + "/posts/", nil
	}
	if strings.HasPrefix(t, "in/") {
		slug := strings.SplitN(strings.TrimPrefix(t, "in/"), "/", 2)[0]
		if !isValidSlug(slug) {
			return "", fmt.Errorf("invalid linkedin profile slug %q", slug)
		}
		return "https://www.linkedin.com/in/" + slug + "/recent-activity/all/", nil
	}
	t = strings.TrimPrefix(t, "@")
	if !isValidSlug(t) {
		return "", fmt.Errorf("invalid linkedin profile slug %q", target)
	}
	return "https://www.linkedin.com/in/" + t + "/recent-activity/all/", nil
}

func isValidSlug(slug string) bool {
	return slug != "." && slug != ".." && validSlugRe.MatchString(slug)
}

func isLinkedInHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "linkedin.com" || strings.HasSuffix(h, ".linkedin.com")
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func collectElementURNs(v any, out *[]string) {
	switch node := v.(type) {
	case map[string]any:
		if elems := asSlice(node["*elements"]); len(elems) > 0 {
			for _, e := range elems {
				if s, ok := e.(string); ok && strings.Contains(s, "urn:li:") {
					*out = append(*out, s)
				}
			}
		}
		for _, val := range node {
			collectElementURNs(val, out)
		}
	case []any:
		for _, item := range node {
			collectElementURNs(item, out)
		}
	}
}

func collectInlineUpdates(v any, out *[]map[string]any) {
	switch node := v.(type) {
	case map[string]any:
		if elems := asSlice(node["elements"]); len(elems) > 0 {
			for _, item := range elems {
				if m := asMap(item); m != nil && looksLikeUpdate(m) {
					*out = append(*out, m)
				}
			}
		}
		for _, val := range node {
			collectInlineUpdates(val, out)
		}
	case []any:
		for _, item := range node {
			collectInlineUpdates(item, out)
		}
	}
}

func looksLikeUpdate(m map[string]any) bool {
	t := asString(m["$type"])
	if strings.Contains(t, "Update") {
		return true
	}
	urn := firstNonEmpty(asString(m["entityUrn"]), asString(m["urn"]))
	if strings.Contains(urn, ":fsd_update:") || strings.Contains(urn, ":fs_updateV2:") || strings.Contains(urn, ":activity:") {
		_, hasComm := m["commentary"]
		_, hasActor := m["actor"]
		_, hasActorPtr := m["*actor"]
		_, hasReshare := m["resharedUpdate"]
		_, hasResharePtr := m["*resharedUpdate"]
		return hasComm || hasActor || hasActorPtr || hasReshare || hasResharePtr
	}
	return false
}

func parseUpdate(u map[string]any, urnMap map[string]map[string]any, now time.Time, visited map[string]bool) (model.CapturedPost, bool) {
	if u == nil {
		return model.CapturedPost{}, false
	}
	entityKey := firstNonEmpty(asString(u["entityUrn"]), asString(u["urn"]))
	if entityKey != "" {
		if visited[entityKey] {
			return model.CapturedPost{}, false
		}
		visited[entityKey] = true
	}

	actor := resolveField(u, "actor", urnMap)
	authorName, authorHandle, authorURL, avatarURL, subDesc := extractActor(actor)

	comm := resolveField(u, "commentary", urnMap)
	bodyText, commLinks := extractCommentary(comm)

	reshare := resolveField(u, "resharedUpdate", urnMap)
	if bodyText == "" && reshare != nil {
		inner, ok := parseUpdate(reshare, urnMap, now, visited)
		if !ok {
			return model.CapturedPost{}, false
		}
		inner.RepostedByHandle = firstNonEmpty(authorHandle, authorName)
		inner.RepostedByName = firstNonEmpty(authorName, authorHandle)
		return inner, true
	}

	var quoted *model.QuotedPost
	if reshare != nil {
		if qp, ok := parseUpdate(reshare, urnMap, now, visited); ok {
			var pubPtr *time.Time
			if !qp.PublishedAt.IsZero() {
				t := qp.PublishedAt
				pubPtr = &t
			}
			quoted = &model.QuotedPost{
				RemoteID:     qp.RemoteID,
				AuthorHandle: qp.AuthorHandle,
				AuthorName:   qp.AuthorName,
				AuthorURL:    qp.AuthorURL,
				BodyText:     qp.BodyText,
				Permalink:    qp.Permalink,
				PublishedAt:  pubPtr,
				Media:        qp.Media,
				OutboundURLs: qp.OutboundURLs,
			}
		}
	}

	canonURN := extractCanonicalURN(u, urnMap)
	if canonURN == "" {
		return model.CapturedPost{}, false
	}

	content := resolveField(u, "content", urnMap)
	contentURLs, media := extractContent(content, urnMap)

	var outbound []model.OutboundURL
	seenURL := make(map[string]struct{})
	addOutbound := func(o model.OutboundURL) {
		key := firstNonEmpty(o.ResolvedURL, o.RawURL)
		if key == "" {
			return
		}
		if _, dup := seenURL[key]; dup {
			return
		}
		seenURL[key] = struct{}{}
		outbound = append(outbound, o)
	}
	for _, o := range contentURLs {
		addOutbound(o)
	}
	for _, o := range commLinks {
		addOutbound(o)
	}
	for _, match := range textURLRe.FindAllString(bodyText, -1) {
		cleaned := strings.TrimRight(match, ".,;:!?)")
		addOutbound(model.OutboundURL{RawURL: cleaned, ResolvedURL: cleaned})
	}

	if bodyText == "" && len(outbound) == 0 && len(media) == 0 && quoted == nil {
		return model.CapturedPost{}, false
	}

	metrics := extractMetrics(u, urnMap)
	pubAt := extractTimestamp(u, urnMap, subDesc, now)
	if authorHandle == "" {
		authorHandle = sanitizeHandle(authorName)
	}

	rawBytes, _ := json.Marshal(u)
	return model.CapturedPost{
		Platform:        model.PlatformLinkedIn,
		RemoteID:        canonURN,
		AuthorHandle:    authorHandle,
		AuthorName:      authorName,
		AuthorURL:       authorURL,
		AuthorAvatarURL: avatarURL,
		BodyText:        bodyText,
		Permalink:       fmt.Sprintf("https://www.linkedin.com/feed/update/%s/", canonURN),
		PublishedAt:     pubAt,
		OutboundURLs:    outbound,
		Media:           media,
		QuotedPost:      quoted,
		Metrics:         metrics,
		RawJSON:         string(rawBytes),
	}, true
}

func resolveField(m map[string]any, field string, urnMap map[string]map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	if obj := asMap(m[field]); obj != nil {
		return obj
	}
	if ptr := asString(m["*"+field]); ptr != "" {
		if obj, ok := urnMap[ptr]; ok {
			return obj
		}
	}
	if ptr := asString(m[field]); strings.HasPrefix(ptr, "urn:li:") {
		if obj, ok := urnMap[ptr]; ok {
			return obj
		}
	}
	return nil
}

func extractCanonicalURN(u map[string]any, urnMap map[string]map[string]any) string {
	if meta := resolveField(u, "metadata", urnMap); meta != nil {
		if b := asString(meta["backendUrn"]); b != "" {
			if extracted := extractActivityURN(b); extracted != "" {
				return extracted
			}
			return b
		}
	}
	if um := resolveField(u, "updateMetadata", urnMap); um != nil {
		if b := asString(um["urn"]); b != "" {
			if extracted := extractActivityURN(b); extracted != "" {
				return extracted
			}
			return b
		}
	}
	for _, raw := range []string{asString(u["entityUrn"]), asString(u["urn"])} {
		if extracted := extractActivityURN(raw); extracted != "" {
			return extracted
		}
	}
	return ""
}

func extractActivityURN(raw string) string {
	if m := activityURNRe.FindString(raw); m != "" {
		return m
	}
	return ""
}

func extractActor(actor map[string]any) (name, handle, authorURL, avatarURL, subDesc string) {
	if actor == nil {
		return "", "", "", "", ""
	}
	if nameObj := asMap(actor["name"]); nameObj != nil {
		name = asString(nameObj["text"])
	} else {
		name = asString(actor["name"])
	}
	if subObj := asMap(actor["subDescription"]); subObj != nil {
		subDesc = asString(subObj["text"])
	}
	var navTarget string
	if nav := asMap(actor["navigationContext"]); nav != nil {
		navTarget = asString(nav["actionTarget"])
	}
	navTarget = firstNonEmpty(navTarget, asString(actor["navigationUrl"]))
	if navTarget != "" {
		authorURL = cleanActorURL(navTarget)
		handle = extractSlugFromAuthorURL(authorURL)
	}
	if img := asMap(actor["image"]); img != nil {
		avatarURL = extractActorAvatar(img)
	}
	return strings.TrimSpace(name), handle, authorURL, avatarURL, subDesc
}

func extractActorAvatar(img map[string]any) string {
	for _, attr := range asSlice(img["attributes"]) {
		am := asMap(attr)
		if am == nil {
			continue
		}
		if dd := asMap(am["detailData"]); dd != nil {
			if pic := asMap(dd["nonEntityProfilePicture"]); pic != nil {
				if u, _, _ := extractVectorImage(asMap(pic["vectorImage"])); u != "" {
					return u
				}
			}
			if pic := asMap(dd["companyLogo"]); pic != nil {
				if u, _, _ := extractVectorImage(asMap(pic["vectorImage"])); u != "" {
					return u
				}
			}
		}
		if mp := asMap(am["miniProfile"]); mp != nil {
			if u, _, _ := extractVectorImage(asMap(mp["picture"])); u != "" {
				return u
			}
		}
		if u, _, _ := extractVectorImage(asMap(am["vectorImage"])); u != "" {
			return u
		}
	}
	return ""
}

func extractCommentary(comm map[string]any) (string, []model.OutboundURL) {
	if comm == nil {
		return "", nil
	}
	var body string
	var urls []model.OutboundURL
	if txtObj := asMap(comm["text"]); txtObj != nil {
		body = asString(txtObj["text"])
		for _, attr := range asSlice(txtObj["attributes"]) {
			am := asMap(attr)
			if am == nil {
				continue
			}
			if dd := asMap(am["detailData"]); dd != nil {
				if hl := asMap(dd["hyperlink"]); hl != nil {
					if u := asString(hl["url"]); u != "" {
						urls = append(urls, model.OutboundURL{RawURL: u, ResolvedURL: u})
					}
				}
			}
			if link := asString(am["link"]); link != "" {
				urls = append(urls, model.OutboundURL{RawURL: link, ResolvedURL: link})
			}
		}
	} else {
		body = asString(comm["text"])
	}
	return strings.TrimSpace(body), urls
}

func extractContent(content map[string]any, urnMap map[string]map[string]any) ([]model.OutboundURL, []model.MediaRef) {
	if content == nil {
		return nil, nil
	}
	var urls []model.OutboundURL
	var media []model.MediaRef

	art := resolveField(content, "articleComponent", urnMap)
	if art == nil {
		art = asMap(content["com.linkedin.voyager.feed.render.ArticleComponent"])
	}
	if art == nil && strings.Contains(asString(content["$type"]), "ArticleComponent") {
		art = content
	}
	if art != nil {
		if u := extractArticleURL(art); u.ResolvedURL != "" {
			urls = append(urls, u)
		}
	}
	imgComp := resolveField(content, "imageComponent", urnMap)
	if imgComp == nil {
		imgComp = asMap(content["com.linkedin.voyager.feed.render.ImageComponent"])
	}
	if imgComp != nil {
		for _, item := range asSlice(imgComp["images"]) {
			im := asMap(item)
			if im == nil {
				continue
			}
			alt := asString(im["accessibilityText"])
			for _, attr := range asSlice(im["attributes"]) {
				am := asMap(attr)
				if am == nil {
					continue
				}
				if src, w, h := extractVectorImage(asMap(am["vectorImage"])); src != "" {
					media = append(media, model.MediaRef{
						Kind:      "image",
						SourceURL: src,
						AltText:   alt,
						Width:     w,
						Height:    h,
					})
				}
			}
		}
	}
	vidComp := resolveField(content, "linkedInVideoComponent", urnMap)
	if vidComp == nil {
		vidComp = asMap(content["com.linkedin.voyager.feed.render.LinkedInVideoComponent"])
	}
	if vidComp != nil {
		if src, w, h := extractVectorImage(asMap(vidComp["thumbnail"])); src != "" {
			media = append(media, model.MediaRef{
				Kind:      "video_poster",
				SourceURL: src,
				Width:     w,
				Height:    h,
			})
		}
	}
	docComp := resolveField(content, "documentComponent", urnMap)
	if docComp == nil {
		docComp = asMap(content["com.linkedin.voyager.feed.render.DocumentComponent"])
	}
	if docComp != nil {
		if doc := asMap(docComp["document"]); doc != nil {
			title := asString(doc["title"])
			if trans := asString(doc["transcribedDocumentUrl"]); trans != "" {
				urls = append(urls, model.OutboundURL{RawURL: trans, ResolvedURL: trans, Title: title})
			}
			for _, page := range asSlice(doc["coverPages"]) {
				pm := asMap(page)
				if pm == nil {
					continue
				}
				if src, w, h := extractVectorImage(pm); src != "" {
					media = append(media, model.MediaRef{Kind: "image", SourceURL: src, Width: w, Height: h})
				}
			}
		}
	}
	return urls, media
}

func extractArticleURL(art map[string]any) model.OutboundURL {
	var targetURL, title string
	if nav := asMap(art["navigationContext"]); nav != nil {
		targetURL = asString(nav["actionTarget"])
	}
	targetURL = firstNonEmpty(targetURL, asString(art["url"]))
	if titleObj := asMap(art["title"]); titleObj != nil {
		title = asString(titleObj["text"])
	} else {
		title = asString(art["title"])
	}
	return model.OutboundURL{
		RawURL:      targetURL,
		ResolvedURL: targetURL,
		Title:       strings.TrimSpace(title),
	}
}

func extractVectorImage(vi map[string]any) (string, int, int) {
	if vi == nil {
		return "", 0, 0
	}
	rootURL := asString(vi["rootUrl"])
	if rootURL == "" {
		return "", 0, 0
	}
	var bestSeg string
	var bestW, bestH int
	for _, a := range asSlice(vi["artifacts"]) {
		am := asMap(a)
		if am == nil {
			continue
		}
		seg := asString(am["fileIdentifyingUrlPathSegment"])
		if seg == "" {
			continue
		}
		w := asInt(am["width"])
		h := asInt(am["height"])
		if bestSeg == "" || w >= bestW {
			bestSeg = seg
			bestW = w
			bestH = h
		}
	}
	if bestSeg == "" {
		return "", 0, 0
	}
	return rootURL + bestSeg, bestW, bestH
}

func extractMetrics(u map[string]any, urnMap map[string]map[string]any) model.PostMetrics {
	sd := resolveField(u, "socialDetail", urnMap)
	if sd == nil {
		return model.PostMetrics{}
	}
	counts := resolveField(sd, "totalSocialActivityCounts", urnMap)
	if counts == nil {
		return model.PostMetrics{}
	}
	return model.PostMetrics{
		Likes:   asInt(counts["numLikes"]),
		Replies: asInt(counts["numComments"]),
		Reposts: asInt(counts["numShares"]),
	}
}

func extractTimestamp(u map[string]any, urnMap map[string]map[string]any, subDesc string, now time.Time) time.Time {
	if meta := resolveField(u, "metadata", urnMap); meta != nil {
		if ms := asInt64(meta["createdAt"]); ms > 0 {
			return time.UnixMilli(ms).UTC()
		}
	}
	if um := resolveField(u, "updateMetadata", urnMap); um != nil {
		if ms := asInt64(um["createdAt"]); ms > 0 {
			return time.UnixMilli(ms).UTC()
		}
	}
	if ms := asInt64(u["createdAt"]); ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	if t := parseRelativeTime(subDesc, now); !t.IsZero() {
		return t
	}
	return time.Time{}
}

func parseFlexibleTime(raw string, now time.Time) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return parseRelativeTime(s, now)
}

func parseRelativeTime(raw string, now time.Time) time.Time {
	m := relTimeRe.FindStringSubmatch(raw)
	if len(m) != 3 {
		return time.Time{}
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 {
		return time.Time{}
	}
	unit := strings.ToLower(m[2])
	var d time.Duration
	switch unit {
	case "s":
		d = time.Duration(n) * time.Second
	case "m":
		d = time.Duration(n) * time.Minute
	case "h":
		d = time.Duration(n) * time.Hour
	case "d":
		d = time.Duration(n) * 24 * time.Hour
	case "w":
		d = time.Duration(n) * 7 * 24 * time.Hour
	case "mo":
		d = time.Duration(n) * 30 * 24 * time.Hour
	case "yr":
		d = time.Duration(n) * 365 * 24 * time.Hour
	default:
		return time.Time{}
	}
	return now.Add(-d).UTC()
}

func cleanActorURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func extractSlugFromAuthorURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && (parts[0] == "in" || parts[0] == "company") {
		return parts[1]
	}
	return ""
}

func sanitizeHandle(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func detectJSONChallenge(root map[string]any) (adapters.ChallengeKind, string) {
	status := asInt(root["status"])
	msg := strings.ToLower(asString(root["message"]))
	if status == 429 || strings.Contains(msg, "too many requests") || strings.Contains(msg, "rate limit") {
		return adapters.ChallengeRateLimited, "linkedin rate limited"
	}
	if status == 401 || status == 403 || strings.Contains(msg, "checkpoint") || strings.Contains(msg, "logged_out") || strings.Contains(msg, "login") {
		return adapters.ChallengeLogin, "linkedin login or checkpoint required"
	}
	return adapters.ChallengeNone, ""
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
