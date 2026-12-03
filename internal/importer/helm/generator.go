package helm

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"helm.sh/helm/v3/pkg/chart"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

const maxSubTogglesPerFeature = 6

var (
	paramPlaceholderRegex = regexp.MustCompile(`\$\{params\.([A-Za-z0-9_.-]+)\}`)
	whenParamRefRegex     = regexp.MustCompile(`\bparams\.([A-Za-z0-9_.-]+)\b`)
)

// GeneratedFeature bundles the KRM FeatureDefinition blueprint and default ApplyFeature config
// emitted for a single extracted Helm feature.
type GeneratedFeature struct {
	Name        string
	Definition  fnv1alpha1.FeatureDefinition
	ApplyConfig fnv1alpha1.ApplyFeature
}

// GenerateInput bundles inputs for sentinel-instrumented KRM feature generation.
type GenerateInput struct {
	Chart          *chart.Chart
	BaseRequest    RenderRequest
	NormalizeOpts  NormalizeOptions
	BaseSet        *NormalizedSet
	FeatureSpecs   map[string]kilnv1alpha1.FeatureSpec
	AutoDiscovered map[string]bool
}

// GenerationResult contains the baseline resource set (after extracting default-enabled feature resources)
// and all generated KRM feature blueprints.
type GenerationResult struct {
	BaseResources      map[ResourceKey]*yaml.RNode
	Features           []GeneratedFeature
	ActiveFeatureSpecs map[string]kilnv1alpha1.FeatureSpec
	HasChecksumTargets bool
	Diagnostics        []importer.Diagnostic
}

type singleFeatureOutcome struct {
	feature       *GeneratedFeature
	resolvedSpec  kilnv1alpha1.FeatureSpec
	extractedKeys []ResourceKey
	hasChecksum   bool
	diagnostics   []importer.Diagnostic
	skipped       bool
}

// GenerateFeatures performs sentinel-instrumented differential renders for each resolved FeatureSpec
// and produces Kpt-native FeatureDefinition and ApplyFeature KRM resources.
func GenerateFeatures(in GenerateInput) (*GenerationResult, error) {
	baseResources := make(map[ResourceKey]*yaml.RNode, len(in.BaseSet.Resources))
	for k, v := range in.BaseSet.Resources {
		baseResources[k] = v.Copy()
	}

	if len(in.FeatureSpecs) == 0 {
		return &GenerationResult{
			BaseResources:      baseResources,
			Features:           []GeneratedFeature{},
			ActiveFeatureSpecs: map[string]kilnv1alpha1.FeatureSpec{},
			HasChecksumTargets: in.BaseSet.HasChecksumTargets,
			Diagnostics:        []importer.Diagnostic{},
		}, nil
	}

	// Evaluate more-specific (deeper) features before parent features so specialized
	// default-enabled sub-features claim their exclusive resources before parent components.
	evalOrder := make([]string, 0, len(in.FeatureSpecs))
	for name := range in.FeatureSpecs {
		evalOrder = append(evalOrder, name)
	}
	sort.Slice(evalOrder, func(i, j int) bool {
		di := strings.Count(evalOrder[i], "-")
		dj := strings.Count(evalOrder[j], "-")
		if di != dj {
			return di > dj
		}
		return evalOrder[i] < evalOrder[j]
	})

	features := make([]GeneratedFeature, 0, len(evalOrder))
	activeSpecs := make(map[string]kilnv1alpha1.FeatureSpec, len(evalOrder))
	claimedDefaultResources := map[ResourceKey]bool{}
	var keysToRemoveFromBase []ResourceKey
	var diags []importer.Diagnostic
	hasChecksum := in.BaseSet.HasChecksumTargets

	for _, name := range evalOrder {
		fSpec := in.FeatureSpecs[name]
		isAuto := in.AutoDiscovered[name]
		outcome, err := generateSingleFeature(
			in,
			name,
			fSpec,
			isAuto,
			claimedDefaultResources,
		)
		if err != nil {
			return nil, fmt.Errorf("generating feature %q: %w", name, err)
		}
		diags = append(diags, outcome.diagnostics...)
		if outcome.skipped {
			continue
		}
		keysToRemoveFromBase = append(keysToRemoveFromBase, outcome.extractedKeys...)
		if outcome.hasChecksum {
			hasChecksum = true
		}
		activeSpecs[name] = outcome.resolvedSpec
		features = append(features, *outcome.feature)
	}

	for _, k := range keysToRemoveFromBase {
		delete(baseResources, k)
	}

	// Order Kptfile mutators so default-enabled parent components synthesize their resources
	// before optional/child add-on mutators execute, with deterministic alphabetical tie-breaking.
	sort.Slice(features, func(i, j int) bool {
		fi := activeSpecs[features[i].Name]
		fj := activeSpecs[features[j].Name]
		if fi.DefaultEnable != fj.DefaultEnable {
			return fi.DefaultEnable && !fj.DefaultEnable
		}
		di := strings.Count(features[i].Name, "-")
		dj := strings.Count(features[j].Name, "-")
		if di != dj {
			return di < dj
		}
		return features[i].Name < features[j].Name
	})

	return &GenerationResult{
		BaseResources:      baseResources,
		Features:           features,
		ActiveFeatureSpecs: activeSpecs,
		HasChecksumTargets: hasChecksum,
		Diagnostics:        diags,
	}, nil
}

