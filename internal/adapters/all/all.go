package all

import (
	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/adapters/linkedin"
	"github.com/obra/feedback/internal/adapters/threads"
	"github.com/obra/feedback/internal/adapters/x"
)

// NewDefaultRegistry returns a Registry populated with all v1 platform adapters.
func NewDefaultRegistry() *adapters.Registry {
	return adapters.NewRegistry(
		x.New(),
		threads.New(),
		linkedin.New(),
	)
}
