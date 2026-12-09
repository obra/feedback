package x_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/adapters/x"
	"github.com/obra/feedback/internal/model"
)

var _ adapters.Adapter = (*x.Adapter)(nil)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestXMetadataAndTargetURLs(t *testing.T) {
	a := x.New()
	if got := a.Platform(); got != model.PlatformX {
		t.Fatalf("Platform() = %q, want %q", got, model.PlatformX)
	}
	if got := a.LoginURL(); got != "https://x.com/i/flow/login" {
		t.Fatalf("LoginURL() = %q, want https://x.com/i/flow/login", got)
	}
	if a.NeedsSSRData() {
		t.Fatalf("NeedsSSRData() = true, want false")
	}

	wantKinds := []string{"following", "mentions", "bookmarks", "list", "profile", "search"}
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
			wantURL: "https://x.com/home",
		},
		{
			name:    "mentions",
			src:     model.Source{Kind: model.KindMentions},
			wantURL: "https://x.com/notifications/mentions",
		},
		{
			name:    "bookmarks",
			src:     model.Source{Kind: model.KindBookmarks},
			wantURL: "https://x.com/i/bookmarks",
		},
		{
			name:    "list numeric id",
			src:     model.Source{Kind: model.KindList, Target: "1738291045"},
			wantURL: "https://x.com/i/lists/1738291045",
		},
		{
			name:    "list full url",
			src:     model.Source{Kind: model.KindList, Target: "https://x.com/i/lists/1738291045?s=20"},
			wantURL: "https://x.com/i/lists/1738291045",
		},
		{
			name:    "list relative path",
			src:     model.Source{Kind: model.KindList, Target: "i/lists/1738291045"},
			wantURL: "https://x.com/i/lists/1738291045",
		},
		{
			name:    "list invalid",
			src:     model.Source{Kind: model.KindList, Target: "not-a-list-id"},
			wantErr: true,
		},
		{
			name:    "profile with at",
			src:     model.Source{Kind: model.KindProfile, Target: "@karpathy"},
			wantURL: "https://x.com/karpathy",
		},
		{
			name:    "profile bare handle",
			src:     model.Source{Kind: model.KindProfile, Target: "simonw"},
			wantURL: "https://x.com/simonw",
		},
		{
			name:    "profile invalid",
			src:     model.Source{Kind: model.KindProfile, Target: "bad handle/!"},
			wantErr: true,
		},
		{
			name:    "profile reserved handle home",
			src:     model.Source{Kind: model.KindProfile, Target: "@home"},
			wantErr: true,
		},
		{
			name:    "profile reserved handle notifications url",
			src:     model.Source{Kind: model.KindProfile, Target: "https://x.com/notifications"},
			wantErr: true,
		},
		{
			name:    "search default live",
			src:     model.Source{Kind: model.KindSearch, Target: "sqlite wal"},
			wantURL: "https://x.com/search?q=sqlite+wal&src=typed_query&f=live",
		},
		{
			name:    "search top sort",
			src:     model.Source{Kind: model.KindSearch, Target: "golang cgo", SearchSort: "top"},
			wantURL: "https://x.com/search?q=golang+cgo&src=typed_query&f=top",
		},
		{
			name:    "search empty",
			src:     model.Source{Kind: model.KindSearch, Target: "   "},
			wantErr: true,
		},
		{
			name:    "unknown kind",
			src:     model.Source{Kind: "reels"},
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

func TestXPreScrollJS(t *testing.T) {
	a := x.New()
	js := a.PreScrollJS(model.Source{Kind: model.KindFollowing})
	if js == "" {
		t.Fatalf("PreScrollJS(following) returned empty string")
	}
	if !strings.Contains(js, "Following") || !strings.Contains(js, "aria-selected") || !strings.Contains(js, `role="tab"`) {
		t.Fatalf("PreScrollJS(following) missing expected tab guard: %s", js)
	}
	for _, kind := range []string{model.KindMentions, model.KindBookmarks, model.KindList, model.KindProfile, model.KindSearch} {
		if other := a.PreScrollJS(model.Source{Kind: kind}); other != "" {
			t.Fatalf("PreScrollJS(%s) = %q, want empty", kind, other)
		}
	}
}

func TestXMatchResponse(t *testing.T) {
	a := x.New()
	tests := []struct {
		url    string
		mime   string
		status int
		want   bool
	}{
		{"https://x.com/i/api/graphql/abc123/HomeLatestTimeline?variables=%7B%7D", "application/json", 200, true},
		{"https://x.com/i/api/graphql/abc123/HomeTimeline", "application/json; charset=utf-8", 200, true},
		{"https://twitter.com/i/api/graphql/def456/NotificationsTimeline", "application/json", 200, true},
		{"https://x.com/i/api/graphql/def456/Bookmarks", "application/json", 200, true},
		{"https://x.com/i/api/graphql/def456/ListLatestTweetsTimeline", "application/json", 200, true},
		{"https://x.com/i/api/graphql/def456/UserTweets", "application/json", 200, true},
		{"https://x.com/i/api/graphql/def456/SearchTimeline", "application/json", 200, true},
		{"https://x.com/i/api/graphql/def456/TweetDetail", "application/json", 200, true},
		{"https://x.com/i/api/2/notifications/all.json?include_profile_interstitial_type=1", "application/json", 200, true},
		{"https://x.com/i/api/2/notifications/mentions.json", "application/json", 200, true},
		{"https://x.com/i/api/graphql/abc123/HomeLatestTimeline", "text/html", 200, false},
		{"https://x.com/i/api/graphql/abc123/HomeLatestTimeline", "application/json", 429, false},
		{"https://x.com/i/api/graphql/abc123/Viewer", "application/json", 200, false},
		{"https://evil.example/i/api/graphql/abc123/HomeLatestTimeline", "application/json", 200, false},
		{"ftp://x.com/i/api/graphql/abc123/HomeLatestTimeline", "application/json", 200, false},
		{"javascript://x.com/i/api/graphql/abc123/HomeLatestTimeline", "application/json", 200, false},
	}

	for _, tc := range tests {
		if got := a.MatchResponse(tc.url, tc.mime, tc.status); got != tc.want {
			t.Errorf("MatchResponse(%q, %q, %d) = %v, want %v", tc.url, tc.mime, tc.status, got, tc.want)
		}
	}
}

func TestXParseResponseGraphQL(t *testing.T) {
	a := x.New()
	body := readFixture(t, "home_latest_timeline.json")
	src := model.Source{Platform: model.PlatformX, Kind: model.KindFollowing}

	res, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/HomeLatestTimeline", body)
	if err != nil {
		t.Fatalf("ParseResponse unexpected error: %v", err)
	}
	if res.Challenge != adapters.ChallengeNone {
		t.Fatalf("Challenge = %q (%q), want none", res.Challenge, res.Reason)
	}
	// 5 top-level tweets + 1 module tweet; promoted ad and cursor skipped.
	if len(res.Posts) != 6 {
		t.Fatalf("len(Posts) = %d, want 6; got IDs: %v", len(res.Posts), postIDs(res.Posts))
	}

	byID := map[string]model.CapturedPost{}
	for _, p := range res.Posts {
		byID[p.RemoteID] = p
	}

	// 1. Regular tweet with photo + alt text + outbound URL + views + Ruby date.
	p1, ok := byID["1890001"]
	if !ok {
		t.Fatalf("missing post 1890001")
	}
	if p1.AuthorHandle != "alice_dev" || p1.AuthorName != "Alice Developer" {
		t.Errorf("1890001 author = %q / %q", p1.AuthorHandle, p1.AuthorName)
	}
	if p1.Permalink != "https://x.com/alice_dev/status/1890001" {
		t.Errorf("1890001 permalink = %q", p1.Permalink)
	}
	wantT1 := time.Date(2026, 12, 8, 18, 15, 0, 0, time.UTC)
	if !p1.PublishedAt.Equal(wantT1) {
		t.Errorf("1890001 published_at = %v, want %v", p1.PublishedAt, wantT1)
	}
	if p1.Metrics.Views != 4210 || p1.Metrics.Bookmarks != 19 || p1.Metrics.Likes != 87 || p1.Metrics.Reposts != 12 || p1.Metrics.Replies != 3 || p1.Metrics.Quotes != 2 {
		t.Errorf("1890001 metrics = %+v", p1.Metrics)
	}
	if len(p1.OutboundURLs) != 1 || p1.OutboundURLs[0].ResolvedURL != "https://simonwillison.net/2026/12/08/sqlite-tips/" {
		t.Errorf("1890001 outbound_urls = %+v", p1.OutboundURLs)
	}
	if len(p1.Media) != 1 || p1.Media[0].Kind != "image" || p1.Media[0].AltText != "SQLite WAL benchmark bar chart" || p1.Media[0].Width != 1600 || p1.Media[0].Height != 900 {
		t.Errorf("1890001 media = %+v", p1.Media)
	}

	// 2. Long-form note_tweet inside TweetWithVisibilityResults + new core user shape.
	p2, ok := byID["1890002"]
	if !ok {
		t.Fatalf("missing post 1890002")
	}
	if !p2.IsNoteTweet {
		t.Errorf("1890002 IsNoteTweet = false, want true")
	}
	if p2.AuthorHandle != "elenawrites" || p2.AuthorName != "Elena Rostova" {
		t.Errorf("1890002 author = %q / %q", p2.AuthorHandle, p2.AuthorName)
	}
	if p2.AuthorAvatarURL != "https://pbs.twimg.com/profile_images/102/elena_normal.jpg" {
		t.Errorf("1890002 avatar = %q", p2.AuthorAvatarURL)
	}
	if len(p2.BodyText) <= 280 || !strings.Contains(p2.BodyText, "engineering notes & benchmarks") || !strings.Contains(p2.BodyText, "amd64 and arm64 hosts") {
		t.Errorf("1890002 BodyText not extracted from note_tweet: %q", p2.BodyText)
	}
	if len(p2.OutboundURLs) != 1 || p2.OutboundURLs[0].ResolvedURL != "https://engineering.example.com/pure-go-sqlite-notes" {
		t.Errorf("1890002 outbound_urls = %+v", p2.OutboundURLs)
	}

	// 3. Retweet: attribution to carol_sec, content/author/permalink from original 1889500.
	p3, ok := byID["1889500"]
	if !ok {
		t.Fatalf("missing retweeted original post 1889500 (got %v)", postIDs(res.Posts))
	}
	if p3.RepostedByHandle != "carol_sec" || p3.RepostedByName != "Carol Security" {
		t.Errorf("retweet attribution = %q / %q", p3.RepostedByHandle, p3.RepostedByName)
	}
	if p3.AuthorHandle != "bob_systems" || p3.AuthorName != "Bob Systems" {
		t.Errorf("retweet author = %q / %q", p3.AuthorHandle, p3.AuthorName)
	}
	if p3.Permalink != "https://x.com/bob_systems/status/1889500" {
		t.Errorf("retweet permalink = %q", p3.Permalink)
	}
	if strings.HasPrefix(p3.BodyText, "RT @") || !strings.Contains(p3.BodyText, "private CIDR blocks") {
		t.Errorf("retweet body = %q", p3.BodyText)
	}
	if len(p3.OutboundURLs) != 1 || p3.OutboundURLs[0].ResolvedURL != "https://security.example.org/ssrf-redirects" {
		t.Errorf("retweet outbound_urls = %+v", p3.OutboundURLs)
	}

	// 4. Quote tweet: QuotedPost extracted, self-quote x.com/.../status/1889100 filtered from OutboundURLs.
	p4, ok := byID["1890004"]
	if !ok {
		t.Fatalf("missing quote tweet 1890004")
	}
	if p4.QuotedPost == nil {
		t.Fatalf("1890004 QuotedPost is nil")
	}
	if p4.QuotedPost.RemoteID != "1889100" || p4.QuotedPost.AuthorHandle != "dave_ai" || p4.QuotedPost.Permalink != "https://x.com/dave_ai/status/1889100" {
		t.Errorf("1890004 QuotedPost = %+v", p4.QuotedPost)
	}
	if len(p4.OutboundURLs) != 1 || p4.OutboundURLs[0].ResolvedURL != "https://example.org/local-evals" {
		t.Errorf("1890004 OutboundURLs should keep essay and filter quote link, got %+v", p4.OutboundURLs)
	}

	// 5. Self-thread reply with video poster.
	p5, ok := byID["1890005"]
	if !ok {
		t.Fatalf("missing self-thread reply 1890005")
	}
	if !p5.IsReply || p5.ConversationID != "1890001" || p5.InReplyToID != "1890001" || p5.InReplyToAuthor != "alice_dev" {
		t.Errorf("1890005 reply metadata = conv:%q replyTo:%q author:%q isReply:%v", p5.ConversationID, p5.InReplyToID, p5.InReplyToAuthor, p5.IsReply)
	}
	if len(p5.Media) != 1 || p5.Media[0].Kind != "video_poster" || p5.Media[0].SourceURL != "https://pbs.twimg.com/ext_tw_video_thumb/1890005/pu/img/poster.jpg" {
		t.Errorf("1890005 media = %+v", p5.Media)
	}

	// 6. Module item tweet.
	if _, ok := byID["1890006"]; !ok {
		t.Errorf("missing module tweet 1890006")
	}
	if _, ok := byID["999999"]; ok {
		t.Errorf("promoted ad 999999 should be skipped")
	}
}

func TestXParseResponseNotificationsV2AndRateLimit(t *testing.T) {
	a := x.New()
	src := model.Source{Platform: model.PlatformX, Kind: model.KindMentions}

	notifBody := readFixture(t, "notifications_all.json")
	res, err := a.ParseResponse(src, "https://x.com/i/api/2/notifications/all.json", notifBody)
	if err != nil {
		t.Fatalf("ParseResponse(notifications) error: %v", err)
	}
	if len(res.Posts) != 2 {
		t.Fatalf("len(Posts) = %d, want 2; got %v", len(res.Posts), postIDs(res.Posts))
	}

	byID := map[string]model.CapturedPost{}
	for _, p := range res.Posts {
		byID[p.RemoteID] = p
	}
	m1, ok := byID["1891001"]
	if !ok {
		t.Fatalf("missing 1891001")
	}
	if m1.AuthorHandle != "frank_mentions" || m1.InReplyToAuthor != "jesse" || !m1.IsReply {
		t.Errorf("1891001 = %+v", m1)
	}
	if len(m1.Media) != 1 || m1.Media[0].Kind != "video_poster" || m1.Media[0].Width != 800 || m1.Media[0].Height != 600 {
		t.Errorf("1891001 gif poster = %+v", m1.Media)
	}
	if len(m1.OutboundURLs) != 1 || m1.OutboundURLs[0].ResolvedURL != "https://datatracker.ietf.org/doc/html/rfc4287" {
		t.Errorf("1891001 urls = %+v", m1.OutboundURLs)
	}

	rt, ok := byID["1890900"]
	if !ok {
		t.Fatalf("missing retweet target 1890900")
	}
	if rt.RepostedByHandle != "grace_ops" || rt.AuthorHandle != "frank_mentions" {
		t.Errorf("1890900 attribution = repost:%q author:%q", rt.RepostedByHandle, rt.AuthorHandle)
	}

	rlBody := readFixture(t, "rate_limit_error.json")
	rlRes, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/HomeLatestTimeline", rlBody)
	if err != nil {
		t.Fatalf("ParseResponse(rate_limit) error: %v", err)
	}
	if rlRes.Challenge != adapters.ChallengeRateLimited {
		t.Fatalf("Challenge = %q, want %q", rlRes.Challenge, adapters.ChallengeRateLimited)
	}

	authErr := []byte(`{"errors":[{"code":32,"message":"Could not authenticate you."}]}`)
	authRes, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/HomeLatestTimeline", authErr)
	if err != nil {
		t.Fatalf("ParseResponse(auth_err) error: %v", err)
	}
	if authRes.Challenge != adapters.ChallengeLogin {
		t.Fatalf("Challenge = %q, want %q", authRes.Challenge, adapters.ChallengeLogin)
	}

	tombstone := []byte(`{"data":{"tweetResult":{"result":{"__typename":"TweetTombstone"}}}}`)
	tombRes, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/TweetDetail", tombstone)
	if err != nil || len(tombRes.Posts) != 0 || tombRes.Challenge != adapters.ChallengeNone {
		t.Fatalf("tombstone parse = (%+v, %v), want empty no-challenge", tombRes, err)
	}

	cyclicV2 := []byte(`{
		"globalObjects": {
			"users": {
				"1": {"id_str": "1", "screen_name": "alice", "name": "Alice"}
			},
			"tweets": {
				"901": {"id_str": "901", "user_id_str": "1", "full_text": "RT A", "retweeted_status_id_str": "902"},
				"902": {"id_str": "902", "user_id_str": "1", "full_text": "RT B", "retweeted_status_id_str": "901"},
				"903": {"id_str": "903", "user_id_str": "1", "full_text": "Quote A", "quoted_status_id_str": "904", "created_at": "Tue Dec 08 18:15:00 +0000 2026"},
				"904": {"id_str": "904", "user_id_str": "1", "full_text": "Quote B", "quoted_status_id_str": "903", "created_at": "Tue Dec 08 18:16:00 +0000 2026"}
			}
		},
		"timeline": {
			"instructions": [{"addEntries": {"entries": [
				{"content": {"item": {"content": {"tweet": {"id": "901"}}}}},
				{"content": {"item": {"content": {"tweet": {"id": "903"}}}}}
			]}}]
		}
	}`)
	cyclicRes, err := a.ParseResponse(src, "https://x.com/i/api/2/notifications/all.json", cyclicV2)
	if err != nil {
		t.Fatalf("ParseResponse(cyclic v2) unexpected error: %v", err)
	}
	if len(cyclicRes.Posts) == 0 {
		t.Errorf("expected cyclic quote tweets 903/904 to still parse cleanly without overflow")
	}

	arrayWrapped := []byte(`[{
		"data": {
			"tweetResult": {
				"result": {
					"__typename": "Tweet",
					"rest_id": "1899999",
					"core": {"user_results": {"result": {"legacy": {"screen_name": "arr_user", "name": "Arr User"}}}},
					"legacy": {"id_str": "1899999", "full_text": "Array wrapped GraphQL response", "created_at": "Tue Dec 08 22:00:00 +0000 2026"}
				}
			}
		}
	}]`)
	arrRes, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/TweetDetail", arrayWrapped)
	if err != nil {
		t.Fatalf("ParseResponse(array wrapped) unexpected error: %v", err)
	}
	if len(arrRes.Posts) != 1 || arrRes.Posts[0].RemoteID != "1899999" {
		t.Fatalf("array wrapped posts = %+v", arrRes.Posts)
	}

	if _, err := a.ParseResponse(src, "https://x.com/i/api/graphql/xyz/HomeLatestTimeline", []byte("{not json")); err == nil {
		t.Fatalf("expected error on malformed JSON")
	}
}

func TestXDetectChallengeAndDOMFallback(t *testing.T) {
	a := x.New()
	cases := []struct {
		name  string
		url   string
		title string
		body  string
		want  adapters.ChallengeKind
	}{
		{"login flow url", "https://x.com/i/flow/login?redirect_after_login=%2Fhome", "X", "", adapters.ChallengeLogin},
		{"account access url", "https://x.com/account/access", "Help", "", adapters.ChallengeLogin},
		{"login path", "https://x.com/login", "Login", "", adapters.ChallengeLogin},
		{"login subpath", "https://x.com/login/error", "X", "", adapters.ChallengeLogin},
		{"sign in text", "https://x.com/home", "Sign in to X / X", "Don't miss what's happening", adapters.ChallengeLogin},
		{"something went wrong interstitial", "https://x.com/home", "X", "Something went wrong. Try reloading.", adapters.ChallengeLogin},
		{"arkose captcha", "https://x.com/account/access", "Verify", "Please complete Arkose Labs captcha verification", adapters.ChallengeLogin},
		{"rate limit", "https://x.com/home", "X", "Rate limit exceeded. Please wait.", adapters.ChallengeRateLimited},
		{"normal home", "https://x.com/home", "Home / X", "Following For you Alice Developer posted 5m ago", adapters.ChallengeNone},
		{"normal timeline false positive guard short", "https://x.com/home", "Home / X", "Great design in this reader; API rate limit exceeded; captcha; something went wrong", adapters.ChallengeNone},
		{"normal timeline false positive guard long", "https://x.com/home", "Home / X", strings.Repeat("Timeline post discussion. ", 30) + "Something went wrong. Try reloading. Rate limit exceeded. Please wait.", adapters.ChallengeNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := a.DetectChallenge(tc.url, tc.title, tc.body)
			if got != tc.want {
				t.Errorf("DetectChallenge(%q, %q, %q) = %q, want %q", tc.url, tc.title, tc.body, got, tc.want)
			}
		})
	}

	if js := a.DOMFallbackJS(model.Source{Kind: model.KindFollowing}); !strings.Contains(js, `article[data-testid="tweet"]`) {
		t.Fatalf("DOMFallbackJS missing tweet selector: %s", js)
	} else if !strings.Contains(js, `x\.com|twitter\.com`) {
		t.Fatalf("DOMFallbackJS must support absolute https://x.com/.../status/... links: %s", js)
	}

	rawDOM := readFixture(t, "dom_fallback.json")
	posts, err := a.ParseDOMFallback(model.Source{Kind: model.KindFollowing}, rawDOM)
	if err != nil {
		t.Fatalf("ParseDOMFallback error: %v", err)
	}
	if len(posts) != 2 {
		t.Fatalf("len(ParseDOMFallback) = %d, want 2", len(posts))
	}
	if posts[0].Platform != model.PlatformX || posts[0].RemoteID != "1892001" || len(posts[0].Media) != 1 {
		t.Errorf("posts[0] = %+v", posts[0])
	}
	if posts[1].RepostedByHandle != "zoe_dom" || posts[1].AuthorHandle != "orig_user" {
		t.Errorf("posts[1] = %+v", posts[1])
	}
}

func postIDs(posts []model.CapturedPost) []string {
	out := make([]string, len(posts))
	for i, p := range posts {
		out[i] = p.RemoteID
	}
	return out
}
