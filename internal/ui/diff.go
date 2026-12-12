package ui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/ui/components"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	sigsyaml "sigs.k8s.io/yaml"
)

func (s *Server) computeDeploymentDiff(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
	src *kilnv1alpha1.PackageSource,
) components.DiffView {
	if s.applyClient == nil || s.artifacts == nil {
		return components.DiffView{Error: "live diff is unavailable in this controller configuration"}
	}
	targetDigest := ""
	if pd.Spec.PinnedRevision != nil && pd.Spec.PinnedRevision.Digest != "" {
		targetDigest = pd.Spec.PinnedRevision.Digest
	} else if src != nil && src.Status.Artifact != nil {
		targetDigest = src.Status.Artifact.Digest
	}
	if targetDigest == "" {
		return components.DiffView{Error: "referenced PackageSource has no cached artifact yet"}
	}

	artifactFS, err := s.artifacts.OpenFS(targetDigest)
	if err != nil {
		if errors.Is(err, source.ErrArtifactNotFound) {
			return components.DiffView{Error: "target artifact is not currently cached; trigger sync and retry"}
		}
		return components.DiffView{Error: fmt.Sprintf("loading source artifact: %v", err)}
	}

	pkgFS, err := openSubPackageFS(artifactFS, pd.Spec.Path)
	if err != nil {
		return components.DiffView{Error: err.Error()}
	}

	pkg, err := pkgmodel.LoadPackageFromFS(pkgFS)
	if err != nil {
		return components.DiffView{Error: fmt.Sprintf("loading Kpt package: %v", err)}
	}

	decrypter, cleanupDec, err := s.loadDeploymentDecrypter(ctx, pd)
	if err != nil {
		return components.DiffView{Error: fmt.Sprintf("loading decryption key: %v", err)}
	}
	defer cleanupDec()

	overrides, err := decodeConfigOverrides(pd.Spec.ConfigOverrides)
	if err != nil {
		return components.DiffView{Error: fmt.Sprintf("parsing configOverrides: %v", err)}
	}

	runner := s.runner
	if runner == nil {
		runner = pipeline.New()
	}
	runRes, err := runner.Run(ctx, pkg, pipeline.RunOptions{
		Overrides: overrides,
		Decrypter: decrypter,
	})
	if err != nil {
		return components.DiffView{Error: fmt.Sprintf("running Kpt pipeline: %v", err)}
	}

	rendered := pkgmodel.StripLocalConfig(runRes.Items)
	statusStore := inventory.NewStatusStore(toApplyInventory(pd.Status.Inventory), nil)
	engine := apply.NewEngine(s.applyClient)

	report, err := engine.Diff(ctx, rendered, apply.Options{
		Owner:            pd.Namespace + "/" + pd.Name,
		FieldManager:     "kilnd",
		DefaultNamespace: pd.Spec.TargetNamespace,
		Force:            pd.Spec.Force,
		Prune:            pd.Spec.ShouldPrune(),
		InventoryStore:   statusStore,
		Decrypter:        decrypter,
	})
	if err != nil {
		return components.DiffView{Error: fmt.Sprintf("running live SSA dry-run diff: %v", err)}
	}

	entries := make([]components.DiffEntryView, 0, len(report.Created)+len(report.Updated)+len(report.Pruned))
	for _, e := range report.Created {
		entries = append(entries, toDiffEntryView(e))
	}
	for _, e := range report.Updated {
		entries = append(entries, toDiffEntryView(e))
	}
	for _, e := range report.Pruned {
		entries = append(entries, toDiffEntryView(e))
	}

	return components.DiffView{
		CreatedCount:   len(report.Created),
		UpdatedCount:   len(report.Updated),
		PrunedCount:    len(report.Pruned),
		UnchangedCount: len(report.Unchanged),
		Entries:        entries,
	}
}

func toDiffEntryView(e apply.DiffEntry) components.DiffEntryView {
	rawLines := strings.Split(strings.TrimSuffix(e.UnifiedDiff, "\n"), "\n")
	lines := make([]components.DiffLine, 0, len(rawLines))
	for _, line := range rawLines {
		if line == "" && len(rawLines) == 1 {
			continue
		}
		class := ""
		switch {
		case strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ "):
			class = "kiln-diff-hdr"
		case strings.HasPrefix(line, "+"):
			class = "kiln-diff-add"
		case strings.HasPrefix(line, "-"):
			class = "kiln-diff-del"
		}
		lines = append(lines, components.DiffLine{Class: class, Text: line})
	}
	return components.DiffEntryView{
		Kind:      e.Kind,
		Namespace: e.Namespace,
		Name:      e.Name,
		Action:    e.Action.String(),
		Lines:     lines,
	}
}

func (s *Server) loadDeploymentDecrypter(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
) (secrets.Decrypter, func(), error) {
	if pd.Spec.Decryption == nil {
		return nil, func() {}, nil
	}
	if !strings.EqualFold(pd.Spec.Decryption.Provider, "sops") {
		return nil, func() {}, fmt.Errorf("unsupported decryption provider %q", pd.Spec.Decryption.Provider)
	}
	if pd.Spec.Decryption.SecretRef == nil || pd.Spec.Decryption.SecretRef.Name == "" {
		return nil, func() {}, fmt.Errorf("decryption.secretRef.name is required")
	}

	reader := s.apiReader
	if reader == nil {
		reader = s.client
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: pd.Namespace,
		Name:      pd.Spec.Decryption.SecretRef.Name,
	}, &sec); err != nil {
		return nil, func() {}, fmt.Errorf("reading decryption secret: %w", err)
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
		return nil, func() {}, fmt.Errorf("secret %s/%s has no age private keys", pd.Namespace, pd.Spec.Decryption.SecretRef.Name)
	}

	dec, err := sops.NewAgeDecrypterFromKeyBytes(keyBuf)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return dec, cleanup, nil
}

func openSubPackageFS(root fs.FS, rawPath string) (fs.FS, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." || trimmed == "./" || trimmed == "/" {
		return root, nil
	}
	cleaned := strings.TrimPrefix(path.Clean(strings.TrimPrefix(trimmed, "./")), "/")
	if cleaned == "" || cleaned == "." {
		return root, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid spec.path %q", rawPath)
	}
	sub, err := fs.Sub(root, cleaned)
	if err != nil {
		return nil, fmt.Errorf("opening package path %q: %w", cleaned, err)
	}
	return sub, nil
}

func decodeConfigOverrides(specs []kilnv1alpha1.ConfigOverrideSpec) ([]pkgmodel.ConfigOverride, error) {
	out := make([]pkgmodel.ConfigOverride, 0, len(specs))
	for _, spec := range specs {
		patchMap := map[string]any{}
		if len(spec.Patch.Raw) > 0 {
			if err := sigsyaml.Unmarshal(spec.Patch.Raw, &patchMap); err != nil {
				return nil, fmt.Errorf("unmarshaling override for %s/%s: %w", spec.Kind, spec.Name, err)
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

func toApplyInventory(in []kilnv1alpha1.InventoryEntry) []inventory.Entry {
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
