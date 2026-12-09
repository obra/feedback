package feeds

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/model"
)

const (
	atomNamespace   = "http://www.w3.org/2005/Atom"
	jsonFeedVersion = "https://jsonfeed.org/version/1.1"
)

var deterministicEmptyTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// FeedOptions configures Atom 1.0, JSON Feed 1.1, and status feed rendering.
type FeedOptions struct {
	BaseURL   string
	FeedToken string
	FeedURL   string
	Title     string
	Subtitle  string
	FeedID    string
	UpdatedAt time.Time
}

type atomFeed struct {
	XMLName   xml.Name    `xml:"feed"`
	Xmlns     string      `xml:"xmlns,attr"`
	ID        string      `xml:"id"`
	Title     string      `xml:"title"`
	Subtitle  string      `xml:"subtitle,omitempty"`
	Updated   string      `xml:"updated"`
	Generator string      `xml:"generator"`
	Links     []atomLink  `xml:"link,omitempty"`
	Entries   []atomEntry `xml:"entry,omitempty"`
}

type atomLink struct {
	Rel    string `xml:"rel,attr,omitempty"`
	Type   string `xml:"type,attr,omitempty"`
	Href   string `xml:"href,attr"`
	Length int64  `xml:"length,attr,omitempty"`
}

type atomAuthor struct {
	Name string `xml:"name"`
	URI  string `xml:"uri,omitempty"`
}

type atomCategory struct {
	Term string `xml:"term,attr"`
}

type atomContent struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

type atomEntry struct {
	ID         string         `xml:"id"`
	Title      string         `xml:"title"`
	Published  string         `xml:"published,omitempty"`
	Updated    string         `xml:"updated"`
	Author     *atomAuthor    `xml:"author,omitempty"`
	Links      []atomLink     `xml:"link,omitempty"`
	Categories []atomCategory `xml:"category,omitempty"`
	Content    atomContent    `xml:"content"`
}

type jsonFeed struct {
	Version     string         `json:"version"`
	Title       string         `json:"title"`
	HomePageURL string         `json:"home_page_url,omitempty"`
	FeedURL     string         `json:"feed_url,omitempty"`
	Description string         `json:"description,omitempty"`
	Items       []jsonFeedItem `json:"items"`
}

type jsonFeedAuthor struct {
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

type jsonFeedAttachment struct {
	URL         string `json:"url"`
	MIMEType    string `json:"mime_type"`
	Title       string `json:"title,omitempty"`
	SizeInBytes int64  `json:"size_in_bytes,omitempty"`
}

type jsonFeedItem struct {
	ID            string               `json:"id"`
	URL           string               `json:"url,omitempty"`
	ExternalURL   string               `json:"external_url,omitempty"`
	Title         string               `json:"title,omitempty"`
	ContentHTML   string               `json:"content_html,omitempty"`
	ContentText   string               `json:"content_text,omitempty"`
	DatePublished string               `json:"date_published,omitempty"`
	DateModified  string               `json:"date_modified,omitempty"`
	Authors       []jsonFeedAuthor     `json:"authors,omitempty"`
	Tags          []string             `json:"tags,omitempty"`
	Attachments   []jsonFeedAttachment `json:"attachments,omitempty"`
	Feedback      any                  `json:"_feedback,omitempty"`
}

type feedbackItemMeta struct {
	Platform         string              `json:"platform"`
	RemoteID         string              `json:"remote_id"`
	ConversationID   string              `json:"conversation_id,omitempty"`
	AuthorHandle     string              `json:"author_handle,omitempty"`
	AuthorName       string              `json:"author_name,omitempty"`
	RepostedByHandle string              `json:"reposted_by_handle,omitempty"`
	RepostedByName   string              `json:"reposted_by_name,omitempty"`
	IsThread         bool                `json:"is_thread"`
	PartCount        int                 `json:"part_count"`
	Metrics          model.PostMetrics   `json:"metrics"`
	OutboundURLs     []model.OutboundURL `json:"outbound_urls,omitempty"`
	QuotedPost       *model.QuotedPost   `json:"quoted_post,omitempty"`
}

type opmlDoc struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    opmlHead `xml:"head"`
	Body    opmlBody `xml:"body"`
}

type opmlHead struct {
	Title string `xml:"title"`
}

type opmlBody struct {
	Outlines []opmlOutline `xml:"outline"`
}