func generateSingleFeature(
	in GenerateInput,
	featureName string,
	fSpec kilnv1alpha1.FeatureSpec,
	isAuto bool,
	claimedDefaultResources map[ResourceKey]bool,
) (*singleFeatureOutcome, error) {
	currentBase := in.BaseSet.Resources
	inactiveMap := currentBase
	var extractedDefaultKeys []ResourceKey
	var diags []importer.Diagnostic

	// When a feature is enabled by default in the chart, render its disabled state to find its inactive baseline.
	if fSpec.DefaultEnable && len(fSpec.DisableValues) > 0 {
		disabledReq := in.BaseRequest
		disabledReq.Values = MergeMaps(in.BaseRequest.Values, fSpec.DisableValues)
		rawDisabled, err := RenderChart(in.Chart, disabledReq)
		if err != nil {
			if isAuto {
				return &singleFeatureOutcome{
					skipped: true,
					diagnostics: []importer.Diagnostic{{
						Severity: importer.SeverityWarning,
						Resource: featureName,
						Message:  fmt.Sprintf("skipping candidate feature %q: rendering disabled state failed: %v", featureName, err),
					}},
				}, nil
			}
			return nil, fmt.Errorf("rendering disabled baseline: %w", err)
		}
		normDisabled, err := NormalizeRender(rawDisabled, in.NormalizeOpts)
		if err != nil {
			if isAuto {
				return &singleFeatureOutcome{
					skipped: true,
					diagnostics: []importer.Diagnostic{{
						Severity: importer.SeverityWarning,
						Resource: featureName,
						Message:  fmt.Sprintf("skipping candidate feature %q: normalizing disabled state failed: %v", featureName, err),
					}},
				}, nil
			}
			return nil, fmt.Errorf("normalizing disabled baseline: %w", err)
		}
		inactiveMap = normDisabled.Resources
		for k := range currentBase {
			if _, stillPresent := inactiveMap[k]; !stillPresent {
				extractedDefaultKeys = append(extractedDefaultKeys, k)
			}
		}
	}

	bindings := BuildSentinelBindings(featureName, fSpec)
	subToggles := findBooleanSubToggles(fSpec)
	defaultBoolMap := make(map[string]bool, len(subToggles))
	for _, st := range subToggles {
		defaultBoolMap[st] = false
	}

	setA, setB, activeBindings, err := renderCompatibleProbes(
		in.Chart,
		in.BaseRequest,
		in.NormalizeOpts,
		inactiveMap,
		fSpec,
		bindings,
		defaultBoolMap,
	)
	if err != nil {
		if isAuto {
			return &singleFeatureOutcome{
				skipped: true,
				diagnostics: []importer.Diagnostic{{
					Severity: importer.SeverityWarning,
					Resource: featureName,
					Message:  fmt.Sprintf("skipping candidate feature %q: %v", featureName, err),
				}},
			}, nil
		}
		return nil, err
	}
	bindings = activeBindings
	diags = append(diags, setA.Diagnostics...)

	// Render each nested boolean sub-toggle (e.g. `tls.enabled = true`) to capture conditional sub-patches.
	type subTogglePair struct {
		paramName string
		setA      *NormalizedSet
		setB      *NormalizedSet
	}
	var toggleRenders []subTogglePair
	for _, st := range subToggles {
		overrides := make(map[string]bool, len(defaultBoolMap))
		for k, v := range defaultBoolMap {
			overrides[k] = v
		}
		overrides[st] = true

		subA, errA := renderNormalizedVariant(in.Chart, in.BaseRequest, in.NormalizeOpts, fSpec, bindings, false, overrides)
		if errA != nil {
			if !isAuto {
				return nil, fmt.Errorf("rendering sub-toggle %q probe a: %w", st, errA)
			}
			continue
		}
		subB := subA
		if len(bindings) > 0 {
			var errB error
			subB, errB = renderNormalizedVariant(in.Chart, in.BaseRequest, in.NormalizeOpts, fSpec, bindings, true, overrides)
			if errB != nil {
				if !isAuto {
					return nil, fmt.Errorf("rendering sub-toggle %q probe b: %w", st, errB)
				}
				continue
			}
		}
		toggleRenders = append(toggleRenders, subTogglePair{
			paramName: st,
			setA:      subA,
			setB:      subB,
		})
	}

	addedKeys := sortedResourceKeysDiff(setA.Resources, inactiveMap)
	emittedKeys := map[ResourceKey]bool{}
	resourceTemplates := make([]fnv1alpha1.ResourceTemplate, 0, len(addedKeys))

	for _, k := range addedKeys {
		if fSpec.DefaultEnable && claimedDefaultResources[k] {
			continue
		}
		mapA, err := NodeToMap(setA.Resources[k])
		if err != nil {
			return nil, err
		}
		var mapB map[string]any
		if nodeB, ok := setB.Resources[k]; ok {
			mapB, _ = NodeToMap(nodeB)
		}

		paramMap := ParameterizeValue(mapA, mapB, bindings).(map[string]any)
		attachFeatureAnnotation(paramMap, featureName)

		var patches []fnv1alpha1.TemplatePatch
		for _, tr := range toggleRenders {
			subNodeA, ok := tr.setA.Resources[k]
			if !ok {
				continue
			}
			subMapA, err := NodeToMap(subNodeA)
			if err != nil {
				continue
			}
			var subMapB map[string]any
			if subNodeB, okB := tr.setB.Resources[k]; okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			whenExpr := fmt.Sprintf("params.%s", tr.paramName)
			subDiffs := diffMaps(mapA, subMapA, subMapB, "", bindings)
			for _, d := range subDiffs {
				patches = append(patches, fnv1alpha1.TemplatePatch{
					When:  whenExpr,
					Op:    d.op,
					Path:  d.path,
					Value: d.value,
				})
			}
		}

		emittedKeys[k] = true
		if fSpec.DefaultEnable {
			claimedDefaultResources[k] = true
		}
		resourceTemplates = append(resourceTemplates, fnv1alpha1.ResourceTemplate{
			Template: paramMap,
			Patches:  patches,
		})
	}

	// Capture whole resources synthesized conditionally by nested sub-toggles (e.g. `serviceMonitor.enabled`).
	for _, tr := range toggleRenders {
		subAdded := sortedResourceKeysDiff(tr.setA.Resources, inactiveMap)
		for _, k := range subAdded {
			if emittedKeys[k] {
				continue
			}
			if _, inPrimary := setA.Resources[k]; inPrimary {
				continue
			}
			subMapA, err := NodeToMap(tr.setA.Resources[k])
			if err != nil {
				continue
			}
			var subMapB map[string]any
			if subNodeB, okB := tr.setB.Resources[k]; okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			paramMap := ParameterizeValue(subMapA, subMapB, bindings).(map[string]any)
			attachFeatureAnnotation(paramMap, featureName)
			emittedKeys[k] = true
			resourceTemplates = append(resourceTemplates, fnv1alpha1.ResourceTemplate{
				When:     fmt.Sprintf("params.%s", tr.paramName),
				Template: paramMap,
			})
		}
	}

	commonKeys := sortedResourceKeysCommon(inactiveMap, setA.Resources)
	var mutations []fnv1alpha1.FieldMutation
	for _, k := range commonKeys {
		baseNode := inactiveMap[k]
		featNodeA := setA.Resources[k]

		baseMap, err := NodeToMap(baseNode)
		if err != nil {
			return nil, err
		}
		mapA, err := NodeToMap(featNodeA)
		if err != nil {
			return nil, err
		}
		var mapB map[string]any
		if nodeB, ok := setB.Resources[k]; ok {
			mapB, _ = NodeToMap(nodeB)
		}

		target := fnv1alpha1.TargetSelector{
			APIVersion: baseNode.GetApiVersion(),
			Kind:       k.Kind,
			Namespace:  k.Namespace,
			Name:       k.Name,
		}

		diffs := diffMaps(baseMap, mapA, mapB, "", bindings)
		for _, d := range diffs {
			mutations = append(mutations, fnv1alpha1.FieldMutation{
				Target:       target,
				Op:           d.op,
				Path:         d.path,
				Value:        d.value,
				DefaultValue: d.defaultValue,
			})
		}

		for _, tr := range toggleRenders {
			subNodeA, ok := tr.setA.Resources[k]
			if !ok {
				continue
			}
			subMapA, err := NodeToMap(subNodeA)
			if err != nil {
				continue
			}
			var subMapB map[string]any
			if subNodeB, okB := tr.setB.Resources[k]; okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			whenExpr := fmt.Sprintf("params.%s", tr.paramName)
			subDiffs := diffMaps(mapA, subMapA, subMapB, "", bindings)
			for _, d := range subDiffs {
				mutations = append(mutations, fnv1alpha1.FieldMutation{
					Target:       target,
					When:         whenExpr,
					Op:           d.op,
					Path:         d.path,
					Value:        d.value,
					DefaultValue: d.defaultValue,
				})
			}
		}
	}

	// Skip inert auto-discovered toggles that neither synthesize resources nor mutate any fields.
	if isAuto && len(resourceTemplates) == 0 && len(mutations) == 0 {
		return &singleFeatureOutcome{
			skipped:     true,
			diagnostics: diags,
		}, nil
	}

	effectiveSpec := fSpec
	if isAuto && len(effectiveSpec.Params) > 0 {
		effectiveSpec = pruneUnreferencedParams(effectiveSpec, resourceTemplates, mutations)
	}

	schema := buildFeatureSchema(effectiveSpec)
	def := fnv1alpha1.FeatureDefinition{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: fnv1alpha1.APIVersion,
			Kind:       fnv1alpha1.KindFeatureDefinition,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: featureName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Spec: fnv1alpha1.FeatureDefinitionSpec{
			Description: effectiveSpec.Description,
			Schema:      schema,
			Resources:   resourceTemplates,
			Mutations:   mutations,
		},
	}

	applyCfg := fnv1alpha1.ApplyFeature{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: fnv1alpha1.APIVersion,
			Kind:       fnv1alpha1.KindApplyFeature,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: featureName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Spec: fnv1alpha1.ApplyFeatureSpec{
			DefinitionRef: fmt.Sprintf("functions/feature-%s.yaml", featureName),
			Enabled:       effectiveSpec.DefaultEnable,
			Params:        buildDefaultParamsMap(effectiveSpec),
		},
	}

	return &singleFeatureOutcome{
		feature: &GeneratedFeature{
			Name:        featureName,
			Definition:  def,
			ApplyConfig: applyCfg,
		},
		resolvedSpec:  effectiveSpec,
		extractedKeys: extractedDefaultKeys,
		hasChecksum:   setA.HasChecksumTargets,
		diagnostics:   diags,
	}, nil
}

