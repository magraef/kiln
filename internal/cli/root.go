// Package cli implements the Cobra command hierarchy for the `kiln` CLI binary.
package cli

import (
	"io"

	"github.com/magraef/kiln/internal/importer/helm"
	"github.com/spf13/cobra"
)

// RootOption customizes the root CLI command for testing or custom wiring.
type RootOption func(*rootConfig)

type rootConfig struct {
	helmAdapter *helm.Adapter
	out         io.Writer
	errOut      io.Writer
}

// WithHelmAdapter injects a custom Helm import Adapter (for example with a test HTTP fetcher).
func WithHelmAdapter(adapter *helm.Adapter) RootOption {
	return func(cfg *rootConfig) {
		if adapter != nil {
			cfg.helmAdapter = adapter
		}
	}
}

// WithOutput overrides stdout and stderr writers on the root Cobra command.
func WithOutput(out, errOut io.Writer) RootOption {
	return func(cfg *rootConfig) {
		if out != nil {
			cfg.out = out
		}
		if errOut != nil {
			cfg.errOut = errOut
		}
	}
}

// NewRootCommand constructs the top-level `kiln` Cobra command.
func NewRootCommand(opts ...RootOption) *cobra.Command {
	cfg := &rootConfig{
		helmAdapter: helm.New(),
	}
	for _, opt := range opts {
		opt(cfg)
	}

	rootCmd := &cobra.Command{
		Use:           "kiln",
		Short:         "Kpt-native package execution and import CLI",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	if cfg.out != nil {
		rootCmd.SetOut(cfg.out)
	}
	if cfg.errOut != nil {
		rootCmd.SetErr(cfg.errOut)
	}

	rootCmd.AddCommand(newImportCommand(cfg.helmAdapter))
	return rootCmd
}
