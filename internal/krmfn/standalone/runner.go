// Package standalone wraps in-process KRM ResourceListProcessors as Kpt-compliant
// standalone container CLI binaries that read and write ResourceList YAML via stdin/stdout.
package standalone

import (
	"fmt"

	"github.com/spf13/cobra"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/fn/framework/command"
)

// Wrap adapts a Kiln ResourceListProcessor for standalone KRM function execution.
//
// In-process Kiln processors append diagnostic entries to rl.Results and return nil
// so pipeline.Runner can inspect all results. When executed as a standalone OCI KRM
// function (for example by `kpt fn render`), framework.Execute writes the ResourceList
// (including rl.Results) to stdout before returning the processor error. Returning
// rl.Results when any Error-severity result is present ensures structured results are
// emitted on stdout AND the container exits non-zero per the KRM Functions Specification.
func Wrap(p framework.ResourceListProcessor) framework.ResourceListProcessorFunc {
	return framework.ResourceListProcessorFunc(func(rl *framework.ResourceList) error {
		if p == nil {
			return fmt.Errorf("standalone: nil resource list processor")
		}
		if err := p.Process(rl); err != nil {
			return err
		}
		if rl != nil && rl.Results.ExitCode() != 0 {
			return rl.Results
		}
		return nil
	})
}

// NewCommand constructs a KRM-compliant cobra.Command for a standalone Kiln function binary.
func NewCommand(name, short string, p framework.ResourceListProcessor) *cobra.Command {
	cmd := command.Build(Wrap(p), command.StandaloneDisabled, false)
	cmd.Use = name
	cmd.Short = short
	return cmd
}

// Run executes the standalone KRM function command and returns the process exit code.
func Run(name, short string, p framework.ResourceListProcessor) int {
	if err := NewCommand(name, short, p).Execute(); err != nil {
		return 1
	}
	return 0
}