func renderCompatibleProbes(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	inactiveMap map[ResourceKey]*yaml.RNode,
	fSpec kilnv1alpha1.FeatureSpec,
	bindings []SentinelBinding,
	boolOverrides map[string]bool,
) (*NormalizedSet, *NormalizedSet, []SentinelBinding, error) {
	if len(bindings) == 0 {
		setA, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("rendering feature variant: %w", err)
		}
		return setA, setA, nil, nil
	}

	var expectedKeys []ResourceKey
	setA, errA := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
	needsFallbackCheck := errA != nil || len(sortedResourceKeysDiff(setA.Resources, inactiveMap)) == 0
	if needsFallbackCheck {
		emptySetA, baseErr := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
		if errA != nil && baseErr != nil {
			return nil, nil, nil, fmt.Errorf("rendering sentinel probe a: %w", errA)
		}
		if baseErr == nil {
			expectedKeys = sortedResourceKeysDiff(emptySetA.Resources, inactiveMap)
		}
		if errA != nil || (len(expectedKeys) > 0 && !containsAllKeys(setA.Resources, expectedKeys)) {
			bindings = filterWorkingBindings(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides, expectedKeys)
			if len(bindings) == 0 && baseErr == nil {
				return emptySetA, emptySetA, nil, nil
			}
			setA, errA = renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
			if errA != nil {
				if baseErr == nil {
					return emptySetA, emptySetA, nil, nil
				}
				return nil, nil, nil, fmt.Errorf("rendering sentinel probe a: %w", errA)
			}
		}
	}

	if len(bindings) == 0 {
		return setA, setA, nil, nil
	}

	setB, errB := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides)
	if errB != nil || (len(expectedKeys) > 0 && !containsAllKeys(setB.Resources, expectedKeys)) {
		bindings = filterWorkingBindings(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides, expectedKeys)
		if len(bindings) == 0 {
			emptySet, emptyErr := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
			if emptyErr != nil {
				return nil, nil, nil, fmt.Errorf("rendering sentinel probe b: %w", errB)
			}
			return emptySet, emptySet, nil, nil
		}
		reA, reErrA := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
		reB, reErrB := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides)
		if reErrA != nil || reErrB != nil {
			emptySet, emptyErr := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
			if emptyErr != nil {
				return nil, nil, nil, fmt.Errorf("rendering sentinel probe b: %w", errB)
			}
			return emptySet, emptySet, nil, nil
		}
		return reA, reB, bindings, nil
	}

	return setA, setB, bindings, nil
}

