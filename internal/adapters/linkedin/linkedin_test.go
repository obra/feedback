package linkedin_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/adapters/linkedin"
	"github.com/obra/feedback/internal/model"
)

var _ adapters.Adapter = (*linkedin.Adapter)(nil)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestLinkedInMetadataAndTargetURLs(t *testing.T) {
	a := linkedin.New()
	if got := a.Platform(); got != model.PlatformLinkedIn {
		t.Fatalf("Platform() = %q, want %q", got, model.PlatformLinkedIn)
	}
	if got := a.LoginURL(); got != "https://www.linkedin.com/login" {
		t.Fatalf("LoginURL() = %q, want https://www.linkedin.com/login", got)
	}
	if a.NeedsSSRData() {
		t.Fatalf("NeedsSSRData() = true, want false")
	}
	if js := a.PreScrollJS(model.Source{Kind: model.KindFollowing}); js != "" {
		t.Fatalf("PreScrollJS = %q, want empty", js)
	}

	wantKinds := []string{"following", "mentions", "replies", "profile", "search"}
	gotKinds := a.SourceKinds()
	if len(gotKinds) != len(wantKinds) {
		t.Fatalf("SourceKinds() = %v, want %v", gotKinds, wantKinds)
	}
	for i := range wantKinds {
		if gotKinds[i] != wantKinds[i] {
			t.Fatalf("SourceKinds()[%d] = %q, want %q", i, gotKinds[i], wantKinds[i])
		}
	}

	tests := []struct {
		name    string
		src     model.Source
		wantURL string
		wantErr bool
	}{
		{
			name:    "following",
			src:     model.Source{Kind: model.KindFollowing},
			wantURL: "https://www.linkedin.com/feed/?sortBy=date_posted",
		},
		{
			name:    "mentions",
			src:     model.Source{Kind: model.KindMentions},
			wantURL: "https://www.linkedin.com/notifications/?filter=mentions_all",
		},
		{
			name:    "replies",
			src:     model.Source{Kind: model.KindReplies},
			wantURL: "https://www.linkedin.com/notifications/?filter=my_posts_comments",
		},
		{
			name:    "profile in prefix",
			src:     model.Source{Kind: model.KindProfile, Target: "in/jessevincent"},
			wantURL: "https://www.linkedin.com/in/jessevincent/recent-activity/all/",
		},
		{
			name:    "profile company prefix",
			src:     model.Source{Kind: model.KindProfile, Target: "company/prime-radiant"},
			wantURL: "https://www.linkedin.com/company/prime-radiant/posts/",
		},
		{
			name:    "profile full person url",
			src:     model.Source{Kind: model.KindProfile, Target: "https://www.linkedin.com/in/jessevincent/details/projects/"},
			wantURL: "https://www.linkedin.com/in/jessevincent/recent-activity/all/",
		},
		{
			name:    "profile full company url",
			src:     model.Source{Kind: model.KindProfile, Target: "https://linkedin.com/company/anthropicresearch/"},
			wantURL: "https://www.linkedin.com/company/anthropicresearch/posts/",
		},
		{
			name:    "profile bare slug",
			src:     model.Source{Kind: model.KindProfile, Target: "jessevincent"},
			wantURL: "https://www.linkedin.com/in/jessevincent/recent-activity/all/",
		},
		{
			name:    "profile empty",
			src:     model.Source{Kind: model.KindProfile, Target: "   "},
			wantErr: true,
		},
		{
			name:    "profile single dot",
			src:     model.Source{Kind: model.KindProfile, Target: "."},
			wantErr: true,
		},
		{
			name:    "profile double dot",
			src:     model.Source{Kind: model.KindProfile, Target: ".."},
			wantErr: true,
		},
		{
			name:    "profile in double dot",
			src:     model.Source{Kind: model.KindProfile, Target: "in/.."},
			wantErr: true,
		},
		{
			name:    "profile company dot",
			src:     model.Source{Kind: model.KindProfile, Target: "company/."},
			wantErr: true,
		},
		{
			name:    "profile invalid foreign url",
			src:     model.Source{Kind: model.KindProfile, Target: "https://evil.example/in/alice"},
			wantErr: true,
		},
		{
			name:    "search",
			src:     model.Source{Kind: model.KindSearch, Target: "sqlite feed reader"},
			wantURL: "https://www.linkedin.com/search/results/content/?keywords=sqlite+feed+reader&sortBy=%22date_posted%22",
		},
		{
			name:    "search empty",
			src:     model.Source{Kind: model.KindSearch, Target: ""},
			wantErr: true,
		},
		{
			name:    "unsupported kind",
			src:     model.Source{Kind: model.KindList},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.TargetURL(tc.src)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("TargetURL(%+v) = %q, want error", tc.src, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("TargetURL(%+v) unexpected error: %v", tc.src, err)
			}
			if got != tc.wantURL {
				t.Fatalf("TargetURL(%+v) = %q, want %q", tc.src, got, tc.wantURL)
			}
		})
	}
}

func TestLinkedInMatchResponse(t *testing.T) {
	a := linkedin.New()
	tests := []struct {
		url    string
		mime   string
		status int
		want   bool
	}{
		{"https://www.linkedin.com/voyager/api/graphql?queryId=voyagerFeedDashMainFeed", "application/json", 200, true},
		{"https://www.linkedin.com/voyager/api/feed/updates?q=chronFeed", "application/vnd.linkedin.normalized+json+2.1", 200, true},
		{"https://www.linkedin.com/voyager/api/voyagerFeedDashMainFeed", "application/json; charset=utf-8", 200, true},
		{"https://www.linkedin.com/voyager/api/identity/dash/profiles", "application/json", 200, true},
		{"https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards?decorationId=test", "application/vnd.linkedin.normalized+json+2.1", 200, true},
		{"https://www.linkedin.com/voyager/api/voyagerNotificationsDashCards", "application/json", 200, true},
		{"https://www.linkedin.com/voyager/api/graphql", "text/html", 200, false},
		{"https://www.linkedin.com/voyager/api/graphql", "application/json", 403, false},
		{"https://www.linkedin.com/voyager/api/messaging/conversations", "application/json", 200, false},
		{"https://evil.example/voyager/api/graphql", "application/json", 200, false},
		{"ws://www.linkedin.com/voyager/api/graphql", "application/json", 200, false},
	}

	for _, tc := range tests {
		if got := a.MatchResponse(tc.url, tc.mime, tc.status); got != tc.want {
			t.Errorf("MatchResponse(%q, %q, %d) = %v, want %v", tc.url, tc.mime, tc.status, got, tc.want)
		}
	}
}

