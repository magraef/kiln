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
	ParamsDefaults  map[string]string // Default base parameters for additive merge into `config/params.yaml`
	KptfileBytes    []byte
	ImportLock      kilnv1alpha1.ImportLock
	ImportLockBytes []byte
	Diagnostics     []importer.Diagnostic
}

// PlanInput bundles inputs required to assemble a complete Kpt PackagePlan.
type PlanInput struct {
	OutputDir               string
	PackageName             string
	Loaded                  *LoadedChart
	RenderOpts              kilnv1alpha1.RenderOptions
	GenResult               *GenerationResult
	BaseParamDefaults       map[string]string
	ExistingKptfile         *pkgmodel.Kptfile
	PreviousManagedMutators []string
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
		var (
			defBytes []byte
			err      error
		)
		if feat.DefinitionNode != nil {
			defBytes, err = FormatNode(feat.DefinitionNode)
		} else {
			defBytes, err = sigsyaml.Marshal(feat.Definition)
		}
		if err != nil {
			return nil, fmt.Errorf("marshaling feature definition %q: %w", feat.Name, err)
		}
		managedFiles[defRelPath] = defBytes
		managedPaths = append(managedPaths, defRelPath)

		cfgRelPath := fmt.Sprintf("config/%s.yaml", feat.Name)
		cfgBytes, err := marshalApplyFeatureWithComments(feat.ApplyConfig, feat.Definition)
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

	managedMutators := make([]pkgmodel.Function, 0, len(featureMutators)+1)
	managedMutators = append(managedMutators, featureMutators...)

	if len(in.BaseParamDefaults) > 0 {
		paramsBytes, err := BuildParamsConfigMapYAML(in.BaseParamDefaults)
		if err != nil {
			return nil, fmt.Errorf("building %s: %w", ParamsConfigRelPath, err)
		}
		userSeedFiles[ParamsConfigRelPath] = paramsBytes
		managedMutators = append(managedMutators, pkgmodel.Function{
			Name:       ParamsMutatorName,
			Image:      ImageApplySetters,
			ConfigPath: ParamsConfigRelPath,
		})
	}

	managedMutatorNames := make([]string, 0, len(managedMutators)+1)
	for _, fn := range managedMutators {
		managedMutatorNames = append(managedMutatorNames, fn.Name)
	}
	if in.GenResult.HasChecksumTargets {
		managedMutatorNames = append(managedMutatorNames, "recompute-pod-checksums")
	}

	description := fmt.Sprintf(
		"Imported from helm chart %s-%s",
		in.Loaded.Chart.Name(),
		in.Loaded.ResolvedVersion,
	)
	mergedKptfile := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		Existing:                in.ExistingKptfile,
		PackageName:             in.PackageName,
		Description:             description,
		ManagedMutators:         managedMutators,
		PreviousManagedMutators: in.PreviousManagedMutators,
		IncludePodChecksum:      in.GenResult.HasChecksumTargets,
		PodChecksumImage:        fnv1alpha1.ImagePodChecksum,
		IncludeValidateFeatures: len(featureMutators) > 0,
		ValidateFeaturesImage:   fnv1alpha1.ImageValidateFeatures,
	})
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
			ManagedFiles:    sortedStringKeys(managedFiles),
			ManagedMutators: managedMutatorNames,
		},
	}

	lockBytes, err := MarshalImportLock(&lock)
	if err != nil {
		return nil, err
	}

	return &PackagePlan{
		ManagedFiles:    managedFiles,
		UserSeedFiles:   userSeedFiles,
		ParamsDefaults:  in.BaseParamDefaults,
		KptfileBytes:    kptfileBytes,
		ImportLock:      lock,
		ImportLockBytes: lockBytes,
		Diagnostics:     diags,
	}, nil
}

// WritePackagePlan writes the prepared PackagePlan to outputDir, removing only previously tracked
// managed files (falling back to previousManagedPaths for legacy lockfiles without managedFiles)
// so upstream deletions do not linger on disk while user files are preserved.
func WritePackagePlan(outputDir string, plan *PackagePlan, prevIntegrity kilnv1alpha1.LockIntegrity) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("creating package directory %q: %w", outputDir, err)
	}

	if len(prevIntegrity.ManagedFiles) > 0 {
		for _, rel := range prevIntegrity.ManagedFiles {
			cleanRel := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "./")
			if cleanRel == "" {
				continue
			}
			absPath := filepath.Join(outputDir, filepath.FromSlash(cleanRel))
			if err := os.Remove(absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cleaning previous managed file %q: %w", absPath, err)
			}
		}
		pruneEmptySubdirs(filepath.Join(outputDir, "resources"))
		pruneEmptySubdirs(filepath.Join(outputDir, "functions"))
	} else {
		cleanupTargets := append([]string{"resources/"}, prevIntegrity.ManagedPaths...)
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
			if relPath == ParamsConfigRelPath && len(plan.ParamsDefaults) > 0 {
				merged, changed, mergeErr := MergeParamsConfigMap(absCfg, plan.ParamsDefaults)
				if mergeErr != nil {
					return fmt.Errorf("merging %s: %w", relPath, mergeErr)
				}
				if changed {
					if err := writeFileWithDirs(absCfg, merged); err != nil {
						return err
					}
				}
			}
			// User-owned config file already exists; never clobber existing keys!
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

func pruneEmptySubdirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sub := filepath.Join(root, entry.Name())
		pruneEmptySubdirs(sub)
		if subEntries, readErr := os.ReadDir(sub); readErr == nil && len(subEntries) == 0 {
			_ = os.Remove(sub)
		}
	}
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

func marshalApplyFeatureWithComments(cfg fnv1alpha1.ApplyFeature, def fnv1alpha1.FeatureDefinition) ([]byte, error) {
	raw, err := sigsyaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	node, err := yaml.Parse(string(raw))
	if err != nil {
		return raw, nil
	}

	if desc := strings.TrimSpace(def.Spec.Description); desc != "" && node.YNode() != nil {
		root := node.YNode()
		if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
			root = root.Content[0]
		}
		if root.Kind == yaml.MappingNode && len(root.Content) > 0 {
			root.Content[0].HeadComment = formatYAMLHeadComment(desc)
		}
	}

	if paramsNode, err := node.Pipe(yaml.Lookup("spec", "params")); err == nil && paramsNode != nil && paramsNode.YNode() != nil {
		annotateParamComments(paramsNode.YNode(), def.Spec.Schema.OpenAPIV3Schema.Properties)
	}

	out, err := node.String()
	if err != nil {
		return raw, nil
	}
	return []byte(out), nil
}

func annotateParamComments(mapNode *yaml.Node, props map[string]fnv1alpha1.JSONSchemaProps) {
	if mapNode == nil || mapNode.Kind != yaml.MappingNode || len(props) == 0 {
		return
	}
	for i := 0; i+1 < len(mapNode.Content); i += 2 {
		keyNode := mapNode.Content[i]
		valNode := mapNode.Content[i+1]
		prop, ok := props[keyNode.Value]
		if !ok {
			continue
		}
		if desc := strings.TrimSpace(prop.Description); desc != "" {
			keyNode.HeadComment = formatYAMLHeadComment(desc)
		}
		if valNode != nil && valNode.Kind == yaml.MappingNode && len(prop.Properties) > 0 {
			annotateParamComments(valNode, prop.Properties)
		}
	}
}

func formatYAMLHeadComment(desc string) string {
	lines := strings.Split(strings.TrimSpace(desc), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out = append(out, "#")
		} else {
			out = append(out, "# "+trimmed)
		}
	}
	return strings.Join(out, "\n")
}
