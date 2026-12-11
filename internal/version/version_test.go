package version_test

import (
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/version"
)

func TestCurrentAndFormatting(t *testing.T) {
	origVer, origCommit, origDate := version.Version, version.Commit, version.Date
	t.Cleanup(func() {
		version.Version = origVer
		version.Commit = origCommit
		version.Date = origDate
	})

	version.Version = "v0.1.0"
	version.Commit = "abc1234"
	version.Date = "2026-12-11T20:00:00Z"

	info := version.Current()
	if info.Version != "v0.1.0" {
		t.Errorf("expected version v0.1.0, got %q", info.Version)
	}
	if info.Commit != "abc1234" {
		t.Errorf("expected commit abc1234, got %q", info.Commit)
	}
	if info.Date != "2026-12-11T20:00:00Z" {
		t.Errorf("expected date 2026-12-11T20:00:00Z, got %q", info.Date)
	}
	if info.GoVersion == "" || info.Platform == "" {
		t.Errorf("expected non-empty GoVersion and Platform, got %+v", info)
	}

	short := info.Short()
	if short != "v0.1.0 (commit abc1234, built 2026-12-11T20:00:00Z)" {
		t.Errorf("unexpected Short(): %q", short)
	}

	formatted := info.Format("kiln")
	if !strings.HasPrefix(formatted, "kiln v0.1.0 (commit abc1234, built 2026-12-11T20:00:00Z, ") {
		t.Errorf("unexpected Format(): %q", formatted)
	}
}
