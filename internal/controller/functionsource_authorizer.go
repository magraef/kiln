package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/krmfn/wasm"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/source/oci"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FunctionSourceAuthorizerOptions configures FunctionSource lookup and trust boundaries.
type FunctionSourceAuthorizerOptions struct {
	// GlobalNamespace is the admin-controlled namespace for global FunctionSources and global Secrets (default: kiln-system).
	GlobalNamespace string
	// AllowUserNamespaces allows a PackageDeployment in namespace X to match FunctionSources in namespace X
	// (falling back to GlobalNamespace). Defaults to false (only GlobalNamespace FunctionSources are trusted).
	AllowUserNamespaces bool
	// DefaultPolicy supplies the master Enabled flag and default SecretPolicy.
	DefaultPolicy wasm.Policy
}

// NewFunctionSourceAuthorizer builds a wasm.SourceAuthorizer backed by FunctionSource CRs.
// Secret references on any FunctionSource are strictly restricted to the FunctionSource's own
// namespace or GlobalNamespace (never another user's namespace), and are read cachelessly via apiReader.
func NewFunctionSourceAuthorizer(
	apiReader client.Reader,
	opts FunctionSourceAuthorizerOptions,
) wasm.SourceAuthorizer {
	globalNS := strings.TrimSpace(opts.GlobalNamespace)
	if globalNS == "" {
		globalNS = DefaultGlobalSecretNamespace
	}

	return func(ctx context.Context, image string) (*wasm.ResolvedSource, error) {
		if !opts.DefaultPolicy.Enabled {
			return nil, fmt.Errorf("%w: WASM functions are disabled", wasm.ErrPolicyDenied)
		}
		if apiReader == nil {
			return nil, fmt.Errorf("%w: no Kubernetes API reader configured for FunctionSource lookup", wasm.ErrPolicyDenied)
		}

		// Build ordered search namespaces: optional deployment namespace first, then global namespace.
		searchNamespaces := make([]string, 0, 2)
		if opts.AllowUserNamespaces {
			if userNS := DeploymentNamespaceFromContext(ctx); userNS != "" && userNS != globalNS {
				searchNamespaces = append(searchNamespaces, userNS)
			}
		}
		searchNamespaces = append(searchNamespaces, globalNS)

		for _, ns := range searchNamespaces {
			var list kilnv1alpha1.FunctionSourceList
			if err := apiReader.List(ctx, &list, client.InNamespace(ns)); err != nil {
				return nil, fmt.Errorf("listing FunctionSources in %s: %w", ns, err)
			}
			sort.Slice(list.Items, func(i, j int) bool {
				return list.Items[i].Name < list.Items[j].Name
			})

			for i := range list.Items {
				fs := &list.Items[i]
				if fs.Spec.Suspend || strings.TrimSpace(fs.Spec.Registry) == "" {
					continue
				}
				if !wasm.MatchImageGlob(fs.Spec.Registry, image) {
					continue
				}
				if fs.Spec.ShouldRequireDigest() && !wasm.HasPinnedDigest(image) {
					return nil, fmt.Errorf("%w: image %q matched FunctionSource %s/%s which requires @sha256:<digest> pinning", wasm.ErrPolicyDenied, image, fs.Namespace, fs.Name)
				}

				secPolicy := opts.DefaultPolicy.SecretPolicy
				if strings.TrimSpace(fs.Spec.SecretPolicy) != "" {
					parsed, err := wasm.ParseSecretPolicy(fs.Spec.SecretPolicy)
					if err != nil {
						return nil, fmt.Errorf("function source %s/%s: %w", fs.Namespace, fs.Name, err)
					}
					secPolicy = parsed
				}

				ociOpts := oci.ClientOptions{
					PlainHTTP: fs.Spec.Insecure,
				}
				if fs.Spec.SecretRef != nil && strings.TrimSpace(fs.Spec.SecretRef.Name) != "" {
					secretNS, err := ResolveSecretNamespace(fs.Namespace, fs.Spec.SecretRef.Namespace, globalNS)
					if err != nil {
						return nil, fmt.Errorf("function source %s/%s: %w", fs.Namespace, fs.Name, err)
					}
					var targetRegistry string
					if ref, err := oci.ParseReference(image); err == nil {
						targetRegistry = ref.Registry
					}
					if err := loadFunctionSourceSecret(ctx, apiReader, secretNS, fs.Spec.SecretRef.Name, targetRegistry, &ociOpts); err != nil {
						return nil, err
					}
				}
				return &wasm.ResolvedSource{
					Client:       oci.NewClient(ociOpts),
					SecretPolicy: secPolicy,
				}, nil
			}
		}

		return nil, fmt.Errorf("%w: no active FunctionSource in namespaces %v matches image %q", wasm.ErrPolicyDenied, searchNamespaces, image)
	}
}

func loadFunctionSourceSecret(
	ctx context.Context,
	reader client.Reader,
	secretNamespace, secretName, targetRegistry string,
	out *oci.ClientOptions,
) error {
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: secretNamespace, Name: secretName}, &sec); err != nil {
		return fmt.Errorf("reading FunctionSource secret %s/%s: %w", secretNamespace, secretName, err)
	}
	defer func() {
		for _, v := range sec.Data {
			secrets.ZeroBytes(v)
		}
	}()

	out.Username = strings.TrimSpace(string(sec.Data["username"]))
	out.Password = strings.TrimSpace(string(sec.Data["password"]))
	out.Token = strings.TrimSpace(string(sec.Data["token"]))

	if out.Username == "" && out.Password == "" && out.Token == "" {
		if rawDockerCfg, ok := sec.Data[corev1.DockerConfigJsonKey]; ok && len(rawDockerCfg) > 0 {
			out.Username, out.Password = oci.ParseDockerConfigAuth(rawDockerCfg, targetRegistry)
		}
	}
	return nil
}
