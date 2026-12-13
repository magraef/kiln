package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/spf13/cobra"
)

// ExitCodeError carries a non-zero process exit code (for example exit code 2 for `kiln diff --exit-code`).
type ExitCodeError struct {
	Code    int
	Message string
}

// Error implements the error interface.
func (e *ExitCodeError) Error() string {
	return e.Message
}

// ApplyClientFactory constructs a Kubernetes apply.Client from kubeconfig and context flags.
type ApplyClientFactory func(kubeconfig, kubeContext string) (*apply.Client, error)

// DecrypterFactory constructs a secrets.Decrypter on demand when SOPS-encrypted resources are present.
type DecrypterFactory func() (secrets.Decrypter, error)

func defaultApplyClientFactory(kubeconfig, kubeContext string) (*apply.Client, error) {
	return apply.NewClientFromKubeconfig(kubeconfig, kubeContext)
}

func defaultDecrypterFactory() (secrets.Decrypter, error) {
	if strings.TrimSpace(os.Getenv("SOPS_AGE_KEY")) != "" || strings.TrimSpace(os.Getenv("SOPS_AGE_KEY_FILE")) != "" {
		return sops.NewAgeDecrypterFromEnv()
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if keyFile := cfg.ResolveSOPSAgeKeyFile(""); keyFile != "" {
		return sops.NewAgeDecrypterFromFile(keyFile)
	}
	return sops.NewAgeDecrypterFromEnv()
}

func resolveDecrypter(decrypterFactory DecrypterFactory, ageKeyFileFlag string) (secrets.Decrypter, error) {
	if trimmed := strings.TrimSpace(ageKeyFileFlag); trimmed != "" {
		expanded, err := config.ExpandHome(trimmed)
		if err != nil {
			return nil, err
		}
		return sops.NewAgeDecrypterFromFile(expanded)
	}
	return decrypterFactory()
}

func newDiffCommand(
	runner *pipeline.Runner,
	clientFactory ApplyClientFactory,
	decrypterFactory DecrypterFactory,
) *cobra.Command {
	var (
		namespace      string
		kubeContext    string
		kubeconfig     string
		sopsAgeKeyFile string
		isPrune        bool
		isForce        bool
		isExitCode     bool
		ovFlags        overrideFlags
		wFlags         wasmFlags
	)

	cmd := &cobra.Command{
		Use:   "diff <pkg-dir>",
		Short: "Run a live Server-Side Apply dry-run diff against the target Kubernetes cluster",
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
			if packageHasEncryptedLocalConfig(pkg) {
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

			runRes, err := runner.Run(cmd.Context(), pkg, pipeline.RunOptions{
				Overrides: overrides,
				Decrypter: dec,
				Resolver:  wasmResolver,
			})
			if err != nil {
				return err
			}

			if dec == nil && secrets.HasEncryptedNodes(runRes.Items) {
				dec, err = resolveDecrypter(decrypterFactory, sopsAgeKeyFile)
				if err != nil {
					return err
				}
			}

			client, err := clientFactory(kubeconfig, kubeContext)
			if err != nil {
				return err
			}

			invNS, owner := resolvePackageIdentity(pkg, namespace)
			store := inventory.NewConfigMapStore(client.Dynamic, invNS, pkg.Kptfile.Metadata.Name, owner)

			engine := apply.NewEngine(client)
			report, err := engine.Diff(cmd.Context(), runRes.Items, apply.Options{
				Owner:            owner,
				DefaultNamespace: namespace,
				Force:            isForce,
				Prune:            isPrune,
				InventoryStore:   store,
				Decrypter:        dec,
			})
			if err != nil {
				return err
			}

			printDiffReport(cmd.OutOrStdout(), report)

			if isExitCode && report.HasChanges() {
				return &ExitCodeError{Code: 2}
			}
			return nil
		},
	}

	f := cmd.Flags()
	ovFlags.bind(f)
	wFlags.bind(f)
	f.StringVarP(&namespace, "namespace", "n", "", "Target namespace for inventory and un-namespaced resources")
	f.StringVar(&kubeContext, "context", "", "Kubeconfig context name")
	f.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	f.StringVar(&sopsAgeKeyFile, "sops-age-key-file", "", "Path to local SOPS age private key file (overrides SOPS_AGE_KEY_FILE and ~/.kiln/config.yaml)")
	f.BoolVar(&isPrune, "prune", true, "Include orphaned inventory resources that would be pruned")
	f.BoolVar(&isForce, "force", true, "Force ownership conflicts during SSA dry-run")
	f.BoolVar(&isExitCode, "exit-code", false, "Exit with code 2 when drift or changes are detected (0 when clean)")
	return cmd
}

func newApplyCommand(
	runner *pipeline.Runner,
	clientFactory ApplyClientFactory,
	decrypterFactory DecrypterFactory,
) *cobra.Command {
	var (
		namespace        string
		kubeContext      string
		kubeconfig       string
		sopsAgeKeyFile   string
		isPrune          bool
		isPruneCRDs      bool
		isPruneNamespace bool
		isWait           bool
		timeout          time.Duration
		isForce          bool
		isDryRun         bool
		ovFlags          overrideFlags
		wFlags           wasmFlags
	)

	cmd := &cobra.Command{
		Use:   "apply <pkg-dir>",
		Short: "Render a Kpt package pipeline and apply it to Kubernetes via ordered Server-Side Apply",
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
			if packageHasEncryptedLocalConfig(pkg) {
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

			runRes, err := runner.Run(cmd.Context(), pkg, pipeline.RunOptions{
				Overrides: overrides,
				Decrypter: dec,
				Resolver:  wasmResolver,
			})
			if err != nil {
				return err
			}

			if dec == nil && secrets.HasEncryptedNodes(runRes.Items) {
				dec, err = resolveDecrypter(decrypterFactory, sopsAgeKeyFile)
				if err != nil {
					return err
				}
			}

			client, err := clientFactory(kubeconfig, kubeContext)
			if err != nil {
				return err
			}

			invNS, owner := resolvePackageIdentity(pkg, namespace)
			store := inventory.NewConfigMapStore(client.Dynamic, invNS, pkg.Kptfile.Metadata.Name, owner)

			engine := apply.NewEngine(client)
			res, err := engine.Apply(cmd.Context(), runRes.Items, apply.Options{
				Owner:            owner,
				DefaultNamespace: namespace,
				Force:            isForce,
				DryRun:           isDryRun,
				Prune:            isPrune,
				PruneCRDs:        isPruneCRDs,
				PruneNamespaces:  isPruneNamespace,
				Wait:             isWait,
				Timeout:          timeout,
				InventoryStore:   store,
				Decrypter:        dec,
			})
			if err != nil {
				return err
			}

			printApplyResult(cmd.OutOrStdout(), pkg.Kptfile.Metadata.Name, res, isDryRun)
			return nil
		},
	}

	f := cmd.Flags()
	ovFlags.bind(f)
	wFlags.bind(f)
	f.StringVarP(&namespace, "namespace", "n", "", "Target namespace for inventory and un-namespaced resources")
	f.StringVar(&kubeContext, "context", "", "Kubeconfig context name")
	f.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	f.StringVar(&sopsAgeKeyFile, "sops-age-key-file", "", "Path to local SOPS age private key file (overrides SOPS_AGE_KEY_FILE and ~/.kiln/config.yaml)")
	f.BoolVar(&isPrune, "prune", true, "Prune orphaned resources removed from the package")
	f.BoolVar(&isPruneCRDs, "prune-crds", false, "Allow pruning orphaned CustomResourceDefinitions")
	f.BoolVar(&isPruneNamespace, "prune-namespaces", false, "Allow pruning orphaned Namespaces")
	f.BoolVar(&isWait, "wait", true, "Wait for each wave to reach healthy status before proceeding")
	f.DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum duration to wait for wave readiness")
	f.BoolVar(&isForce, "force", true, "Force SSA field ownership conflicts")
	f.BoolVar(&isDryRun, "dry-run", false, "Run Server-Side Apply in server dry-run mode without persisting changes")
	return cmd
}

func newDestroyCommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		namespace        string
		kubeContext      string
		kubeconfig       string
		isPruneCRDs      bool
		isPruneNamespace bool
		isDryRun         bool
	)

	cmd := &cobra.Command{
		Use:   "destroy <pkg-dir>",
		Short: "Prune all cluster resources tracked in a package's inventory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkg, err := pkgmodel.LoadPackage(args[0])
			if err != nil {
				return err
			}

			client, err := clientFactory(kubeconfig, kubeContext)
			if err != nil {
				return err
			}

			invNS, owner := resolvePackageIdentity(pkg, namespace)
			store := inventory.NewConfigMapStore(client.Dynamic, invNS, pkg.Kptfile.Metadata.Name, owner)

			engine := apply.NewEngine(client)
			res, err := engine.Destroy(cmd.Context(), apply.Options{
				Owner:           owner,
				PruneCRDs:       isPruneCRDs,
				PruneNamespaces: isPruneNamespace,
				DryRun:          isDryRun,
				InventoryStore:  store,
			})
			if err != nil {
				return err
			}

			verb := "Destroyed"
			if isDryRun {
				verb = "Dry-run destroy"
			}
			_, _ = fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s package %q (%d pruned, %d skipped)\n",
				verb,
				pkg.Kptfile.Metadata.Name,
				len(res.Pruned),
				len(res.Skipped),
			)
			for _, p := range res.Pruned {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  - pruned %s\n", p.IdentityKey())
			}
			for _, s := range res.Skipped {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  - skipped %s (%s)\n", s.Entry.IdentityKey(), s.Reason)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&namespace, "namespace", "n", "", "Namespace holding the package inventory ConfigMap")
	f.StringVar(&kubeContext, "context", "", "Kubeconfig context name")
	f.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	f.BoolVar(&isPruneCRDs, "prune-crds", false, "Allow deleting CustomResourceDefinitions")
	f.BoolVar(&isPruneNamespace, "prune-namespaces", false, "Allow deleting Namespaces")
	f.BoolVar(&isDryRun, "dry-run", false, "Preview resources that would be deleted without deleting them")
	return cmd
}

