package version

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionMatchesVERSIONFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	want := strings.TrimSpace(string(raw))
	if Version != want {
		t.Fatalf("Version = %q, want %q from VERSION file", Version, want)
	}
}

func TestFormat(t *testing.T) {
	cases := []struct {
		name   string
		ver    string
		commit string
		want   string
	}{
		{name: "version only", ver: "2026.12.09", commit: "", want: "v2026.12.09"},
		{name: "already prefixed", ver: "v2026.12.09", commit: "", want: "v2026.12.09"},
		{name: "version and commit", ver: "2026.12.09", commit: "abc1234", want: "v2026.12.09 (abc1234)"},
		{name: "empty version", ver: "", commit: "", want: "vdev"},
		{name: "empty version with commit", ver: "  ", commit: "abc1234", want: "vdev (abc1234)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Format(tc.ver, tc.commit); got != tc.want {
				t.Fatalf("Format(%q, %q) = %q, want %q", tc.ver, tc.commit, got, tc.want)
			}
		})
	}
}

func TestString(t *testing.T) {
	origVer, origCommit := Version, Commit
	t.Cleanup(func() {
		Version, Commit = origVer, origCommit
	})

	Version = "2026.12.09"
	Commit = "deadbee"
	if got, want := String(), "v2026.12.09 (deadbee)"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
