package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/source/oci"
	"github.com/spf13/cobra"
)

func newFnCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fn",
		Short: "Author, build, and publish custom WASI (wasm32-wasip1) KRM functions",
	}
	cmd.AddCommand(
		newFnInitCommand(),
		newFnBuildCommand(),
		newFnPushCommand(),
	)
	return cmd
}

func newFnInitCommand() *cobra.Command {
	var (
		fnName string
		modURI string
	)

	cmd := &cobra.Command{
		Use:   "init <dir>",
		Short: "Scaffold a Go wasip1 KRM function project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := strings.TrimSpace(args[0])
			if dir == "" {
				return fmt.Errorf("target directory is required")
			}
			if strings.TrimSpace(fnName) == "" {
				fnName = filepath.Base(dir)
			}
			if strings.TrimSpace(modURI) == "" {
				modURI = "example.com/kiln-fn/" + fnName
			}

			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("creating directory %q: %w", dir, err)
			}

			files := map[string]string{
				"go.mod":    renderFnGoMod(modURI),
				"main.go":   renderFnMainGo(fnName),
				"README.md": renderFnReadme(fnName),
			}
			for rel, content := range files {
				dest := filepath.Join(dir, rel)
				if _, err := os.Stat(dest); err == nil {
					return fmt.Errorf("file %q already exists (refusing to overwrite)", dest)
				}
				if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
					return fmt.Errorf("writing %q: %w", dest, err)
				}
			}

			_, err := fmt.Fprintf(
				cmd.OutOrStdout(),
				"Initialized Go wasip1 KRM function %q in %s\nNext steps:\n  cd %s && go mod tidy\n  kiln fn build . -o dist/%s.wasm\n",
				fnName, dir, dir, fnName,
			)
			return err
		},
	}

	cmd.Flags().StringVar(&fnName, "name", "", "Logical function name (defaults to directory basename)")
	cmd.Flags().StringVar(&modURI, "module", "", "Go module path (defaults to example.com/kiln-fn/<name>)")
	return cmd
}

func newFnBuildCommand() *cobra.Command {
	var outputPath string

	cmd := &cobra.Command{
		Use:   "build [dir]",
		Short: "Compile a Go KRM function project to a wasm32-wasip1 binary",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
				dir = args[0]
			}
			absDir, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			out := strings.TrimSpace(outputPath)
			if out == "" {
				out = filepath.Join(absDir, "dist", filepath.Base(absDir)+".wasm")
			} else if !filepath.IsAbs(out) {
				out, err = filepath.Abs(out)
				if err != nil {
					return err
				}
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return fmt.Errorf("creating output directory: %w", err)
			}

			goBin, err := exec.LookPath("go")
			if err != nil {
				return fmt.Errorf("go toolchain not found in PATH: %w", err)
			}

			buildCmd := exec.CommandContext(
				cmd.Context(),
				goBin,
				"build",
				"-trimpath",
				"-ldflags=-s -w",
				"-o", out,
				".",
			)
			buildCmd.Dir = absDir
			buildCmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
			buildCmd.Stdout = cmd.ErrOrStderr()
			buildCmd.Stderr = cmd.ErrOrStderr()
			if err := buildCmd.Run(); err != nil {
				return fmt.Errorf("building wasip1 function in %q: %w", absDir, err)
			}

			info, err := os.Stat(out)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Built WASI KRM function %s (%d bytes)\n", out, info.Size())
			return err
		},
	}

	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Output .wasm file path (defaults to <dir>/dist/<name>.wasm)")
	return cmd
}