func resolvePackageIdentity(pkg *pkgmodel.Package, flagNamespace string) (invNamespace, owner string) {
	pkgName := "package"
	if pkg != nil && pkg.Kptfile != nil && strings.TrimSpace(pkg.Kptfile.Metadata.Name) != "" {
		pkgName = strings.TrimSpace(pkg.Kptfile.Metadata.Name)
	}

	ns := strings.TrimSpace(flagNamespace)
	if ns == "" && pkg != nil {
		for _, n := range collectAllPackageResources(pkg) {
			if n == nil || pkgmodel.IsLocalConfig(n) {
				continue
			}
			if n.GetKind() == "Namespace" && n.GetName() != "" {
				ns = n.GetName()
				break
			}
			if n.GetNamespace() != "" {
				ns = n.GetNamespace()
				break
			}
		}
	}
	if ns == "" {
		ns = "default"
	}

	return ns, ns + "/" + pkgName
}

func printDiffReport(w io.Writer, report *apply.DiffReport) {
	_, _ = fmt.Fprintf(
		w,
		"Diff summary: %d created, %d updated, %d unchanged, %d pruned\n",
		len(report.Created),
		len(report.Updated),
		len(report.Unchanged),
		len(report.Pruned),
	)
	for _, item := range report.Created {
		_, _ = fmt.Fprintf(w, "\n[CREATE] %s\n%s", formatDiffTarget(item), item.UnifiedDiff)
	}
	for _, item := range report.Updated {
		_, _ = fmt.Fprintf(w, "\n[UPDATE] %s\n%s", formatDiffTarget(item), item.UnifiedDiff)
	}
	for _, item := range report.Pruned {
		_, _ = fmt.Fprintf(w, "\n[PRUNE] %s\n", formatDiffTarget(item))
	}
}

