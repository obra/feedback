package linkedin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/model"
)

const loginURL = "https://www.linkedin.com/login"

var (
	validSlugRe                  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	activityURNRe                = regexp.MustCompile(`urn:li:(?:activity|ugcPost|share):[0-9]+`)
	textURLRe                    = regexp.MustCompile(`https?://[^\s<>"'\]]+`)
	relTimeRe                    = regexp.MustCompile(`(?i)\b(\d+)\s*(yr|mo|s|m|h|d|w)\b`)
	notifNoiseHeadlineRe         = regexp.MustCompile(`(?i)\b(?:reacted to|liked (?:your|a|this|the)|celebrated (?:your|a|this|the)|loved (?:your|a|this|the)|supported (?:your|a|this|the)|viewed your profile|impressions?)\b|\bfound (?:your|a|this|the)\b.*\binsightful\b|\breached\b.*\bviews?\b`)
	notifExplicitCommentActionRe = regexp.MustCompile(`(?i)\b(?:commented on|replied to)\b`)
	notifCommentReplyHeadlineRe  = regexp.MustCompile(`(?i)\b(?:commented|replied)\b`)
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
		return "https://www.linkedin.com/feed/?sortBy=date_posted", nil
	case model.KindMentions:
		return "https://www.linkedin.com/notifications/?filter=mentions_all", nil
	case model.KindReplies:
		return "https://www.linkedin.com/notifications/?filter=my_posts_comments", nil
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
		strings.HasPrefix(p, "/voyager/api/identity/dash/") ||
		strings.HasPrefix(p, "/voyager/api/voyagerIdentityDashNotificationCards") ||
		strings.HasPrefix(p, "/voyager/api/voyagerNotificationsDash")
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

	allowNotificationCards := src.Kind == model.KindMentions && !isUnfilteredBellNotificationResponse(reqURL, included)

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
		if m := asMap(item); m != nil && (looksLikeUpdate(m) || (allowNotificationCards && looksLikeNotificationCard(m))) {
			candidates = append(candidates, m)
		}
	}
	collectInlineUpdates(root["data"], &candidates)

	var posts []model.CapturedPost
	seenPostID := make(map[string]struct{})
	now := time.Now().UTC()
	collectPosts := func(items []map[string]any) {
		for _, cand := range items {
			var p model.CapturedPost
			var ok bool
			if looksLikeNotificationCard(cand) {
				if !allowNotificationCards {
					continue
				}
				p, ok = parseNotificationCard(cand, urnMap)
			} else {
				p, ok = parseUpdate(cand, urnMap, now, map[string]bool{})
			}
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
			if m == nil || (!looksLikeUpdate(m) && !(allowNotificationCards && looksLikeNotificationCard(m))) {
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
	if src.Kind == model.KindReplies || src.Kind == model.KindMentions {
		return notificationsDOMFallbackJS(src.Kind == model.KindReplies)
	}
	return `(() => {
  const nodes = document.querySelectorAll('[role="listitem"][componentkey^="update-card-"], [data-urn^="urn:li:activity:"], [data-id^="urn:li:activity:"]');
  const out = [];
  const seen = new Set();
  const urnRe = /urn:li:(?:activity|ugcPost|share):[0-9]+/;
  const relRe = /(?:^|[\s\u2022\u00b7|])(\d+\s*(?:yr|mo|s|m|h|d|w))(?=$|[\s\u2022\u00b7|])/i;
  function hashText(str) {
    let h = 2166136261;
    for (let i = 0; i < str.length; i++) {
      h ^= str.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return "sdui-" + (h >>> 0).toString(16);
  }
  function cleanAuthorName(raw) {
    if (!raw) return "";
    let s = raw.trim().replace(/^Photo\s+of\s+/i, "").trim();
    const m = s.match(/^(?:View\s+)?(.+?)(?:[\u2019']s?\s+profile\.?)$/i);
    if (m && m[1]) return m[1].trim();
    return s.split("\n")[0].replace(/\s*[\u2022\u00b7].*$/, "").trim();
  }
  for (const el of nodes) {
    if (el.querySelector('[data-testid="share-box"], .share-box-feed-entry__trigger')) continue;
    const sduiTextEl = el.querySelector('[data-testid="expandable-text-box"]');
    let isPromoted = false;
    for (const metaNode of el.querySelectorAll("span, p")) {
      if (sduiTextEl && sduiTextEl.contains(metaNode)) continue;
      if ((metaNode.textContent || "").trim().toLowerCase() === "promoted") {
        isPromoted = true;
        break;
      }
    }
    if (isPromoted) continue;
    const ck = el.getAttribute("componentkey") || "";
    let urn = el.getAttribute("data-urn") || el.getAttribute("data-id") || "";
    if (!urn && ck) {
      const cm = ck.match(urnRe);
      if (cm) urn = cm[0];
    }
    let linkPerm = "";
    for (const pl of el.querySelectorAll('a[href*="/feed/update/"], a[href*="/posts/"]')) {
      const rawHref = pl.getAttribute("href") || "";
      let decoded = rawHref;
      try { decoded = decodeURIComponent(rawHref); } catch (_e) {}
      const lm = decoded.match(urnRe);
      if (lm && !urn) urn = lm[0];
      if (!linkPerm && pl.href) linkPerm = pl.href.split("?")[0];
      if (!urn) {
        const pm = rawHref.match(/-(activity|ugcPost|share)-(\d+)/i);
        if (pm) {
          const kind = pm[1].toLowerCase() === "ugcpost" ? "ugcPost" : pm[1].toLowerCase();
          urn = "urn:li:" + kind + ":" + pm[2];
        }
      }
    }
    if (!urn) {
      const hm = (el.innerHTML || "").match(urnRe);
      if (hm) urn = hm[0];
    }
    const legacyTextEl = el.querySelector('.update-components-text, .feed-shared-update-v2__description');
    const bodyText = sduiTextEl ? (sduiTextEl.textContent || "").trim() : (legacyTextEl ? (legacyTextEl.innerText || "").trim() : "");
    function parseValidActor(a) {
      const rawActor = a.getAttribute("href") || a.href || "";
      if (!rawActor) return null;
      try {
        const au = new URL(rawActor, "https://www.linkedin.com");
        const ah = au.hostname.toLowerCase();
        const isLI = ah === "linkedin.com" || ah.endsWith(".linkedin.com");
        const pm = au.pathname.match(/^\/(?:in|company)\/([^/?#]+)/);
        if ((au.protocol === "http:" || au.protocol === "https:") && isLI && pm && pm[1] !== "." && pm[1] !== "..") {
          return { el: a, url: au.origin + au.pathname, handle: pm[1] };
        }
      } catch (_e) {}
      return null;
    }
    const actorLinks = Array.from(el.querySelectorAll('a[href*="/in/"], a[href*="/company/"]')).filter((a) => (!sduiTextEl || !sduiTextEl.contains(a)) && parseValidActor(a));
    const actorLink = actorLinks[0] || null;
    const actorParsed = actorLink ? parseValidActor(actorLink) : null;
    const authorURL = actorParsed ? actorParsed.url : "";
    const authorHandle = actorParsed ? actorParsed.handle : "";
    const actorNameEl = el.querySelector('.update-components-actor__name span[aria-hidden="true"], .feed-shared-actor__name');
    let authorName = actorNameEl ? (actorNameEl.innerText || "").trim() : "";
    if (!authorName) {
      for (const a of actorLinks) {
        const txt = cleanAuthorName(a.innerText || "");
        if (txt) { authorName = txt; break; }
        const aria = cleanAuthorName(a.getAttribute("aria-label") || "");
        if (aria) { authorName = aria; break; }
      }
    }
    if (!authorName) authorName = authorHandle;
    const media = [];
    const seenMedia = new Set();
    function addMedia(src, alt, isVid) {
      if (!src || seenMedia.has(src)) return;
      seenMedia.add(src);
      media.push({ kind: isVid ? "video_poster" : "image", source_url: src, alt_text: alt || "" });
    }
    for (const img of el.querySelectorAll('.update-components-image img[src], .feed-shared-image img[src]')) {
      addMedia(img.src, img.alt || "", false);
    }
    for (const img of el.querySelectorAll("img[src]")) {
      const src = img.src || "";
      const low = src.toLowerCase();
      if (!src || low.includes("profile-displayphoto") || low.includes("company-logo")) continue;
      if ((img.naturalWidth || 0) >= 200) {
        const isVid = low.includes("videocover") || low.includes("playlist/vid");
        addMedia(src, img.alt || "", isVid);
      }
    }
    for (const vid of el.querySelectorAll("video[poster]")) {
      if (vid.poster) addMedia(vid.poster, "", true);
    }
    const outbound = [];
    const seenOut = new Set();
    function addOut(rawUrl, resUrl) {
      const key = resUrl || rawUrl;
      if (!key || seenOut.has(key)) return;
      seenOut.add(key);
      outbound.push({ raw_url: rawUrl, resolved_url: resUrl });
    }
    for (const a of el.querySelectorAll('a[href*="/safety/go/"], a[href*="/safety/go?"], a[href^="http"]')) {
      const rawHref = a.href || a.getAttribute("href") || "";
      if (!rawHref) continue;
      try {
        const u = new URL(rawHref, "https://www.linkedin.com");
        const host = u.hostname.toLowerCase();
        const isLI = host === "linkedin.com" || host.endsWith(".linkedin.com");
        if (isLI && u.pathname.includes("/safety/go")) {
          const rawTarget = u.searchParams.get("url");
          if (rawTarget) {
            try {
              const tu = new URL(rawTarget);
              if ((tu.protocol === "http:" || tu.protocol === "https:") && tu.hostname) {
                addOut(rawHref, tu.href);
              }
            } catch (_e) {}
          }
          continue;
        }
        if ((u.protocol === "http:" || u.protocol === "https:") && !isLI) {
          addOut(rawHref, u.href);
        }
      } catch (_e) {}
    }
    for (const a of el.querySelectorAll('.update-components-article a[href^="http"], .update-components-text a[href^="http"]')) {
      addOut(a.href, a.href);
    }
    if (!bodyText && media.length === 0 && outbound.length === 0) continue;
    const contentSeed = bodyText.slice(0, 120) || (media[0] && media[0].source_url) || (outbound[0] && outbound[0].resolved_url) || "";
    const dedupeKey = urn || hashText((authorHandle || authorName) + "|" + contentSeed);
    if (!dedupeKey || seen.has(dedupeKey)) continue;
    seen.add(dedupeKey);
    let publishedAt = "";
    const timeEl = el.querySelector('.update-components-actor__sub-description span[aria-hidden="true"], time');
    if (timeEl) {
      publishedAt = timeEl.getAttribute("datetime") || (timeEl.innerText || "").trim();
    }
    if (!publishedAt) {
      for (const node of el.querySelectorAll("p, span")) {
        if (sduiTextEl && sduiTextEl.contains(node)) continue;
        const txt = (node.textContent || "").trim();
        if (!txt || txt.length > 40) continue;
        const tm = txt.match(relRe);
        if (tm && tm[1]) {
          publishedAt = tm[1].replace(/\s+/g, "");
          break;
        }
      }
    }
    const permalink = urn ? ("https://www.linkedin.com/feed/update/" + urn + "/") : (linkPerm || "https://www.linkedin.com/feed/");
    out.push({
      remote_id: urn,
      author_handle: authorHandle,
      author_name: authorName,
      author_url: authorURL,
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

func notificationsDOMFallbackJS(commentsOnly bool) string {
	return "(() => {\n  const commentsOnly = " + strconv.FormatBool(commentsOnly) + ";\n" + `  const anchorSel = 'a[href*="/feed/update/"], a[href*="highlightedUpdateUrn"]';
  const anchors = document.querySelectorAll(anchorSel);
  const out = [];
  const seenKeys = new Set();
  const urnRe = /urn:li:(?:activity|ugcPost|share):[0-9]+/;
  const relRe = /(?:^|[\s\u2022\u00b7|])(\d+\s*(?:yr|mo|s|m|h|d|w))(?=$|[\s\u2022\u00b7|])/i;
  const relStandAloneRe = /^[\s\u2022\u00b7|]*(\d+\s*(?:yr|mo|s|m|h|d|w))(?:\s*[\u2022\u00b7|]\s*edited)?[\s\u2022\u00b7|]*$/i;
  const countsRe = /^\d[\d,]*\s+(?:reactions?|likes?|comments?|reposts?)(?:\s*[\u00b7\u2022|]\s*\d[\d,]*\s+(?:reactions?|likes?|comments?|reposts?))*$/i;
  const noiseTypeRe = /^(REACTED_TO_|LIKED_|CELEBRATED_|LOVED_|SUPPORTED_|FOUND_INSIGHTFUL_|CURIOUS_|VIEWED_|IMPRESSION|FOLLOWED_|CONNECTED_|JOB_|BIRTHDAY_|WORK_ANNIVERSARY_)/i;
  const noiseHeadlineRe = /\b(?:reacted to|liked (?:your|a|this|the)|celebrated (?:your|a|this|the)|loved (?:your|a|this|the)|supported (?:your|a|this|the)|viewed your profile|impressions?)\b|\bfound (?:your|a|this|the)\b.*\binsightful\b|\breached\b.*\bviews?\b/i;
  const explicitCommentRe = /\b(?:commented on|replied to)\b/i;

  function isNoiseHeadline(headline) {
    if (!headline) return false;
    const nm = noiseHeadlineRe.exec(headline);
    if (!nm) return false;
    const cm = explicitCommentRe.exec(headline);
    if (cm && cm.index < nm.index) return false;
    return true;
  }

  function hashText(str) {
    let h = 2166136261;
    for (let i = 0; i < str.length; i++) {
      h ^= str.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return (h >>> 0).toString(16);
  }

  function safeDecode(s) {
    if (!s) return "";
    let cur = String(s).trim();
    if (/%[0-9A-Fa-f]{2}/.test(cur)) {
      try { cur = decodeURIComponent(cur); } catch (_e) {}
    }
    return cur;
  }

  function cleanAuthorName(raw) {
    if (!raw) return "";
    const line = String(raw).trim().split("\n")[0].replace(/\s*[\u2022\u00b7].*$/, "").trim();
    const hadPhoto = /^Photo\s+of\s+/i.test(line);
    let s = line.replace(/^Photo\s+of\s+/i, "").trim();
    const profRe = /[\u2019']s?\s+profile\.?$/i;
    let strippedProfile = false;
    if (profRe.test(s)) {
      s = s.replace(profRe, "").trim();
      strippedProfile = true;
    }
    if (!hadPhoto && strippedProfile) {
      s = s.replace(/^View\s+/i, "").trim();
    }
    if (/^(?:view\s+profile|profile\s+photo|photo|avatar|profile)$/i.test(s)) {
      return "";
    }
    return s;
  }

  function parseAnchorInfo(a) {
    const rawHref = a.getAttribute("href") || a.href || "";
    if (!rawHref) return null;
    let u = null;
    let permalink = "";
    try {
      u = new URL(rawHref, "https://www.linkedin.com");
      const host = u.hostname.toLowerCase();
      if ((u.protocol === "http:" || u.protocol === "https:") && (host === "linkedin.com" || host.endsWith(".linkedin.com"))) {
        permalink = u.href;
      }
    } catch (_e) {}
    if (!permalink || !u) return null;
    const commentUrn = safeDecode(u.searchParams.get("commentUrn") || "");
    const dashCommentUrn = safeDecode(u.searchParams.get("dashCommentUrn") || "");
    const highlightedUpdateUrn = safeDecode(u.searchParams.get("highlightedUpdateUrn") || "");
    const highlightedUpdateType = (u.searchParams.get("highlightedUpdateType") || "").trim();
    let decodedHref = permalink;
    try { decodedHref = decodeURIComponent(permalink); } catch (_e) {}
    const urnMatch = (highlightedUpdateUrn && highlightedUpdateUrn.match(urnRe)) || decodedHref.match(urnRe);
    let urn = urnMatch ? urnMatch[0] : "";
    if (!urn && (commentUrn || dashCommentUrn)) {
      const cm = (commentUrn || dashCommentUrn).match(/(activity|ugcPost|share):([0-9]+)/);
      if (cm) urn = "urn:li:" + cm[1] + ":" + cm[2];
    }
    const identity = commentUrn || dashCommentUrn || highlightedUpdateUrn || urn || (u.origin + u.pathname);
    return {
      permalink,
      commentUrn,
      dashCommentUrn,
      highlightedUpdateUrn,
      highlightedUpdateType,
      urn,
      identity
    };
  }

  function anchorIdentity(a) {
    const info = parseAnchorInfo(a);
    return info ? info.identity : "";
  }

  function distinctIdentities(root) {
    const commentKeys = new Set();
    const commentBaseURNs = new Set();
    const otherKeys = [];
    for (const node of root.querySelectorAll(anchorSel)) {
      const info = parseAnchorInfo(node);
      if (!info) continue;
      if (info.commentUrn || info.dashCommentUrn) {
        commentKeys.add(info.commentUrn || info.dashCommentUrn);
        if (info.urn) commentBaseURNs.add(info.urn);
      } else if (info.identity) {
        otherKeys.push(info);
      }
    }
    const ids = new Set(commentKeys);
    for (const info of otherKeys) {
      if (info.urn && commentBaseURNs.has(info.urn)) continue;
      ids.add(info.identity);
    }
    return ids.size;
  }

  function hasSiblingNotifCards(parent) {
    const kids = parent && parent.children ? parent.children : [];
    let count = 0;
    for (const ch of kids) {
      if (!ch || typeof ch.querySelector !== "function") continue;
      if (ch.querySelector(anchorSel) && ch.querySelector("p") && ch.querySelector('a[href*="/in/"], a[href*="/company/"], time')) {
        count++;
        if (count >= 2) return true;
      }
    }
    return false;
  }

  function findCardContainer(anchor) {
    const closestCard = typeof anchor.closest === "function" ? anchor.closest('[role="listitem"], article, li') : null;
    if (closestCard) {
      const cTag = (closestCard.tagName || "").toUpperCase();
      if (cTag !== "MAIN" && cTag !== "BODY" && cTag !== "HTML" && closestCard.querySelector("p") && distinctIdentities(closestCard) <= 1) {
        return closestCard;
      }
    }
    let cur = anchor;
    let fallback = null;
    while (cur) {
      const tag = (cur.tagName || "").toUpperCase();
      if (tag === "MAIN" || tag === "BODY" || tag === "HTML") break;
      if (cur.querySelector("p") && ((cur.innerText || cur.textContent || "").trim().length < 5000)) {
        fallback = cur;
      }
      const parent = cur.parentElement;
      if (!parent) break;
      if (cur !== anchor && cur.tagName !== "A" && cur.querySelector("p") && (distinctIdentities(parent) >= 2 || hasSiblingNotifCards(parent))) {
        return cur;
      }
      cur = parent;
    }
    return fallback;
  }

  const cardGroups = new Map();
  for (const a of anchors) {
    const info = parseAnchorInfo(a);
    if (!info) continue;
    const card = findCardContainer(a);
    if (!card) continue;
    const score = (info.commentUrn || info.dashCommentUrn ? 4 : 0) + (info.highlightedUpdateType ? 2 : 0);
    const txtLen = ((a.innerText || a.textContent || "").trim()).length;
    const existing = cardGroups.get(card);
    if (!existing || score > existing.score || (score === existing.score && txtLen > existing.txtLen)) {
      cardGroups.set(card, { anchor: a, info, score, txtLen });
    }
  }

  for (const [card, entry] of cardGroups.entries()) {
    const a = entry.anchor;
    const { permalink, commentUrn, dashCommentUrn, highlightedUpdateType, urn } = entry.info;

    if (noiseTypeRe.test(highlightedUpdateType)) {
      continue;
    }

    const rawP = [];
    const seenP = new Set();
    let relTime = "";
    for (const p of card.querySelectorAll("p")) {
      const txt = (p.innerText || p.textContent || "").trim();
      if (!txt) continue;
      const rm = txt.match(relStandAloneRe);
      if (rm && rm[1]) {
        if (!relTime) relTime = rm[1].replace(/\s+/g, "");
        continue;
      }
      if (countsRe.test(txt)) continue;
      if (seenP.has(txt)) continue;
      seenP.add(txt);
      rawP.push(txt);
    }
    if (!relTime) {
      const timeEl = card.querySelector("time");
      if (timeEl) {
        const tVal = timeEl.getAttribute("datetime") || (timeEl.innerText || timeEl.textContent || "").trim();
        if (tVal) relTime = tVal;
      }
    }
    if (!relTime) {
      for (const node of card.querySelectorAll("p, span")) {
        const txt = (node.innerText || node.textContent || "").trim();
        if (!txt || txt.length > 40) continue;
        const tm = txt.match(relRe);
        if (tm && tm[1]) {
          relTime = tm[1].replace(/\s+/g, "");
          break;
        }
      }
    }

    const headline = rawP[0] || "";
    const hasCommentParam = Boolean(commentUrn || dashCommentUrn);
    if (isNoiseHeadline(headline)) {
      continue;
    }
    if (commentsOnly) {
      const isCommentOrReply = Boolean(
        hasCommentParam ||
        /\b(?:commented|replied)\b/i.test(headline) ||
        /(?:COMMENTED_ON_|REPLIED_TO_)/i.test(highlightedUpdateType)
      );
      if (!isCommentOrReply) continue;
    }

    const bodyText = rawP.join("\n\n");

    const outbound = [];
    const seenOut = new Set();
    function addOut(rawUrl, resUrl) {
      const key = resUrl || rawUrl;
      if (!key || seenOut.has(key)) return;
      seenOut.add(key);
      outbound.push({ raw_url: rawUrl, resolved_url: resUrl });
    }
    for (const link of card.querySelectorAll('a[href*="/safety/go"], a[href^="http"]')) {
      const lh = link.href || link.getAttribute("href") || "";
      if (!lh) continue;
      try {
        const lu = new URL(lh, "https://www.linkedin.com");
        const lHost = lu.hostname.toLowerCase();
        const isLI = lHost === "linkedin.com" || lHost.endsWith(".linkedin.com");
        if (isLI && lu.pathname.includes("/safety/go")) {
          const rawTarget = lu.searchParams.get("url");
          if (rawTarget) {
            try {
              const tu = new URL(rawTarget);
              if ((tu.protocol === "http:" || tu.protocol === "https:") && tu.hostname) {
                addOut(lh, tu.href);
              }
            } catch (_e) {}
          }
          continue;
        }
        if ((lu.protocol === "http:" || lu.protocol === "https:") && !isLI) {
          addOut(lh, lu.href);
        }
      } catch (_e) {}
    }

    if (!bodyText && outbound.length === 0) continue;

    const isReply = Boolean(
      hasCommentParam ||
      commentsOnly ||
      /commented|replied/i.test(highlightedUpdateType) ||
      /\b(?:commented|replied)\b/i.test(headline)
    );
    const inReplyToId = (isReply && urn) ? urn : "";
    const conversationId = (isReply && urn) ? urn : "";

    let actorLink = null;
    let authorURL = "";
    let authorHandle = "";
    for (const cand of card.querySelectorAll('a[href*="/in/"], a[href*="/company/"]')) {
      const rawActor = cand.getAttribute("href") || cand.href || "";
      if (!rawActor) continue;
      try {
        const au = new URL(rawActor, "https://www.linkedin.com");
        const ah = au.hostname.toLowerCase();
        const isLIHost = ah === "linkedin.com" || ah.endsWith(".linkedin.com");
        const pm = au.pathname.match(/^\/(?:in|company)\/([^/?#]+)/);
        if ((au.protocol === "http:" || au.protocol === "https:") && isLIHost && pm && pm[1] !== "." && pm[1] !== "..") {
          actorLink = cand;
          authorURL = au.origin + au.pathname;
          authorHandle = pm[1];
          break;
        }
      } catch (_e) {}
    }

    let authorName = "";
    const anchorStrong = a.querySelector("strong, b");
    if (anchorStrong) {
      authorName = (anchorStrong.innerText || anchorStrong.textContent || "").trim();
    }
    if (!authorName && actorLink) {
      authorName = cleanAuthorName(actorLink.innerText || actorLink.textContent || "") ||
        cleanAuthorName(actorLink.getAttribute("aria-label") || "");
      if (!authorName) {
        const actorImg = actorLink.querySelector("img[alt]");
        if (actorImg) {
          authorName = cleanAuthorName(actorImg.getAttribute("alt") || "");
        }
      }
    }
    if (!authorName) {
      const cardStrong = card.querySelector("strong, b");
      if (cardStrong) {
        authorName = (cardStrong.innerText || cardStrong.textContent || "").trim();
      }
    }
    if (!authorName) authorName = authorHandle;

    let authorAvatarURL = "";
    for (const img of card.querySelectorAll("img[src]")) {
      const src = (img.src || img.getAttribute("src") || "").trim();
      const low = src.toLowerCase();
      if (src && /^https?:/i.test(src) && (low.includes("profile-displayphoto") || low.includes("company-logo"))) {
        authorAvatarURL = src;
        break;
      }
    }

    let remoteId = "";
    if (commentUrn) {
      remoteId = commentUrn;
    } else if (dashCommentUrn) {
      remoteId = dashCommentUrn;
    } else if (urn) {
      const uniq = (authorHandle ? authorHandle + "-" : "") + hashText((authorHandle || authorName) + "|" + bodyText.slice(0, 120));
      if (highlightedUpdateType) {
        remoteId = "notif:" + highlightedUpdateType + ":" + urn + ":" + uniq;
      } else {
        remoteId = "notif:" + urn + ":" + uniq;
      }
    }

    const dedupeKey = remoteId || (authorHandle + "|" + bodyText.slice(0, 120));
    if (seenKeys.has(dedupeKey)) continue;
    seenKeys.add(dedupeKey);

    out.push({
      remote_id: remoteId,
      conversation_id: conversationId,
      in_reply_to_id: inReplyToId,
      is_reply: isReply,
      author_handle: authorHandle,
      author_name: authorName,
      author_url: authorURL,
      author_avatar_url: authorAvatarURL,
      body_text: bodyText,
      permalink: permalink,
      published_at: relTime,
      outbound_urls: outbound
    });
  }
  return JSON.stringify(out);
})()`
}

type domUpdate struct {
	RemoteID         string              `json:"remote_id"`
	ConversationID   string              `json:"conversation_id"`
	InReplyToID      string              `json:"in_reply_to_id"`
	IsReply          bool                `json:"is_reply"`
	AuthorHandle     string              `json:"author_handle"`
	AuthorName       string              `json:"author_name"`
	AuthorURL        string              `json:"author_url"`
	AuthorAvatarURL  string              `json:"author_avatar_url"`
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
		authorURL := cleanActorURL(it.AuthorURL)
		handle := strings.TrimSpace(it.AuthorHandle)
		if handle == "" && authorURL != "" {
			handle = extractSlugFromAuthorURL(authorURL)
		}
		authorName := firstNonEmpty(cleanAccessibilityName(it.AuthorName), handle)
		rawOutbound := make([]model.OutboundURL, 0, len(it.OutboundURLs)+2)
		rawOutbound = append(rawOutbound, it.OutboundURLs...)
		for _, match := range textURLRe.FindAllString(it.BodyText, -1) {
			cleaned := strings.TrimRight(match, ".,;:!?)")
			if cleaned != "" {
				rawOutbound = append(rawOutbound, model.OutboundURL{RawURL: cleaned, ResolvedURL: cleaned})
			}
		}
		outbound := normalizeDOMOutbound(rawOutbound)
		var firstMediaURL, firstOutURL string
		if len(it.Media) > 0 {
			firstMediaURL = strings.TrimSpace(it.Media[0].SourceURL)
		}
		if len(outbound) > 0 {
			firstOutURL = firstNonEmpty(outbound[0].ResolvedURL, outbound[0].RawURL)
		}
		if urn == "" && (handle != "" || authorName != "" || strings.TrimSpace(it.BodyText) != "" || firstMediaURL != "" || firstOutURL != "") {
			urn = deterministicDOMID(firstNonEmpty(handle, authorName), it.BodyText, firstMediaURL, firstOutURL)
		}
		if urn == "" {
			continue
		}
		if _, dup := seen[urn]; dup {
			continue
		}
		seen[urn] = struct{}{}

		permalink := validHTTPURL(it.Permalink)
		if permalink == "" {
			if strings.HasPrefix(urn, "urn:li:") {
				permalink = fmt.Sprintf("https://www.linkedin.com/feed/update/%s/", urn)
			} else {
				permalink = "https://www.linkedin.com/feed/"
			}
		}
		pubAt := parseFlexibleTime(it.PublishedAt, now)
		inReplyToID := strings.TrimSpace(it.InReplyToID)
		conversationID := strings.TrimSpace(it.ConversationID)
		if it.IsReply {
			parentURN := extractActivityURN(permalink)
			if parentURN == "" {
				parentURN = extractActivityURN(urn)
			}
			if inReplyToID == "" {
				inReplyToID = parentURN
			}
			if conversationID == "" {
				conversationID = firstNonEmpty(parentURN, inReplyToID)
			}
		}

		out = append(out, model.CapturedPost{
			Platform:         model.PlatformLinkedIn,
			RemoteID:         urn,
			ConversationID:   conversationID,
			InReplyToID:      inReplyToID,
			AuthorHandle:     handle,
			AuthorName:       authorName,
			AuthorURL:        authorURL,
			AuthorAvatarURL:  validHTTPURL(it.AuthorAvatarURL),
			RepostedByHandle: strings.TrimSpace(it.RepostedByHandle),
			RepostedByName:   strings.TrimSpace(it.RepostedByName),
			BodyText:         it.BodyText,
			Permalink:        permalink,
			PublishedAt:      pubAt,
			Media:            it.Media,
			OutboundURLs:     outbound,
			IsReply:          it.IsReply,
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
				if m := asMap(item); m != nil && (looksLikeUpdate(m) || looksLikeNotificationCard(m)) {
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

func looksLikeNotificationCard(m map[string]any) bool {
	return asString(m["$type"]) == "com.linkedin.voyager.dash.identity.notifications.Card"
}

func isUnfilteredBellNotificationResponse(reqURL string, included []any) bool {
	if u, err := url.Parse(strings.TrimSpace(reqURL)); err == nil {
		isNotifEndpoint := strings.HasPrefix(u.Path, "/voyager/api/voyagerIdentityDashNotificationCards") ||
			strings.HasPrefix(u.Path, "/voyager/api/voyagerNotificationsDash")
		if isNotifEndpoint {
			q := u.Query()
			fv := strings.TrimSpace(q.Get("filterVanityName"))
			if fv != "" && !strings.EqualFold(fv, "all") {
				return false
			}
			if q.Get("q") == "filterVanityName" && (fv == "" || strings.EqualFold(fv, "all")) {
				return true
			}
		}
	}
	hasAllFilter := false
	hasSpecificFilter := false
	for _, item := range included {
		m := asMap(item)
		if m == nil {
			continue
		}
		if asString(m["$type"]) == "com.linkedin.voyager.dash.notifications.NotificationFilter" {
			vn := strings.TrimSpace(asString(m["vanityName"]))
			if vn == "" {
				continue
			}
			if strings.EqualFold(vn, "all") {
				hasAllFilter = true
			} else {
				hasSpecificFilter = true
			}
		}
	}
	return hasAllFilter && !hasSpecificFilter
}

type notificationCardMeta struct {
	entityURN             string
	objectURN             string
	actionTarget          string
	decodedAction         string
	commentURN            string
	dashCommentURN        string
	highlightedUpdateType string
	highlightedUpdateURN  string
	headline              string
	targetURN             string
}

func extractNotificationMeta(card map[string]any) notificationCardMeta {
	var actionTarget string
	if ca := asMap(card["cardAction"]); ca != nil {
		actionTarget = strings.TrimSpace(asString(ca["actionTarget"]))
	}
	decodedAction := unescapeLinkedInAction(actionTarget)
	entityURN := strings.TrimSpace(asString(card["entityUrn"]))
	objectURN := strings.TrimSpace(asString(card["objectUrn"]))
	headline := strings.TrimSpace(extractCardText(card["headline"]))

	var commentURN, dashCommentURN, highlightedType, highlightedURN string
	for _, candidate := range []string{decodedAction, actionTarget} {
		if candidate == "" {
			continue
		}
		if u, err := url.Parse(candidate); err == nil {
			q := u.Query()
			if commentURN == "" {
				commentURN = safeUnescapeParam(q.Get("commentUrn"))
			}
			if dashCommentURN == "" {
				dashCommentURN = safeUnescapeParam(q.Get("dashCommentUrn"))
			}
			if highlightedType == "" {
				highlightedType = strings.TrimSpace(q.Get("highlightedUpdateType"))
			}
			if highlightedURN == "" {
				highlightedURN = safeUnescapeParam(q.Get("highlightedUpdateUrn"))
			}
		}
	}
	commentURN = firstNonEmpty(commentURN, safeUnescapeParam(asString(card["commentUrn"])))
	dashCommentURN = firstNonEmpty(dashCommentURN, safeUnescapeParam(asString(card["dashCommentUrn"])))

	targetURN := firstNonEmpty(
		extractActivityURN(highlightedURN),
		extractActivityURN(decodedAction),
		extractActivityURN(objectURN),
		extractActivityURN(entityURN),
	)

	return notificationCardMeta{
		entityURN:             entityURN,
		objectURN:             objectURN,
		actionTarget:          actionTarget,
		decodedAction:         decodedAction,
		commentURN:            commentURN,
		dashCommentURN:        dashCommentURN,
		highlightedUpdateType: highlightedType,
		highlightedUpdateURN:  highlightedURN,
		headline:              headline,
		targetURN:             targetURN,
	}
}

func safeUnescapeParam(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "%") {
		if u, err := url.PathUnescape(s); err == nil {
			s = strings.TrimSpace(u)
		}
	}
	return s
}

func isCommentOrReplyMeta(m notificationCardMeta) bool {
	if m.commentURN != "" || m.dashCommentURN != "" {
		return true
	}
	objLow := strings.ToLower(m.objectURN)
	entLow := strings.ToLower(m.entityURN)
	if strings.Contains(objLow, "urn:li:comment:") || strings.Contains(objLow, "urn:li:fsd_comment:") ||
		strings.Contains(entLow, "urn:li:comment:") || strings.Contains(entLow, "urn:li:fsd_comment:") {
		return true
	}
	metaUpper := strings.ToUpper(m.entityURN + " " + m.objectURN + " " + m.decodedAction + " " + m.highlightedUpdateType)
	if strings.Contains(metaUpper, "COMMENTED_ON_") || strings.Contains(metaUpper, "REPLIED_TO_") {
		return true
	}
	return notifCommentReplyHeadlineRe.MatchString(m.headline)
}

func isNoisyNotificationCard(card map[string]any) bool {
	if card == nil {
		return true
	}
	m := extractNotificationMeta(card)
	metaUpper := strings.ToUpper(m.entityURN + " " + m.objectURN + " " + m.decodedAction + " " + m.highlightedUpdateType)
	for _, marker := range []string{
		"REACTED_TO_",
		"LIKED_",
		"CELEBRATED_",
		"LOVED_",
		"SUPPORTED_",
		"FOUND_INSIGHTFUL_",
		"CURIOUS_",
		"VIEWED_",
		"IMPRESSION",
		"FOLLOWED_",
		"CONNECTED_",
		"BIRTHDAY_",
		"WORK_ANNIVERSARY_",
		"JOB_ALERT",
		"JOB_RECOMMENDATION",
	} {
		if strings.Contains(metaUpper, marker) {
			return true
		}
	}
	if isNoiseNotificationHeadline(m.headline) {
		return true
	}
	return false
}

func isNoiseNotificationHeadline(headline string) bool {
	nm := notifNoiseHeadlineRe.FindStringIndex(headline)
	if nm == nil {
		return false
	}
	if cm := notifExplicitCommentActionRe.FindStringIndex(headline); cm != nil && cm[0] < nm[0] {
		return false
	}
	return true
}

func parseNotificationCard(card map[string]any, urnMap map[string]map[string]any) (model.CapturedPost, bool) {
	if isNoisyNotificationCard(card) {
		return model.CapturedPost{}, false
	}

	meta := extractNotificationMeta(card)
	decodedAction := meta.decodedAction
	entityURN := meta.entityURN
	objectURN := meta.objectURN
	targetURN := meta.targetURN

	var remoteID string
	switch {
	case entityURN != "":
		if isBareActivityURN(entityURN) {
			remoteID = "notif:" + entityURN
		} else {
			remoteID = entityURN
		}
	case objectURN != "":
		if isBareActivityURN(objectURN) {
			remoteID = "notif:" + objectURN
		} else {
			remoteID = objectURN
		}
	case meta.commentURN != "":
		remoteID = meta.commentURN
	case meta.dashCommentURN != "":
		remoteID = meta.dashCommentURN
	case targetURN != "":
		remoteID = "notif:" + targetURN
	}
	if remoteID == "" {
		return model.CapturedPost{}, false
	}

	var bodyParts []string
	if h := strings.TrimSpace(extractCardText(card["headline"])); h != "" {
		bodyParts = append(bodyParts, h)
	}
	for _, t := range extractCardTextSlice(card["contentPrimaryText"]) {
		if s := strings.TrimSpace(t); s != "" {
			bodyParts = append(bodyParts, s)
		}
	}
	bodyText := strings.Join(bodyParts, "\n\n")

	var profileName, cleanedAccessibility, authorHandle, authorURL, avatarURL string
	if hi := resolveField(card, "headerImage", urnMap); hi != nil {
		navTarget := strings.TrimSpace(asString(hi["actionTarget"]))
		if nav := asMap(hi["navigationContext"]); nav != nil && navTarget == "" {
			navTarget = strings.TrimSpace(asString(nav["actionTarget"]))
		}
		if navTarget != "" {
			authorURL = cleanActorURL(navTarget)
			authorHandle = extractSlugFromAuthorURL(authorURL)
		}
		avatarURL = extractActorAvatar(hi)
		cleanedAccessibility = cleanAccessibilityName(asString(hi["accessibilityText"]))

		for _, attr := range asSlice(hi["attributes"]) {
			am := asMap(attr)
			if am == nil {
				continue
			}
			prof := resolveField(am, "miniProfile", urnMap)
			if prof == nil {
				prof = resolveField(am, "profile", urnMap)
			}
			if prof == nil {
				if dd := asMap(am["detailData"]); dd != nil {
					prof = resolveField(dd, "profile", urnMap)
					if prof == nil {
						prof = resolveField(dd, "miniProfile", urnMap)
					}
				}
			}
			if prof != nil {
				pName := strings.TrimSpace(firstNonEmpty(
					strings.TrimSpace(asString(prof["firstName"])+" "+asString(prof["lastName"])),
					extractCardText(prof["name"]),
				))
				if pName != "" && profileName == "" {
					profileName = pName
				}
				if pubID := strings.TrimSpace(asString(prof["publicIdentifier"])); pubID != "" && authorHandle == "" {
					authorHandle = pubID
					if authorURL == "" {
						authorURL = "https://www.linkedin.com/in/" + pubID + "/"
					}
				}
			}
		}
	}
	authorName := firstNonEmpty(profileName, cleanedAccessibility, authorHandle, "LinkedIn")
	if authorHandle == "" {
		authorHandle = sanitizeHandle(authorName)
	}

	permalink := buildCardPermalink(decodedAction, targetURN)

	var pubAt time.Time
	if ms := asInt64(card["publishedAt"]); ms > 0 {
		pubAt = time.UnixMilli(ms).UTC()
	}

	var metrics model.PostMetrics
	if counts := resolveField(card, "socialActivityCounts", urnMap); counts != nil {
		metrics = model.PostMetrics{
			Likes:   asInt(counts["numLikes"]),
			Replies: asInt(counts["numComments"]),
			Reposts: asInt(counts["numShares"]),
		}
	}

	var media []model.MediaRef
	for _, item := range asSlice(card["contentImages"]) {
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

	var outbound []model.OutboundURL
	seenURL := make(map[string]struct{})
	for _, match := range textURLRe.FindAllString(bodyText, -1) {
		cleaned := strings.TrimRight(match, ".,;:!?)")
		if _, dup := seenURL[cleaned]; dup {
			continue
		}
		seenURL[cleaned] = struct{}{}
		outbound = append(outbound, model.OutboundURL{RawURL: cleaned, ResolvedURL: cleaned})
	}

	if bodyText == "" && len(outbound) == 0 && len(media) == 0 {
		return model.CapturedPost{}, false
	}

	isReply := isCommentOrReplyMeta(meta)
	var inReplyToID, conversationID string
	if isReply && targetURN != "" {
		inReplyToID = targetURN
		conversationID = targetURN
	}

	rawBytes, _ := json.Marshal(card)
	return model.CapturedPost{
		Platform:        model.PlatformLinkedIn,
		RemoteID:        remoteID,
		ConversationID:  conversationID,
		InReplyToID:     inReplyToID,
		AuthorHandle:    authorHandle,
		AuthorName:      authorName,
		AuthorURL:       authorURL,
		AuthorAvatarURL: avatarURL,
		BodyText:        bodyText,
		Permalink:       permalink,
		PublishedAt:     pubAt,
		OutboundURLs:    outbound,
		Media:           media,
		Metrics:         metrics,
		IsReply:         isReply,
		RawJSON:         string(rawBytes),
	}, true
}

func extractCardText(v any) string {
	if m := asMap(v); m != nil {
		return asString(m["text"])
	}
	return asString(v)
}

func extractCardTextSlice(v any) []string {
	switch x := v.(type) {
	case []any:
		var out []string
		for _, item := range x {
			if s := extractCardText(item); strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		if s := extractCardText(v); strings.TrimSpace(s) != "" {
			return []string{s}
		}
		return nil
	}
}

func unescapeLinkedInAction(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	pathPart, queryPart, hasQuery := strings.Cut(raw, "?")
	if unescaped, err := url.PathUnescape(pathPart); err == nil {
		pathPart = unescaped
	}
	if hasQuery {
		return pathPart + "?" + queryPart
	}
	return pathPart
}

func isBareActivityURN(s string) bool {
	m := activityURNRe.FindString(s)
	return m != "" && m == s
}

func cleanAccessibilityName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	hadPhoto := false
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "photo of ") {
		s = strings.TrimSpace(s[len("photo of "):])
		low = strings.ToLower(s)
		hadPhoto = true
	}
	strippedProfile := false
	for _, suffix := range []string{
		"’s profile.", "'s profile.", "’ profile.", "' profile.",
		"’s profile", "'s profile", "’ profile", "' profile",
	} {
		if strings.HasSuffix(low, suffix) {
			s = strings.TrimSpace(s[:len(s)-len(suffix)])
			low = strings.ToLower(s)
			strippedProfile = true
			break
		}
	}
	if !hadPhoto && strippedProfile && strings.HasPrefix(low, "view ") {
		s = strings.TrimSpace(s[len("view "):])
	}
	return strings.TrimSpace(s)
}

func buildCardPermalink(actionTarget, targetURN string) string {
	actionTarget = strings.TrimSpace(actionTarget)
	if actionTarget != "" {
		low := strings.ToLower(actionTarget)
		switch {
		case strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://"):
			if u, err := url.Parse(actionTarget); err == nil && u.Host != "" {
				return u.String()
			}
		case strings.HasPrefix(actionTarget, "/") && !strings.HasPrefix(actionTarget, "//"):
			cand := "https://www.linkedin.com" + actionTarget
			if u, err := url.Parse(cand); err == nil && u.Host == "www.linkedin.com" {
				return u.String()
			}
		}
	}
	if strings.HasPrefix(targetURN, "urn:li:") {
		return fmt.Sprintf("https://www.linkedin.com/feed/update/%s/", targetURN)
	}
	return "https://www.linkedin.com/notifications/"
}

func deterministicDOMID(author, bodyText, mediaURL, outboundURL string) string {
	snippet := strings.TrimSpace(bodyText)
	if utf8.RuneCountInString(snippet) > 120 {
		runes := []rune(snippet)
		snippet = string(runes[:120])
	}
	if snippet == "" {
		snippet = firstNonEmpty(strings.TrimSpace(mediaURL), strings.TrimSpace(outboundURL))
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(author) + "\x00" + snippet))
	return "sdui-" + hex.EncodeToString(sum[:8])
}

func normalizeDOMOutbound(list []model.OutboundURL) []model.OutboundURL {
	if len(list) == 0 {
		return list
	}
	out := make([]model.OutboundURL, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		raw := strings.TrimSpace(item.RawURL)
		res := strings.TrimSpace(item.ResolvedURL)
		cand := firstNonEmpty(res, raw)
		if cand == "" {
			continue
		}
		if unwrapped, isSafetyGo := unwrapSafetyGo(cand); isSafetyGo {
			if unwrapped == "" {
				continue
			}
			res = unwrapped
		} else {
			res = validHTTPURL(cand)
			if res == "" {
				continue
			}
		}
		if rawValid := validHTTPURL(raw); rawValid != "" {
			raw = rawValid
		} else {
			raw = res
		}
		if raw == "" {
			raw = res
		}
		if _, dup := seen[res]; dup {
			continue
		}
		seen[res] = struct{}{}
		item.RawURL = raw
		item.ResolvedURL = res
		out = append(out, item)
	}
	return out
}

func unwrapSafetyGo(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "" && scheme != "http" && scheme != "https" {
		return "", false
	}
	if u.Host != "" && !isLinkedInHost(u.Hostname()) {
		return "", false
	}
	if !strings.Contains(u.Path, "/safety/go") {
		return "", false
	}
	target := strings.TrimSpace(u.Query().Get("url"))
	if target == "" {
		return "", true
	}
	tu, err := url.Parse(target)
	if err != nil || tu.Host == "" {
		return "", true
	}
	tScheme := strings.ToLower(tu.Scheme)
	if tScheme != "http" && tScheme != "https" {
		return "", true
	}
	return tu.String(), true
}

func validHTTPURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return u.String()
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
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		raw = "https://www.linkedin.com" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if !isLinkedInHost(u.Hostname()) {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	if extractSlugFromAuthorURL(u.String()) == "" {
		return ""
	}
	return u.String()
}

func extractSlugFromAuthorURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Host != "" && !isLinkedInHost(u.Hostname()) {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && (parts[0] == "in" || parts[0] == "company") && isValidSlug(parts[1]) {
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
