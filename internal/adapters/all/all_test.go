package all_test

import (
	"testing"

	"github.com/obra/feedback/internal/adapters/all"
	"github.com/obra/feedback/internal/model"
)

func TestNewDefaultRegistry(t *testing.T) {
	reg := all.NewDefaultRegistry()
	if reg == nil {
		t.Fatalf("NewDefaultRegistry() returned nil")
	}

	got := reg.All()
	if len(got) != 3 {
		t.Fatalf("len(All()) = %d, want 3", len(got))
	}

	wantOrder := []string{model.PlatformX, model.PlatformThreads, model.PlatformLinkedIn}
	for i, want := range wantOrder {
		if got[i].Platform() != want {
			t.Errorf("All()[%d].Platform() = %q, want %q", i, got[i].Platform(), want)
		}
		a, ok := reg.Get(want)
		if !ok || a.Platform() != want {
			t.Errorf("Get(%q) = (%v, %v), want registered adapter", want, a, ok)
		}
	}
}