type opmlOutline struct {
	Text     string        `xml:"text,attr"`
	Title    string        `xml:"title,attr,omitempty"`
	Type     string        `xml:"type,attr,omitempty"`
	XMLURL   string        `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string        `xml:"htmlUrl,attr,omitempty"`
	Outlines []opmlOutline `xml:"outline,omitempty"`
}

// RenderAtom renders entries into an RFC 4287 Atom 1.0 XML feed and returns
// the XML bytes, a quoted strong ETag, and the feed's Last-Modified timestamp.
func RenderAtom(opts FeedOptions, entries []enrich.FeedEntry) ([]byte, string, time.Time, error) {
	opts = normalizeOptions(opts, "Feedback", "urn:feedback:feed")
	lastMod := computeEntriesUpdated(opts.UpdatedAt, entries)

	feed := atomFeed{
		Xmlns:     atomNamespace,
		ID:        opts.FeedID,
		Title:     opts.Title,
		Subtitle:  opts.Subtitle,
		Updated:   lastMod.UTC().Format(time.RFC3339),
		Generator: "Feedback",
	}
	if safeSelf := safeHTTPURL(opts.FeedURL); safeSelf != "" {
		feed.Links = append(feed.Links, atomLink{
			Rel:  "self",
			Type: "application/atom+xml",
			Href: safeSelf,
		})
	}
	if safeHome := safeHTTPURL(opts.BaseURL); safeHome != "" {
		feed.Links = append(feed.Links, atomLink{
			Rel:  "alternate",
			Type: "text/html",
			Href: safeHome,
		})
	}

	for _, entry := range entries {
		parts := effectiveParts(entry)
		entryMod := entryUpdatedTime(entry, lastMod)
		pub := entry.Root.PublishedAt
		if pub.IsZero() {
			pub = entryMod
		}

		ae := atomEntry{
			ID:        entryURN(entry.Root),
			Title:     formatEntryTitle(entry),
			Published: pub.UTC().Format(time.RFC3339),
			Updated:   entryMod.UTC().Format(time.RFC3339),
			Author: &atomAuthor{
				Name: formatAuthorDisplay(entry.Root.AuthorName, entry.Root.AuthorHandle),
				URI:  safeHTTPURL(entry.Root.AuthorURL),
			},
			Content: atomContent{
				Type: "html",
				Body: renderEntryHTML(opts, entry),
			},
		}

		if perm := safeHTTPURL(entry.Root.Permalink); perm != "" {
			ae.Links = append(ae.Links, atomLink{
				Rel:  "alternate",
				Type: "text/html",
				Href: perm,
			})
		}

		for _, u := range collectSafeOutboundURLs(parts) {
			ae.Links = append(ae.Links, atomLink{
				Rel:  "related",
				Href: u,
			})
		}

		for _, att := range collectAttachments(opts, parts) {
			ae.Links = append(ae.Links, atomLink{
				Rel:    "enclosure",
				Type:   att.MIMEType,
				Href:   att.URL,
				Length: att.SizeInBytes,
			})
		}

		for _, tag := range entryCategories(entry) {
			ae.Categories = append(ae.Categories, atomCategory{Term: tag})
		}

		feed.Entries = append(feed.Entries, ae)
	}

	raw, err := marshalAtomXML(feed)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	return raw, strongETag(raw), lastMod, nil
}

// RenderJSONFeed renders entries into a JSON Feed 1.1 document and returns
// the JSON bytes, a quoted strong ETag, and the feed's Last-Modified timestamp.
func RenderJSONFeed(opts FeedOptions, entries []enrich.FeedEntry) ([]byte, string, time.Time, error) {
	opts = normalizeOptions(opts, "Feedback", "urn:feedback:feed")
	lastMod := computeEntriesUpdated(opts.UpdatedAt, entries)

	jf := jsonFeed{
		Version:     jsonFeedVersion,
		Title:       opts.Title,
		HomePageURL: safeHTTPURL(opts.BaseURL),
		FeedURL:     safeHTTPURL(opts.FeedURL),
		Description: opts.Subtitle,
		Items:       make([]jsonFeedItem, 0, len(entries)),
	}

	for _, entry := range entries {
		parts := effectiveParts(entry)
		entryMod := entryUpdatedTime(entry, lastMod)
		pub := entry.Root.PublishedAt
		if pub.IsZero() {
			pub = entryMod
		}

		outbound := collectSafeOutboundURLs(parts)
		externalURL := ""
		if len(outbound) > 0 {
			externalURL = outbound[0]
		}

		item := jsonFeedItem{
			ID:            entryURN(entry.Root),
			URL:           safeHTTPURL(entry.Root.Permalink),
			ExternalURL:   externalURL,
			Title:         formatEntryTitle(entry),
			ContentHTML:   renderEntryHTML(opts, entry),
			ContentText:   renderEntryText(entry),
			DatePublished: pub.UTC().Format(time.RFC3339),
			DateModified:  entryMod.UTC().Format(time.RFC3339),
			Authors: []jsonFeedAuthor{
				{
					Name: formatAuthorDisplay(entry.Root.AuthorName, entry.Root.AuthorHandle),
					URL:  safeHTTPURL(entry.Root.AuthorURL),
				},
			},
			Tags:        entryCategories(entry),
			Attachments: collectAttachments(opts, parts),
			Feedback:    buildFeedbackMeta(entry, parts),
		}
		jf.Items = append(jf.Items, item)
	}

	raw, err := json.MarshalIndent(jf, "", "  ")
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("marshal json feed: %w", err)
	}
	raw = append(raw, '\n')
	return raw, strongETag(raw), lastMod, nil
}

// RenderStatusAtom renders system status alerts into an Atom 1.0 feed.
func RenderStatusAtom(opts FeedOptions, events []model.SystemEvent) ([]byte, string, time.Time, error) {
	opts = normalizeOptions(opts, "Feedback Status", "urn:feedback:status")
	lastMod := computeEventsUpdated(opts.UpdatedAt, events)

	feed := atomFeed{
		Xmlns:     atomNamespace,
		ID:        opts.FeedID,
		Title:     opts.Title,
		Subtitle:  opts.Subtitle,
		Updated:   lastMod.UTC().Format(time.RFC3339),
		Generator: "Feedback",
	}
	if safeSelf := safeHTTPURL(opts.FeedURL); safeSelf != "" {
		feed.Links = append(feed.Links, atomLink{
			Rel:  "self",
			Type: "application/atom+xml",
			Href: safeSelf,
		})
	}
	if safeHome := safeHTTPURL(opts.BaseURL); safeHome != "" {
		feed.Links = append(feed.Links, atomLink{
			Rel:  "alternate",
			Type: "text/html",
			Href: safeHome,
		})
	}

	for _, ev := range events {
		created := ev.CreatedAt
		if created.IsZero() {
			created = lastMod
		}
		actionURL := resolveActionURL(opts.BaseURL, ev.ActionURL)

		ae := atomEntry{
			ID:        eventURN(ev),
			Title:     formatEventTitle(ev),
			Published: created.UTC().Format(time.RFC3339),
			Updated:   created.UTC().Format(time.RFC3339),
			Author:    &atomAuthor{Name: "Feedback"},
			Content: atomContent{
				Type: "html",
				Body: renderEventHTML(ev, actionURL),
			},
		}
		if actionURL != "" {
			ae.Links = append(ae.Links, atomLink{
				Rel:  "alternate",
				Type: "text/html",
				Href: actionURL,
			})
		}
		for _, tag := range eventCategories(ev) {
			ae.Categories = append(ae.Categories, atomCategory{Term: tag})
		}
		feed.Entries = append(feed.Entries, ae)
	}

	raw, err := marshalAtomXML(feed)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	return raw, strongETag(raw), lastMod, nil
}

// RenderStatusJSON renders system status alerts into a JSON Feed 1.1 document.
func RenderStatusJSON(opts FeedOptions, events []model.SystemEvent) ([]byte, string, time.Time, error) {
	opts = normalizeOptions(opts, "Feedback Status", "urn:feedback:status")
	lastMod := computeEventsUpdated(opts.UpdatedAt, events)

	jf := jsonFeed{
		Version:     jsonFeedVersion,
		Title:       opts.Title,
		HomePageURL: safeHTTPURL(opts.BaseURL),
		FeedURL:     safeHTTPURL(opts.FeedURL),
		Description: opts.Subtitle,
		Items:       make([]jsonFeedItem, 0, len(events)),
	}

	for _, ev := range events {
		created := ev.CreatedAt
		if created.IsZero() {
			created = lastMod
		}
		actionURL := resolveActionURL(opts.BaseURL, ev.ActionURL)

		jf.Items = append(jf.Items, jsonFeedItem{
			ID:            eventURN(ev),
			URL:           actionURL,
			Title:         formatEventTitle(ev),
			ContentHTML:   renderEventHTML(ev, actionURL),
			ContentText:   strings.TrimSpace(ev.Message),
			DatePublished: created.UTC().Format(time.RFC3339),
			DateModified:  created.UTC().Format(time.RFC3339),
			Authors:       []jsonFeedAuthor{{Name: "Feedback"}},
			Tags:          eventCategories(ev),
		})
	}

	raw, err := json.MarshalIndent(jf, "", "  ")
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("marshal status json feed: %w", err)
	}
	raw = append(raw, '\n')
	return raw, strongETag(raw), lastMod, nil
}

// RenderOPML exports a valid OPML 2.0 subscription file grouped by platform,
// including Feedback Status (status.atom) and combined feeds.
func RenderOPML(baseURL, token string, sources []model.Source) ([]byte, error) {
	safeBase := safeHTTPURL(baseURL)
	if safeBase == "" {
		return nil, errors.New("invalid baseURL for OPML")
	}
	safeBase = strings.TrimRight(safeBase, "/")
	escToken := url.PathEscape(token)
	if escToken == "" {
		return nil, errors.New("feed token cannot be empty")
	}

	grouped := make(map[string][]model.Source)
	for _, s := range sources {
		grouped[s.Platform] = append(grouped[s.Platform], s)
	}

	order := []string{model.PlatformX, model.PlatformThreads, model.PlatformLinkedIn}
	seen := map[string]bool{}
	var platforms []string
	for _, p := range order {
		if len(grouped[p]) > 0 {
			platforms = append(platforms, p)
			seen[p] = true
		}
	}
	var extras []string
	for p := range grouped {
		if !seen[p] {
			extras = append(extras, p)
		}
	}
	sort.Strings(extras)
	platforms = append(platforms, extras...)

	doc := opmlDoc{
		Version: "2.0",
		Head:    opmlHead{Title: "Feedback Feeds"},
	}

	doc.Body.Outlines = append(doc.Body.Outlines,
		opmlOutline{
			Text:    "Feedback Status",
			Title:   "Feedback Status",
			Type:    "rss",
			XMLURL:  fmt.Sprintf("%s/feeds/%s/status.atom", safeBase, escToken),
			HTMLURL: safeBase + "/debug",
		},
		opmlOutline{
			Text:    "All Platforms",
			Title:   "All Platforms",
			Type:    "rss",
			XMLURL:  fmt.Sprintf("%s/feeds/%s/all.atom", safeBase, escToken),
			HTMLURL: safeBase + "/",
		},
	)

	for _, p := range platforms {
		label := platformDisplayName(p)
		folder := opmlOutline{
			Text:  label,
			Title: label,
		}
		folder.Outlines = append(folder.Outlines, opmlOutline{
			Text:    "All " + label,
			Title:   "All " + label,
			Type:    "rss",
			XMLURL:  fmt.Sprintf("%s/feeds/%s/%s/all.atom", safeBase, escToken, url.PathEscape(p)),
			HTMLURL: safeBase + "/",
		})
		for _, src := range grouped[p] {
			title := src.Title
			if title == "" {
				title = src.Slug
			}
			folder.Outlines = append(folder.Outlines, opmlOutline{
				Text:    title,
				Title:   title,
				Type:    "rss",
				XMLURL:  fmt.Sprintf("%s/feeds/%s/%s/%s.atom", safeBase, escToken, url.PathEscape(src.Platform), url.PathEscape(src.Slug)),
				HTMLURL: safeBase + "/",
			})
		}
		doc.Body.Outlines = append(doc.Body.Outlines, folder)
	}

	encoded, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal opml: %w", err)
	}
	out := make([]byte, 0, len(xml.Header)+len(encoded)+1)
	out = append(out, xml.Header...)
	out = append(out, encoded...)
	out = append(out, '\n')
	return out, nil
}

// WriteConditional writes body with ETag and Last-Modified headers, returning
// 304 Not Modified when If-None-Match or If-Modified-Since matches.
func WriteConditional(w http.ResponseWriter, r *http.Request, contentType string, body []byte, etag string, lastMod time.Time) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if !lastMod.IsZero() {
		w.Header().Set("Last-Modified", lastMod.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Cache-Control", "private, max-age=60")

	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" {
		if etag != "" && matchETagHeader(inm, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	} else if ims := strings.TrimSpace(r.Header.Get("If-Modified-Since")); ims != "" && !lastMod.IsZero() {
		if imsTime, err := http.ParseTime(ims); err == nil {
			if !lastMod.UTC().Truncate(time.Second).After(imsTime.UTC()) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}

	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func matchETagHeader(headerVal, currentETag string) bool {
	normCurrent := strings.TrimPrefix(strings.TrimSpace(currentETag), "W/")
	for _, part := range strings.Split(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" {
			return true
		}
		normCand := strings.TrimPrefix(cand, "W/")
		if normCand == normCurrent {
			return true
		}
	}
	return false
}

func normalizeOptions(opts FeedOptions, defaultTitle, defaultID string) FeedOptions {
	opts.BaseURL = strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	opts.FeedURL = strings.TrimSpace(opts.FeedURL)
	if strings.TrimSpace(opts.Title) == "" {
		opts.Title = defaultTitle
	}
	if strings.TrimSpace(opts.FeedID) == "" {
		if safe := safeHTTPURL(opts.FeedURL); safe != "" {
			opts.FeedID = safe
		} else {
			opts.FeedID = defaultID
		}
	}
	return opts
}

func computeEntriesUpdated(optTime time.Time, entries []enrich.FeedEntry) time.Time {
	max := optTime
	for _, e := range entries {
		t := entryUpdatedTime(e, time.Time{})
		if t.After(max) {
			max = t
		}
	}
	if max.IsZero() {
		return deterministicEmptyTime
	}
	return max.UTC()
}

func computeEventsUpdated(optTime time.Time, events []model.SystemEvent) time.Time {
	max := optTime
	for _, ev := range events {
		if ev.CreatedAt.After(max) {
			max = ev.CreatedAt
		}
	}
	if max.IsZero() {
		return deterministicEmptyTime
	}
	return max.UTC()
}

func entryUpdatedTime(e enrich.FeedEntry, fallback time.Time) time.Time {
	t := e.UpdatedAt
	if e.Root.PublishedAt.After(t) {
		t = e.Root.PublishedAt
	}
	if e.Root.UpdatedAt.After(t) {
		t = e.Root.UpdatedAt
	}
	for _, p := range e.Parts {
		if p.PublishedAt.After(t) {
			t = p.PublishedAt
		}
		if p.UpdatedAt.After(t) {
			t = p.UpdatedAt
		}
	}
	if t.IsZero() {
		return fallback
	}
	return t.UTC()
}

func effectiveParts(entry enrich.FeedEntry) []model.Post {
	if len(entry.Parts) > 0 {
		return entry.Parts
	}
	return []model.Post{entry.Root}
}

func entryURN(p model.Post) string {
	plat := strings.TrimSpace(p.Platform)
	if plat == "" {
		plat = "unknown"
	}
	return fmt.Sprintf("urn:feedback:%s:%s", plat, p.RemoteID)
}

func eventURN(ev model.SystemEvent) string {
	if ev.ID > 0 {
		return fmt.Sprintf("urn:feedback:event:%d", ev.ID)
	}
	return fmt.Sprintf("urn:feedback:event:%s:%d", ev.Kind, ev.CreatedAt.UTC().UnixNano())
}

func formatAuthorDisplay(name, handle string) string {
	name = strings.TrimSpace(name)
	handle = strings.TrimPrefix(strings.TrimSpace(handle), "@")
	switch {
	case name != "" && handle != "":
		return fmt.Sprintf("%s (@%s)", name, handle)
	case name != "":
		return name
	case handle != "":
		return "@" + handle
	default:
		return "Unknown"
	}
}

func formatEntryTitle(entry enrich.FeedEntry) string {
	var prefix string
	if reName := strings.TrimSpace(entry.Root.RepostedByName); reName != "" {
		prefix = "RT by " + reName + ": "
	} else if reHandle := strings.TrimPrefix(strings.TrimSpace(entry.Root.RepostedByHandle), "@"); reHandle != "" {
		prefix = "RT by @" + reHandle + ": "
	}

	author := strings.TrimSpace(entry.Root.AuthorName)
	if author == "" {
		if h := strings.TrimPrefix(strings.TrimSpace(entry.Root.AuthorHandle), "@"); h != "" {
			author = "@" + h
		} else {
			author = "Unknown"
		}
	}

	parts := effectiveParts(entry)
	var snippet string
	for _, p := range parts {
		if s := collapseWhitespace(p.BodyText); s != "" {
			snippet = s
			break
		}
	}
	if snippet == "" {
		for _, p := range parts {
			for _, u := range p.OutboundURLs {
				if t := collapseWhitespace(u.Title); t != "" {
					snippet = t
					break
				}
			}
			if snippet != "" {
				break
			}
		}
	}
	if snippet == "" && entry.Root.QuotedPost != nil {
		snippet = collapseWhitespace(entry.Root.QuotedPost.BodyText)
	}
	if snippet == "" {
		snippet = "Post"
	}
	snippet = truncateRunes(snippet, 80)

	title := fmt.Sprintf("%s%s: %s", prefix, author, snippet)
	if entry.IsThread && len(parts) > 1 {
		title += fmt.Sprintf(" [Thread · %d]", len(parts))
	}
	return title
}

func formatEventTitle(ev model.SystemEvent) string {
	if ev.Level != "" {
		return fmt.Sprintf("[%s] %s", strings.ToUpper(ev.Level), ev.Title)
	}
	return ev.Title
}

func renderEntryHTML(opts FeedOptions, entry enrich.FeedEntry) string {
	var b strings.Builder
	parts := effectiveParts(entry)

	if reName := strings.TrimSpace(entry.Root.RepostedByName); reName != "" {
		handle := strings.TrimPrefix(strings.TrimSpace(entry.Root.RepostedByHandle), "@")
		if handle != "" {
			fmt.Fprintf(&b, "<p><small>Reposted by %s (@%s)</small></p>", html.EscapeString(reName), html.EscapeString(handle))
		} else {
			fmt.Fprintf(&b, "<p><small>Reposted by %s</small></p>", html.EscapeString(reName))
		}
	} else if reHandle := strings.TrimPrefix(strings.TrimSpace(entry.Root.RepostedByHandle), "@"); reHandle != "" {
		fmt.Fprintf(&b, "<p><small>Reposted by @%s</small></p>", html.EscapeString(reHandle))
	}

	for i, part := range parts {
		if i > 0 {
			b.WriteString("<hr/>")
		}
		if len(parts) > 1 {
			fmt.Fprintf(&b, "<p><small>Part %d of %d</small></p>", i+1, len(parts))
		}

		// 1. Body text (100% HTML-escaped).
		if strings.TrimSpace(part.BodyText) != "" {
			renderParagraphs(&b, part.BodyText)
		}

		// 2. Resolved outbound article links placed FIRST before platform author/video links.
		renderOutboundLinks(&b, part.OutboundURLs)

		// 3. Cached media gallery + video original watch link.
		renderMediaGallery(&b, opts, part.Media, part.Permalink)

		// 4. Semantic quoted post.
		if part.QuotedPost != nil {
			renderQuotedPost(&b, opts, part.QuotedPost)
		}
	}

	// 5. Quiet metadata footer at bottom.
	b.WriteString("<hr/><p><small>")
	authorDisplay := formatAuthorDisplay(entry.Root.AuthorName, entry.Root.AuthorHandle)
	if safeAuthor := safeHTTPURL(entry.Root.AuthorURL); safeAuthor != "" {
		fmt.Fprintf(&b, `<a href="%s">%s</a>`, html.EscapeString(safeAuthor), html.EscapeString(authorDisplay))
	} else {
		b.WriteString(html.EscapeString(authorDisplay))
	}
	if entry.Root.Platform != "" {
		fmt.Fprintf(&b, " on %s", html.EscapeString(platformDisplayName(entry.Root.Platform)))
	}
	if perm := safeHTTPURL(entry.Root.Permalink); perm != "" {
		fmt.Fprintf(&b, ` &middot; <a href="%s">View original</a>`, html.EscapeString(perm))
	}
	if stats := formatMetricsSummary(entry.Root.Metrics); stats != "" {
		fmt.Fprintf(&b, " &middot; %s", html.EscapeString(stats))
	}
	b.WriteString("</small></p>")

	return b.String()
}

func renderParagraphs(b *strings.Builder, text string) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	blocks := strings.Split(normalized, "\n\n")
	for _, block := range blocks {
		trimmed := strings.TrimSpace(block)
		if trimmed == "" {
			continue
		}
		lines := strings.Split(trimmed, "\n")
		b.WriteString("<p>")
		for idx, line := range lines {
			if idx > 0 {
				b.WriteString("<br/>")
			}
			b.WriteString(html.EscapeString(line))
		}
		b.WriteString("</p>")
	}
}

func renderOutboundLinks(b *strings.Builder, links []model.OutboundURL) {
	seen := make(map[string]bool)
	for _, u := range links {
		target := safeHTTPURL(u.ResolvedURL)
		if target == "" {
			target = safeHTTPURL(u.RawURL)
		}
		if target == "" || seen[target] {
			continue
		}
		seen[target] = true

		label := strings.TrimSpace(u.Title)
		if label == "" {
			label = strings.TrimSpace(u.DisplayURL)
		}
		if label == "" {
			label = target
		}

		fmt.Fprintf(b, `<p><a href="%s">%s</a>`, html.EscapeString(target), html.EscapeString(label))
		if desc := strings.TrimSpace(u.Description); desc != "" {
			fmt.Fprintf(b, ` &middot; %s`, html.EscapeString(desc))
		}
		b.WriteString("</p>")
	}
}

func renderMediaGallery(b *strings.Builder, opts FeedOptions, media []model.MediaRef, permalink string) {
	hasVideo := false
	for _, m := range media {
		if strings.EqualFold(m.Kind, "video") {
			hasVideo = true
		}
		if imgURL, _, _, ok := cachedMediaURL(opts, m); ok {
			fmt.Fprintf(b, `<figure><img src="%s" alt="%s"/></figure>`, html.EscapeString(imgURL), html.EscapeString(m.AltText))
		}
	}
	if hasVideo {
		if safePerm := safeHTTPURL(permalink); safePerm != "" {
			fmt.Fprintf(b, `<p><a href="%s">Video post: watch original</a></p>`, html.EscapeString(safePerm))
		} else {
			b.WriteString("<p>Video post: watch original</p>")
		}
	}
}

func renderQuotedPost(b *strings.Builder, opts FeedOptions, qp *model.QuotedPost) {
	b.WriteString("<blockquote>")
	author := formatAuthorDisplay(qp.AuthorName, qp.AuthorHandle)
	fmt.Fprintf(b, "<p><strong>%s</strong></p>", html.EscapeString(author))
	if strings.TrimSpace(qp.BodyText) != "" {
		renderParagraphs(b, qp.BodyText)
	}
	renderOutboundLinks(b, qp.OutboundURLs)
	renderMediaGallery(b, opts, qp.Media, qp.Permalink)
	if safePerm := safeHTTPURL(qp.Permalink); safePerm != "" {
		fmt.Fprintf(b, `<p><small><a href="%s">Quoted post</a></small></p>`, html.EscapeString(safePerm))
	}
	b.WriteString("</blockquote>")
}

func renderEntryText(entry enrich.FeedEntry) string {
	var partsOut []string
	parts := effectiveParts(entry)
	for i, part := range parts {
		var lines []string
		if len(parts) > 1 {
			lines = append(lines, fmt.Sprintf("[%d/%d]", i+1, len(parts)))
		}
		if t := strings.TrimSpace(part.BodyText); t != "" {
			lines = append(lines, t)
		}
		for _, u := range part.OutboundURLs {
			target := safeHTTPURL(u.ResolvedURL)
			if target == "" {
				target = safeHTTPURL(u.RawURL)
			}
			if target != "" {
				lines = append(lines, target)
			}
		}
		if part.QuotedPost != nil && strings.TrimSpace(part.QuotedPost.BodyText) != "" {
			qAuthor := formatAuthorDisplay(part.QuotedPost.AuthorName, part.QuotedPost.AuthorHandle)
			lines = append(lines, fmt.Sprintf("> %s: %s", qAuthor, strings.TrimSpace(part.QuotedPost.BodyText)))
		}
		if len(lines) > 0 {
			partsOut = append(partsOut, strings.Join(lines, "\n"))
		}
	}
	return strings.Join(partsOut, "\n\n")
}

func renderEventHTML(ev model.SystemEvent, actionURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<p><strong>%s</strong>", html.EscapeString(ev.Title))
	if ev.Platform != "" {
		fmt.Fprintf(&b, " (%s)", html.EscapeString(platformDisplayName(ev.Platform)))
	}
	b.WriteString("</p>")
	if strings.TrimSpace(ev.Message) != "" {
		renderParagraphs(&b, ev.Message)
	}
	if actionURL != "" {
		fmt.Fprintf(&b, `<p><a href="%s">Open Feedback</a></p>`, html.EscapeString(actionURL))
	}
	return b.String()
}

func collectSafeOutboundURLs(parts []model.Post) []string {
	var out []string
	seen := make(map[string]bool)
	for _, p := range parts {
		for _, u := range p.OutboundURLs {
			target := safeHTTPURL(u.ResolvedURL)
			if target == "" {
				target = safeHTTPURL(u.RawURL)
			}
			if target != "" && !seen[target] {
				seen[target] = true
				out = append(out, target)
			}
		}
	}
	return out
}

func collectAttachments(opts FeedOptions, parts []model.Post) []jsonFeedAttachment {
	var out []jsonFeedAttachment
	seen := make(map[string]bool)
	addMedia := func(list []model.MediaRef) {
		for _, m := range list {
			u, mime, size, ok := cachedMediaURL(opts, m)
			if !ok || seen[u] {
				continue
			}
			seen[u] = true
			out = append(out, jsonFeedAttachment{
				URL:         u,
				MIMEType:    mime,
				Title:       m.AltText,
				SizeInBytes: size,
			})
		}
	}
	for _, p := range parts {
		addMedia(p.Media)
		if p.QuotedPost != nil {
			addMedia(p.QuotedPost.Media)
		}
	}
	return out
}

func buildFeedbackMeta(entry enrich.FeedEntry, parts []model.Post) feedbackItemMeta {
	meta := feedbackItemMeta{
		Platform:         entry.Root.Platform,
		RemoteID:         entry.Root.RemoteID,
		ConversationID:   entry.Root.ConversationID,
		AuthorHandle:     entry.Root.AuthorHandle,
		AuthorName:       entry.Root.AuthorName,
		RepostedByHandle: entry.Root.RepostedByHandle,
		RepostedByName:   entry.Root.RepostedByName,
		IsThread:         entry.IsThread,
		PartCount:        len(parts),
		Metrics:          entry.Root.Metrics,
	}
	for _, p := range parts {
		for _, u := range p.OutboundURLs {
			cleanRaw := safeHTTPURL(u.RawURL)
			cleanRes := safeHTTPURL(u.ResolvedURL)
			if cleanRaw == "" && cleanRes == "" {
				continue
			}
			meta.OutboundURLs = append(meta.OutboundURLs, model.OutboundURL{
				RawURL:      cleanRaw,
				ResolvedURL: cleanRes,
				DisplayURL:  u.DisplayURL,
				Title:       u.Title,
				Description: u.Description,
			})
		}
	}
	if qp := entry.Root.QuotedPost; qp != nil {
		sanitized := &model.QuotedPost{
			RemoteID:     qp.RemoteID,
			AuthorHandle: qp.AuthorHandle,
			AuthorName:   qp.AuthorName,
			AuthorURL:    safeHTTPURL(qp.AuthorURL),
			BodyText:     qp.BodyText,
			Permalink:    safeHTTPURL(qp.Permalink),
			PublishedAt:  qp.PublishedAt,
		}
		for _, u := range qp.OutboundURLs {
			cleanRaw := safeHTTPURL(u.RawURL)
			cleanRes := safeHTTPURL(u.ResolvedURL)
			if cleanRaw == "" && cleanRes == "" {
				continue
			}
			sanitized.OutboundURLs = append(sanitized.OutboundURLs, model.OutboundURL{
				RawURL:      cleanRaw,
				ResolvedURL: cleanRes,
				DisplayURL:  u.DisplayURL,
				Title:       u.Title,
				Description: u.Description,
			})
		}
		meta.QuotedPost = sanitized
	}
	return meta
}

func entryCategories(entry enrich.FeedEntry) []string {
	var cats []string
	if entry.Root.Platform != "" {
		cats = append(cats, entry.Root.Platform)
	}
	if entry.IsThread {
		cats = append(cats, "thread")
	}
	if entry.Root.RepostedByHandle != "" || entry.Root.RepostedByName != "" {
		cats = append(cats, "repost")
	}
	if entry.Root.IsReply && !entry.IsThread {
		cats = append(cats, "reply")
	}
	return cats
}

func eventCategories(ev model.SystemEvent) []string {
	var cats []string
	if ev.Level != "" {
		cats = append(cats, ev.Level)
	}
	if ev.Platform != "" {
		cats = append(cats, ev.Platform)
	}
	if ev.Kind != "" {
		cats = append(cats, ev.Kind)
	}
	return cats
}

func cachedMediaURL(opts FeedOptions, m model.MediaRef) (mediaURL string, mimeType string, byteSize int64, ok bool) {
	if opts.FeedToken == "" {
		return "", "", 0, false
	}
	safeBase := safeHTTPURL(opts.BaseURL)
	if safeBase == "" {
		return "", "", 0, false
	}
	if !isHexSHA256(m.LocalSHA256) || !isAllowedExt(m.LocalExt) {
		return "", "", 0, false
	}
	mime := m.MIMEType
	if mime == "" {
		mime = mimeFromExt(m.LocalExt)
	}
	u := fmt.Sprintf("%s/media/%s/%s.%s", strings.TrimRight(safeBase, "/"), url.PathEscape(opts.FeedToken), m.LocalSHA256, m.LocalExt)
	return u, mime, m.ByteSize, true
}

func safeHTTPURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	u.Scheme = scheme
	return u.String()
}

func resolveActionURL(baseURL, actionURL string) string {
	trimmed := strings.TrimSpace(actionURL)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		safeBase := safeHTTPURL(baseURL)
		if safeBase == "" {
			return ""
		}
		return safeHTTPURL(strings.TrimRight(safeBase, "/") + trimmed)
	}
	return safeHTTPURL(trimmed)
}

func formatMetricsSummary(m model.PostMetrics) string {
	var parts []string
	if m.Replies > 0 {
		parts = append(parts, fmt.Sprintf("%d replies", m.Replies))
	}
	if m.Reposts > 0 {
		parts = append(parts, fmt.Sprintf("%d reposts", m.Reposts))
	}
	if m.Likes > 0 {
		parts = append(parts, fmt.Sprintf("%d likes", m.Likes))
	}
	if m.Quotes > 0 {
		parts = append(parts, fmt.Sprintf("%d quotes", m.Quotes))
	}
	if m.Bookmarks > 0 {
		parts = append(parts, fmt.Sprintf("%d bookmarks", m.Bookmarks))
	}
	if m.Views > 0 {
		parts = append(parts, fmt.Sprintf("%d views", m.Views))
	}
	return strings.Join(parts, ", ")
}

func platformDisplayName(p string) string {
	switch strings.ToLower(p) {
	case model.PlatformX:
		return "X"
	case model.PlatformThreads:
		return "Threads"
	case model.PlatformLinkedIn:
		return "LinkedIn"
	default:
		if p == "" {
			return "Unknown"
		}
		return p
	}
}

func marshalAtomXML(feed atomFeed) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(feed); err != nil {
		return nil, fmt.Errorf("encode atom xml: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func strongETag(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf(`"%x"`, sum[:])
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 3 {
		return string(runes[:max])
	}
	return strings.TrimSpace(string(runes[:max-3])) + "..."
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isAllowedExt(ext string) bool {
	switch ext {
	case "jpg", "png", "webp", "gif", "avif":
		return true
	default:
		return false
	}
}

func mimeFromExt(ext string) string {
	switch ext {
	case "jpg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "avif":
		return "image/avif"
	default:
		return "application/octet-stream"
	}
}

type PreviewMedia struct {
	URL     string `json:"url"`
	Kind    string `json:"kind"`
	AltText string `json:"alt_text,omitempty"`
}
type PreviewQuotedPost struct {
	AuthorHandle string              `json:"author_handle,omitempty"`
	AuthorName   string              `json:"author_name,omitempty"`
	AuthorURL    string              `json:"author_url,omitempty"`
	BodyText     string              `json:"body_text,omitempty"`
	Permalink    string              `json:"permalink,omitempty"`
	OutboundURLs []model.OutboundURL `json:"outbound_urls,omitempty"`
	Media        []PreviewMedia      `json:"media,omitempty"`
}
type PreviewEntry struct {
	ID            string              `json:"id"`
	Title         string              `json:"title"`
	AuthorName    string              `json:"author_name"`
	AuthorHandle  string              `json:"author_handle"`
	AuthorURL     string              `json:"author_url,omitempty"`
	Permalink     string              `json:"permalink,omitempty"`
	Platform      string              `json:"platform"`
	PublishedAt   time.Time           `json:"published_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
	IsThread      bool                `json:"is_thread"`
	PartCount     int                 `json:"part_count"`
	RepostedBy    string              `json:"reposted_by,omitempty"`
	ReplyToHandle string              `json:"reply_to_handle,omitempty"`
	BodyParts     []string            `json:"body_parts"`
	OutboundURLs  []model.OutboundURL `json:"outbound_urls"`
	Media         []PreviewMedia      `json:"media"`
	QuotedPost    *PreviewQuotedPost  `json:"quoted_post,omitempty"`
	Metrics       model.PostMetrics   `json:"metrics"`
	Settling      bool                `json:"settling"`
}

