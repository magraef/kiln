// Package version exposes build-time version, commit, and platform metadata
// injected via Go linker flags (`-ldflags`) with runtime/debug fallbacks.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Build-time variables overridden via `-ldflags "-X github.com/magraef/kiln/internal/version.<Var>=..."`.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// Info describes the compiled binary version and build provenance.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"goVersion"`
	Platform  string `json:"platform"`
}

// Current returns the resolved build Info for the running binary.
func Current() Info {
	ver := strings.TrimSpace(Version)
	commit := strings.TrimSpace(Commit)
	date := strings.TrimSpace(Date)

	if bi, ok := debug.ReadBuildInfo(); ok && bi != nil {
		if (ver == "" || ver == "dev") && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			ver = bi.Main.Version
		}
		var isDirty bool
		for _, setting := range bi.Settings {
			switch setting.Key {
			case "vcs.revision":
				if commit == "" || commit == "none" {
					commit = shortCommit(setting.Value)
				}
			case "vcs.time":
				if date == "" || date == "unknown" {
					date = setting.Value
				}
			case "vcs.modified":
				if setting.Value == "true" {
					isDirty = true
				}
			}
		}
		if isDirty && commit != "" && commit != "none" && !strings.HasSuffix(commit, "-dirty") {
			commit += "-dirty"
		}
	}

	if ver == "" {
		ver = "dev"
	}
	if commit == "" {
		commit = "none"
	}
	if date == "" {
		date = "unknown"
	}

	return Info{
		Version:   ver,
		Commit:    commit,
		Date:      date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// Short returns a concise single-line version string suitable for `--version` flags.
func (i Info) Short() string {
	return fmt.Sprintf("%s (commit %s, built %s)", i.Version, i.Commit, i.Date)
}

// Format returns a human-readable version summary prefixed with binaryName.
func (i Info) Format(binaryName string) string {
	return fmt.Sprintf(
		"%s %s (commit %s, built %s, %s %s)",
		binaryName,
		i.Version,
		i.Commit,
		i.Date,
		i.GoVersion,
		i.Platform,
	)
}

func shortCommit(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
