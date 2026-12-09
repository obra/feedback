package version

import (
	"fmt"
	"strings"
)

// Version and Commit may be overridden at link time via -ldflags.
var (
	Version = "2026.12.09"
	Commit  = ""
)

// Format formats a release version and optional commit hash for display.
func Format(ver, commit string) string {
	ver = strings.TrimSpace(ver)
	commit = strings.TrimSpace(commit)

	var base string
	switch {
	case ver == "":
		base = "vdev"
	case strings.HasPrefix(ver, "v"):
		base = ver
	default:
		base = "v" + ver
	}

	if commit != "" {
		return fmt.Sprintf("%s (%s)", base, commit)
	}
	return base
}

// String returns the formatted build version string.
func String() string {
	return Format(Version, Commit)
}