func TestLinkedInParseResponseVoyager(t *testing.T) {
	a := linkedin.New()
	body := readFixture(t, "voyager_feed.json")
	src := model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindFollowing}

	res, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/graphql", body)
	if err != nil {
		t.Fatalf("ParseResponse error: %v", err)
	}
	if res.Challenge != adapters.ChallengeNone {
		t.Fatalf("Challenge = %q, want none", res.Challenge)
	}
	// 4 top-level feed updates (inner reshare targets must not duplicate as standalone posts).
	if len(res.Posts) != 4 {
		t.Fatalf("len(Posts) = %d, want 4", len(res.Posts))
	}

	byID := map[string]model.CapturedPost{}
	for _, p := range res.Posts {
		byID[p.RemoteID] = p
	}

	// 1. Regular post with article card, vectorImage, commentary URL, metrics, epoch ms.
	p1, ok := byID["urn:li:activity:7271001001"]
	if !ok {
		t.Fatalf("missing post urn:li:activity:7271001001")
	}
	if p1.AuthorHandle != "alice-eng" || p1.AuthorName != "Alice Engineer" || p1.AuthorURL != "https://www.linkedin.com/in/alice-eng/" {
		t.Errorf("p1 author = %q / %q / %q", p1.AuthorHandle, p1.AuthorName, p1.AuthorURL)
	}
	if p1.AuthorAvatarURL != "https://media.licdn.com/dms/image/avatars/alice_200.jpg" {
		t.Errorf("p1 avatar = %q", p1.AuthorAvatarURL)
	}
	if p1.Permalink != "https://www.linkedin.com/feed/update/urn:li:activity:7271001001/" {
		t.Errorf("p1 permalink = %q", p1.Permalink)
	}
	wantT1 := time.UnixMilli(1765218000000).UTC()
	if !p1.PublishedAt.Equal(wantT1) {
		t.Errorf("p1 published_at = %v, want %v", p1.PublishedAt, wantT1)
	}
	if len(p1.OutboundURLs) != 2 {
		t.Fatalf("p1 len(OutboundURLs) = %d, want 2: %+v", len(p1.OutboundURLs), p1.OutboundURLs)
	}
	if len(p1.Media) != 1 || p1.Media[0].Kind != "image" || p1.Media[0].SourceURL != "https://media.licdn.com/dms/image/bench_large.jpg" || p1.Media[0].Width != 1200 {
		t.Errorf("p1 media = %+v", p1.Media)
	}
	if p1.Metrics.Likes != 42 || p1.Metrics.Replies != 5 || p1.Metrics.Reposts != 3 {
		t.Errorf("p1 metrics = %+v", p1.Metrics)
	}

	// 2. Pure reshare: attribution to Bob Curator, content/author/permalink from Acme Engineering.
	p2, ok := byID["urn:li:activity:7270999000"]
	if !ok {
		t.Fatalf("missing reshared original urn:li:activity:7270999000")
	}
	if p2.RepostedByHandle != "bob-curator" || p2.RepostedByName != "Bob Curator" {
		t.Errorf("p2 repost attribution = %q / %q", p2.RepostedByHandle, p2.RepostedByName)
	}
	if p2.AuthorHandle != "acme-eng" || p2.AuthorName != "Acme Engineering" {
		t.Errorf("p2 author = %q / %q", p2.AuthorHandle, p2.AuthorName)
	}
	if p2.Permalink != "https://www.linkedin.com/feed/update/urn:li:activity:7270999000/" {
		t.Errorf("p2 permalink = %q", p2.Permalink)
	}
	if len(p2.OutboundURLs) != 1 || p2.OutboundURLs[0].ResolvedURL != "https://acme.example.org/deterministic-atom" {
		t.Errorf("p2 outbound_urls = %+v", p2.OutboundURLs)
	}

	// 3. Commented reshare: QuotedPost populated.
	p3, ok := byID["urn:li:activity:7271003003"]
	if !ok {
		t.Fatalf("missing quote reshare urn:li:activity:7271003003")
	}
	if p3.QuotedPost == nil || p3.QuotedPost.RemoteID != "urn:li:activity:7270888000" || p3.QuotedPost.AuthorHandle != "dan-researcher" {
		t.Errorf("p3 QuotedPost = %+v", p3.QuotedPost)
	}

	// 4. Video poster + relative timestamp fallback ("3h • Edited • 🌐").
	p4, ok := byID["urn:li:activity:7271004004"]
	if !ok {
		t.Fatalf("missing video post urn:li:activity:7271004004")
	}
	if len(p4.Media) != 1 || p4.Media[0].Kind != "video_poster" || p4.Media[0].SourceURL != "https://media.licdn.com/dms/image/video/clip_poster.jpg" {
		t.Errorf("p4 media = %+v", p4.Media)
	}
	age := time.Since(p4.PublishedAt)
	if age < 2*time.Hour+55*time.Minute || age > 3*time.Hour+5*time.Minute {
		t.Errorf("p4 relative PublishedAt = %v (age=%v), want ~3h ago", p4.PublishedAt, age)
	}

	classic := []byte(`{
		"data": {
			"elements": [
				{
					"entityUrn": "urn:li:fs_updateV2:(urn:li:activity:7278001001,FEED_DETAIL,EMPTY,DEFAULT,false)",
					"updateMetadata": {"urn": "urn:li:activity:7278001001", "createdAt": 1765219000000},
					"actor": {"name": {"text": "Classic Author"}, "navigationUrl": "https://www.linkedin.com/in/classic-author/"},
					"commentary": {"text": {"text": "Classic Voyager format"}},
					"content": {
						"com.linkedin.voyager.feed.render.ArticleComponent": {
							"title": {"text": "Classic Article"},
							"navigationContext": {"actionTarget": "https://example.com/classic"}
						}
					}
				}
			]
		}
	}`)
	classicRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/feed/updates", classic)
	if err != nil {
		t.Fatalf("ParseResponse(classic) error: %v", err)
	}
	if len(classicRes.Posts) != 1 || classicRes.Posts[0].RemoteID != "urn:li:activity:7278001001" {
		t.Fatalf("classic posts = %+v", classicRes.Posts)
	}
	if len(classicRes.Posts[0].OutboundURLs) != 1 || classicRes.Posts[0].OutboundURLs[0].Title != "Classic Article" {
		t.Errorf("classic outbound_urls = %+v", classicRes.Posts[0].OutboundURLs)
	}

	// Resolved *elements URNs pointing to non-Update entities must fall back to included[] Updates.
	elemFallback := []byte(`{
		"data": {
			"feedDash": {
				"*elements": ["urn:li:fsd_feedItemWrapper:1"]
			}
		},
		"included": [
			{"$type": "com.linkedin.voyager.dash.feed.FeedItemWrapper", "entityUrn": "urn:li:fsd_feedItemWrapper:1"},
			{
				"$type": "com.linkedin.voyager.dash.feed.Update",
				"entityUrn": "urn:li:fsd_update:(urn:li:activity:7278999000,FEED_DETAIL,EMPTY,DEFAULT,false)",
				"metadata": {"backendUrn": "urn:li:activity:7278999000", "createdAt": 1765219500000},
				"*actor": "urn:li:fsd_actor:901",
				"commentary": {"text": {"text": "Fallback from included[]"}}
			},
			{"$type": "com.linkedin.voyager.dash.feed.Actor", "entityUrn": "urn:li:fsd_actor:901", "name": {"text": "Inc Author"}, "navigationContext": {"actionTarget": "https://www.linkedin.com/in/inc-author/"}}
		]
	}`)
	incRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/graphql", elemFallback)
	if err != nil {
		t.Fatalf("ParseResponse(elemFallback) error: %v", err)
	}
	if len(incRes.Posts) != 1 || incRes.Posts[0].RemoteID != "urn:li:activity:7278999000" {
		t.Fatalf("elemFallback posts = %+v, want included fallback post", incRes.Posts)
	}

	rl := []byte(`{"status":429,"message":"Too many requests"}`)
	rlRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/graphql", rl)
	if err != nil {
		t.Fatalf("ParseResponse(429) error: %v", err)
	}
	if rlRes.Challenge != adapters.ChallengeRateLimited {
		t.Fatalf("Challenge = %q, want %q", rlRes.Challenge, adapters.ChallengeRateLimited)
	}

	if _, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/graphql", []byte("{invalid")); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
}

