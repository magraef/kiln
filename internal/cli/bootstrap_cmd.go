package cli

import (
	"fmt"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	deploykilnd "github.com/magraef/kiln/deploy/kilnd"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/spf13/cobra"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func newBootstrapCommand(runner *pipeline.Runner, clientFactory ApplyClientFactory) *cobra.Command {
	var (
		namespace    string
		pkgDir       string
		image        string
		sourceURL    string
		sourceName   string
		sourceType   string
		sourceRef    string
		sourceSemver string
		sourceSecret string
		insecure     bool
		rootPath     string
		rootName     string
		sopsSecret   string
		wait         bool
		timeout      time.Duration
		dryRun       bool
		kube         kubeFlags
	)

	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Install kilnd CRDs and controller onto a cluster and optionally seed the root GitOps source",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var (
				pkg *pkgmodel.Package
				err error
			)
			if pkgDir != "" {
				pkg, err = pkgmodel.LoadPackage(pkgDir)
			} else {
				pkg, err = pkgmodel.LoadPackageFromFS(deploykilnd.FS)
			}
			if err != nil {
				return fmt.Errorf("loading kilnd deployment package: %w", err)
			}

			runRes, err := runner.Run(cmd.Context(), pkg, pipeline.RunOptions{})
			if err != nil {
				return err
			}
			nodes := pkgmodel.StripLocalConfig(runRes.Items)

			if err := customizeBootstrapNodes(nodes, namespace, image); err != nil {
				return err
			}

			if sourceURL != "" {
				seedNodes, err := buildBootstrapSeedNodes(bootstrapSeedOptions{
					namespace:    namespace,
					sourceName:   sourceName,
					sourceURL:    sourceURL,
					sourceType:   sourceType,
					sourceRef:    sourceRef,
					sourceSemver: sourceSemver,
					sourceSecret: sourceSecret,
					isInsecure:   insecure,
					rootName:     rootName,
					rootPath:     rootPath,
					sopsSecret:   sopsSecret,
				})
				if err != nil {
					return err
				}
				nodes = append(nodes, seedNodes...)
			}

			client, err := kube.client(clientFactory)
			if err != nil {
				return err
			}

			invStore := inventory.NewConfigMapStore(client.Dynamic, namespace, "kilnd", "kiln-bootstrap")
			engine := apply.NewEngine(client)

			res, err := engine.Apply(cmd.Context(), nodes, apply.Options{
				Owner:            namespace + "/kilnd",
				FieldManager:     "kiln-bootstrap",
				DefaultNamespace: namespace,
				Force:            true,
				DryRun:           dryRun,
				Wait:             wait,
				Timeout:          timeout,
				InventoryStore:   invStore,
			})
			if err != nil {
				return err
			}

			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"bootstrapped kilnd in namespace %s (%d resources applied)\n",
				namespace,
				len(res.Applied),
			)
			return err
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "kiln-system", "Namespace where kilnd and initial GitOps CRs are installed")
	cmd.Flags().StringVar(&pkgDir, "package-dir", "", "Optional local deploy/kilnd package directory overriding embedded manifests")
	cmd.Flags().StringVar(&image, "image", "", "Optional override for the kilnd controller container image")
	cmd.Flags().StringVar(&sourceURL, "source-url", "", "Optional OCI (oci://...) or Git URL to create an initial PackageSource")
	cmd.Flags().StringVar(&sourceName, "source-name", "platform", "Name of the initial PackageSource when --source-url is set")
	cmd.Flags().StringVar(&sourceType, "source-type", "", "Source type (oci or git); auto-detected from oci:// prefix when omitted")
	cmd.Flags().StringVar(&sourceRef, "source-ref", "", "OCI tag/digest or Git branch for the initial PackageSource")
	cmd.Flags().StringVar(&sourceSemver, "source-semver", "", "Optional OCI semver range constraint (e.g. ^1.0.0) for the initial PackageSource")
	cmd.Flags().StringVar(&sourceSecret, "source-secret", "", "Optional Secret name (in --namespace) for Git/OCI PackageSource authentication")
	cmd.Flags().BoolVar(&insecure, "insecure", false, "Allow plain HTTP for OCI PackageSource")
	cmd.Flags().StringVar(&rootPath, "root-path", "", "Optional package path inside --source-url for a root App-of-Apps PackageDeployment")
	cmd.Flags().StringVar(&rootName, "root-name", "root", "Name of the initial root PackageDeployment when --root-path is set")
	cmd.Flags().StringVar(&sopsSecret, "sops-secret", "", "Optional SOPS age decryption Secret name (in --namespace) wired onto the root PackageDeployment")
	cmd.Flags().BoolVar(&wait, "wait", true, "Wait for CRDs and kilnd Deployment to report Ready")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum time to wait for bootstrap readiness")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Run server-side dry-run without persisting changes")
	kube.bind(cmd.Flags())
	return cmd
}

