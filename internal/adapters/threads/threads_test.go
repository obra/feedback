package threads_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/adapters/threads"
	"github.com/obra/feedback/internal/model"
)

var _ adapters.Adapter = (*threads.Adapter)(nil)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestThreadsMetadataAndTargetURLs(t *testing.T) {
	a := threads.New()
	if got := a.Platform(); got != model.PlatformThreads {
		t.Fatalf("Platform() = %q, want %q", got, model.PlatformThreads)
	}
	if got := a.LoginURL(); got != "https://www.threads.com/login" {
		t.Fatalf("LoginURL() = %q, want https://www.threads.com/login", got)
	}
	if !a.NeedsSSRData() {
		t.Fatalf("NeedsSSRData() = false, want true")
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
			wantURL: "https://www.threads.com/following",
		},
		{
			name:    "mentions",
			src:     model.Source{Kind: model.KindMentions},
			wantURL: "https://www.threads.com/activity/mentions",
		},
		{
			name:    "replies",
			src:     model.Source{Kind: model.KindReplies},
			wantURL: "https://www.threads.com/activity/replies",
		},
		{
			name:    "profile with at",
			src:     model.Source{Kind: model.KindProfile, Target: "@zuck"},
			wantURL: "https://www.threads.com/@zuck",
		},
		{
			name:    "profile with dot",
			src:     model.Source{Kind: model.KindProfile, Target: "simon.willison"},
			wantURL: "https://www.threads.com/@simon.willison",
		},
		{
			name:    "profile empty",
			src:     model.Source{Kind: model.KindProfile, Target: ""},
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
			name:    "profile url double dot",
			src:     model.Source{Kind: model.KindProfile, Target: "https://www.threads.com/@.."},
			wantErr: true,
		},
		{
			name:    "search default",
			src:     model.Source{Kind: model.KindSearch, Target: "atom feed"},
			wantURL: "https://www.threads.com/search?q=atom+feed&serp_type=default",
		},
		{
			name:    "search recent via live",
			src:     model.Source{Kind: model.KindSearch, Target: "golang", SearchSort: "live"},
			wantURL: "https://www.threads.com/search?q=golang&serp_type=recent",
		},
		{
			name:    "search recent",
			src:     model.Source{Kind: model.KindSearch, Target: "golang", SearchSort: "recent"},
			wantURL: "https://www.threads.com/search?q=golang&serp_type=recent",
		},
		{
			name:    "search empty",
			src:     model.Source{Kind: model.KindSearch, Target: "  "},
			wantErr: true,
		},
		{
			name:    "unsupported kind",
			src:     model.Source{Kind: model.KindBookmarks},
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

func TestThreadsMatchResponse(t *testing.T) {
	a := threads.New()
	tests := []struct {
		url    string
		mime   string
		status int
		want   bool
	}{
		{"https://www.threads.com/graphql/query", "application/json", 200, true},
		{"https://threads.net/api/graphql", "application/json; charset=utf-8", 200, true},
		{"https://www.threads.net/graphql/query?doc_id=123", "text/javascript; charset=utf-8", 200, true},
		{"https://www.threads.com/api/graphql", "text/javascript", 200, true},
		{"https://www.threads.com/api/graphql", "application/x-javascript; charset=utf-8", 200, true},
		{"https://www.threads.com/api/graphql", "", 200, true},
		{"https://www.threads.com/api/graphql", "text/html; charset=utf-8", 200, false},
		{"https://www.threads.com/graphql/query", "application/json", 401, false},
		{"https://www.threads.com/following", "text/html", 200, false},
		{"https://evil.example/graphql/query", "application/json", 200, false},
		{"ftp://www.threads.com/graphql/query", "application/json", 200, false},
	}

	for _, tc := range tests {
		if got := a.MatchResponse(tc.url, tc.mime, tc.status); got != tc.want {
			t.Errorf("MatchResponse(%q, %q, %d) = %v, want %v", tc.url, tc.mime, tc.status, got, tc.want)
		}
	}
}

func TestThreadsParseResponseGraphQL(t *testing.T) {
	a := threads.New()
	body := readFixture(t, "graphql_timeline.json")
	src := model.Source{Platform: model.PlatformThreads, Kind: model.KindFollowing}

	res, err := a.ParseResponse(src, "https://www.threads.com/graphql/query", body)
	if err != nil {
		t.Fatalf("ParseResponse unexpected error: %v", err)
	}
	if res.Challenge != adapters.ChallengeNone {
		t.Fatalf("Challenge = %q, want none", res.Challenge)
	}
	// 2 posts in self-thread + 1 carousel/quote post + 1 reposted post = 4 posts.
	if len(res.Posts) != 4 {
		t.Fatalf("len(Posts) = %d, want 4", len(res.Posts))
	}

	byID := map[string]model.CapturedPost{}
	for _, p := range res.Posts {
		byID[p.RemoteID] = p
	}

	// Self-thread root.
	p1, ok := byID["3501001001"]
	if !ok {
		t.Fatalf("missing self-thread root 3501001001")
	}
	if p1.AuthorHandle != "maya_threads" || p1.AuthorName != "Maya Threads" {
		t.Errorf("p1 author = %q / %q", p1.AuthorHandle, p1.AuthorName)
	}
	if p1.Permalink != "https://www.threads.com/@maya_threads/post/DDxPost001" {
		t.Errorf("p1 permalink = %q", p1.Permalink)
	}
	if !p1.PublishedAt.Equal(time.Unix(1765218900, 0).UTC()) {
		t.Errorf("p1 published_at = %v", p1.PublishedAt)
	}
	if p1.ConversationID != "3501001001" {
		t.Errorf("p1 ConversationID = %q, want 3501001001", p1.ConversationID)
	}
	if len(p1.OutboundURLs) != 1 || p1.OutboundURLs[0].ResolvedURL != "https://sqlite.org/wal.html" || p1.OutboundURLs[0].Title != "Write-Ahead Logging in SQLite" {
		t.Errorf("p1 OutboundURLs = %+v", p1.OutboundURLs)
	}
	if len(p1.Media) != 1 || p1.Media[0].Kind != "image" || p1.Media[0].SourceURL != "https://scontent.cdninstagram.com/v/wal_diagram.jpg" || p1.Media[0].AltText != "Diagram of SQLite WAL frame checkpointing" || p1.Media[0].Width != 1200 {
		t.Errorf("p1 Media = %+v", p1.Media)
	}
	if p1.Metrics.Likes != 48 || p1.Metrics.Replies != 3 || p1.Metrics.Reposts != 6 || p1.Metrics.Quotes != 2 {
		t.Errorf("p1 Metrics = %+v", p1.Metrics)
	}

	// Self-thread part 2.
	p2, ok := byID["3501001002"]
	if !ok {
		t.Fatalf("missing self-thread part 2 3501001002")
	}
	if p2.ConversationID != "3501001001" || p2.InReplyToID != "3501001001" || p2.InReplyToAuthor != "maya_threads" || !p2.IsReply || p2.ThreadRootRemoteID != "3501001001" {
		t.Errorf("p2 self-thread metadata = %+v", p2)
	}

	// Carousel + Quoted post.
	p3, ok := byID["3501002001"]
	if !ok {
		t.Fatalf("missing carousel/quote post 3501002001")
	}
	if len(p3.Media) != 2 {
		t.Fatalf("p3 len(Media) = %d, want 2", len(p3.Media))
	}
	if p3.Media[0].Kind != "image" || p3.Media[0].AltText != "Serif body layout screenshot" {
		t.Errorf("p3 Media[0] = %+v", p3.Media[0])
	}
	if p3.Media[1].Kind != "video_poster" || p3.Media[1].SourceURL != "https://scontent.cdninstagram.com/v/slide2_poster.jpg" || p3.Media[1].AltText != "Scroll animation clip" {
		t.Errorf("p3 Media[1] = %+v", p3.Media[1])
	}
	if p3.QuotedPost == nil || p3.QuotedPost.AuthorHandle != "priya_type" || p3.QuotedPost.Permalink != "https://www.threads.com/@priya_type/post/DDxQuoted00" {
		t.Errorf("p3 QuotedPost = %+v", p3.QuotedPost)
	}

	// Repost attribution.
	p4, ok := byID["3500888000"]
	if !ok {
		t.Fatalf("missing reposted original post 3500888000")
	}
	if p4.RepostedByHandle != "nina_curates" || p4.RepostedByName != "Nina Curates" {
		t.Errorf("p4 repost attribution = %q / %q", p4.RepostedByHandle, p4.RepostedByName)
	}
	if p4.AuthorHandle != "owen_arch" || p4.Permalink != "https://www.threads.com/@owen_arch/post/DDxOrigArch" {
		t.Errorf("p4 author/permalink = %q / %q", p4.AuthorHandle, p4.Permalink)
	}
}

func TestThreadsParseSSRBlob(t *testing.T) {
	a := threads.New()
	blob := readFixture(t, "ssr_blob.json")
	src := model.Source{Platform: model.PlatformThreads, Kind: model.KindProfile, Target: "sam_ssr"}

	res, err := a.ParseSSRBlob(src, blob)
	if err != nil {
		t.Fatalf("ParseSSRBlob error: %v", err)
	}
	if len(res.Posts) != 1 {
		t.Fatalf("len(Posts) = %d, want 1", len(res.Posts))
	}
	p := res.Posts[0]
	if p.RemoteID != "3502001001" || p.AuthorHandle != "sam_ssr" || p.Permalink != "https://www.threads.com/@sam_ssr/post/DDxSSRVideo" {
		t.Errorf("SSR post = %+v", p)
	}
	if len(p.Media) != 1 || p.Media[0].Kind != "video_poster" || p.Media[0].SourceURL != "https://scontent.cdninstagram.com/v/walkthrough_poster.jpg" {
		t.Errorf("SSR media = %+v", p.Media)
	}
	if len(p.OutboundURLs) != 1 || p.OutboundURLs[0].ResolvedURL != "https://example.com/cdp-notes" {
		t.Errorf("SSR outbound_urls = %+v", p.OutboundURLs)
	}

	crossThread := []byte(`{"thread_items":[
		{"post":{"pk":"100","code":"C1","taken_at":1765225000,"user":{"username":"alice"},"caption":{"text":"Root"}}},
		{"post":{"pk":"101","code":"C2","taken_at":1765225060,"user":{"username":"bob"},"caption":{"text":"Reply"}}}
	]}`)
	crossRes, err := a.ParseResponse(src, "https://www.threads.com/graphql/query", crossThread)
	if err != nil || len(crossRes.Posts) != 2 {
		t.Fatalf("cross-author thread parse = (%+v, %v)", crossRes, err)
	}
	if crossRes.Posts[1].ConversationID != "100" || crossRes.Posts[1].InReplyToID != "100" || !crossRes.Posts[1].IsReply {
		t.Errorf("cross-author reply metadata = %+v", crossRes.Posts[1])
	}
	if crossRes.Posts[1].ThreadRootRemoteID != "" {
		t.Errorf("cross-author reply ThreadRootRemoteID = %q, want empty", crossRes.Posts[1].ThreadRootRemoteID)
	}

	loginBlob := []byte(`{"require_login":true}`)
	loginRes, err := a.ParseSSRBlob(src, loginBlob)
	if err != nil {
		t.Fatalf("ParseSSRBlob(login) error: %v", err)
	}
	if loginRes.Challenge != adapters.ChallengeLogin {
		t.Fatalf("Challenge = %q, want %q", loginRes.Challenge, adapters.ChallengeLogin)
	}

	// Subsequent non-repost item after a reposted parsed[0] must not be linked as a reply to the repost.
	repostFirst := []byte(`{"thread_items":[
		{"post":{"pk":"200","code":"R1","taken_at":1765225000,"user":{"username":"reposter"},"caption":null,"text_post_app_info":{"share_info":{"reposted_post":{"pk":"199","code":"Orig1","taken_at":1765224000,"user":{"username":"orig"},"caption":{"text":"Original"}}}}}},
		{"post":{"pk":"201","code":"N1","taken_at":1765225100,"user":{"username":"alice"},"caption":{"text":"Standalone follow-up"}}}
	]}`)
	rfRes, err := a.ParseResponse(src, "https://www.threads.com/graphql/query", repostFirst)
	if err != nil || len(rfRes.Posts) != 2 {
		t.Fatalf("repost-first thread_items = (%+v, %v)", rfRes, err)
	}
	if rfRes.Posts[1].InReplyToID != "" || rfRes.Posts[1].IsReply || rfRes.Posts[1].ThreadRootRemoteID != "" || rfRes.Posts[1].ConversationID == "199" {
		t.Errorf("non-repost item wrongly linked under reposted parsed[0]: %+v", rfRes.Posts[1])
	}

	// Deeply nested quoted_post chain (30 levels) must stop at depth 1 cleanly.
	nested := `{"pk":"999","code":"DeepEnd","taken_at":1765225000,"user":{"username":"u_deep"},"caption":{"text":"leaf"}}`
	for i := 30; i >= 1; i-- {
		nested = `{"pk":"` + string(rune('a'+(i%26))) + `","code":"C` + string(rune('a'+(i%26))) + `","taken_at":1765225000,"user":{"username":"user"},"caption":{"text":"layer"},"text_post_app_info":{"share_info":{"quoted_post":` + nested + `}}}`
	}
	deepPayload := []byte(`{"thread_items":[{"post":{"pk":"1000","code":"Top","taken_at":1765226000,"user":{"username":"top_user"},"caption":{"text":"top"},"text_post_app_info":{"share_info":{"quoted_post":` + nested + `}}}}]}`)
	deepRes, err := a.ParseResponse(src, "https://www.threads.com/graphql/query", deepPayload)
	if err != nil || len(deepRes.Posts) != 1 {
		t.Fatalf("deep quote parse = (%+v, %v)", deepRes, err)
	}
	if deepRes.Posts[0].QuotedPost == nil || deepRes.Posts[0].QuotedPost.AuthorHandle != "user" {
		t.Errorf("deep QuotedPost = %+v", deepRes.Posts[0].QuotedPost)
	}

	if _, err := a.ParseResponse(src, "https://www.threads.com/graphql/query", []byte("{bad")); err == nil {
		t.Fatalf("expected error on malformed threads JSON")
	}
}

func TestThreadsDetectChallengeAndDOMFallback(t *testing.T) {
	a := threads.New()
	cases := []struct {
		name  string
		url   string
		title string
		body  string
		want  adapters.ChallengeKind
	}{
		{"login path", "https://www.threads.com/login", "Threads", "", adapters.ChallengeLogin},
		{"login subpath", "https://www.threads.com/login/oauth", "Threads", "", adapters.ChallengeLogin},
		{"accounts login", "https://www.threads.com/accounts/login/?next=%2Ffollowing", "Login", "", adapters.ChallengeLogin},
		{"challenge path", "https://www.threads.com/challenge/123/", "Challenge", "", adapters.ChallengeLogin},
		{"log in title", "https://www.threads.com/following", "Log in to Threads", "", adapters.ChallengeLogin},
		{"log in bullet title", "https://www.threads.com/following", "Log in • Threads", "", adapters.ChallengeLogin},
		{"something went wrong", "https://www.threads.com/", "Threads", "Something went wrong, please try again.", adapters.ChallengeLogin},
		{"rate limit", "https://www.threads.com/", "Threads", "Please wait a few minutes before you try again.", adapters.ChallengeRateLimited},
		{"normal page", "https://www.threads.com/following", "Following on Threads", "Maya Threads posted 2h ago", adapters.ChallengeNone},
		{"normal timeline false positive guard short", "https://www.threads.com/following", "Following on Threads", "Great design in this reader; API rate limit exceeded; captcha; something went wrong", adapters.ChallengeNone},
		{"normal timeline false positive guard long", "https://www.threads.com/following", "Following on Threads", strings.Repeat("Normal Threads feed item. ", 30) + "Please wait a few minutes before you try again.", adapters.ChallengeNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := a.DetectChallenge(tc.url, tc.title, tc.body)
			if got != tc.want {
				t.Errorf("DetectChallenge(%q, %q, %q) = %q, want %q", tc.url, tc.title, tc.body, got, tc.want)
			}
		})
	}

	if js := a.DOMFallbackJS(model.Source{Kind: model.KindFollowing}); !strings.Contains(js, "/post/") {
		t.Fatalf("DOMFallbackJS missing /post/ selector: %s", js)
	}

	rawDOM := readFixture(t, "dom_fallback.json")
	posts, err := a.ParseDOMFallback(model.Source{Kind: model.KindFollowing}, rawDOM)
	if err != nil {
		t.Fatalf("ParseDOMFallback error: %v", err)
	}
	if len(posts) != 1 || posts[0].Platform != model.PlatformThreads || posts[0].RemoteID != "DDxDom01" {
		t.Fatalf("ParseDOMFallback = %+v", posts)
	}
}

func TestThreadsParseNotificationAndNDJSON(t *testing.T) {
	a := threads.New()
	srcMentions := model.Source{Platform: model.PlatformThreads, Kind: model.KindMentions}
	srcReplies := model.Source{Platform: model.PlatformThreads, Kind: "replies"}

	ssrNotifs := []byte(`{
		"data": {
			"notifications": {
				"edges": [
					{
						"node": {
							"__typename": "XDTTextAppNotification",
							"timestamp": 1796787603,
							"notif_name": "text_post_app_reply",
							"title": {"text": "alice replied to your thread"},
							"body": {"text": "Actual reply or mention text here!"},
							"subtitle": {"text": "Fallback subtitle"},
							"sender_users": {
								"edges": [{
									"node": {
										"pk": "123",
										"username": "alice",
										"full_name": "Alice",
										"profile_pic_url": "https://cdn.example/alice.jpg"
									}
								}]
							},
							"destination": "/@alice/post/Dgu_RqCCBvy",
							"image_list": [
								{"url": "https://cdn.example/img1.jpg"},
								{"url": "https://cdn.example/img2.jpg"}
							],
							"ufi_media": {
								"pk": "4038352274989187420",
								"id": "4038352274989187420_123",
								"code": "DgLG_98nwFc",
								"taken_at": 1796787603,
								"like_count": 4,
								"user": {"pk": "123", "username": "alice"},
								"image_versions2": {
									"candidates": [{"url": "https://cdn.example/img1.jpg", "width": 800, "height": 600}]
								},
								"text_post_app_info": {
									"is_reply": true,
									"reply_to_post_id": "4038350000000000000"
								}
							}
						}
					},
					{
						"node": {
							"__typename": "XDTTextAppNotification",
							"pk": "notif-2",
							"timestamp": 1796788000,
							"notif_name": "text_post_app_mention",
							"title": {"text": "carol mentioned you"},
							"subtitle": {"text": "Mention body from subtitle"},
							"sender_users": {
								"edges": [{"node": {"pk": "456", "username": "carol", "full_name": "Carol"}}]
							},
							"destination": "/@carol/post/DguDest001"
						}
					},
					{
						"node": {
							"__typename": "XDTTextAppNotification",
							"pk": "notif-follow",
							"timestamp": 1796788100,
							"notif_name": "follow",
							"title": {"text": "dave followed you"},
							"destination": "/@dave"
						}
					}
				]
			}
		}
	}`)

	res, err := a.ParseSSRBlob(srcReplies, ssrNotifs)
	if err != nil {
		t.Fatalf("ParseSSRBlob error: %v", err)
	}
	if len(res.Posts) != 2 {
		t.Fatalf("len(Posts) = %d, want 2 (must not emit empty orphan ufi_media or follow notif): %+v", len(res.Posts), res.Posts)
	}

	p1 := res.Posts[0]
	if p1.RemoteID != "4038352274989187420" || p1.BodyText != "Actual reply or mention text here!" {
		t.Errorf("p1 RemoteID/BodyText = (%q, %q)", p1.RemoteID, p1.BodyText)
	}
	if p1.AuthorHandle != "alice" || p1.AuthorName != "Alice" || p1.AuthorAvatarURL != "https://cdn.example/alice.jpg" {
		t.Errorf("p1 author = (%q, %q, %q)", p1.AuthorHandle, p1.AuthorName, p1.AuthorAvatarURL)
	}
	if p1.Permalink != "https://www.threads.com/@alice/post/DgLG_98nwFc" {
		t.Errorf("p1 Permalink = %q", p1.Permalink)
	}
	if !p1.PublishedAt.Equal(time.Unix(1796787603, 0).UTC()) {
		t.Errorf("p1 PublishedAt = %v", p1.PublishedAt)
	}
	if !p1.IsReply || p1.InReplyToID != "4038350000000000000" {
		t.Errorf("p1 reply fields = (IsReply=%v, InReplyToID=%q)", p1.IsReply, p1.InReplyToID)
	}
	if p1.Metrics.Likes != 4 {
		t.Errorf("p1 Likes = %d, want 4", p1.Metrics.Likes)
	}
	if len(p1.Media) != 2 || p1.Media[0].SourceURL != "https://cdn.example/img1.jpg" || p1.Media[1].SourceURL != "https://cdn.example/img2.jpg" {
		t.Errorf("p1 Media = %+v", p1.Media)
	}

	p2 := res.Posts[1]
	if p2.RemoteID != "notif-2" || p2.BodyText != "Mention body from subtitle" || p2.AuthorHandle != "carol" || p2.AuthorName != "Carol" || p2.Permalink != "https://www.threads.com/@carol/post/DguDest001" {
		t.Errorf("p2 mismatch: %+v", p2)
	}

	// Non-content notifications (like/follow/repost/impression/unknown without text) must NOT emit posts or ufi_media orphans.
	nonContentNotifs := []byte(`{
		"data": {
			"notifications": {
				"edges": [
					{"node": {"__typename": "XDTTextAppNotification", "notif_name": "text_post_app_like", "title": {"text": "bob liked your post"}, "ufi_media": {"pk": "901", "code": "L1", "taken_at": 1796788000, "user": {"username": "me"}}}},
					{"node": {"__typename": "XDTTextAppNotification", "notif_name": "text_post_app_repost", "title": {"text": "bob reposted"}, "ufi_media": {"pk": "902", "code": "R1", "taken_at": 1796788000, "user": {"username": "me"}}}},
					{"node": {"__typename": "XDTTextAppNotification", "notif_name": "impressions", "title": {"text": "100 views"}, "ufi_media": {"pk": "903", "code": "I1", "taken_at": 1796788000, "user": {"username": "me"}}}},
					{"node": {"__typename": "XDTTextAppNotification", "notif_name": "other_notif", "title": {"text": "generic ping"}, "ufi_media": {"pk": "904", "code": "O1", "taken_at": 1796788000, "user": {"username": "me"}}}},
					{
						"node": {
							"__typename": "XDTTextAppNotification",
							"notif_name": "text_post_app_quote",
							"title": {"text": "dan quoted your thread"},
							"sender_users": {"edges": [{"node": {"username": "dan", "full_name": "Dan"}}]},
							"destination": "/@dan/post/Q1",
							"ufi_media": {"pk": "905", "code": "Q1", "taken_at": 1796788200, "user": {"username": "dan"}, "caption": {"text": "Real quote caption text"}}
						}
					},
					{
						"node": {
							"__typename": "XDTTextAppNotification",
							"pk": "notif-nil-ufi",
							"notif_name": "text_post_app_mention",
							"body": {"text": "Alice mentioned you in Bob's thread"},
							"sender_users": {"edges": [{"node": {"username": "alice", "full_name": "Alice"}}]},
							"destination": "/@bob/post/DestSlug1",
							"timestamp": 1796788300
						}
					}
				]
			}
		}
	}`)
	ncRes, err := a.ParseSSRBlob(srcMentions, nonContentNotifs)
	if err != nil {
		t.Fatalf("ParseSSRBlob(nonContentNotifs) error: %v", err)
	}
	if len(ncRes.Posts) != 2 {
		t.Fatalf("len(ncRes.Posts) = %d, want 2 (only quote + nil-ufi mention): %+v", len(ncRes.Posts), ncRes.Posts)
	}
	if ncRes.Posts[0].RemoteID != "905" || ncRes.Posts[0].BodyText != "Real quote caption text" {
		t.Errorf("quote caption priority failed: %+v", ncRes.Posts[0])
	}
	if ncRes.Posts[1].Permalink != "https://www.threads.com/@bob/post/DestSlug1" {
		t.Errorf("nil-ufi permalink = %q, want https://www.threads.com/@bob/post/DestSlug1", ncRes.Posts[1].Permalink)
	}

	// XSSI prefix + NDJSON stream from /api/graphql text/javascript response.
	ndjson := []byte("for (;;);\n" +
		`{"thread_items":[{"post":{"pk":"801","code":"ND1","taken_at":1765225000,"user":{"username":"u1"},"caption":{"text":"Line 1 with for (;;); inside text"}}}]}` + "\n" +
		`{"thread_items":[{"post":{"pk":"802","code":"ND2","taken_at":1765225060,"user":{"username":"u2"},"caption":{"text":"Line 2"}}}]}` + "\n")
	ndRes, err := a.ParseResponse(srcMentions, "https://www.threads.com/api/graphql", ndjson)
	if err != nil {
		t.Fatalf("ParseResponse(NDJSON) error: %v", err)
	}
	if len(ndRes.Posts) != 2 || ndRes.Posts[0].RemoteID != "801" || ndRes.Posts[1].RemoteID != "802" {
		t.Fatalf("ParseResponse(NDJSON) Posts = %+v", ndRes.Posts)
	}
	if ndRes.Posts[0].BodyText != "Line 1 with for (;;); inside text" {
		t.Errorf("NDJSON text mangled: %q", ndRes.Posts[0].BodyText)
	}

	// Truncated trailing NDJSON chunk (e.g. 4 MiB CDP cap) preserves valid earlier lines.
	truncNDJSON := []byte("for (;;);\n" +
		`{"thread_items":[{"post":{"pk":"811","code":"T1","taken_at":1765225000,"user":{"username":"u1"},"caption":{"text":"Valid 1"}}}]}` + "\n" +
		`{"thread_items":[{"post":{"pk":"812","code":"T2","taken_at":1765225060,"user":{"username":"u2"},"caption":{"text":"Valid 2"}}}]}` + "\n" +
		`{"thread_items":[{"post":{"pk":"813","caption":{"text":"trunc`)
	truncRes, err := a.ParseResponse(srcMentions, "https://www.threads.com/api/graphql", truncNDJSON)
	if err != nil {
		t.Fatalf("ParseResponse(truncated NDJSON) unexpected error: %v", err)
	}
	if len(truncRes.Posts) != 2 || truncRes.Posts[0].RemoteID != "811" || truncRes.Posts[1].RemoteID != "812" {
		t.Fatalf("truncated NDJSON Posts = %+v, want [811, 812]", truncRes.Posts)
	}
	if _, err := a.ParseResponse(srcMentions, "https://www.threads.com/api/graphql", []byte(`{"broken":`)); err == nil {
		t.Fatalf("expected error when zero valid JSON documents decode")
	}
}