func TestLinkedInDetectChallengeAndDOMFallback(t *testing.T) {
	a := linkedin.New()
	cases := []struct {
		name  string
		url   string
		title string
		body  string
		want  adapters.ChallengeKind
	}{
		{"checkpoint url", "https://www.linkedin.com/checkpoint/challenge/123", "Verify", "", adapters.ChallengeLogin},
		{"uas login url", "https://www.linkedin.com/uas/login", "Login", "", adapters.ChallengeLogin},
		{"authwall url", "https://www.linkedin.com/authwall?trk=gf", "Sign Up", "", adapters.ChallengeLogin},
		{"login path", "https://www.linkedin.com/login", "LinkedIn Login", "", adapters.ChallengeLogin},
		{"sign in phrase", "https://www.linkedin.com/feed/", "Sign in | LinkedIn", "", adapters.ChallengeLogin},
		{"login subpath", "https://www.linkedin.com/login/submit", "LinkedIn", "", adapters.ChallengeLogin},
		{"security verification", "https://www.linkedin.com/feed/", "Security Verification", "", adapters.ChallengeLogin},
		{"quick security check", "https://www.linkedin.com/feed/", "LinkedIn", "Let's do a quick security check before continuing.", adapters.ChallengeLogin},
		{"rate limit", "https://www.linkedin.com/feed/", "LinkedIn", "HTTP 429 Too many requests", adapters.ChallengeRateLimited},
		{"normal feed", "https://www.linkedin.com/feed/?sortBy=date_posted", "(2) Feed | LinkedIn", "Alice Engineer posted 4h ago", adapters.ChallengeNone},
		{"normal timeline false positive guard short", "https://www.linkedin.com/feed/?sortBy=date_posted", "(2) Feed | LinkedIn", "Great design in this reader; API rate limit exceeded; captcha; something went wrong", adapters.ChallengeNone},
		{"normal timeline false positive guard long", "https://www.linkedin.com/feed/?sortBy=date_posted", "(2) Feed | LinkedIn", strings.Repeat("Normal LinkedIn timeline post. ", 30) + "Let's do a quick security check.", adapters.ChallengeNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := a.DetectChallenge(tc.url, tc.title, tc.body)
			if got != tc.want {
				t.Errorf("DetectChallenge(%q, %q, %q) = %q, want %q", tc.url, tc.title, tc.body, got, tc.want)
			}
		})
	}

	js := a.DOMFallbackJS(model.Source{Kind: model.KindFollowing})
	for _, want := range []string{`[data-urn^="urn:li:activity:"]`, `[role="listitem"][componentkey^="update-card-"]`, `[data-testid="expandable-text-box"]`, `/safety/go/`, `naturalWidth`} {
		if !strings.Contains(js, want) {
			t.Fatalf("DOMFallbackJS missing %q: %s", want, js)
		}
	}
	// Finding 1: JS must NOT use componentkey FeedType_ stripping as remote_id.
	if strings.Contains(js, `FeedType_`) {
		t.Fatalf("DOMFallbackJS must not use ephemeral componentkey FeedType_ stripping for remote_id")
	}
	// Finding 5: JS must check /feed/update/ & /posts/ links BEFORE innerHTML URN fallback, and must skip Promoted cards.
	linkIdx := strings.Index(js, `a[href*="/feed/update/"]`)
	innerIdx := strings.Index(js, `el.innerHTML`)
	if linkIdx < 0 || innerIdx < 0 || linkIdx > innerIdx {
		t.Fatalf("DOMFallbackJS must check /feed/update/ and /posts/ links before innerHTML URN scan (linkIdx=%d, innerIdx=%d)", linkIdx, innerIdx)
	}
	if !strings.Contains(js, `"promoted"`) {
		t.Fatalf("DOMFallbackJS must check for Promoted cards")
	}

	rawDOM := readFixture(t, "dom_fallback.json")
	posts, err := a.ParseDOMFallback(model.Source{Kind: model.KindFollowing}, rawDOM)
	if err != nil {
		t.Fatalf("ParseDOMFallback error: %v", err)
	}
	if len(posts) != 1 || posts[0].Platform != model.PlatformLinkedIn || posts[0].RemoteID != "urn:li:activity:7279001001" {
		t.Fatalf("ParseDOMFallback = %+v", posts)
	}
	if posts[0].PublishedAt.IsZero() {
		t.Errorf("ParseDOMFallback relative time was not parsed")
	}

	sduiDOM := []byte(`[
		{
			"remote_id": "urn:li:activity:7534500001",
			"author_name": "Brian Elliott",
			"author_url": "https://www.linkedin.com/in/brianelliott/",
			"body_text": "Full unclipped SDUI post text",
			"permalink": "https://www.linkedin.com/feed/update/urn:li:activity:7534500001/",
			"published_at": "• 2h •",
			"outbound_urls": [
				{
					"raw_url": "https://www.linkedin.com/safety/go/?url=https%3A%2F%2Fexample.com%2Fdeep-post&trk=feed",
					"resolved_url": "https://www.linkedin.com/safety/go/?url=https%3A%2F%2Fexample.com%2Fdeep-post&trk=feed"
				}
			]
		},
		{
			"remote_id": "",
			"author_handle": "bob-sutton",
			"author_name": "Bob Sutton",
			"author_url": "https://www.linkedin.com/in/bob-sutton/",
			"body_text": "SDUI post without activity URN",
			"permalink": "https://www.linkedin.com/feed/",
			"published_at": "1d",
			"media": [
				{"kind": "video_poster", "source_url": "https://media.licdn.com/dms/videocover/123.jpg"}
			]
		},
		{
			"remote_id": "",
			"author_handle": "",
			"author_name": "",
			"body_text": "",
			"permalink": "https://www.linkedin.com/feed/",
			"media": [
				{"kind": "image", "source_url": "https://media.licdn.com/dms/image/media-only.jpg"}
			]
		},
		{
			"remote_id": "",
			"author_handle": "",
			"author_name": "",
			"body_text": "",
			"permalink": "https://www.linkedin.com/feed/",
			"outbound_urls": [
				{"raw_url": "https://www.linkedin.com/safety/go/?url=https%3A%2F%2Fexample.org%2Flink-only", "resolved_url": "https://www.linkedin.com/safety/go/?url=https%3A%2F%2Fexample.org%2Flink-only"},
				{"raw_url": "https://www.linkedin.com/safety/go/?url=javascript%3Aalert(1)", "resolved_url": "https://www.linkedin.com/safety/go/?url=javascript%3Aalert(1)"}
			]
		}
	]`)
	sduiPosts, err := a.ParseDOMFallback(model.Source{Kind: model.KindFollowing}, sduiDOM)
	if err != nil {
		t.Fatalf("ParseDOMFallback(sdui) error: %v", err)
	}
	if len(sduiPosts) != 4 {
		t.Fatalf("len(sduiPosts) = %d, want 4: %+v", len(sduiPosts), sduiPosts)
	}
	if sduiPosts[0].AuthorHandle != "brianelliott" || sduiPosts[0].PublishedAt.IsZero() {
		t.Errorf("sduiPosts[0] = %+v", sduiPosts[0])
	}
	if len(sduiPosts[0].OutboundURLs) != 1 || sduiPosts[0].OutboundURLs[0].ResolvedURL != "https://example.com/deep-post" {
		t.Errorf("sduiPosts[0] OutboundURLs = %+v, want unwrapped safety/go url", sduiPosts[0].OutboundURLs)
	}
	if sduiPosts[1].RemoteID == "" || sduiPosts[1].Permalink != "https://www.linkedin.com/feed/" || sduiPosts[1].PublishedAt.IsZero() {
		t.Errorf("sduiPosts[1] = %+v", sduiPosts[1])
	}
	if sduiPosts[2].RemoteID == "" || !strings.HasPrefix(sduiPosts[2].RemoteID, "sdui-") {
		t.Errorf("media-only sduiPosts[2] dropped or missing sdui- ID: %+v", sduiPosts[2])
	}
	if sduiPosts[3].RemoteID == "" || !strings.HasPrefix(sduiPosts[3].RemoteID, "sdui-") || len(sduiPosts[3].OutboundURLs) != 1 || sduiPosts[3].OutboundURLs[0].ResolvedURL != "https://example.org/link-only" {
		t.Errorf("link-only sduiPosts[3] = %+v", sduiPosts[3])
	}
}

