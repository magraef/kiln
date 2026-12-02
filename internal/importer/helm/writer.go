package helm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// PackagePlan holds all serialized package files prepared prior to writing to disk.
type PackagePlan struct {
	ManagedFiles    map[string][]byte // Importer-owned files (`resources/**`, `functions/feature-*.yaml`)
	UserSeedFiles   map[string][]byte // Written only if absent on disk (`config/*.yaml`)
	KptfileBytes    []byte
	ImportLock      kilnv1alpha1.ImportLock
	ImportLockBytes []byte
	Diagnostics     []importer.Diagnostic
}

// PlanInput bundles inputs required to assemble a complete Kpt PackagePlan.
type PlanInput struct {
	OutputDir       string
	PackageName     string
	Loaded          *LoadedChart
	RenderOpts      kilnv1alpha1.RenderOptions
	GenResult       *GenerationResult
	ExistingKptfile *pkgmodel.Kptfile
}

// BuildPackagePlan serializes base KRM resources, generated FeatureDefinitions, default ApplyFeature
// functionConfigs, Kptfile, and ImportLock (with computed managedTreeHash) in memory.
func BuildPackagePlan(in PlanInput) (*PackagePlan, error) {
	managedFiles := map[string][]byte{}
	userSeedFiles := map[string][]byte{}
	var diags []importer.Diagnostic

	relPathsByKey := assignResourcePaths(in.GenResult.BaseResources, in.RenderOpts.Namespace)
	sortedKeys := make([]ResourceKey, 0, len(in.GenResult.BaseResources))
	for k := range in.GenResult.BaseResources {
		sortedKeys = append(sortedKeys, k)
	}
	sortResourceKeys(sortedKeys)

	for _, k := range sortedKeys {
		formatted, err := FormatNode(in.GenResult.BaseResources[k])
		if err != nil {
			return nil, fmt.Errorf("formatting resource %s: %w", k.String(), err)
		}
		managedFiles[relPathsByKey[k]] = formatted
	}

	managedPaths := []string{"resources/"}
	featureMutators := make([]pkgmodel.Function, 0, len(in.GenResult.Features))

	for _, feat := range in.GenResult.Features {
		defRelPath := fmt.Sprintf("functions/feature-%s.yaml", feat.Name)
		defBytes, err := sigsyaml.Marshal(feat.Definition)
		if err != nil {
			return nil, fmt.Errorf("marshaling feature definition %q: %w", feat.Name, err)
		}
		managedFiles[defRelPath] = defBytes
		managedPaths = append(managedPaths, defRelPath)

		cfgRelPath := fmt.Sprintf("config/%s.yaml", feat.Name)
		cfgBytes, err := sigsyaml.Marshal(feat.ApplyConfig)
		if err != nil {
			return nil, fmt.Errorf("marshaling apply-feature config %q: %w", feat.Name, err)
		}
		userSeedFiles[cfgRelPath] = cfgBytes

		featureMutators = append(featureMutators, pkgmodel.Function{
			Name:       "feature-" + feat.Name,
			Image:      fnv1alpha1.ImageApplyFeature,
			ConfigPath: cfgRelPath,
		})

		cfgDiags := validateExistingFeatureConfig(in.OutputDir, cfgRelPath, feat.Definition)
		diags = append(diags, cfgDiags...)
	}

	description := fmt.Sprintf(
		"Imported from helm chart %s-%s",
		in.Loaded.Chart.Name(),
		in.Loaded.ResolvedVersion,
	)
	mergedKptfile := pkgmodel.MergeManagedPipeline(
		in.ExistingKptfile,
		in.PackageName,
		description,
		featureMutators,
		in.GenResult.HasChecksumTargets,
		fnv1alpha1.ImagePodChecksum,
		fnv1alpha1.ImageValidateFeatures,
	)
	kptfileBytes, err := pkgmodel.MarshalKptfile(mergedKptfile)
	if err != nil {
		return nil, err
	}

	treeHash := ComputeInMemoryTreeHash(managedFiles, managedPaths)
	lock := kilnv1alpha1.ImportLock{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: kilnv1alpha1.APIVersion,
			Kind:       kilnv1alpha1.KindImportLock,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: in.PackageName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Upstream: kilnv1alpha1.Upstream{
			Type:    in.Loaded.SourceType.String(),
			Repo:    in.Loaded.RepoURL,
			Chart:   in.Loaded.ChartRef,
			Version: in.Loaded.ResolvedVersion,
			Digest:  in.Loaded.Digest,
			OCIRef:  in.Loaded.OCIRef,
		},
		RenderOptions: in.RenderOpts,
		Integrity: kilnv1alpha1.LockIntegrity{
			ManagedTreeHash: treeHash,
			ManagedPaths:    managedPaths,
		},
	}

	lockBytes, err := MarshalImportLock(&lock)
	if err != nil {
		return nil, err
	}

	return &PackagePlan{
		ManagedFiles:    managedFiles,
		UserSeedFiles:   userSeedFiles,
		KptfileBytes:    kptfileBytes,
		ImportLock:      lock,
		ImportLockBytes: lockBytes,
		Diagnostics:     diags,
	}, nil
}

