package cli

import (
	"fmt"
	"path/filepath"

	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/oci"
	"github.com/spf13/cobra"
)

func newPkgCommand() *cobra.Command {
	pkgCmd := &cobra.Command{
		Use:   "pkg",
		Short: "Publish and pull immutable Kpt packages via OCI registries",
	}

	pkgCmd.AddCommand(
		newPkgPushCommand(),
		newPkgPullCommand(),
	)
	return pkgCmd
}

func newPkgPushCommand() *cobra.Command {
	var (
		revision string
		insecure bool
		username string
		password string
		token    string
	)

	cmd := &cobra.Command{
		Use:   "push <pkg-dir> <oci://registry/repo:tag>",
		Short: "Pack a Kpt package directory deterministically and push it to an OCI registry",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkgDir := args[0]
			rawRef := args[1]

			// Verify the directory is a valid Kpt package before publishing.
			pkg, err := pkgmodel.LoadPackage(pkgDir)
			if err != nil {
				return fmt.Errorf("loading package before push: %w", err)
			}
			pkgName := pkg.Kptfile.Metadata.Name
			if pkgName == "" {
				pkgName = filepath.Base(pkgDir)
			}

			if username == "" && password == "" && token == "" {
				if cfg, cfgErr := config.Load(); cfgErr == nil {
					if parsedRef, refErr := oci.ParseReference(rawRef); refErr == nil {
						username, password, token = oci.ResolveLocalCredentials(cmd.Context(), parsedRef.Registry, cfg.ResolveDockerConfigPath())
					}
				}
			}

			client := oci.NewClient(oci.ClientOptions{
				PlainHTTP: insecure,
				Username:  username,
				Password:  password,
				Token:     token,
			})
			res, err := client.Push(cmd.Context(), pkgDir, rawRef, oci.PushOptions{
				PackageName: pkgName,
				Revision:    revision,
			})
			if err != nil {
				return err
			}

			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"pushed %s\ndigest: %s\nlayer:  %s\nsize:   %d bytes\n",
				res.Reference,
				res.Digest,
				res.LayerDigest,
				res.Size,
			)
			return err
		},
	}

	cmd.Flags().StringVar(&revision, "revision", "", "Source revision annotation (org.opencontainers.image.revision)")
	cmd.Flags().BoolVar(&insecure, "insecure", false, "Allow plain HTTP connections to the OCI registry")
	cmd.Flags().StringVar(&username, "username", "", "Registry username")
	cmd.Flags().StringVar(&password, "password", "", "Registry password")
	cmd.Flags().StringVar(&token, "token", "", "Registry bearer access token")
	return cmd
}

func newPkgPullCommand() *cobra.Command {
	var (
		outDir   string
		semver   string
		insecure bool
		username string
		password string
		token    string
	)

	cmd := &cobra.Command{
		Use:   "pull <oci://registry/repo[:tag|@digest]>",
		Short: "Pull and verify a Kiln Kpt package from an OCI registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rawRef := args[0]
			if outDir == "" {
				return fmt.Errorf("--output (-o) directory is required")
			}

			if username == "" && password == "" && token == "" {
				if cfg, cfgErr := config.Load(); cfgErr == nil {
					if parsedRef, refErr := oci.ParseReference(rawRef); refErr == nil {
						username, password, token = oci.ResolveLocalCredentials(cmd.Context(), parsedRef.Registry, cfg.ResolveDockerConfigPath())
					}
				}
			}

			client := oci.NewClient(oci.ClientOptions{
				PlainHTTP: insecure,
				Username:  username,
				Password:  password,
				Token:     token,
			})
			if semver != "" {
				tag, err := client.ResolveSemverTag(cmd.Context(), rawRef, semver)
				if err != nil {
					return err
				}
				rawRef = rawRef + ":" + tag
			}
			res, err := client.Pull(cmd.Context(), rawRef)
			if err != nil {
				return err
			}
			if err := oci.UnpackToDir(res.TarGz, outDir, 0); err != nil {
				return err
			}

			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"pulled %s into %s (%d bytes)\n",
				res.Digest,
				outDir,
				res.Size,
			)
			return err
		},
	}

	cmd.Flags().StringVarP(&outDir, "output", "o", "", "Destination directory for the extracted Kpt package (required)")
	cmd.Flags().StringVar(&semver, "semver", "", "Optional semver range constraint (e.g. ^1.0.0) resolved from repository tags")
	cmd.Flags().BoolVar(&insecure, "insecure", false, "Allow plain HTTP connections to the OCI registry")
	cmd.Flags().StringVar(&username, "username", "", "Registry username")
	cmd.Flags().StringVar(&password, "password", "", "Registry password")
	cmd.Flags().StringVar(&token, "token", "", "Registry bearer access token")
	return cmd
}