func filterWorkingBindings(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	fSpec kilnv1alpha1.FeatureSpec,
	candidates []SentinelBinding,
	useProbeB bool,
	boolOverrides map[string]bool,
	expectedKeys []ResourceKey,
) []SentinelBinding {
	if len(candidates) == 0 {
		return nil
	}
	if set, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, candidates, useProbeB, boolOverrides); err == nil &&
		containsAllKeys(set.Resources, expectedKeys) {
		return candidates
	}
	if len(candidates) == 1 {
		return nil
	}
	mid := len(candidates) / 2
	left := filterWorkingBindings(chrt, baseReq, normOpts, fSpec, candidates[:mid], useProbeB, boolOverrides, expectedKeys)
	right := filterWorkingBindings(chrt, baseReq, normOpts, fSpec, candidates[mid:], useProbeB, boolOverrides, expectedKeys)
	combined := make([]SentinelBinding, 0, len(left)+len(right))
	combined = append(combined, left...)
	combined = append(combined, right...)
	if len(combined) > 0 {
		if set, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, combined, useProbeB, boolOverrides); err != nil ||
			!containsAllKeys(set.Resources, expectedKeys) {
			if len(left) >= len(right) {
				return left
			}
			return right
		}
	}
	return combined
}

func containsAllKeys(resources map[ResourceKey]*yaml.RNode, required []ResourceKey) bool {
	for _, k := range required {
		if _, ok := resources[k]; !ok {
			return false
		}
	}
	return true
}