func ResolveActionURL(baseURL, actionURL string) string { return resolveActionURL(baseURL, actionURL) }
func BuildPreviewEntries(token string, entries []enrich.FeedEntry, now time.Time, settle time.Duration) []PreviewEntry {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := make([]PreviewEntry, 0, len(entries))
	for _, entry := range entries {
		parts, upd, pub := effectiveParts(entry), entryUpdatedTime(entry, now), entry.Root.PublishedAt
		if pub.IsZero() {
			pub = upd
		}
		bodyParts, outbound, mediaList, seen := make([]string, 0, len(parts)), []model.OutboundURL{}, []PreviewMedia{}, map[string]bool{}
		var qp *model.QuotedPost
		for _, p := range parts {
			bodyParts = append(bodyParts, p.BodyText)
			outbound = append(outbound, sanitizeOutbound(p.OutboundURLs, seen)...)
			mediaList = append(mediaList, previewMedia(token, p.Media, seen)...)
			if qp == nil && p.QuotedPost != nil {
				qp = p.QuotedPost
			}
		}
		var pq *PreviewQuotedPost
		if qp != nil {
			qs := map[string]bool{}
			pq = &PreviewQuotedPost{AuthorHandle: qp.AuthorHandle, AuthorName: qp.AuthorName, AuthorURL: safeHTTPURL(qp.AuthorURL), BodyText: qp.BodyText, Permalink: safeHTTPURL(qp.Permalink), OutboundURLs: sanitizeOutbound(qp.OutboundURLs, qs), Media: previewMedia(token, qp.Media, qs)}
		}
		reBy := ""
		if rn, rh := strings.TrimSpace(entry.Root.RepostedByName), strings.TrimPrefix(strings.TrimSpace(entry.Root.RepostedByHandle), "@"); rn != "" || rh != "" {
			reBy = formatAuthorDisplay(rn, rh)
		}
		age := now.Sub(entry.Root.PublishedAt)
		out = append(out, PreviewEntry{
			ID: entryURN(entry.Root), Title: formatEntryTitle(entry),
			AuthorName: entry.Root.AuthorName, AuthorHandle: entry.Root.AuthorHandle,
			AuthorURL: safeHTTPURL(entry.Root.AuthorURL), Permalink: safeHTTPURL(entry.Root.Permalink),
			Platform: entry.Root.Platform, PublishedAt: pub.UTC(), UpdatedAt: upd.UTC(),
			IsThread: entry.IsThread, PartCount: len(parts), RepostedBy: reBy,
			ReplyToHandle: strings.TrimPrefix(strings.TrimSpace(entry.Root.InReplyToAuthor), "@"),
			BodyParts:     bodyParts, OutboundURLs: outbound, Media: mediaList, QuotedPost: pq, Metrics: entry.Root.Metrics,
			Settling: settle > 0 && len(parts) == 1 && !entry.Root.PublishedAt.IsZero() && age >= 0 && age < settle,
		})
	}
	return out
}
func sanitizeOutbound(links []model.OutboundURL, seen map[string]bool) []model.OutboundURL {
	out := []model.OutboundURL{}
	for _, u := range links {
		if cr, cs := safeHTTPURL(u.RawURL), safeHTTPURL(u.ResolvedURL); cs != "" || cr != "" {
			t := cs
			if t == "" {
				t = cr
			}
			if !seen["u:"+t] {
				seen["u:"+t] = true
				out = append(out, model.OutboundURL{RawURL: cr, ResolvedURL: cs, DisplayURL: u.DisplayURL, Title: u.Title, Description: u.Description})
			}
		}
	}
	return out
}
func previewMedia(token string, list []model.MediaRef, seen map[string]bool) []PreviewMedia {
	out := []PreviewMedia{}
	for _, m := range list {
		if token != "" && isHexSHA256(m.LocalSHA256) && isAllowedExt(m.LocalExt) {
			if u := fmt.Sprintf("/media/%s/%s.%s", url.PathEscape(token), m.LocalSHA256, m.LocalExt); !seen["m:"+u] {
				seen["m:"+u] = true
				out = append(out, PreviewMedia{URL: u, Kind: m.Kind, AltText: m.AltText})
			}
		}
	}
	return out
}
