package adapters

import (
	"strings"

	"github.com/obra/feedback/internal/model"
)

// ChallengeKind classifies a platform block, login wall, or rate limit detected during capture.
type ChallengeKind string

const (
	ChallengeNone        ChallengeKind = ""
	ChallengeLogin       ChallengeKind = "needs_login"
	ChallengeRateLimited ChallengeKind = "rate_limited"
)

// ParseResult holds parsed posts and any challenge encountered in an API or SSR payload.
type ParseResult struct {
	Posts     []model.CapturedPost
	Challenge ChallengeKind
	Reason    string
}

// Adapter defines the platform-specific capture, parsing, and challenge detection contract.
type Adapter interface {
	Platform() string
	SourceKinds() []string
	LoginURL() string
	TargetURL(src model.Source) (string, error)
	MatchResponse(reqURL, mimeType string, status int) bool
	NeedsSSRData() bool
	PreScrollJS(src model.Source) string
	ParseResponse(src model.Source, reqURL string, body []byte) (ParseResult, error)
	ParseSSRBlob(src model.Source, blob []byte) (ParseResult, error)
	DetectChallenge(pageURL, title, bodySnippet string) (ChallengeKind, string)
	DOMFallbackJS(src model.Source) string
	ParseDOMFallback(src model.Source, rawJSON []byte) ([]model.CapturedPost, error)
}

// Registry stores registered platform adapters keyed by normalized platform name.
type Registry struct {
	byPlatform map[string]Adapter
	order      []string
}

// NewRegistry constructs a Registry containing the supplied adapters in order.
func NewRegistry(adapters ...Adapter) *Registry {
	r := &Registry{
		byPlatform: make(map[string]Adapter, len(adapters)),
	}
	for _, a := range adapters {
		if a == nil {
			continue
		}
		key := normalizePlatform(a.Platform())
		if key == "" {
			continue
		}
		if _, exists := r.byPlatform[key]; !exists {
			r.order = append(r.order, key)
		}
		r.byPlatform[key] = a
	}
	return r
}

// Get returns the adapter registered for platform.
func (r *Registry) Get(platform string) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	a, ok := r.byPlatform[normalizePlatform(platform)]
	return a, ok
}

// All returns all registered adapters in registration order.
func (r *Registry) All() []Adapter {
	if r == nil || len(r.order) == 0 {
		return nil
	}
	out := make([]Adapter, 0, len(r.order))
	for _, key := range r.order {
		if a, ok := r.byPlatform[key]; ok {
			out = append(out, a)
		}
	}
	return out
}

func normalizePlatform(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}
