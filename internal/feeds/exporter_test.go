package feeds

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/model"
)

type atomFeedXML struct {
	XMLName   xml.Name `xml:"feed"`
	Xmlns     string   `xml:"xmlns,attr"`
	ID        string   `xml:"id"`
	Title     string   `xml:"title"`
	Subtitle  string   `xml:"subtitle"`
	Updated   string   `xml:"updated"`
	Generator string   `xml:"generator"`
	Links     []struct {
		Rel    string `xml:"rel,attr"`
		Type   string `xml:"type,attr"`
		Href   string `xml:"href,attr"`
		Length string `xml:"length,attr"`
	} `xml:"link"`
	Entries []struct {
		ID        string `xml:"id"`
		Title     string `xml:"title"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
		Author    struct {
			Name string `xml:"name"`
			URI  string `xml:"uri"`
		} `xml:"author"`
		Links []struct {
			Rel    string `xml:"rel,attr"`
			Type   string `xml:"type,attr"`
			Href   string `xml:"href,attr"`
			Length string `xml:"length,attr"`
		} `xml:"link"`
		Categories []struct {
			Term string `xml:"term,attr"`
		} `xml:"category"`
		Content struct {
			Type string `xml:"type,attr"`
			Body string `xml:",chardata"`
		} `xml:"content"`
	} `xml:"entry"`
}

type opmlXML struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    struct {
		Title string `xml:"title"`
	} `xml:"head"`
	Body struct {
		Outlines []opmlOutlineXML `xml:"outline"`
	} `xml:"body"`
}

type opmlOutlineXML struct {
	Text     string           `xml:"text,attr"`
	Title    string           `xml:"title,attr"`
	Type     string           `xml:"type,attr"`
	XMLURL   string           `xml:"xmlUrl,attr"`
	HTMLURL  string           `xml:"htmlUrl,attr"`
	Outlines []opmlOutlineXML `xml:"outline"`
}

func TestRenderAtomAndJSONFeedRichnessAndXSSSafety(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)
	qsha := strings.Repeat("c", 64)

	entries := []enrich.FeedEntry{
		{
			Root: model.Post{
				Platform:         model.PlatformX,
				RemoteID:         "1001",
				ConversationID:   "1001",
				AuthorHandle:     "alice",
				AuthorName:       `Alice <script>alert("name")</script>`,
				AuthorURL:        "https://x.com/alice",
				RepostedByHandle: "editor",
				RepostedByName:   "The Editor",
				BodyText:         `Read this article <img src=x onerror="alert(1)">`,
				BodyHTML:         `<script>evil()</script><p>ignored raw html</p>`,
				Permalink:        "https://x.com/alice/status/1001",
				PublishedAt:      t0,
				UpdatedAt:        t0,
				OutboundURLs: []model.OutboundURL{
					{
						RawURL:      "https://t.co/abc",
						ResolvedURL: "https://example.com/deep-dive?id=1",
						DisplayURL:  "example.com/deep-dive",
						Title:       `Deep Dive <script>xss</script>`,
					},
					{
						RawURL:      "javascript:alert(1)",
						ResolvedURL: "javascript:alert(2)",
						Title:       "Bad JS link",
					},
					{
						RawURL:      "data:text/html,<script>alert(3)</script>",
						ResolvedURL: "data:text/html,<script>alert(3)</script>",
						Title:       "Bad Data link",
					},
				},
				Media: []model.MediaRef{
					{
						Kind:        "video",
						SourceURL:   "https://video.twimg.com/poster.jpg",
						AltText:     `Poster "quoted" <script>x</script>`,
						LocalSHA256: sha1,
						LocalExt:    "jpg",
						MIMEType:    "image/jpeg",
						ByteSize:    4321,
					},
				},
				QuotedPost: &model.QuotedPost{
					RemoteID:     "900",
					AuthorHandle: "bob",
					AuthorName:   "Bob",
					AuthorURL:    "javascript:alert(9)",
					BodyText:     "Quoted insight <b>escaped</b>",
					Permalink:    "https://x.com/bob/status/900",
					OutboundURLs: []model.OutboundURL{
						{ResolvedURL: "https://quoted.example/paper", Title: "Paper"},
						{RawURL: "https://quoted.example/raw-only", Title: "Raw Only"},
						{RawURL: "javascript:alert(1)", Title: "Bad Quoted Raw"},
					},
					Media: []model.MediaRef{
						{
							Kind:        "image",
							SourceURL:   "https://pbs.twimg.com/q.png",
							AltText:     "Quoted chart",
							LocalSHA256: qsha,
							LocalExt:    "png",
							MIMEType:    "image/png",
							ByteSize:    777,
						},
					},
				},
				Metrics: model.PostMetrics{Likes: 42, Reposts: 7, Replies: 3},
			},
			Parts: []model.Post{
				{
					Platform:     model.PlatformX,
					RemoteID:     "1001",
					AuthorHandle: "alice",
					AuthorName:   `Alice <script>alert("name")</script>`,
					AuthorURL:    "https://x.com/alice",
					BodyText:     `Read this article <img src=x onerror="alert(1)">`,
					Permalink:    "https://x.com/alice/status/1001",
					PublishedAt:  t0,
					OutboundURLs: []model.OutboundURL{
						{
							RawURL:      "https://t.co/abc",
							ResolvedURL: "https://example.com/deep-dive?id=1",
							DisplayURL:  "example.com/deep-dive",
							Title:       `Deep Dive <script>xss</script>`,
						},
						{
							RawURL:      "javascript:alert(1)",
							ResolvedURL: "javascript:alert(2)",
							Title:       "Bad JS link",
						},
					},
					Media: []model.MediaRef{
						{
							Kind:        "video",
							SourceURL:   "https://video.twimg.com/poster.jpg",
							AltText:     `Poster "quoted" <script>x</script>`,
							LocalSHA256: sha1,
							LocalExt:    "jpg",
							MIMEType:    "image/jpeg",
							ByteSize:    4321,
						},
					},
					QuotedPost: &model.QuotedPost{
						RemoteID:     "900",
						AuthorHandle: "bob",
						AuthorName:   "Bob",
						AuthorURL:    "javascript:alert(9)",
						BodyText:     "Quoted insight <b>escaped</b>",
						Permalink:    "https://x.com/bob/status/900",
						OutboundURLs: []model.OutboundURL{
							{ResolvedURL: "https://quoted.example/paper", Title: "Paper"},
						},
						Media: []model.MediaRef{
							{
								Kind:        "image",
								SourceURL:   "https://pbs.twimg.com/q.png",
								AltText:     "Quoted chart",
								LocalSHA256: qsha,
								LocalExt:    "png",
								MIMEType:    "image/png",
								ByteSize:    777,
							},
						},
					},
				},
				{
					Platform:     model.PlatformX,
					RemoteID:     "1002",
					AuthorHandle: "alice",
					AuthorName:   `Alice <script>alert("name")</script>`,
					BodyText:     "Second part of the thread",
					Permalink:    "https://x.com/alice/status/1002",
					PublishedAt:  t0.Add(time.Minute),
					Media: []model.MediaRef{
						{
							Kind:        "image",
							SourceURL:   "https://pbs.twimg.com/2.webp",
							AltText:     "Diagram",
							LocalSHA256: sha2,
							LocalExt:    "webp",
							MIMEType:    "image/webp",
							ByteSize:    999,
						},
					},
				},
			},
			UpdatedAt: t0.Add(2 * time.Minute),
			IsThread:  true,
		},
	}

	opts := FeedOptions{
		BaseURL:   "https://magic-kingdom.trout-rigel.ts.net:8444/",
		FeedToken: "tok123",
		FeedURL:   "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/tok123/x/all.atom",
		Title:     "X Feeds",
		Subtitle:  "All X sources",
		FeedID:    "urn:feedback:x:all",
	}

	atomBytes, etag, lastMod, err := RenderAtom(opts, entries)
	if err != nil {
		t.Fatalf("RenderAtom: %v", err)
	}
	if !strings.HasPrefix(string(atomBytes), `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Fatalf("missing UTF-8 XML declaration: %q", string(atomBytes[:60]))
	}
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("expected strong quoted ETag, got %q", etag)
	}
	if !lastMod.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("lastMod = %v, want %v", lastMod, t0.Add(2*time.Minute))
	}

	var parsed atomFeedXML
	if err := xml.Unmarshal(atomBytes, &parsed); err != nil {
		t.Fatalf("xml.Unmarshal Atom: %v\n%s", err, string(atomBytes))
	}
	if parsed.Xmlns != "http://www.w3.org/2005/Atom" || parsed.ID != "urn:feedback:x:all" || len(parsed.Entries) != 1 {
		t.Fatalf("unexpected parsed Atom feed: %+v", parsed)
	}

	entry := parsed.Entries[0]
	if entry.ID != "urn:feedback:x:1001" {
		t.Errorf("entry ID = %q, want urn:feedback:x:1001", entry.ID)
	}
	if !strings.HasPrefix(entry.Title, "RT by ") || !strings.Contains(entry.Title, "[Thread · 2]") {
		t.Errorf("entry Title = %q, want RT by prefix and [Thread · 2] suffix", entry.Title)
	}
	if !strings.Contains(entry.Author.Name, "(@alice)") || entry.Author.URI != "https://x.com/alice" {
		t.Errorf("entry Author = %+v", entry.Author)
	}

	// Verify links: alternate, related (no javascript:), and enclosures.
	var hasAlt, hasRelated, hasBadJS bool
	var enclosureCount int
	for _, l := range entry.Links {
		switch l.Rel {
		case "alternate":
			if l.Href == "https://x.com/alice/status/1001" {
				hasAlt = true
			}
		case "related":
			if l.Href == "https://example.com/deep-dive?id=1" {
				hasRelated = true
			}
			if strings.HasPrefix(l.Href, "javascript:") || strings.HasPrefix(l.Href, "data:") {
				hasBadJS = true
			}
		case "enclosure":
			enclosureCount++
		}
	}
	if !hasAlt || !hasRelated || hasBadJS || enclosureCount != 3 {
		t.Errorf("unexpected entry links alt=%v related=%v badJS=%v enclosures=%d links=%+v",
			hasAlt, hasRelated, hasBadJS, enclosureCount, entry.Links)
	}

	htmlBody := entry.Content.Body
	if strings.Contains(htmlBody, "<script>") || strings.Contains(htmlBody, "onerror=\"alert") ||
		strings.Contains(htmlBody, "javascript:") || strings.Contains(htmlBody, "data:text/html") ||
		strings.Contains(htmlBody, "ignored raw html") {
		t.Fatalf("XSS or unsafe URL leaked into content HTML:\n%s", htmlBody)
	}
	if !strings.Contains(htmlBody, "&lt;script&gt;") {
		t.Errorf("expected HTML-escaped script tag in content HTML")
	}
	if !strings.Contains(htmlBody, "<blockquote>") || !strings.Contains(htmlBody, "Quoted insight") {
		t.Errorf("expected semantic blockquote for quoted post")
	}
	if !strings.Contains(htmlBody, "Video post: watch original") {
		t.Errorf("expected video watch note in content HTML")
	}
	if strings.Contains(htmlBody, "—") {
		t.Errorf("unexpected emdash in rendered HTML")
	}
	if !strings.Contains(htmlBody, "Second part of the thread") {
		t.Errorf("expected second thread part in content HTML")
	}

	// Verify outbound article link comes FIRST before platform author/video links.
	outboundIdx := strings.Index(htmlBody, "https://example.com/deep-dive?id=1")
	authorLinkIdx := strings.Index(htmlBody, "https://x.com/alice\"")
	videoLinkIdx := strings.Index(htmlBody, "Video post: watch original")
	if outboundIdx < 0 || authorLinkIdx < 0 || videoLinkIdx < 0 || outboundIdx > authorLinkIdx || outboundIdx > videoLinkIdx {
		t.Errorf("expected outbound article link (%d) before author (%d) and video (%d) links", outboundIdx, authorLinkIdx, videoLinkIdx)
	}

	// JSON Feed 1.1 parity and structure.
	jsonOpts := opts
	jsonOpts.FeedURL = "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/tok123/x/all.json"
	jsonBytes, jEtag, jMod, err := RenderJSONFeed(jsonOpts, entries)
	if err != nil {
		t.Fatalf("RenderJSONFeed: %v", err)
	}
	if jEtag == "" || !jMod.Equal(lastMod) {
		t.Fatalf("JSON Feed metadata mismatch: etag=%q mod=%v", jEtag, jMod)
	}

	var jf map[string]any
	if err := json.Unmarshal(jsonBytes, &jf); err != nil {
		t.Fatalf("json.Unmarshal JSON Feed: %v", err)
	}
	if jf["version"] != "https://jsonfeed.org/version/1.1" {
		t.Errorf("version = %v", jf["version"])
	}
	items := jf["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	item := items[0].(map[string]any)
	if item["external_url"] != "https://example.com/deep-dive?id=1" {
		t.Errorf("external_url = %v", item["external_url"])
	}
	if item["content_text"] == "" || item["content_html"] == "" {
		t.Errorf("expected both content_text and content_html")
	}
	if atts := item["attachments"].([]any); len(atts) != 3 {
		t.Errorf("len(attachments) = %d, want 3", len(atts))
	}
	if _, ok := item["_feedback"].(map[string]any); !ok {
		t.Errorf("expected _feedback structured object")
	}
	fb := item["_feedback"].(map[string]any)
	if qp, ok := fb["quoted_post"].(map[string]any); ok {
		if aurl, _ := qp["author_url"].(string); aurl != "" {
			t.Errorf("expected unsafe quoted author_url stripped from _feedback, got %q", aurl)
		}
		qLinks, _ := qp["outbound_urls"].([]any)
		if len(qLinks) != 2 {
			t.Fatalf("expected 2 safe quoted outbound_urls (including raw-only fallback), got %d: %#v", len(qLinks), qp["outbound_urls"])
		}
		second, _ := qLinks[1].(map[string]any)
		if second["raw_url"] != "https://quoted.example/raw-only" {
			t.Errorf("expected raw-only quoted link preserved in _feedback, got %#v", second)
		}
	}
	if strings.Contains(string(jsonBytes), "javascript:") {
		t.Errorf("javascript: URL leaked into JSON Feed output")
	}

	// Empty feed produces valid JSON items: [] (not null) and deterministic ETag.
	empty1, eTag1, _, err := RenderJSONFeed(jsonOpts, nil)
	if err != nil {
		t.Fatalf("RenderJSONFeed empty: %v", err)
	}
	empty2, eTag2, _, _ := RenderJSONFeed(jsonOpts, nil)
	if eTag1 != eTag2 || !strings.Contains(string(empty1), `"items": []`) && !strings.Contains(string(empty1), `"items":[]`) {
		t.Errorf("empty JSON feed items/etag check failed: %s etags=(%s,%s)", string(empty1), eTag1, eTag2)
	}
	_ = empty2
}