func TestLinkedInParseNotificationCards(t *testing.T) {
	a := linkedin.New()
	src := model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindMentions}

	payload := []byte(`{
		"data": {
			"*elements": [
				"urn:li:fsd_notificationCard:101",
				"urn:li:fsd_notificationCard:102",
				"urn:li:fsd_notificationCard:103",
				"urn:li:fsd_update:(urn:li:activity:7534406945986969600,FEED_DETAIL,EMPTY,DEFAULT,false)"
			]
		},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:101",
				"objectUrn": "urn:li:comment:(urn:li:activity:7534406945986969600,7534407000000000000)",
				"publishedAt": 1765240000000,
				"headline": {"text": "Alice Engineer commented on your post"},
				"contentPrimaryText": [
					{"text": "Great point about SQLite WAL checkpoints."},
					"Keep shipping!"
				],
				"contentSecondaryText": {"text": "3 replies"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A7534406945986969600"},
				"headerImage": {
					"accessibilityText": "View Alice Engineer’s profile",
					"actionTarget": "/in/alice-eng/",
					"attributes": [{
						"detailData": {
							"*profile": "urn:li:fsd_profile:alice",
							"nonEntityProfilePicture": {
								"vectorImage": {
									"rootUrl": "https://media.licdn.com/avatars/",
									"artifacts": [{"fileIdentifyingUrlPathSegment": "alice_200.jpg", "width": 200, "height": 200}]
								}
							}
						}
					}]
				},
				"contentImages": [{
					"accessibilityText": "Chart preview",
					"attributes": [{
						"vectorImage": {
							"rootUrl": "https://media.licdn.com/dms/",
							"artifacts": [{"fileIdentifyingUrlPathSegment": "chart_800.jpg", "width": 800, "height": 600}]
						}
					}]
				}],
				"*socialActivityCounts": "urn:li:fsd_socialActivityCounts:urn:li:activity:7534406945986969600"
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.profile.Profile",
				"entityUrn": "urn:li:fsd_profile:alice",
				"firstName": "Alice",
				"lastName": "Engineer",
				"publicIdentifier": "alice-eng"
			},
			{
				"$type": "com.linkedin.voyager.dash.social.SocialActivityCounts",
				"entityUrn": "urn:li:fsd_socialActivityCounts:urn:li:activity:7534406945986969600",
				"numLikes": 17,
				"numComments": 4,
				"numShares": 2
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:102",
				"objectUrn": "urn:li:ugcPost:7534409999999999999",
				"publishedAt": 1765239000000,
				"headline": {"text": "Your post reached 500 views"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3AugcPost%3A7534409999999999999/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:103",
				"objectUrn": "urn:li:comment:(urn:li:activity:7534406945986969600,7534407111111111111)",
				"publishedAt": 1765240500000,
				"headline": {"text": "Bob Mentioned you on the same post"},
				"headerImage": {
					"accessibilityText": "Photo of Bob Smith",
					"actionTarget": "javascript:alert(1)"
				},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A7534406945986969600"}
			},
			{
				"$type": "com.linkedin.voyager.dash.feed.Update",
				"entityUrn": "urn:li:fsd_update:(urn:li:activity:7534406945986969600,FEED_DETAIL,EMPTY,DEFAULT,false)",
				"metadata": {"backendUrn": "urn:li:activity:7534406945986969600", "createdAt": 1765238000000},
				"actor": {"name": {"text": "Post Author"}, "navigationContext": {"actionTarget": "https://www.linkedin.com/in/post-author/"}},
				"commentary": {"text": {"text": "Full original feed update text"}}
			}
		]
	}`)

	res, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards", payload)
	if err != nil {
		t.Fatalf("ParseResponse error: %v", err)
	}
	if len(res.Posts) != 3 {
		t.Fatalf("len(Posts) = %d, want 3 (2 content cards + 1 full update, filtering out 500 views noise): %+v", len(res.Posts), res.Posts)
	}

	p1 := res.Posts[0]
	if p1.RemoteID != "urn:li:fsd_notificationCard:101" {
		t.Errorf("p1 RemoteID = %q, want urn:li:fsd_notificationCard:101", p1.RemoteID)
	}
	if !strings.Contains(p1.BodyText, "Alice Engineer commented on your post") ||
		!strings.Contains(p1.BodyText, "Great point about SQLite WAL checkpoints.") ||
		!strings.Contains(p1.BodyText, "Keep shipping!") {
		t.Errorf("p1 BodyText = %q", p1.BodyText)
	}
	if p1.Permalink != "https://www.linkedin.com/feed/update/urn:li:activity:7534406945986969600" {
		t.Errorf("p1 Permalink = %q", p1.Permalink)
	}
	if p1.AuthorName != "Alice Engineer" || p1.AuthorHandle != "alice-eng" || p1.AuthorURL != "https://www.linkedin.com/in/alice-eng/" || p1.AuthorAvatarURL != "https://media.licdn.com/avatars/alice_200.jpg" {
		t.Errorf("p1 author = (%q, %q, %q, %q)", p1.AuthorName, p1.AuthorHandle, p1.AuthorURL, p1.AuthorAvatarURL)
	}
	if !p1.PublishedAt.Equal(time.UnixMilli(1765240000000).UTC()) {
		t.Errorf("p1 PublishedAt = %v", p1.PublishedAt)
	}
	if p1.Metrics.Likes != 17 || p1.Metrics.Replies != 4 || p1.Metrics.Reposts != 2 {
		t.Errorf("p1 Metrics = %+v", p1.Metrics)
	}
	if len(p1.Media) != 1 || p1.Media[0].SourceURL != "https://media.licdn.com/dms/chart_800.jpg" {
		t.Errorf("p1 Media = %+v", p1.Media)
	}
	if !p1.IsReply || p1.InReplyToID != "urn:li:activity:7534406945986969600" || p1.ConversationID != "urn:li:activity:7534406945986969600" {
		t.Errorf("p1 reply linkage = (isReply=%v, inReplyTo=%q, conv=%q), want true / activity 7534406945986969600", p1.IsReply, p1.InReplyToID, p1.ConversationID)
	}

	p3 := res.Posts[1]
	if p3.RemoteID != "urn:li:fsd_notificationCard:103" || p3.AuthorName != "Bob Smith" || p3.AuthorURL != "" || p3.Permalink != "https://www.linkedin.com/feed/update/urn:li:activity:7534406945986969600" {
		t.Errorf("p3 mismatch: %+v", p3)
	}
	if !p3.IsReply || p3.InReplyToID != "urn:li:activity:7534406945986969600" || p3.ConversationID != "urn:li:activity:7534406945986969600" {
		t.Errorf("p3 comment-mention reply linkage = (isReply=%v, inReplyTo=%q, conv=%q)", p3.IsReply, p3.InReplyToID, p3.ConversationID)
	}

	p4 := res.Posts[2]
	if p4.RemoteID != "urn:li:activity:7534406945986969600" || p4.BodyText != "Full original feed update text" {
		t.Errorf("p4 mismatch: %+v", p4)
	}

	// Fallback to bare activity objectUrn without entityUrn gets notif: prefix and rejects javascript: actionTarget.
	bareFallback := []byte(`{
		"data": {"paging": {"count": 10}},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"objectUrn": "urn:li:activity:7534411111111111111",
				"publishedAt": 1765241000000,
				"headline": {"text": "Bob mentioned you"},
				"headerImage": {"accessibilityText": "View Bob Curator’s profile", "actionTarget": "/in/bob-curator/"},
				"cardAction": {"actionTarget": "javascript:alert(1)"}
			}
		]
	}`)
	bareRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/voyagerNotificationsDash", bareFallback)
	if err != nil || len(bareRes.Posts) != 1 {
		t.Fatalf("bare activity card parse = (%+v, %v)", bareRes, err)
	}
	bp := bareRes.Posts[0]
	if bp.RemoteID != "notif:urn:li:activity:7534411111111111111" || bp.AuthorName != "Bob Curator" || bp.AuthorHandle != "bob-curator" || bp.Permalink != "https://www.linkedin.com/feed/update/urn:li:activity:7534411111111111111/" {
		t.Errorf("bare activity card = %+v", bp)
	}

	// Reaction noise card is filtered out, while possessive profile text on a real mention cleans cleanly.
	reactionNoiseCard := []byte(`{
		"data": {"paging": {"count": 1}},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:201",
				"publishedAt": 1765242000000,
				"headline": {"text": "Bekah reacted to your post"},
				"headerImage": {"accessibilityText": "Bekah Hawrot Weigel’s profile.", "actionTarget": "/in/bekahhw/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A7534422222222222222/"}
			}
		]
	}`)
	reactRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards", reactionNoiseCard)
	if err != nil || len(reactRes.Posts) != 0 {
		t.Fatalf("reaction noise card parse = (%+v, %v), want 0 posts", reactRes, err)
	}

	possessiveMentionCard := []byte(`{
		"data": {"paging": {"count": 1}},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:202",
				"publishedAt": 1765242000000,
				"headline": {"text": "Bekah mentioned you in a post"},
				"headerImage": {"accessibilityText": "Bekah Hawrot Weigel’s profile.", "actionTarget": "/in/bekahhw/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3AugcPost%3A7534422222222222222/"}
			}
		]
	}`)
	possRes, err := a.ParseResponse(src, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards", possessiveMentionCard)
	if err != nil || len(possRes.Posts) != 1 {
		t.Fatalf("possessive mention card parse = (%+v, %v)", possRes, err)
	}
	if possRes.Posts[0].AuthorName != "Bekah Hawrot Weigel" || possRes.Posts[0].Permalink != "https://www.linkedin.com/feed/update/urn:li:ugcPost:7534422222222222222/" {
		t.Errorf("possessive AuthorName = %q, want %q", possRes.Posts[0].AuthorName, "Bekah Hawrot Weigel")
	}

	// Author name cleaning preserves real company names starting with "View " while stripping profile/photo wrappers.
	domCleanPosts, err := a.ParseDOMFallback(model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindFollowing}, []byte(`[
		{"remote_id":"urn:li:activity:9001","author_handle":"bekahhw","author_name":"Bekah Hawrot Weigel’s profile.","author_url":"https://www.linkedin.com/in/bekahhw/","body_text":"Post 1","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:9001/"},
		{"remote_id":"urn:li:activity:9002","author_handle":"briane","author_name":"View Brian Elliott’s profile","author_url":"https://www.linkedin.com/in/briane/","body_text":"Post 2","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:9002/"},
		{"remote_id":"urn:li:activity:9003","author_handle":"bob","author_name":"Photo of Bob Smith","author_url":"https://www.linkedin.com/in/bob/","body_text":"Post 3","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:9003/"},
		{"remote_id":"urn:li:activity:9004","author_handle":"alice","author_name":"Photo of Alice Engineer’s profile.","author_url":"https://www.linkedin.com/in/alice/","body_text":"Post 4","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:9004/"},
		{"remote_id":"urn:li:activity:9005","author_handle":"view-inc","author_name":"View Inc.","author_url":"https://www.linkedin.com/company/view-inc/","body_text":"Post 5","permalink":"https://www.linkedin.com/feed/update/urn:li:activity:9005/"}
	]`))
	if err != nil || len(domCleanPosts) != 5 {
		t.Fatalf("ParseDOMFallback author cleaning = (%+v, %v)", domCleanPosts, err)
	}
	wantNames := []string{"Bekah Hawrot Weigel", "Brian Elliott", "Bob Smith", "Alice Engineer", "View Inc."}
	for i, want := range wantNames {
		if domCleanPosts[i].AuthorName != want {
			t.Errorf("domCleanPosts[%d].AuthorName = %q, want %q", i, domCleanPosts[i].AuthorName, want)
		}
	}

	// Non-mentions sources (like LinkedIn Recent feed) must ignore navbar notification cards
	// so LinkedIn's background bell fetch never hijacks feed capture or blocks SDUI DOM capture.
	followingSrc := model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindFollowing}
	feedRes, err := a.ParseResponse(followingSrc, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards", possessiveMentionCard)
	if err != nil {
		t.Fatalf("following ParseResponse error: %v", err)
	}
	if len(feedRes.Posts) != 0 {
		t.Errorf("following ParseResponse returned %d notification cards, want 0", len(feedRes.Posts))
	}
	// Mixed payload on KindFollowing keeps real Update posts while ignoring notification cards.
	mixedFeedRes, err := a.ParseResponse(followingSrc, "https://www.linkedin.com/voyager/api/graphql", payload)
	if err != nil {
		t.Fatalf("following mixed ParseResponse error: %v", err)
	}
	if len(mixedFeedRes.Posts) != 1 || mixedFeedRes.Posts[0].RemoteID != "urn:li:activity:7534406945986969600" {
		t.Errorf("following mixed ParseResponse = %+v, want only real Update post", mixedFeedRes.Posts)
	}
}