func customizeBootstrapNodes(nodes []*yaml.RNode, namespace, image string) error {
	for _, n := range nodes {
		if n == nil {
			continue
		}
		switch n.GetKind() {
		case "Namespace":
			if namespace != "" && n.GetName() == "kiln-system" {
				if err := n.SetName(namespace); err != nil {
					return fmt.Errorf("setting bootstrap namespace name %q: %w", namespace, err)
				}
			}
		case "ServiceAccount":
			if namespace != "" {
				if err := n.SetNamespace(namespace); err != nil {
					return err
				}
			}
		case "ClusterRoleBinding":
			if namespace != "" && namespace != "kiln-system" {
				doc, err := pkgmodel.NodeToMap(n)
				if err != nil {
					return err
				}
				if subjects, ok := doc["subjects"].([]any); ok {
					for _, rawSub := range subjects {
						if sub, okMap := rawSub.(map[string]any); okMap {
							sub["namespace"] = namespace
						}
					}
				}
				rebuilt, err := pkgmodel.MapToNode(doc)
				if err != nil {
					return err
				}
				*n = *rebuilt
			}
		case "Deployment":
			if namespace != "" {
				if err := n.SetNamespace(namespace); err != nil {
					return err
				}
			}
			if image != "" {
				doc, err := pkgmodel.NodeToMap(n)
				if err != nil {
					return err
				}
				setDeploymentContainerImage(doc, image)
				rebuilt, err := pkgmodel.MapToNode(doc)
				if err != nil {
					return err
				}
				*n = *rebuilt
			}
		}
	}
	return nil
}

func setDeploymentContainerImage(doc map[string]any, image string) {
	spec, ok := doc["spec"].(map[string]any)
	if !ok {
		return
	}
	tmpl, ok := spec["template"].(map[string]any)
	if !ok {
		return
	}
	podSpec, ok := tmpl["spec"].(map[string]any)
	if !ok {
		return
	}
	containers, ok := podSpec["containers"].([]any)
	if !ok || len(containers) == 0 {
		return
	}
	if c0, ok := containers[0].(map[string]any); ok {
		c0["image"] = image
	}
}

type bootstrapSeedOptions struct {
	namespace    string
	sourceName   string
	sourceURL    string
	sourceType   string
	sourceRef    string
	sourceSemver string
	sourceSecret string
	isInsecure   bool
	rootName     string
	rootPath     string
	sopsSecret   string
}

func buildBootstrapSeedNodes(opts bootstrapSeedOptions) ([]*yaml.RNode, error) {
	resolvedType := strings.ToLower(strings.TrimSpace(opts.sourceType))
	if resolvedType == "" {
		if strings.HasPrefix(opts.sourceURL, "oci://") {
			resolvedType = "oci"
		} else {
			resolvedType = "git"
		}
	}

	srcSpec := map[string]any{
		"interval": "5m",
	}
	switch resolvedType {
	case "oci":
		ociMap := map[string]any{
			"url":      opts.sourceURL,
			"insecure": opts.isInsecure,
		}
		ref := strings.TrimSpace(opts.sourceRef)
		semverExpr := strings.TrimSpace(opts.sourceSemver)
		switch {
		case strings.HasPrefix(ref, "sha256:"):
			ociMap["ref"] = map[string]any{"digest": ref}
		case semverExpr != "":
			ociMap["ref"] = map[string]any{"semver": semverExpr}
		case ref != "":
			ociMap["ref"] = map[string]any{"tag": ref}
		}
		if sec := strings.TrimSpace(opts.sourceSecret); sec != "" {
			ociMap["secretRef"] = map[string]any{"name": sec}
		}
		srcSpec["oci"] = ociMap
	case "git":
		branch := strings.TrimSpace(opts.sourceRef)
		if branch == "" {
			branch = "main"
		}
		gitMap := map[string]any{
			"url": opts.sourceURL,
			"ref": map[string]any{"branch": branch},
		}
		if sec := strings.TrimSpace(opts.sourceSecret); sec != "" {
			gitMap["secretRef"] = map[string]any{"name": sec}
		}
		srcSpec["git"] = gitMap
	default:
		return nil, fmt.Errorf("unsupported --source-type %q (expected oci or git)", opts.sourceType)
	}

	srcObj := map[string]any{
		"apiVersion": kilnv1alpha1.APIVersion,
		"kind":       "PackageSource",
		"metadata": map[string]any{
			"name":      opts.sourceName,
			"namespace": opts.namespace,
			"annotations": map[string]any{
				kilnv1alpha1.AnnotationApplyWave: "5",
			},
		},
		"spec": srcSpec,
	}
	srcNode, err := pkgmodel.MapToNode(srcObj)
	if err != nil {
		return nil, err
	}
	out := []*yaml.RNode{srcNode}

	if strings.TrimSpace(opts.rootPath) != "" {
		depSpec := map[string]any{
			"sourceRef": map[string]any{
				"name":      opts.sourceName,
				"namespace": opts.namespace,
			},
			"path":     opts.rootPath,
			"interval": "10m",
			"force":    true,
			"prune":    true,
			// App-of-Apps root deploys child PackageDeployments which manage their own
			// readiness and dependsOn ordering; waiting here would deadlock at --concurrency=1.
			"wait": false,
		}
		if sec := strings.TrimSpace(opts.sopsSecret); sec != "" {
			depSpec["decryption"] = map[string]any{
				"provider": "sops",
				"secretRef": map[string]any{
					"name": sec,
				},
			}
		}
		depObj := map[string]any{
			"apiVersion": kilnv1alpha1.APIVersion,
			"kind":       "PackageDeployment",
			"metadata": map[string]any{
				"name":      opts.rootName,
				"namespace": opts.namespace,
				"annotations": map[string]any{
					kilnv1alpha1.AnnotationApplyWave: "6",
				},
			},
			"spec": depSpec,
		}
		depNode, err := pkgmodel.MapToNode(depObj)
		if err != nil {
			return nil, err
		}
		out = append(out, depNode)
	}

	return out, nil
}