func TestRenderStatusOPMLAndConditionalHTTP(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 16, 30, 0, 0, time.UTC)
	events := []model.SystemEvent{
		{
			ID:        5,
			Level:     "warn",
			Platform:  model.PlatformX,
			Kind:      model.StatusNeedsLogin,
			Title:     "X login required <script>",
			Message:   "Session expired, sign in again.",
			ActionURL: "/browser",
			CreatedAt: t0,
		},
	}

	opts := FeedOptions{
		BaseURL:   "https://magic-kingdom.trout-rigel.ts.net:8444",
		FeedToken: "tok123",
		FeedURL:   "https://magic-kingdom.trout-rigel.ts.net:8444/feeds/tok123/status.atom",
	}

	stAtom, stETag, stMod, err := RenderStatusAtom(opts, events)
	if err != nil {
		t.Fatalf("RenderStatusAtom: %v", err)
	}
	var parsed atomFeedXML
	if err := xml.Unmarshal(stAtom, &parsed); err != nil {
		t.Fatalf("xml.Unmarshal status atom: %v", err)
	}
	if len(parsed.Entries) != 1 || parsed.Entries[0].ID != "urn:feedback:event:5" {
		t.Fatalf("unexpected status entry: %+v", parsed.Entries)
	}
	if parsed.Entries[0].Links[0].Href != "https://magic-kingdom.trout-rigel.ts.net:8444/browser" {
		t.Errorf("action link = %q", parsed.Entries[0].Links[0].Href)
	}
	if strings.Contains(parsed.Entries[0].Content.Body, "<script>") {
		t.Errorf("script leaked in status content")
	}

	stJSON, _, _, err := RenderStatusJSON(opts, events)
	if err != nil {
		t.Fatalf("RenderStatusJSON: %v", err)
	}
	if !strings.Contains(string(stJSON), "https://magic-kingdom.trout-rigel.ts.net:8444/browser") {
		t.Errorf("status JSON missing resolved /browser URL: %s", string(stJSON))
	}

	sources := []model.Source{
		{Platform: model.PlatformX, Title: "X Following", Slug: "following"},
		{Platform: model.PlatformThreads, Title: "Threads Search", Slug: "go-search"},
	}
	opmlBytes, err := RenderOPML(opts.BaseURL, opts.FeedToken, sources)
	if err != nil {
		t.Fatalf("RenderOPML: %v", err)
	}
	var opml opmlXML
	if err := xml.Unmarshal(opmlBytes, &opml); err != nil {
		t.Fatalf("xml.Unmarshal OPML: %v\n%s", err, string(opmlBytes))
	}
	if opml.Version != "2.0" {
		t.Errorf("OPML version = %q, want 2.0", opml.Version)
	}
	opmlStr := string(opmlBytes)
	if !strings.Contains(opmlStr, "/feeds/tok123/status.atom") ||
		!strings.Contains(opmlStr, "/feeds/tok123/x/following.atom") ||
		!strings.Contains(opmlStr, "/feeds/tok123/threads/go-search.atom") {
		t.Errorf("OPML missing expected feed URLs:\n%s", opmlStr)
	}

	// WriteConditional: 200 -> ETag 304 -> weak ETag 304 -> IMS 304 -> mismatch 200.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/feeds/tok123/status.atom", nil)
	WriteConditional(rec1, req1, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec1.Code != http.StatusOK || rec1.Header().Get("ETag") != stETag || rec1.Body.Len() == 0 {
		t.Fatalf("initial WriteConditional = code:%d etag:%q len:%d", rec1.Code, rec1.Header().Get("ETag"), rec1.Body.Len())
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/feeds/tok123/status.atom", nil)
	req2.Header.Set("If-None-Match", `"other", `+stETag)
	WriteConditional(rec2, req2, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec2.Code != http.StatusNotModified || rec2.Body.Len() != 0 {
		t.Fatalf("If-None-Match WriteConditional = code:%d len:%d, want 304 empty", rec2.Code, rec2.Body.Len())
	}

	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/feeds/tok123/status.atom", nil)
	req3.Header.Set("If-Modified-Since", stMod.UTC().Format(http.TimeFormat))
	WriteConditional(rec3, req3, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec3.Code != http.StatusNotModified || rec3.Body.Len() != 0 {
		t.Fatalf("If-Modified-Since WriteConditional = code:%d len:%d, want 304 empty", rec3.Code, rec3.Body.Len())
	}

	rec4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodGet, "/feeds/tok123/status.atom", nil)
	req4.Header.Set("If-None-Match", `"stale-etag"`)
	req4.Header.Set("If-Modified-Since", stMod.UTC().Format(http.TimeFormat))
	WriteConditional(rec4, req4, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec4.Code != http.StatusOK {
		t.Fatalf("mismatched If-None-Match must override IMS and return 200, got %d", rec4.Code)
	}

	rec5 := httptest.NewRecorder()
	req5 := httptest.NewRequest(http.MethodGet, "/feeds/tok123/status.atom", nil)
	req5.Header.Set("If-None-Match", "W/"+stETag)
	WriteConditional(rec5, req5, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec5.Code != http.StatusNotModified || rec5.Body.Len() != 0 {
		t.Fatalf("weak ETag If-None-Match = code:%d len:%d, want 304 empty", rec5.Code, rec5.Body.Len())
	}

	rec6 := httptest.NewRecorder()
	req6 := httptest.NewRequest(http.MethodHead, "/feeds/tok123/status.atom", nil)
	WriteConditional(rec6, req6, "application/atom+xml; charset=utf-8", stAtom, stETag, stMod)
	if rec6.Code != http.StatusOK || rec6.Body.Len() != 0 || rec6.Header().Get("ETag") != stETag {
		t.Fatalf("HEAD WriteConditional = code:%d len:%d etag:%q", rec6.Code, rec6.Body.Len(), rec6.Header().Get("ETag"))
	}
}
