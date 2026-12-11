package cli_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/cli"
	"github.com/magraef/kiln/internal/version"
)

func TestCLI_VersionCommandAndFlag(t *testing.T) {
	origVer, origCommit, origDate := version.Version, version.Commit, version.Date
	t.Cleanup(func() {
		version.Version = origVer
		version.Commit = origCommit
		version.Date = origDate
	})

	version.Version = "v0.1.0"
	version.Commit = "deadbeef"
	version.Date = "2026-12-11T21:00:00Z"

	t.Run("text subcommand", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCommand(cli.WithOutput(&out, &errOut))
		cmd.SetArgs([]string{"version"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("version failed: %v", err)
		}
		if !strings.Contains(out.String(), "kiln v0.1.0 (commit deadbeef, built 2026-12-11T21:00:00Z") {
			t.Errorf("unexpected version text output: %q", out.String())
		}
	})

	t.Run("json subcommand", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCommand(cli.WithOutput(&out, &errOut))
		cmd.SetArgs([]string{"version", "--output", "json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("version --output json failed: %v", err)
		}
		var got version.Info
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshaling json version: %v\nraw:\n%s", err, out.String())
		}
		if got.Version != "v0.1.0" || got.Commit != "deadbeef" {
			t.Errorf("unexpected json version info: %+v", got)
		}
	})

	t.Run("root --version flag", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCommand(cli.WithOutput(&out, &errOut))
		cmd.SetArgs([]string{"--version"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--version failed: %v", err)
		}
		if !strings.Contains(out.String(), "v0.1.0") {
			t.Errorf("expected v0.1.0 in --version output, got: %q", out.String())
		}
	})
}
