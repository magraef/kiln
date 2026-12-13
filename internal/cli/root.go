// Package cli implements the Cobra command hierarchy for the `kiln` CLI binary.
package cli

import (
	"io"

	"github.com/magraef/kiln/internal/importer/helm"
	kptimporter "github.com/magraef/kiln/internal/importer/kpt"
	"github.com/magraef/kiln/internal/importer/kustomize"
	yamlimporter "github.com/magraef/kiln/internal/importer/yaml"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/version"
	"github.com/spf13/cobra"
)

// RootOption customizes the root CLI command for testing or custom wiring.
type RootOption func(*rootConfig)

type rootConfig struct {
	helmAdapter        *helm.Adapter
	kustomizeAdapter   *kustomize.Adapter
	yamlAdapter        *yamlimporter.Adapter
	kptAdapter         *kptimporter.Adapter
	runner             *pipeline.Runner
	applyClientFactory ApplyClientFactory
	decrypterFactory   DecrypterFactory
	out                io.Writer
	errOut             io.Writer
}

// WithHelmAdapter injects a custom Helm import Adapter (for example with a test HTTP fetcher).
func WithHelmAdapter(adapter *helm.Adapter) RootOption {
	return func(cfg *rootConfig) {
		if adapter != nil {
			cfg.helmAdapter = adapter
		}
	}
}

// WithKustomizeAdapter injects a custom Kustomize import Adapter.
func WithKustomizeAdapter(adapter *kustomize.Adapter) RootOption {
	return func(cfg *rootConfig) {
		if adapter != nil {
			cfg.kustomizeAdapter = adapter
		}
	}
}

// WithYAMLAdapter injects a custom plain YAML import Adapter (for example with a test HTTP client).
func WithYAMLAdapter(adapter *yamlimporter.Adapter) RootOption {
	return func(cfg *rootConfig) {
		if adapter != nil {
			cfg.yamlAdapter = adapter
		}
	}
}

// WithPipelineRunner injects a custom Kptfile pipeline Runner.
func WithPipelineRunner(runner *pipeline.Runner) RootOption {
	return func(cfg *rootConfig) {
		if runner != nil {
			cfg.runner = runner
		}
	}
}

// WithApplyClientFactory overrides Kubernetes client creation for diff/apply/destroy commands.
func WithApplyClientFactory(factory ApplyClientFactory) RootOption {
	return func(cfg *rootConfig) {
		if factory != nil {
			cfg.applyClientFactory = factory
		}
	}
}

// WithDecrypterFactory overrides SOPS decrypter construction for render/diff/apply commands.
func WithDecrypterFactory(factory DecrypterFactory) RootOption {
	return func(cfg *rootConfig) {
		if factory != nil {
			cfg.decrypterFactory = factory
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
		helmAdapter:        helm.New(),
		kustomizeAdapter:   kustomize.New(),
		yamlAdapter:        yamlimporter.New(),
		kptAdapter:         kptimporter.New(),
		runner:             pipeline.New(),
		applyClientFactory: defaultApplyClientFactory,
		decrypterFactory:   defaultDecrypterFactory,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	rootCmd := &cobra.Command{
		Use:           "kiln",
		Short:         "Kpt-native package execution and import CLI",
		Version:       version.Current().Short(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	if cfg.out != nil {
		rootCmd.SetOut(cfg.out)
	}
	if cfg.errOut != nil {
		rootCmd.SetErr(cfg.errOut)
	}

	rootCmd.AddCommand(
		newImportCommand(cfg.helmAdapter, cfg.kustomizeAdapter, cfg.yamlAdapter, cfg.kptAdapter),
		newFeatureCommand(),
		newFnCommand(),
		newRenderCommand(cfg.runner, cfg.decrypterFactory),
		newValidateCommand(cfg.runner),
		newDiffCommand(cfg.runner, cfg.applyClientFactory, cfg.decrypterFactory),
		newApplyCommand(cfg.runner, cfg.applyClientFactory, cfg.decrypterFactory),
		newDestroyCommand(cfg.applyClientFactory),
		newRolloutCommand(cfg.applyClientFactory),
		newPkgCommand(),
		newBootstrapCommand(cfg.runner, cfg.applyClientFactory),
		newSecretCommand(cfg.applyClientFactory),
		newVersionCommand(),
	)
	return rootCmd
}
