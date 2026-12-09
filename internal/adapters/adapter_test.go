package adapters_test

import (
	"testing"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/model"
)

type stubAdapter struct {
	platform string
}

func (s *stubAdapter) Platform() string                       { return s.platform }
func (s *stubAdapter) SourceKinds() []string                  { return []string{model.KindFollowing} }
func (s *stubAdapter) LoginURL() string                       { return "https://example.com/login" }
func (s *stubAdapter) TargetURL(model.Source) (string, error) { return "https://example.com", nil }
func (s *stubAdapter) MatchResponse(string, string, int) bool { return false }
func (s *stubAdapter) NeedsSSRData() bool                     { return false }
func (s *stubAdapter) PreScrollJS(model.Source) string        { return "" }
func (s *stubAdapter) ParseResponse(model.Source, string, []byte) (adapters.ParseResult, error) {
	return adapters.ParseResult{}, nil
}
func (s *stubAdapter) ParseSSRBlob(model.Source, []byte) (adapters.ParseResult, error) {
	return adapters.ParseResult{}, nil
}
func (s *stubAdapter) DetectChallenge(string, string, string) (adapters.ChallengeKind, string) {
	return adapters.ChallengeNone, ""
}
func (s *stubAdapter) DOMFallbackJS(model.Source) string { return "" }
func (s *stubAdapter) ParseDOMFallback(model.Source, []byte) ([]model.CapturedPost, error) {
	return nil, nil
}

func TestRegistryGetAllAndReplace(t *testing.T) {
	firstX := &stubAdapter{platform: "x"}
	threads := &stubAdapter{platform: "threads"}
	replacementX := &stubAdapter{platform: "X"}

	reg := adapters.NewRegistry(nil, firstX, threads, replacementX)

	gotX, ok := reg.Get("x")
	if !ok {
		t.Fatalf("Get(\"x\") = false, want true")
	}
	if gotX != replacementX {
		t.Fatalf("Get(\"x\") returned %v, want replacement adapter %v", gotX, replacementX)
	}

	gotUpper, ok := reg.Get("  THREADS ")
	if !ok || gotUpper != threads {
		t.Fatalf("Get(\"  THREADS \") = (%v, %v), want (%v, true)", gotUpper, ok, threads)
	}

	if _, ok := reg.Get("mastodon"); ok {
		t.Fatalf("Get(\"mastodon\") = true, want false")
	}

	all := reg.All()
	if len(all) != 2 {
		t.Fatalf("len(All()) = %d, want 2", len(all))
	}
	if all[0] != replacementX || all[1] != threads {
		t.Fatalf("All() order/elements = %v, want [%v, %v]", all, replacementX, threads)
	}

	// Mutating returned slice must not affect registry state.
	all[0] = nil
	allAgain := reg.All()
	if allAgain[0] != replacementX {
		t.Fatalf("mutating All() slice corrupted registry")
	}
}

func TestChallengeConstants(t *testing.T) {
	if adapters.ChallengeNone != "" {
		t.Fatalf("ChallengeNone = %q, want empty", adapters.ChallengeNone)
	}
	if adapters.ChallengeLogin != model.StatusNeedsLogin {
		t.Fatalf("ChallengeLogin = %q, want %q", adapters.ChallengeLogin, model.StatusNeedsLogin)
	}
	if adapters.ChallengeRateLimited != model.StatusRateLimited {
		t.Fatalf("ChallengeRateLimited = %q, want %q", adapters.ChallengeRateLimited, model.StatusRateLimited)
	}
}