func newFnPushCommand() *cobra.Command {
	var (
		fnName      string
		revision    string
		useGzip     bool
		insecure    bool
		username    string
		passwordEnv string
		tokenEnv    string
	)

	cmd := &cobra.Command{
		Use:   "push <wasm-file> <oci-ref>",
		Short: "Push a compiled .wasm KRM function as an OCI artifact and print its pinned @sha256 digest",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			wasmPath := strings.TrimSpace(args[0])
			ociRef := strings.TrimSpace(args[1])

			wasmBytes, err := os.ReadFile(wasmPath)
			if err != nil {
				return fmt.Errorf("reading wasm file %q: %w", wasmPath, err)
			}

			user := strings.TrimSpace(username)
			var password, token string
			if strings.TrimSpace(passwordEnv) != "" {
				password = strings.TrimSpace(os.Getenv(strings.TrimSpace(passwordEnv)))
			}
			if strings.TrimSpace(tokenEnv) != "" {
				token = strings.TrimSpace(os.Getenv(strings.TrimSpace(tokenEnv)))
			}
			if user == "" && password == "" && token == "" {
				if cfg, cfgErr := config.Load(); cfgErr == nil {
					if parsedRef, refErr := oci.ParseReference(ociRef); refErr == nil {
						user, password, token = oci.ResolveLocalCredentials(cmd.Context(), parsedRef.Registry, cfg.ResolveDockerConfigPath())
					}
				}
			}

			client := oci.NewClient(oci.ClientOptions{
				PlainHTTP: insecure,
				Username:  user,
				Password:  password,
				Token:     token,
			})

			name := strings.TrimSpace(fnName)
			if name == "" {
				name = strings.TrimSuffix(filepath.Base(wasmPath), filepath.Ext(wasmPath))
			}

			res, err := client.PushWasm(cmd.Context(), wasmBytes, ociRef, oci.PushWasmOptions{
				Name:     name,
				Revision: strings.TrimSpace(revision),
				Gzip:     useGzip,
			})
			if err != nil {
				return err
			}

			ref, _ := oci.ParseReference(ociRef)
			pinned := fmt.Sprintf("%s/%s@%s", ref.Registry, ref.Repository, res.Digest)
			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"Pushed WASM KRM function %s\n  Digest: %s\n  Pinned: %s\n  Size:   %d bytes\n",
				res.Reference, res.Digest, pinned, res.Size,
			)
			return err
		},
	}

	cmd.Flags().StringVar(&fnName, "name", "", "Function name annotation (defaults to wasm filename)")
	cmd.Flags().StringVar(&revision, "revision", "", "Optional source Git revision annotation")
	cmd.Flags().BoolVar(&useGzip, "gzip", true, "Gzip-compress the WASM layer before pushing")
	cmd.Flags().BoolVar(&insecure, "insecure", false, "Allow plain HTTP OCI registry connections")
	cmd.Flags().StringVar(&username, "username", "", "Optional OCI registry username")
	cmd.Flags().StringVar(&passwordEnv, "password-env", "", "Optional environment variable containing OCI registry password")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "Optional environment variable containing OCI registry bearer token")
	return cmd
}

func renderFnGoMod(modURI string) string {
	return fmt.Sprintf(`module %s

go 1.24

require sigs.k8s.io/kustomize/kyaml v0.21.1
`, modURI)
}

func renderFnMainGo(fnName string) string {
	return fmt.Sprintf(`// Custom WASI (wasm32-wasip1) KRM function %q.
// Reads a KRM ResourceList YAML from stdin and writes the mutated ResourceList to stdout.
package main

import (
	"fmt"
	"os"

	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/fn/framework/command"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type fnConfig struct {
	Data map[string]string `+"`yaml:\"data\"`"+`
}

func main() {
	var cfg fnConfig
	p := framework.SimpleProcessor{
		Config: &cfg,
		Filter: kio.FilterFunc(func(items []*yaml.RNode) ([]*yaml.RNode, error) {
			labelKey := cfg.Data["labelKey"]
			if labelKey == "" {
				labelKey = "org.example/%s"
			}
			labelVal := cfg.Data["labelValue"]
			if labelVal == "" {
				labelVal = "enabled"
			}
			for _, item := range items {
				if item == nil {
					continue
				}
				if item.GetAnnotations()["config.kubernetes.io/local-config"] == "true" {
					continue
				}
				if err := item.PipeE(yaml.SetLabel(labelKey, labelVal)); err != nil {
					return nil, fmt.Errorf("setting label on %%s/%%s: %%w", item.GetKind(), item.GetName(), err)
				}
			}
			return items, nil
		}),
	}
	cmd := command.Build(p, command.StandaloneDisabled, false)
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}
`, fnName, fnName)
}

func renderFnReadme(fnName string) string {
	return fmt.Sprintf(`# %s (Kiln WASI KRM Function)

Build to WebAssembly (`+"`wasm32-wasip1`"+`):

`+"```bash"+`
go mod tidy
kiln fn build . -o dist/%s.wasm
`+"```"+`

Test locally against a Kpt package without pushing to an OCI registry:

`+"```bash"+`
kiln render ./my-package --wasm-map ghcr.io/my-org/kiln-fn/%s:v0.1.0=./dist/%s.wasm
`+"```"+`

Push to an OCI registry and pin by digest in `+"`Kptfile`"+`:

`+"```bash"+`
kiln fn push ./dist/%s.wasm ghcr.io/my-org/kiln-fn/%s:v0.1.0
`+"```"+`
`, fnName, fnName, fnName, fnName, fnName, fnName)
}