func pruneUnreferencedParams(
	fSpec kilnv1alpha1.FeatureSpec,
	resources []fnv1alpha1.ResourceTemplate,
	mutations []fnv1alpha1.FieldMutation,
) kilnv1alpha1.FeatureSpec {
	referenced := map[string]bool{}
	for _, rt := range resources {
		collectWhenRefs(rt.When, referenced)
		collectValueRefs(rt.Template, referenced)
		for _, p := range rt.Patches {
			collectWhenRefs(p.When, referenced)
			collectValueRefs(p.Value, referenced)
		}
	}
	for _, m := range mutations {
		collectWhenRefs(m.When, referenced)
		collectValueRefs(m.Value, referenced)
	}

	filtered := make(map[string]kilnv1alpha1.ParamSpec, len(referenced))
	for name, p := range fSpec.Params {
		if referenced[name] || p.Required {
			filtered[name] = p
			if p.TogglePath != "" {
				if toggleSpec, ok := fSpec.Params[p.TogglePath]; ok {
					filtered[p.TogglePath] = toggleSpec
				}
			}
		}
	}
	out := fSpec
	out.Params = filtered
	return out
}

func collectWhenRefs(expr string, dst map[string]bool) {
	for _, m := range whenParamRefRegex.FindAllStringSubmatch(expr, -1) {
		if len(m) == 2 {
			dst[m[1]] = true
		}
	}
}