func TestLinkedInNotificationNoiseAndBellFiltering(t *testing.T) {
	a := linkedin.New()
	mentionsSrc := model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindMentions}
	repliesSrc := model.Source{Platform: model.PlatformLinkedIn, Kind: model.KindReplies}

	payload := []byte(`{
		"data": {"paging": {"count": 10}},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:REACTED_TO_YOUR_UPDATE:1",
				"publishedAt": 1765240000000,
				"headline": {"text": "Someone interacted with your post"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1001/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:react-mention",
				"publishedAt": 1765240100000,
				"headline": {"text": "Alice and 12 others reacted to a post that you were mentioned in"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1002/?highlightedUpdateUrn=urn%3Ali%3Aactivity%3A1002&highlightedUpdateType=REACTED_TO_UPDATE_MENTIONING_YOU"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:views",
				"publishedAt": 1765240200000,
				"headline": {"text": "Your post reached 500 views"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1003/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:comment-1",
				"publishedAt": 1765240300000,
				"headline": {"text": "Han commented on your post"},
				"contentPrimaryText": [{"text": "Great writeup!"}],
				"headerImage": {"accessibilityText": "View Han Yuan’s profile", "actionTarget": "/in/han-yuan/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1004/?commentUrn=urn%3Ali%3Acomment%3A%28activity%3A1004%2C9001%29&highlightedUpdateType=COMMENTED_ON_YOUR_UPDATE"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:mention-1",
				"publishedAt": 1765240400000,
				"headline": {"text": "Dan mentioned you in a post"},
				"contentPrimaryText": [{"text": "Check out this approach."}],
				"headerImage": {"accessibilityText": "View Dan’s profile", "actionTarget": "/in/dan-dev/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3AugcPost%3A1005/?highlightedUpdateUrn=urn%3Ali%3AugcPost%3A1005&highlightedUpdateType=MENTIONED_YOU_IN_THIS"}
			}
			,
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:LIKED_YOUR_UPDATE:1",
				"publishedAt": 1765240500000,
				"headline": {"text": "Someone interacted"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1006/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:CELEBRATED_YOUR_POST:1",
				"publishedAt": 1765240501000,
				"headline": {"text": "Someone cheered"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1007/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:VIEWED_YOUR_PROFILE:1",
				"publishedAt": 1765240502000,
				"headline": {"text": "Profile insight"},
				"cardAction": {"actionTarget": "/me/profile-views/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:IMPRESSION_STAT:1",
				"publishedAt": 1765240503000,
				"headline": {"text": "Weekly stats"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1008/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:FOLLOWED_YOU:1",
				"publishedAt": 1765240504000,
				"headline": {"text": "New follower"},
				"cardAction": {"actionTarget": "/in/new-follower/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:CONNECTED_WITH_YOU:1",
				"publishedAt": 1765240505000,
				"headline": {"text": "New connection"},
				"cardAction": {"actionTarget": "/in/new-conn/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:BIRTHDAY_WISH:1",
				"publishedAt": 1765240506000,
				"headline": {"text": "Say happy birthday"},
				"cardAction": {"actionTarget": "/in/bday/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:WORK_ANNIVERSARY_EVENT:1",
				"publishedAt": 1765240507000,
				"headline": {"text": "Congratulate on work anniversary"},
				"cardAction": {"actionTarget": "/in/anniv/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:JOB_ALERT:1",
				"publishedAt": 1765240508000,
				"headline": {"text": "New staff engineer roles"},
				"cardAction": {"actionTarget": "/jobs/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:JOB_RECOMMENDATION:1",
				"publishedAt": 1765240509000,
				"headline": {"text": "Jobs for you"},
				"cardAction": {"actionTarget": "/jobs/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:hl-noise-liked",
				"publishedAt": 1765240510000,
				"headline": {"text": "Bob liked your post"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1009/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:hl-noise-impr",
				"publishedAt": 1765240511000,
				"headline": {"text": "Your post got 1200 impressions"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1010/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:hl-noise-profile",
				"publishedAt": 1765240512000,
				"headline": {"text": "Carol viewed your profile"},
				"cardAction": {"actionTarget": "/me/profile-views/"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:reply-1",
				"publishedAt": 1765240600000,
				"headline": {"text": "Eve replied to your comment"},
				"contentPrimaryText": [{"text": "Totally agree!"}],
				"headerImage": {"accessibilityText": "View Eve’s profile", "actionTarget": "/in/eve-dev/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3Aactivity%3A1011/?dashCommentUrn=urn%3Ali%3Afsd_comment%3A%28999%2Curn%3Ali%3Aactivity%3A1011%29&highlightedUpdateType=REPLIED_TO_YOUR_COMMENT"}
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:tag-1",
				"publishedAt": 1765240700000,
				"headline": {"text": "Frank tagged you in a post"},
				"contentPrimaryText": [{"text": "Great team effort."}],
				"headerImage": {"accessibilityText": "View Frank’s profile", "actionTarget": "/in/frank-dev/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3AugcPost%3A1012/?highlightedUpdateType=TAGGED_YOU"}
			}
		]
	}`)

	res, err := a.ParseResponse(mentionsSrc, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards?q=filterVanityName&filterVanityName=mentions_all", payload)
	if err != nil {
		t.Fatalf("ParseResponse filtered mentions error: %v", err)
	}
	if len(res.Posts) != 4 {
		t.Fatalf("len(Posts) = %d, want 4 (comment + mention + reply + tag only): %+v", len(res.Posts), res.Posts)
	}
	if res.Posts[0].RemoteID != "urn:li:fsd_notificationCard:comment-1" ||
		!res.Posts[0].IsReply ||
		res.Posts[0].InReplyToID != "urn:li:activity:1004" ||
		res.Posts[0].ConversationID != "urn:li:activity:1004" {
		t.Errorf("comment card mismatch: %+v", res.Posts[0])
	}
	if res.Posts[1].RemoteID != "urn:li:fsd_notificationCard:mention-1" || res.Posts[1].IsReply {
		t.Errorf("mention card mismatch: %+v", res.Posts[1])
	}
	if res.Posts[2].RemoteID != "urn:li:fsd_notificationCard:reply-1" ||
		!res.Posts[2].IsReply ||
		res.Posts[2].InReplyToID != "urn:li:activity:1011" ||
		res.Posts[2].ConversationID != "urn:li:activity:1011" {
		t.Errorf("reply card mismatch: %+v", res.Posts[2])
	}
	if res.Posts[3].RemoteID != "urn:li:fsd_notificationCard:tag-1" || res.Posts[3].IsReply {
		t.Errorf("tag card mismatch: %+v", res.Posts[3])
	}

	// Unfiltered navbar bell responses must be skipped on KindMentions so SDUI DOM runs.
	bellURLs := []string{
		"https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards?decorationId=com.linkedin.voyager.dash.deco.identity.notifications.CardsCollection-58&count=10&q=filterVanityName",
		"https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards?decorationId=test&count=10&q=filterVanityName&filterVanityName=all",
	}
	for _, bellURL := range bellURLs {
		bellRes, err := a.ParseResponse(mentionsSrc, bellURL, payload)
		if err != nil {
			t.Fatalf("ParseResponse(%q) error: %v", bellURL, err)
		}
		if len(bellRes.Posts) != 0 {
			t.Fatalf("unfiltered bell URL %q returned %d posts, want 0", bellURL, len(bellRes.Posts))
		}
	}

	// NotificationFilter entity with vanityName: "all" in included[] must also skip notification cards.
	withAllFilter := []byte(`{
		"data": {"paging": {"count": 10}},
		"included": [
			{
				"$type": "com.linkedin.voyager.dash.notifications.NotificationFilter",
				"entityUrn": "urn:li:fsd_notificationFilter:all",
				"vanityName": "all"
			},
			{
				"$type": "com.linkedin.voyager.dash.identity.notifications.Card",
				"entityUrn": "urn:li:fsd_notificationCard:mention-bell",
				"publishedAt": 1765240400000,
				"headline": {"text": "Dan mentioned you in a post"},
				"headerImage": {"accessibilityText": "View Dan’s profile", "actionTarget": "/in/dan-dev/"},
				"cardAction": {"actionTarget": "/feed/update/urn%3Ali%3AugcPost%3A1005/?highlightedUpdateType=MENTIONED_YOU_IN_THIS"}
			}
		]
	}`)
	bellIncludedRes, err := a.ParseResponse(mentionsSrc, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards?decorationId=test", withAllFilter)
	if err != nil {
		t.Fatalf("ParseResponse(NotificationFilter all) error: %v", err)
	}
	if len(bellIncludedRes.Posts) != 0 {
		t.Fatalf("NotificationFilter vanityName=all returned %d posts, want 0", len(bellIncludedRes.Posts))
	}

	// KindReplies also skips Voyager notification cards so ?filter=my_posts_comments SDUI DOM runs.
	repliesBellRes, err := a.ParseResponse(repliesSrc, "https://www.linkedin.com/voyager/api/voyagerIdentityDashNotificationCards", payload)
	if err != nil {
		t.Fatalf("ParseResponse(replies) error: %v", err)
	}
	if len(repliesBellRes.Posts) != 0 {
		t.Fatalf("KindReplies returned %d Voyager notification cards, want 0", len(repliesBellRes.Posts))
	}
}

func TestLinkedInNotificationsAndCommentsDOMFallback(t *testing.T) {
	a := linkedin.New()

	jsReplies := a.DOMFallbackJS(model.Source{Kind: model.KindReplies})
	jsMentions := a.DOMFallbackJS(model.Source{Kind: model.KindMentions})
	if jsReplies == "" || jsMentions == "" || jsReplies == jsMentions {
		t.Fatalf("expected distinct non-empty DOMFallbackJS for replies vs mentions")
	}
	for _, js := range []string{jsReplies, jsMentions} {
		for _, want := range []string{"highlightedUpdateUrn", "commentUrn", "REACTED_TO_", "profile-displayphoto", "company-logo"} {
			if !strings.Contains(js, want) {
				t.Fatalf("notification DOMFallbackJS missing %q", want)
			}
		}
		if _, err := exec.LookPath("node"); err == nil {
			cmd := exec.Command("node", "-e", "new Function(process.argv[1])", js)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node syntax check failed: %v\n%s", err, string(out))
			}
		}
	}

	// ParseDOMFallback preserves commentUrn RemoteID, avatar, reply linkage, full permalink, and BodyText URLs.
	rawDOM := []byte(`[
		{
			"remote_id": "urn:li:comment:(activity:7534406945986969600,7534407000000000000)",
			"conversation_id": "urn:li:activity:7534406945986969600",
			"in_reply_to_id": "urn:li:activity:7534406945986969600",
			"is_reply": true,
			"author_handle": "han-yuan",
			"author_name": "Han-Shen (Han) Yuan",
			"author_url": "https://www.linkedin.com/in/han-yuan/",
			"author_avatar_url": "https://media.licdn.com/dms/image/profile-displayphoto-shrink_100_100/han.jpg",
			"body_text": "Han-Shen (Han) Yuan commented on your post\n\nSee https://example.com/notes for details.",
			"permalink": "https://www.linkedin.com/feed/update/urn:li:activity:7534406945986969600/?commentUrn=urn%3Ali%3Acomment%3A%28activity%3A7534406945986969600%2C7534407000000000000%29",
			"published_at": "4d",
			"outbound_urls": []
		},
		{
			"remote_id": "notif:MENTIONED_YOU_IN_THIS:urn:li:ugcPost:7534500000000000000",
			"is_reply": false,
			"author_handle": "dan-dev",
			"author_name": "Dan Dev",
			"author_url": "https://www.linkedin.com/in/dan-dev/",
			"author_avatar_url": "javascript:alert(1)",
			"body_text": "Dan Dev mentioned you in a post",
			"permalink": "https://www.linkedin.com/feed/update/urn:li:ugcPost:7534500000000000000/?highlightedUpdateType=MENTIONED_YOU_IN_THIS",
			"published_at": "2w"
		}
	]`)

	posts, err := a.ParseDOMFallback(model.Source{Kind: model.KindReplies}, rawDOM)
	if err != nil {
		t.Fatalf("ParseDOMFallback error: %v", err)
	}
	if len(posts) != 2 {
		t.Fatalf("len(posts) = %d, want 2: %+v", len(posts), posts)
	}
	c := posts[0]
	if c.RemoteID != "urn:li:comment:(activity:7534406945986969600,7534407000000000000)" {
		t.Errorf("c.RemoteID = %q", c.RemoteID)
	}
	if !c.IsReply || c.InReplyToID != "urn:li:activity:7534406945986969600" || c.ConversationID != "urn:li:activity:7534406945986969600" {
		t.Errorf("c reply linkage = (%v, %q, %q)", c.IsReply, c.InReplyToID, c.ConversationID)
	}
	if c.AuthorAvatarURL != "https://media.licdn.com/dms/image/profile-displayphoto-shrink_100_100/han.jpg" {
		t.Errorf("c.AuthorAvatarURL = %q", c.AuthorAvatarURL)
	}
	if !strings.Contains(c.Permalink, "commentUrn=") {
		t.Errorf("c.Permalink = %q, want full commentUrn permalink", c.Permalink)
	}
	if len(c.OutboundURLs) != 1 || c.OutboundURLs[0].ResolvedURL != "https://example.com/notes" {
		t.Errorf("c.OutboundURLs = %+v, want extracted https://example.com/notes from BodyText", c.OutboundURLs)
	}
	if c.PublishedAt.IsZero() {
		t.Errorf("c.PublishedAt is zero")
	}

	m := posts[1]
	if m.IsReply || m.AuthorAvatarURL != "" {
		t.Errorf("mention post mismatch (expected IsReply=false and sanitized empty avatar): %+v", m)
	}
	if m.PublishedAt.IsZero() {
		t.Errorf("m.PublishedAt is zero")
	}
}