func printApplyResult(w io.Writer, pkgName string, res *apply.Result, isDryRun bool) {
	verb := "Applied"
	if isDryRun {
		verb = "Dry-run applied"
	}
	_, _ = fmt.Fprintf(
		w,
		"%s package %q (%d resources, %d pruned, %d skipped)\n",
		verb,
		pkgName,
		len(res.Applied),
		len(res.Pruned),
		len(res.Skipped),
	)
	for _, item := range res.Applied {
		suffix := ""
		if item.Replaced {
			suffix = " (replaced immutable)"
		}
		target := item.Kind + "/" + item.Name
		if item.Namespace != "" {
			target = item.Kind + "/" + item.Namespace + "/" + item.Name
		}
		_, _ = fmt.Fprintf(w, "  [wave %d] %s%s\n", item.Wave, target, suffix)
	}
	for _, p := range res.Pruned {
		_, _ = fmt.Fprintf(w, "  [pruned] %s\n", p.IdentityKey())
	}
	for _, s := range res.Skipped {
		_, _ = fmt.Fprintf(w, "  [skipped] %s (%s)\n", s.Entry.IdentityKey(), s.Reason)
	}
}

func formatDiffTarget(d apply.DiffEntry) string {
	if d.Namespace != "" {
		return fmt.Sprintf("%s/%s/%s", d.Kind, d.Namespace, d.Name)
	}
	return fmt.Sprintf("%s/%s", d.Kind, d.Name)
}
