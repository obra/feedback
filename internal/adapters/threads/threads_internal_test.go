package threads

import (
	"testing"
)

func TestThreadsQuoteDepthCapPreventsCyclicMarshalAndRecursion(t *testing.T) {
	inner := map[string]any{
		"pk":       "2002",
		"code":     "Q2",
		"taken_at": float64(1765225100),
		"user": map[string]any{
			"username":  "quoted_user",
			"full_name": "Quoted User",
		},
		"caption": map[string]any{"text": "Quoted body"},
	}
	outer := map[string]any{
		"pk":       "1001",
		"code":     "Q1",
		"taken_at": float64(1765225000),
		"user": map[string]any{
			"username":  "outer_user",
			"full_name": "Outer User",
		},
		"caption": map[string]any{"text": "Outer body"},
		"text_post_app_info": map[string]any{
			"share_info": map[string]any{
				"quoted_post": inner,
			},
		},
	}
	// Make inner.quoted_post cyclic back to outer; depth cap must prevent infinite recursion
	// and skip json.Marshal on nested quotes (which would otherwise fail on cyclic Go maps).
	inner["text_post_app_info"] = map[string]any{
		"share_info": map[string]any{
			"quoted_post": outer,
		},
	}

	// Verify depth=1 skips nested quote extraction and json.Marshal on inner directly.
	qOnly, ok := parseSinglePost(inner, 1)
	if !ok {
		t.Fatalf("parseSinglePost(inner, 1) = false, want true")
	}
	if qOnly.QuotedPost != nil {
		t.Fatalf("depth=1 unexpectedly extracted nested QuotedPost: %+v", qOnly.QuotedPost)
	}
	if qOnly.RawJSON != "" {
		t.Fatalf("depth=1 unexpectedly marshaled RawJSON (%d bytes), want empty", len(qOnly.RawJSON))
	}

	// Verify parseSinglePost(outer, 0) works cleanly when inner has a cycle back to outer.
	top, ok := parseSinglePost(outer, 0)
	if !ok || top.QuotedPost == nil || top.QuotedPost.RemoteID != "2002" {
		t.Fatalf("parseSinglePost(outer, 0) = (%+v, %v)", top, ok)
	}
}