func collectValueRefs(v any, dst map[string]bool) {
	switch typed := v.(type) {
	case string:
		for _, m := range paramPlaceholderRegex.FindAllStringSubmatch(typed, -1) {
			if len(m) == 2 {
				dst[m[1]] = true
			}
		}
	case map[string]any:
		for _, val := range typed {
			collectValueRefs(val, dst)
		}
	case []any:
		for _, item := range typed {
			collectValueRefs(item, dst)
		}
	}
}

func renderNormalizedVariant(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	fSpec kilnv1alpha1.FeatureSpec,
	bindings []SentinelBinding,
	useProbeB bool,
	boolOverrides map[string]bool,
) (*NormalizedSet, error) {
	vals, err := InjectSentinels(baseReq.Values, fSpec, bindings, useProbeB, boolOverrides)
	if err != nil {
		return nil, err
	}
	apis := mergeUniqueStrings(baseReq.APIVersions, fSpec.APIVersions)

	req := RenderRequest{
		ReleaseName: baseReq.ReleaseName,
		Namespace:   baseReq.Namespace,
		KubeVersion: baseReq.KubeVersion,
		APIVersions: apis,
		Values:      vals,
		IncludeCRDs: baseReq.IncludeCRDs,
		IsStrict:    baseReq.IsStrict,
	}

	raw, err := RenderChart(chrt, req)
	if err != nil {
		return nil, err
	}
	return NormalizeRender(raw, normOpts)
}

type fieldDiff struct {
	op           string
	path         string
	value        any
	defaultValue any
}

func diffMaps(
	base map[string]any,
	featA map[string]any,
	featB map[string]any,
	prefix string,
	bindings []SentinelBinding,
) []fieldDiff {
	keySet := map[string]bool{}
	for k := range base {
		keySet[k] = true
	}
	for k := range featA {
		keySet[k] = true
	}
	keys := sortedStringKeys(keySet)

	var out []fieldDiff
	for _, k := range keys {
		// Ignore dynamic pod checksum annotations when diffing; pod-checksum mutator owns them at render time.
		if strings.HasSuffix(prefix, "metadata.annotations") &&
			(strings.HasPrefix(k, "checksum/") || k == kilnv1alpha1.AnnotationChecksumTargets) {
			continue
		}

		currPath := joinFieldPath(prefix, k)
		vb, hasBase := base[k]
		va, hasFeat := featA[k]
		var vProbeB any
		if featB != nil {
			vProbeB = featB[k]
		}

		if !hasFeat && hasBase {
			out = append(out, fieldDiff{
				op:           "remove",
				path:         currPath,
				defaultValue: vb,
			})
			continue
		}
		if hasFeat && !hasBase {
			out = append(out, fieldDiff{
				op:    "set",
				path:  currPath,
				value: ParameterizeValue(va, vProbeB, bindings),
			})
			continue
		}
		if reflect.DeepEqual(vb, va) && (featB == nil || reflect.DeepEqual(va, vProbeB)) {
			continue
		}

		baseSub, okBaseMap := vb.(map[string]any)
		featSubA, okFeatMap := va.(map[string]any)
		if okBaseMap && okFeatMap {
			featSubB, _ := vProbeB.(map[string]any)
			out = append(out, diffMaps(baseSub, featSubA, featSubB, currPath, bindings)...)
			continue
		}

		baseSlice, okBaseSlice := vb.([]any)
		featSliceA, okFeatSlice := va.([]any)
		if okBaseSlice && okFeatSlice {
			featSliceB, _ := vProbeB.([]any)
			sliceDiffs, handled := diffKeyedSlices(baseSlice, featSliceA, featSliceB, currPath, bindings)
			if handled {
				out = append(out, sliceDiffs...)
				continue
			}
		}

		out = append(out, fieldDiff{
			op:           "set",
			path:         currPath,
			value:        ParameterizeValue(va, vProbeB, bindings),
			defaultValue: bValIfPresent(vb),
		})
	}
	return out
}