// WritePackagePlan writes the prepared PackagePlan to outputDir, cleaning previousManagedPaths first
// so resources removed upstream do not linger on disk.
func WritePackagePlan(outputDir string, plan *PackagePlan, previousManagedPaths []string) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("creating package directory %q: %w", outputDir, err)
	}

	cleanupTargets := append([]string{"resources/"}, previousManagedPaths...)
	for _, rel := range cleanupTargets {
		cleanRel := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
		if cleanRel == "" {
			continue
		}
		absPath := filepath.Join(outputDir, filepath.FromSlash(cleanRel))
		if err := os.RemoveAll(absPath); err != nil {
			return fmt.Errorf("cleaning previous managed path %q: %w", absPath, err)
		}
	}

	// Always ensure `resources/` exists even if all resources were extracted into features.
	if err := os.MkdirAll(filepath.Join(outputDir, "resources"), 0o755); err != nil {
		return fmt.Errorf("creating resources directory: %w", err)
	}

	for _, relPath := range sortedStringKeys(plan.ManagedFiles) {
		if err := writeFileWithDirs(filepath.Join(outputDir, filepath.FromSlash(relPath)), plan.ManagedFiles[relPath]); err != nil {
			return err
		}
	}

	for _, relPath := range sortedStringKeys(plan.UserSeedFiles) {
		absCfg := filepath.Join(outputDir, filepath.FromSlash(relPath))
		if _, err := os.Stat(absCfg); err == nil {
			// User-owned config file already exists; never clobber it!
			continue
		}
		if err := writeFileWithDirs(absCfg, plan.UserSeedFiles[relPath]); err != nil {
			return err
		}
	}

	if err := writeFileWithDirs(filepath.Join(outputDir, pkgmodel.KptfileName), plan.KptfileBytes); err != nil {
		return err
	}
	if err := writeFileWithDirs(filepath.Join(outputDir, LockFileName), plan.ImportLockBytes); err != nil {
		return err
	}
	return nil
}

func writeFileWithDirs(absPath string, data []byte) error {
	parent := filepath.Dir(absPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("creating parent directory %q: %w", parent, err)
	}
	if err := os.WriteFile(absPath, data, 0o644); err != nil {
		return fmt.Errorf("writing file %q: %w", absPath, err)
	}
	return nil
}

func assignResourcePaths(resources map[ResourceKey]*yaml.RNode, primaryNamespace string) map[ResourceKey]string {
	keys := make([]ResourceKey, 0, len(resources))
	for k := range resources {
		keys = append(keys, k)
	}
	sortResourceKeys(keys)

	candidatePaths := make(map[ResourceKey]string, len(keys))
	pathCounts := map[string]int{}

	for _, k := range keys {
		p := canonicalResourceRelPath(k, primaryNamespace, false)
		candidatePaths[k] = p
		pathCounts[p]++
	}

	finalPaths := make(map[ResourceKey]string, len(keys))
	for _, k := range keys {
		p := candidatePaths[k]
		if pathCounts[p] > 1 {
			p = canonicalResourceRelPath(k, primaryNamespace, true)
		}
		finalPaths[k] = p
	}
	return finalPaths
}

func canonicalResourceRelPath(k ResourceKey, primaryNamespace string, includeGroup bool) string {
	safeName := sanitizeFileSegment(k.Name)
	if k.Kind == "CustomResourceDefinition" {
		return "resources/crds/" + safeName + ".yaml"
	}

	kindSlug := sanitizeFileSegment(strings.ToLower(k.Kind))
	prefix := kindSlug
	if includeGroup && k.Group != "" {
		prefix = sanitizeFileSegment(strings.ToLower(k.Group)) + "-" + kindSlug
	}
	baseFile := prefix + "-" + safeName + ".yaml"

	if k.Namespace != "" && primaryNamespace != "" && k.Namespace != primaryNamespace {
		return "resources/" + sanitizeFileSegment(k.Namespace) + "/" + baseFile
	}
	return "resources/" + baseFile
}

func sanitizeFileSegment(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "resource"
	}
	return res
}

func validateExistingFeatureConfig(
	outputDir string,
	cfgRelPath string,
	def fnv1alpha1.FeatureDefinition,
) []importer.Diagnostic {
	absCfg := filepath.Join(outputDir, filepath.FromSlash(cfgRelPath))
	raw, err := os.ReadFile(absCfg)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []importer.Diagnostic{{
			Severity: importer.SeverityWarning,
			Resource: cfgRelPath,
			Message:  fmt.Sprintf("could not read existing feature config: %v", err),
		}}
	}

	var existing fnv1alpha1.ApplyFeature
	if err := sigsyaml.Unmarshal(raw, &existing); err != nil {
		return []importer.Diagnostic{{
			Severity: importer.SeverityWarning,
			Resource: cfgRelPath,
			Message:  fmt.Sprintf("existing feature config is invalid yaml: %v", err),
		}}
	}
	if !existing.Spec.Enabled {
		return nil
	}

	var diags []importer.Diagnostic
	reqNames := append([]string{}, def.Spec.Schema.OpenAPIV3Schema.Required...)
	sort.Strings(reqNames)
	for _, reqField := range reqNames {
		val, found := GetHelmPath(existing.Spec.Params, reqField)
		if !found || isEmptyDefault(val) {
			diags = append(diags, importer.Diagnostic{
				Severity:  importer.SeverityWarning,
				Resource:  cfgRelPath,
				FieldPath: "spec.params." + reqField,
				Message: fmt.Sprintf(
					"enabled feature %q is missing required parameter %q after chart update",
					def.Metadata.Name,
					reqField,
				),
			})
		}
	}
	return diags
}
