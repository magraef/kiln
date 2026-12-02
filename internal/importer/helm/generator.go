package helm

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"helm.sh/helm/v3/pkg/chart"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// GeneratedFeature bundles the KRM FeatureDefinition blueprint and default ApplyFeature config
// emitted for a single extracted Helm feature.
type GeneratedFeature struct {
	Name        string
	Definition  fnv1alpha1.FeatureDefinition
	ApplyConfig fnv1alpha1.ApplyFeature
}

// GenerationResult contains the baseline resource set (after extracting default-enabled feature resources)
// and all generated KRM feature blueprints.
type GenerationResult struct {
	BaseResources      map[ResourceKey]*yaml.RNode
	Features           []GeneratedFeature
	HasChecksumTargets bool
	Diagnostics        []importer.Diagnostic
}

// GenerateFeatures performs sentinel-instrumented differential renders for each resolved FeatureSpec
// and produces Kpt-native FeatureDefinition and ApplyFeature KRM resources.
func GenerateFeatures(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	baseSet *NormalizedSet,
	featureSpecs map[string]kilnv1alpha1.FeatureSpec,
) (*GenerationResult, error) {
	baseResources := make(map[ResourceKey]*yaml.RNode, len(baseSet.Resources))
	for k, v := range baseSet.Resources {
		baseResources[k] = v.Copy()
	}

	if len(featureSpecs) == 0 {
		return &GenerationResult{
			BaseResources:      baseResources,
			Features:           []GeneratedFeature{},
			HasChecksumTargets: baseSet.HasChecksumTargets,
			Diagnostics:        []importer.Diagnostic{},
		}, nil
	}

	featureNames := make([]string, 0, len(featureSpecs))
	for name := range featureSpecs {
		featureNames = append(featureNames, name)
	}
	sort.Strings(featureNames)

	features := make([]GeneratedFeature, 0, len(featureNames))
	var keysToRemoveFromBase []ResourceKey
	var diags []importer.Diagnostic
	hasChecksum := baseSet.HasChecksumTargets

	for _, name := range featureNames {
		fSpec := featureSpecs[name]
		genFeat, extractedKeys, featChecksum, featDiags, err := generateSingleFeature(
			chrt,
			baseReq,
			normOpts,
			baseSet.Resources,
			name,
			fSpec,
		)
		if err != nil {
			return nil, fmt.Errorf("generating feature %q: %w", name, err)
		}
		keysToRemoveFromBase = append(keysToRemoveFromBase, extractedKeys...)
		if featChecksum {
			hasChecksum = true
		}
		diags = append(diags, featDiags...)
		features = append(features, *genFeat)
	}

	for _, k := range keysToRemoveFromBase {
		delete(baseResources, k)
	}

	return &GenerationResult{
		BaseResources:      baseResources,
		Features:           features,
		HasChecksumTargets: hasChecksum,
		Diagnostics:        diags,
	}, nil
}

func generateSingleFeature(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	currentBase map[ResourceKey]*yaml.RNode,
	featureName string,
	fSpec kilnv1alpha1.FeatureSpec,
) (*GeneratedFeature, []ResourceKey, bool, []importer.Diagnostic, error) {
	inactiveMap := currentBase
	var extractedDefaultKeys []ResourceKey
	var diags []importer.Diagnostic

	// When a feature is enabled by default in the chart, render its disabled state to find its inactive baseline.
	if fSpec.DefaultEnable && len(fSpec.DisableValues) > 0 {
		disabledReq := baseReq
		disabledReq.Values = MergeMaps(baseReq.Values, fSpec.DisableValues)
		rawDisabled, err := RenderChart(chrt, disabledReq)
		if err != nil {
			return nil, nil, false, nil, fmt.Errorf("rendering disabled baseline: %w", err)
		}
		normDisabled, err := NormalizeRender(rawDisabled, normOpts)
		if err != nil {
			return nil, nil, false, nil, fmt.Errorf("normalizing disabled baseline: %w", err)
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

	setA, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, defaultBoolMap)
	if err != nil {
		return nil, nil, false, nil, fmt.Errorf("rendering sentinel probe a: %w", err)
	}
	setB, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, defaultBoolMap)
	if err != nil {
		return nil, nil, false, nil, fmt.Errorf("rendering sentinel probe b: %w", err)
	}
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

		subA, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, overrides)
		if err != nil {
			return nil, nil, false, nil, fmt.Errorf("rendering sub-toggle %q probe a: %w", st, err)
		}
		subB, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, overrides)
		if err != nil {
			return nil, nil, false, nil, fmt.Errorf("rendering sub-toggle %q probe b: %w", st, err)
		}
		toggleRenders = append(toggleRenders, subTogglePair{
			paramName: st,
			setA:      subA,
			setB:      subB,
		})
	}

	addedKeys := sortedResourceKeysDiff(setA.Resources, inactiveMap)
	resourceTemplates := make([]fnv1alpha1.ResourceTemplate, 0, len(addedKeys))
	for _, k := range addedKeys {
		mapA, err := NodeToMap(setA.Resources[k])
		if err != nil {
			return nil, nil, false, nil, err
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

		resourceTemplates = append(resourceTemplates, fnv1alpha1.ResourceTemplate{
			Template: paramMap,
			Patches:  patches,
		})
	}

	commonKeys := sortedResourceKeysCommon(inactiveMap, setA.Resources)
	var mutations []fnv1alpha1.FieldMutation
	for _, k := range commonKeys {
		baseNode := inactiveMap[k]
		featNodeA := setA.Resources[k]

		baseMap, err := NodeToMap(baseNode)
		if err != nil {
			return nil, nil, false, nil, err
		}
		mapA, err := NodeToMap(featNodeA)
		if err != nil {
			return nil, nil, false, nil, err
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

	schema := buildFeatureSchema(fSpec)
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
			Description: fSpec.Description,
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
			Enabled:       fSpec.DefaultEnable,
			Params:        buildDefaultParamsMap(fSpec),
		},
	}

	return &GeneratedFeature{
		Name:        featureName,
		Definition:  def,
		ApplyConfig: applyCfg,
	}, extractedDefaultKeys, setA.HasChecksumTargets, diags, nil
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
	apis := make([]string, 0, len(baseReq.APIVersions)+len(fSpec.APIVersions))
	apis = append(apis, baseReq.APIVersions...)
	apis = append(apis, fSpec.APIVersions...)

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
			defaultValue: vb,
		})
	}
	return out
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
		if p.Type == "boolean" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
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