func bValIfPresent(v any) any {
	return v
}

func diffKeyedSlices(
	baseSlice []any,
	featSliceA []any,
	featSliceB []any,
	slicePath string,
	bindings []SentinelBinding,
) ([]fieldDiff, bool) {
	mergeKey := detectSliceMergeKey(baseSlice, featSliceA)
	if mergeKey == "" {
		return nil, false
	}

	baseByKey := indexSliceByKey(baseSlice, mergeKey)
	featAByKey := indexSliceByKey(featSliceA, mergeKey)
	featBByKey := indexSliceByKey(featSliceB, mergeKey)

	allKeysSet := map[string]bool{}
	for k := range baseByKey {
		allKeysSet[k] = true
	}
	for k := range featAByKey {
		allKeysSet[k] = true
	}
	allKeys := sortedStringKeys(allKeysSet)

	var out []fieldDiff
	for _, itemKey := range allKeys {
		bItem, inBase := baseByKey[itemKey]
		aItem, inFeat := featAByKey[itemKey]
		bProbeItem := featBByKey[itemKey]
		selectorPath := fmt.Sprintf("%s[%s=%s]", slicePath, mergeKey, itemKey)

		if inFeat && !inBase {
			out = append(out, fieldDiff{
				op:    "listAppend",
				path:  selectorPath,
				value: ParameterizeValue(aItem, bProbeItem, bindings),
			})
			continue
		}
		if !inFeat && inBase {
			out = append(out, fieldDiff{
				op:           "remove",
				path:         selectorPath,
				defaultValue: bItem,
			})
			continue
		}
		if !reflect.DeepEqual(bItem, aItem) || (bProbeItem != nil && !reflect.DeepEqual(aItem, bProbeItem)) {
			// If top-level fields of a named item (such as volume emptyDir -> persistentVolumeClaim) changed,
			// emit a clean item-level replacement with defaultValue so toggling back restores the exact item.
			out = append(out, fieldDiff{
				op:           "set",
				path:         selectorPath,
				value:        ParameterizeValue(aItem, bProbeItem, bindings),
				defaultValue: bItem,
			})
		}
	}
	return out, true
}

func detectSliceMergeKey(a, b []any) string {
	combined := append([]any{}, a...)
	combined = append(combined, b...)
	if len(combined) == 0 {
		return ""
	}
	for _, candidate := range []string{"name", "containerPort"} {
		allHave := true
		for _, elem := range combined {
			m, ok := elem.(map[string]any)
			if !ok {
				return ""
			}
			if _, hasKey := m[candidate]; !hasKey {
				allHave = false
				break
			}
		}
		if allHave {
			return candidate
		}
	}
	return ""
}

func indexSliceByKey(items []any, key string) map[string]map[string]any {
	out := make(map[string]map[string]any, len(items))
	for _, elem := range items {
		m, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if kv, has := m[key]; has {
			out[fmt.Sprint(kv)] = m
		}
	}
	return out
}

func buildFeatureSchema(fSpec kilnv1alpha1.FeatureSpec) fnv1alpha1.FeatureSchema {
	root := fnv1alpha1.JSONSchemaProps{
		Type:       "object",
		Properties: map[string]fnv1alpha1.JSONSchemaProps{},
	}

	paramNames := sortedStringKeys(fSpec.Params)
	var celRules []fnv1alpha1.CELValidationRule

	for _, name := range paramNames {
		p := fSpec.Params[name]
		schemaType := p.Type
		pattern := p.Pattern
		if schemaType == "quantity" {
			schemaType = "string"
			if pattern == "" {
				pattern = `^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei)?$`
			}
		}
		if schemaType == "" {
			schemaType = "string"
		}

		prop := fnv1alpha1.JSONSchemaProps{
			Type:        schemaType,
			Format:      p.Format,
			Pattern:     pattern,
			Description: p.Description,
			Default:     p.Default,
			Enum:        p.Enum,
		}
		if schemaType == "array" {
			prop.Items = &fnv1alpha1.JSONSchemaProps{Type: "string"}
		}

		insertNestedSchemaProp(&root, strings.Split(name, "."), prop, p.Required && p.TogglePath == "")

		if p.TogglePath != "" && (p.Required || isSecretOrRequiredSubfield(name, p)) {
			msg := p.RequiredMsg
			if msg == "" {
				msg = fmt.Sprintf("params.%s is required when params.%s is true", name, p.TogglePath)
			}
			celRules = append(celRules, fnv1alpha1.CELValidationRule{
				Rule:    fmt.Sprintf("!self.%s || size(self.%s) > 0", p.TogglePath, name),
				Message: msg,
			})
		}
	}

	if len(root.Properties) == 0 {
		root.Properties = nil
	}
	root.XKubernetesValidations = celRules
	return fnv1alpha1.FeatureSchema{OpenAPIV3Schema: root}
}

