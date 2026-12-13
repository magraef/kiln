package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// LoadDeploymentDecrypter reads a PackageDeployment's optional SOPS age Secret via a cacheless reader,
// respecting globalSecretNamespace scope rules, and returns a cleanup func that zeroes all key bytes.
func LoadDeploymentDecrypter(
	ctx context.Context,
	reader client.Reader,
	pd *kilnv1alpha1.PackageDeployment,
	globalSecretNamespace string,
) (secrets.Decrypter, func(), error) {
	if pd == nil || pd.Spec.Decryption == nil {
		return nil, func() {}, nil
	}
	if !strings.EqualFold(pd.Spec.Decryption.Provider, "sops") {
		return nil, func() {}, fmt.Errorf("unsupported decryption provider %q", pd.Spec.Decryption.Provider)
	}
	if pd.Spec.Decryption.SecretRef == nil || pd.Spec.Decryption.SecretRef.Name == "" {
		return nil, func() {}, fmt.Errorf("decryption.secretRef.name is required for sops provider")
	}

	secretNS, err := ResolveSecretNamespace(pd.Namespace, pd.Spec.Decryption.SecretRef.Namespace, globalSecretNamespace)
	if err != nil {
		return nil, func() {}, err
	}

	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: secretNS,
		Name:      pd.Spec.Decryption.SecretRef.Name,
	}, &sec); err != nil {
		return nil, func() {}, fmt.Errorf("reading decryption secret %s/%s: %w", secretNS, pd.Spec.Decryption.SecretRef.Name, err)
	}

	var keyBuf []byte
	for k, v := range sec.Data {
		if strings.HasSuffix(k, ".agekey") || k == "keys.txt" || strings.Contains(string(v), "AGE-SECRET-KEY-") {
			keyBuf = append(keyBuf, v...)
			keyBuf = append(keyBuf, '\n')
		}
	}
	for _, v := range sec.Data {
		secrets.ZeroBytes(v)
	}

	cleanup := func() {
		secrets.ZeroBytes(keyBuf)
	}
	if len(keyBuf) == 0 {
		cleanup()
		return nil, func() {}, fmt.Errorf("secret %s/%s contains no age private key entries", secretNS, pd.Spec.Decryption.SecretRef.Name)
	}

	dec, err := sops.NewAgeDecrypterFromKeyBytes(keyBuf)
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("initializing age decrypter from %s/%s: %w", secretNS, pd.Spec.Decryption.SecretRef.Name, err)
	}
	return dec, cleanup, nil
}

// SubPackageFS returns a sub-filesystem for rawPath while preventing directory traversal.
func SubPackageFS(root fs.FS, rawPath string) (fs.FS, error) {
	trimmed := strings.TrimSpace(rawPath)
	if isRootSubpath(trimmed) {
		return root, nil
	}
	cleaned := path.Clean(strings.TrimPrefix(trimmed, "./"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return root, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid spec.path %q: path traversal not allowed", rawPath)
	}
	sub, err := fs.Sub(root, cleaned)
	if err != nil {
		return nil, fmt.Errorf("opening package subpath %q: %w", cleaned, err)
	}
	return sub, nil
}

func isRootSubpath(p string) bool {
	return p == "" || p == "." || p == "./" || p == "/"
}

// ParseConfigOverrides converts CRD ConfigOverrideSpec entries into pkgmodel.ConfigOverride structs.
func ParseConfigOverrides(specs []kilnv1alpha1.ConfigOverrideSpec) ([]pkgmodel.ConfigOverride, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]pkgmodel.ConfigOverride, 0, len(specs))
	for _, spec := range specs {
		patchMap := map[string]any{}
		if len(spec.Patch.Raw) > 0 {
			if err := yaml.Unmarshal(spec.Patch.Raw, &patchMap); err != nil {
				return nil, fmt.Errorf("unmarshaling configOverride patch for %s/%s: %w", spec.Kind, spec.Name, err)
			}
		}
		out = append(out, pkgmodel.ConfigOverride{
			APIVersion: spec.APIVersion,
			Kind:       spec.Kind,
			Name:       spec.Name,
			Namespace:  spec.Namespace,
			Patch:      patchMap,
		})
	}
	return out, nil
}

// ToInventoryEntries converts CRD status inventory entries into internal inventory entries.
func ToInventoryEntries(in []kilnv1alpha1.InventoryEntry) []inventory.Entry {
	out := make([]inventory.Entry, 0, len(in))
	for _, e := range in {
		out = append(out, inventory.Entry{
			Group:     e.Group,
			Version:   e.Version,
			Kind:      e.Kind,
			Namespace: e.Namespace,
			Name:      e.Name,
			Wave:      e.Wave,
			SpecHash:  e.SpecHash,
		})
	}
	return out
}

func fromInventoryEntries(in []inventory.Entry) []kilnv1alpha1.InventoryEntry {
	out := make([]kilnv1alpha1.InventoryEntry, 0, len(in))
	for _, e := range in {
		out = append(out, kilnv1alpha1.InventoryEntry{
			Group:     e.Group,
			Version:   e.Version,
			Kind:      e.Kind,
			Namespace: e.Namespace,
			Name:      e.Name,
			Wave:      e.Wave,
			SpecHash:  e.SpecHash,
		})
	}
	return out
}

func computeConfigHash(spec *kilnv1alpha1.PackageDeploymentSpec) string {
	payload := struct {
		Path            string                            `json:"path"`
		TargetNamespace string                            `json:"targetNamespace"`
		Force           bool                              `json:"force"`
		Prune           bool                              `json:"prune"`
		Wait            bool                              `json:"wait"`
		ConfigOverrides []kilnv1alpha1.ConfigOverrideSpec `json:"configOverrides"`
	}{
		Path:            spec.Path,
		TargetNamespace: spec.TargetNamespace,
		Force:           spec.Force,
		Prune:           spec.ShouldPrune(),
		Wait:            spec.ShouldWait(),
		ConfigOverrides: spec.ConfigOverrides,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// Fall back to deterministic non-empty hash input rather than silently hashing empty bytes.
		raw = []byte(spec.Path + ":" + spec.TargetNamespace)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}
