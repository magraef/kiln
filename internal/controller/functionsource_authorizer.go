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

// NewFunctionSourceAuthorizer builds a wasm.SourceAuthorizer that authorizes remote
// WASM KRM function images against FunctionSource objects in controllerNamespace
// (reading referenced pull Secrets cachelessly via apiReader) and falls back to
// staticPolicy when no FunctionSource matches.
func NewFunctionSourceAuthorizer(
	apiReader client.Reader,
	controllerNamespace string,
	staticPolicy wasm.Policy,
) wasm.SourceAuthorizer {
	return func(ctx context.Context, image string) (*wasm.ResolvedSource, error) {
		if !staticPolicy.Enabled {
			return nil, fmt.Errorf("%w: WASM functions are disabled", wasm.ErrPolicyDenied)
		}

		if apiReader != nil && strings.TrimSpace(controllerNamespace) != "" {
			var list kilnv1alpha1.FunctionSourceList
			if err := apiReader.List(ctx, &list, client.InNamespace(controllerNamespace)); err != nil {
				return nil, fmt.Errorf("listing FunctionSources in %s: %w", controllerNamespace, err)
			}
			// Deterministic ordering by name.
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

				secPolicy := staticPolicy.SecretPolicy
				if strings.TrimSpace(fs.Spec.SecretPolicy) != "" {
					parsed, err := wasm.ParseSecretPolicy(fs.Spec.SecretPolicy)
					if err != nil {
						return nil, fmt.Errorf("FunctionSource %s/%s: %w", fs.Namespace, fs.Name, err)
					}
					secPolicy = parsed
				}

				ociOpts := oci.ClientOptions{
					PlainHTTP: fs.Spec.Insecure,
				}
				if fs.Spec.SecretRef != nil && strings.TrimSpace(fs.Spec.SecretRef.Name) != "" {
					var targetRegistry string
					if ref, err := oci.ParseReference(image); err == nil {
						targetRegistry = ref.Registry
					}
					if err := loadFunctionSourceSecret(ctx, apiReader, fs.Namespace, fs.Spec.SecretRef.Name, targetRegistry, &ociOpts); err != nil {
						return nil, err
					}
				}
				return &wasm.ResolvedSource{
					Client:       oci.NewClient(ociOpts),
					SecretPolicy: secPolicy,
				}, nil
			}
		}

		return nil, fmt.Errorf("%w: no active FunctionSource in namespace %q matches image %q", wasm.ErrPolicyDenied, controllerNamespace, image)
	}
}

func loadFunctionSourceSecret(
	ctx context.Context,
	reader client.Reader,
	namespace, secretName, targetRegistry string,
	out *oci.ClientOptions,
) error {
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, &sec); err != nil {
		return fmt.Errorf("reading FunctionSource secret %s/%s: %w", namespace, secretName, err)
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