func isSecretOrRequiredSubfield(name string, p kilnv1alpha1.ParamSpec) bool {
	if p.Type != "string" {
		return false
	}
	lower := strings.ToLower(name)
	return strings.Contains(lower, "secretname") && isEmptyDefault(p.Default)
}

func insertNestedSchemaProp(
	curr *fnv1alpha1.JSONSchemaProps,
	parts []string,
	leaf fnv1alpha1.JSONSchemaProps,
	markRequired bool,
) {
	if curr.Properties == nil {
		curr.Properties = map[string]fnv1alpha1.JSONSchemaProps{}
	}
	head := parts[0]
	if len(parts) == 1 {
		curr.Properties[head] = leaf
		if markRequired && !containsString(curr.Required, head) {
			curr.Required = append(curr.Required, head)
			sort.Strings(curr.Required)
		}
		return
	}

	child, exists := curr.Properties[head]
	if !exists {
		child = fnv1alpha1.JSONSchemaProps{
			Type:       "object",
			Properties: map[string]fnv1alpha1.JSONSchemaProps{},
		}
	}
	insertNestedSchemaProp(&child, parts[1:], leaf, markRequired)
	curr.Properties[head] = child
}

func buildDefaultParamsMap(fSpec kilnv1alpha1.FeatureSpec) map[string]any {
	out := map[string]any{}
	names := sortedStringKeys(fSpec.Params)
	for _, name := range names {
		p := fSpec.Params[name]
		defVal := p.Default
		if defVal == nil {
			switch p.Type {
			case "boolean":
				defVal = false
			case "array":
				defVal = []any{}
			default:
				defVal = ""
			}
		}
		_ = SetHelmPath(out, name, defVal)
	}
	return out
}

func findBooleanSubToggles(fSpec kilnv1alpha1.FeatureSpec) []string {
	var out []string
	for name, p := range fSpec.Params {
		if p.Type != "boolean" {
			continue
		}
		if defB, ok := p.Default.(bool); ok && defB {
			continue
		}
		if strings.HasSuffix(name, ".enabled") || strings.HasSuffix(name, ".create") || strings.HasSuffix(name, ".install") {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	if len(out) > maxSubTogglesPerFeature {
		out = out[:maxSubTogglesPerFeature]
	}
	return out
}

func attachFeatureAnnotation(res map[string]any, featureName string) {
	meta, _ := res["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		res["metadata"] = meta
	}
	annos, _ := meta["annotations"].(map[string]any)
	if annos == nil {
		annos = map[string]any{}
		meta["annotations"] = annos
	}
	annos[kilnv1alpha1.AnnotationFeature] = featureName
}

func joinFieldPath(prefix, key string) string {
	escapedKey := key
	if strings.ContainsAny(key, "./") {
		escapedKey = fmt.Sprintf("[%q]", key)
		if prefix == "" {
			return escapedKey
		}
		return prefix + escapedKey
	}
	if prefix == "" {
		return escapedKey
	}
	return prefix + "." + escapedKey
}

func sortedResourceKeysDiff(a, b map[ResourceKey]*yaml.RNode) []ResourceKey {
	var out []ResourceKey
	for k := range a {
		if _, exists := b[k]; !exists {
			out = append(out, k)
		}
	}
	sortResourceKeys(out)
	return out
}

func sortedResourceKeysCommon(a, b map[ResourceKey]*yaml.RNode) []ResourceKey {
	var out []ResourceKey
	for k := range a {
		if _, exists := b[k]; exists {
			out = append(out, k)
		}
	}
	sortResourceKeys(out)
	return out
}

func sortResourceKeys(keys []ResourceKey) {
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].String() < keys[j].String()
	})
}
