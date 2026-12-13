package cli

import (
	"fmt"

	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/spf13/cobra"
)

func newRenderCommand(runner *pipeline.Runner, decrypterFactory DecrypterFactory) *cobra.Command {
	var (
		isIncludeLocalConfig bool
		isDecrypt            bool
		sopsAgeKeyFile       string
		ovFlags              overrideFlags
		wFlags               wasmFlags
	)

	cmd := &cobra.Command{
		Use:   "render <pkg-dir>",
		Short: "Evaluate a Kpt package pipeline in memory and emit rendered KRM YAML",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkg, err := pkgmodel.LoadPackage(args[0])
			if err != nil {
				return err
			}

			overrides, err := ovFlags.build(pkg)
			if err != nil {
				return err
			}

			var dec secrets.Decrypter
			if isDecrypt && packageHasEncryptedLocalConfig(pkg) {
				dec, err = resolveDecrypter(decrypterFactory, sopsAgeKeyFile)
				if err != nil {
					return err
				}
			}

			wasmResolver, wasmCleanup, err := wFlags.buildResolver(cmd.Context())
			if err != nil {
				return err
			}
			defer wasmCleanup()

			res, err := runner.Run(cmd.Context(), pkg, pipeline.RunOptions{
				Overrides: overrides,
				Decrypter: dec,
				Resolver:  wasmResolver,
			})
			if err != nil {
				return err
			}

			nodes := res.Items
			if !isIncludeLocalConfig {
				nodes = pkgmodel.StripLocalConfig(nodes)
			}

			if isDecrypt && secrets.HasEncryptedNodes(nodes) {
				if dec == nil {
					dec, err = resolveDecrypter(decrypterFactory, sopsAgeKeyFile)
					if err != nil {
						return err
					}
				}
				decrypted, cleanup, err := secrets.DecryptNodes(cmd.Context(), dec, nodes)
				if err != nil {
					return err
				}
				defer cleanup()
				nodes = decrypted
			}

			rendered, err := pkgmodel.FormatResources(nodes)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), string(rendered))
			return err
		},
	}

	ovFlags.bind(cmd.Flags())
	wFlags.bind(cmd.Flags())
	cmd.Flags().BoolVar(
		&isIncludeLocalConfig,
		"include-local-config",
		false,
		"Include resources annotated with config.kubernetes.io/local-config: true",
	)
	cmd.Flags().BoolVar(
		&isDecrypt,
		"decrypt",
		false,
		"Decrypt SOPS-encrypted resources in memory when writing to stdout (off by default)",
	)
	cmd.Flags().StringVar(
		&sopsAgeKeyFile,
		"sops-age-key-file",
		"",
		"Path to local SOPS age private key file (overrides SOPS_AGE_KEY_FILE and ~/.kiln/config.yaml)",
	)
	return cmd
}
