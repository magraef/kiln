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

const (
	maxSubTogglesPerFeature         = 10
	maxIndividualOptionalShadowRuns = 4
)

var (
	paramPlaceholderRegex = regexp.MustCompile(`\$\{params\.([A-Za-z0-9_.-]+)\}`)
	whenParamRefRegex     = regexp.MustCompile(`\bparams\.([A-Za-z0-9_.-]+)\b`)
)

// GeneratedFeature bundles the KRM FeatureDefinition blueprint and default ApplyFeature config
// emitted for a single extracted Helm feature.
type GeneratedFeature struct {
	Name           string
	Definition     fnv1alpha1.FeatureDefinition
	DefinitionNode *yaml.RNode
	EnableValues   map[string]any
	ApplyConfig    fnv1alpha1.ApplyFeature
}

// GenerateInput bundles inputs for sentinel-instrumented KRM feature generation.
type GenerateInput struct {
	Chart          *chart.Chart
	BaseRequest    RenderRequest
	NormalizeOpts  NormalizeOptions
	BaseSet        *NormalizedSet
	FeatureSpecs   map[string]kilnv1alpha1.FeatureSpec
	AutoDiscovered map[string]bool
	CRDsAsFeature  bool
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

type optionalProbeVariant struct {
	singleParam string
	setA        *NormalizedSet
	setB        *NormalizedSet
	bindings    []SentinelBinding
}

// GenerateFeatures performs sentinel-instrumented differential renders for each resolved FeatureSpec
// and produces Kpt-native FeatureDefinition and ApplyFeature KRM resources.
func GenerateFeatures(in GenerateInput) (*GenerationResult, error) {
	baseResources := make(map[ResourceKey]*yaml.RNode, len(in.BaseSet.Resources))
	for k, v := range in.BaseSet.Resources {
		baseResources[k] = v.Copy()
	}

	var features []GeneratedFeature
	activeSpecs := make(map[string]kilnv1alpha1.FeatureSpec, len(in.FeatureSpecs))
	claimedDefaultResources := map[ResourceKey]bool{}
	var keysToRemoveFromBase []ResourceKey
	var diags []importer.Diagnostic
	hasChecksum := in.BaseSet.HasChecksumTargets

	if len(in.FeatureSpecs) > 0 {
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
	}

	for _, k := range keysToRemoveFromBase {
		delete(baseResources, k)
	}

	if in.CRDsAsFeature && len(in.BaseSet.StaticCRDKeys) > 0 {
		if _, hasCRDsFeature := activeSpecs["crds"]; !hasCRDsFeature {
			crdFeature, extractedCRDKeys, err := buildStaticCRDsFeature(baseResources, in.BaseSet.StaticCRDKeys)
			if err != nil {
				return nil, fmt.Errorf("generating static crds feature: %w", err)
			}
			if crdFeature != nil {
				for _, k := range extractedCRDKeys {
					delete(baseResources, k)
				}
				features = append(features, *crdFeature)
			}
		}
	}

	// Order Kptfile mutators so default-enabled parent components synthesize their resources
	// before optional/child add-on mutators execute, with deterministic alphabetical tie-breaking.
	sort.Slice(features, func(i, j int) bool {
		fi := activeSpecs[features[i].Name]
		fj := activeSpecs[features[j].Name]
		diEnabled := fi.DefaultEnable || features[i].ApplyConfig.Spec.Enabled
		djEnabled := fj.DefaultEnable || features[j].ApplyConfig.Spec.Enabled
		if diEnabled != djEnabled {
			return diEnabled && !djEnabled
		}
		di := strings.Count(features[i].Name, "-")
		dj := strings.Count(features[j].Name, "-")
		if di != dj {
			return di < dj
		}
		return features[i].Name < features[j].Name
	})

	if features == nil {
		features = []GeneratedFeature{}
	}
	if diags == nil {
		diags = []importer.Diagnostic{}
	}

	return &GenerationResult{
		BaseResources:      baseResources,
		Features:           features,
		ActiveFeatureSpecs: activeSpecs,
		HasChecksumTargets: hasChecksum,
		Diagnostics:        diags,
	}, nil
}

func buildStaticCRDsFeature(
	baseResources map[ResourceKey]*yaml.RNode,
	staticCRDKeys map[ResourceKey]bool,
) (*GeneratedFeature, []ResourceKey, error) {
	keys := make([]ResourceKey, 0, len(staticCRDKeys))
	for k := range staticCRDKeys {
		if _, exists := baseResources[k]; exists {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	sortResourceKeys(keys)

	templates := make([]fnv1alpha1.ResourceTemplate, 0, len(keys))
	for _, k := range keys {
		m, err := NodeToMap(baseResources[k])
		if err != nil {
			return nil, nil, err
		}
		attachFeatureAnnotation(m, "crds")
		templates = append(templates, fnv1alpha1.ResourceTemplate{
			Template: m,
		})
	}

	def := fnv1alpha1.FeatureDefinition{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: fnv1alpha1.APIVersion,
			Kind:       fnv1alpha1.KindFeatureDefinition,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: "crds",
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Spec: fnv1alpha1.FeatureDefinitionSpec{
			Description: "Install chart CustomResourceDefinitions from crds/",
			Schema: fnv1alpha1.FeatureSchema{
				OpenAPIV3Schema: fnv1alpha1.JSONSchemaProps{
					Type:       "object",
					Properties: map[string]fnv1alpha1.JSONSchemaProps{},
				},
			},
			Resources: templates,
		},
	}

	cfg := fnv1alpha1.ApplyFeature{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: fnv1alpha1.APIVersion,
			Kind:       fnv1alpha1.KindApplyFeature,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: "crds",
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Spec: fnv1alpha1.ApplyFeatureSpec{
			DefinitionRef: "functions/feature-crds.yaml",
			Enabled:       true,
		},
	}

	return &GeneratedFeature{
		Name:        "crds",
		Definition:  def,
		ApplyConfig: cfg,
	}, keys, nil
}

func generateSingleFeature(
	in GenerateInput,
	featureName string,
	fSpec kilnv1alpha1.FeatureSpec,
	isAuto bool,
	claimedDefaultResources map[ResourceKey]bool,
) (*singleFeatureOutcome, error) {
	fSpec = cloneFeatureSpecParams(fSpec)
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

	probedBools := findProbedBooleans(fSpec)
	defaultBoolMap := make(map[string]bool, len(probedBools))
	for _, st := range probedBools {
		defaultBoolMap[st] = boolParamDefault(fSpec.Params[st])
	}

	// Render the feature once without sentinels so we know the exact set of expected resources
	// and can promote required Ingress host parameters when `spec.rules` would otherwise be null.
	noSentinelSet, _ := renderNormalizedVariant(in.Chart, in.BaseRequest, in.NormalizeOpts, fSpec, nil, false, defaultBoolMap)
	promoteRequiredIngressHost(noSentinelSet, &fSpec, inactiveMap)

	allBindings := BuildSentinelBindings(featureName, fSpec)
	primaryBindings, optionalBindings, toggleBindings := categorizeBindings(allBindings, fSpec.EnableValues, defaultBoolMap)

	setA, setB, activePrimary, err := renderCompatibleProbes(
		in.Chart,
		in.BaseRequest,
		in.NormalizeOpts,
		inactiveMap,
		noSentinelSet,
		fSpec,
		primaryBindings,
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
	primaryBindings = activePrimary
	diags = append(diags, setA.Diagnostics...)

	// Probe optional (empty/zero-default) parameters so conditional overrides (`priorityClassName`,
	// `image.tag`, `ingressClassName`, `minAvailable` / `maxUnavailable`, `explicitID`) are captured
	// either inline (when equivalent at default) or via `when: params.<x> != ...` patches.
	optSpecs := map[string]kilnv1alpha1.ParamSpec{}
	for _, ob := range optionalBindings {
		optSpecs[ob.ParamName] = ob.Spec
	}
	optVariants := buildOptionalProbeVariants(
		in,
		inactiveMap,
		noSentinelSet,
		fSpec,
		primaryBindings,
		optionalBindings,
		defaultBoolMap,
	)

	// Render each boolean parameter in its flipped state (`false -> true` or `true -> false`)
	// to capture conditional resources and field patches.
	type subTogglePair struct {
		paramName      string
		defaultEnabled bool
		setA           *NormalizedSet
		setB           *NormalizedSet
		bindings       []SentinelBinding
	}
	var toggleRenders []subTogglePair
	for _, st := range probedBools {
		defVal := defaultBoolMap[st]
		overrides := make(map[string]bool, len(defaultBoolMap))
		for k, v := range defaultBoolMap {
			overrides[k] = v
		}
		overrides[st] = !defVal

		tBindings := primaryBindings
		if scoped := toggleBindings[st]; len(scoped) > 0 {
			tBindings = sortSentinelBindings(append(cloneBindings(primaryBindings), scoped...))
		}

		subA, errA := renderNormalizedVariant(in.Chart, in.BaseRequest, in.NormalizeOpts, fSpec, tBindings, false, overrides)
		if errA != nil {
			if !isAuto {
				return nil, fmt.Errorf("rendering sub-toggle %q probe a: %w", st, errA)
			}
			continue
		}
		subB := subA
		if len(tBindings) > 0 {
			var errB error
			subB, errB = renderNormalizedVariant(in.Chart, in.BaseRequest, in.NormalizeOpts, fSpec, tBindings, true, overrides)
			if errB != nil {
				if !isAuto {
					return nil, fmt.Errorf("rendering sub-toggle %q probe b: %w", st, errB)
				}
				continue
			}
		}
		toggleRenders = append(toggleRenders, subTogglePair{
			paramName:      st,
			defaultEnabled: defVal,
			setA:           subA,
			setB:           subB,
			bindings:       tBindings,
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
		if nodeB, ok := lookupProbeBNode(setB.Resources, k, primaryBindings); ok {
			mapB, _ = NodeToMap(nodeB)
		}

		paramMap := ParameterizeMap(mapA, mapB, primaryBindings)
		nonDetPaths := map[string]bool{}
		collectNonDeterministicPaths(mapA, mapB, paramMap, "", nonDetPaths)

		baseParamForToggles := CloneMap(paramMap)
		var patches []fnv1alpha1.TemplatePatch

		// Reconcile optional empty/zero-default parameter diffs (inline if default-equivalent, else conditional patch).
		for _, ov := range optVariants {
			optKeyA, optNodeA, okOptA := lookupVariantResource(setA.Resources, ov.setA.Resources, k)
			if !okOptA {
				continue
			}
			optMapA, err := NodeToMap(optNodeA)
			if err != nil {
				continue
			}
			var optMapB map[string]any
			if optNodeB, okOptB := lookupProbeBNode(ov.setB.Resources, optKeyA, ov.bindings); okOptB {
				optMapB, _ = NodeToMap(optNodeB)
			}
			optParamMap := ParameterizeMap(optMapA, optMapB, ov.bindings)
			collectNonDeterministicPaths(optMapA, optMapB, optParamMap, "", nonDetPaths)
			reconcileOptionalMapDiffs(paramMap, optParamMap, "", optSpecs, ov.singleParam, nonDetPaths, &patches)
		}

		attachFeatureAnnotation(paramMap, featureName)

		var resourceWhen string
		for _, tr := range toggleRenders {
			subKeyA, subNodeA, hasSubA := lookupVariantResource(setA.Resources, tr.setA.Resources, k)
			if !hasSubA {
				if tr.defaultEnabled && resourceWhen == "" {
					resourceWhen = fmt.Sprintf("params.%s", tr.paramName)
				}
				continue
			}
			subMapA, err := NodeToMap(subNodeA)
			if err != nil {
				continue
			}
			var subMapB map[string]any
			if subNodeB, okB := lookupProbeBNode(tr.setB.Resources, subKeyA, tr.bindings); okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			subParamMap := ParameterizeMap(subMapA, subMapB, tr.bindings)
			collectNonDeterministicPaths(subMapA, subMapB, subParamMap, "", nonDetPaths)

			whenExpr := fmt.Sprintf("params.%s == true", tr.paramName)
			if tr.defaultEnabled {
				whenExpr = fmt.Sprintf("params.%s == false", tr.paramName)
			}
			diffParameterizedMapsForPatches(baseParamForToggles, subParamMap, "", whenExpr, nonDetPaths, &patches)
		}

		emittedKeys[k] = true
		if fSpec.DefaultEnable {
			claimedDefaultResources[k] = true
		}
		resourceTemplates = append(resourceTemplates, fnv1alpha1.ResourceTemplate{
			When:     resourceWhen,
			Template: paramMap,
			Patches:  patches,
		})
	}

	// Capture whole resources synthesized conditionally by `default: false` nested sub-toggles.
	for _, tr := range toggleRenders {
		if tr.defaultEnabled {
			continue
		}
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
			if subNodeB, okB := lookupProbeBNode(tr.setB.Resources, k, tr.bindings); okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			paramMap := ParameterizeMap(subMapA, subMapB, tr.bindings)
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
		if nodeB, ok := lookupProbeBNode(setB.Resources, k, primaryBindings); ok {
			mapB, _ = NodeToMap(nodeB)
		}

		target := fnv1alpha1.TargetSelector{
			APIVersion: baseNode.GetApiVersion(),
			Kind:       k.Kind,
			Namespace:  k.Namespace,
			Name:       k.Name,
		}

		primaryParamMap := ParameterizeMap(mapA, mapB, primaryBindings)
		nonDetPaths := map[string]bool{}
		collectNonDeterministicPaths(mapA, mapB, primaryParamMap, "", nonDetPaths)
		baseParamForToggles := CloneMap(primaryParamMap)

		var optMutationPatches []fnv1alpha1.TemplatePatch
		for _, ov := range optVariants {
			optKeyA, optNodeA, okOptA := lookupVariantResource(setA.Resources, ov.setA.Resources, k)
			if !okOptA {
				continue
			}
			optMapA, err := NodeToMap(optNodeA)
			if err != nil {
				continue
			}
			var optMapB map[string]any
			if optNodeB, okOptB := lookupProbeBNode(ov.setB.Resources, optKeyA, ov.bindings); okOptB {
				optMapB, _ = NodeToMap(optNodeB)
			}
			optParamMap := ParameterizeMap(optMapA, optMapB, ov.bindings)
			collectNonDeterministicPaths(optMapA, optMapB, optParamMap, "", nonDetPaths)
			reconcileOptionalMapDiffs(primaryParamMap, optParamMap, "", optSpecs, ov.singleParam, nonDetPaths, &optMutationPatches)
		}

		diffs := diffMaps(baseMap, primaryParamMap, nil, "", nil)
		for _, d := range diffs {
			if nonDetPaths[d.path] && !valueContainsParamRef(d.value) && d.forEach == "" {
				continue
			}
			opName := d.op
			if opName == "set" {
				if pName, okRef := extractSingleParamRef(d.value); okRef && fSpec.Params[pName].Type == "object" {
					opName = "merge"
				}
			}
			mutations = append(mutations, fnv1alpha1.FieldMutation{
				Target:       target,
				ForEach:      d.forEach,
				Op:           opName,
				Path:         d.path,
				Value:        d.value,
				DefaultValue: d.defaultValue,
			})
		}
		for _, op := range optMutationPatches {
			mutations = append(mutations, fnv1alpha1.FieldMutation{
				Target:  target,
				When:    op.When,
				ForEach: op.ForEach,
				Op:      op.Op,
				Path:    op.Path,
				Value:   op.Value,
			})
		}

		for _, tr := range toggleRenders {
			subKeyA, subNodeA, ok := lookupVariantResource(setA.Resources, tr.setA.Resources, k)
			if !ok {
				continue
			}
			subMapA, err := NodeToMap(subNodeA)
			if err != nil {
				continue
			}
			var subMapB map[string]any
			if subNodeB, okB := lookupProbeBNode(tr.setB.Resources, subKeyA, tr.bindings); okB {
				subMapB, _ = NodeToMap(subNodeB)
			}
			subParamMap := ParameterizeMap(subMapA, subMapB, tr.bindings)
			collectNonDeterministicPaths(subMapA, subMapB, subParamMap, "", nonDetPaths)

			whenExpr := fmt.Sprintf("params.%s == true", tr.paramName)
			if tr.defaultEnabled {
				whenExpr = fmt.Sprintf("params.%s == false", tr.paramName)
			}
			subDiffs := diffMaps(baseParamForToggles, subParamMap, nil, "", nil)
			for _, d := range subDiffs {
				if nonDetPaths[d.path] && !valueContainsParamRef(d.value) {
					continue
				}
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
			Name:         featureName,
			Definition:   def,
			EnableValues: effectiveSpec.EnableValues,
			ApplyConfig:  applyCfg,
		},
		resolvedSpec:  effectiveSpec,
		extractedKeys: extractedDefaultKeys,
		hasChecksum:   setA.HasChecksumTargets,
		diagnostics:   diags,
	}, nil
}

func cloneFeatureSpecParams(in kilnv1alpha1.FeatureSpec) kilnv1alpha1.FeatureSpec {
	out := in
	if len(in.Params) > 0 {
		out.Params = make(map[string]kilnv1alpha1.ParamSpec, len(in.Params))
		for k, v := range in.Params {
			out.Params[k] = v
		}
	}
	return out
}

func promoteRequiredIngressHost(
	noSentSet *NormalizedSet,
	fSpec *kilnv1alpha1.FeatureSpec,
	inactiveMap map[ResourceKey]*yaml.RNode,
) {
	if noSentSet == nil {
		return
	}
	hostParamName := ""
	for _, candidate := range []string{"host", "hostname"} {
		if p, ok := fSpec.Params[candidate]; ok && !p.Required && p.TogglePath == "" && isEmptyDefault(p.Default) {
			hostParamName = candidate
			break
		}
	}
	if hostParamName == "" {
		return
	}

	added := sortedResourceKeysDiff(noSentSet.Resources, inactiveMap)
	for _, k := range added {
		if k.Kind != "Ingress" {
			continue
		}
		m, err := NodeToMap(noSentSet.Resources[k])
		if err != nil {
			continue
		}
		specMap, _ := m["spec"].(map[string]any)
		if specMap == nil {
			p := fSpec.Params[hostParamName]
			p.Required = true
			fSpec.Params[hostParamName] = p
			return
		}
		rules, _ := specMap["rules"].([]any)
		_, hasDefaultBackend := specMap["defaultBackend"]
		if len(rules) == 0 && !hasDefaultBackend {
			p := fSpec.Params[hostParamName]
			p.Required = true
			fSpec.Params[hostParamName] = p
			return
		}
	}
}

func categorizeBindings(
	all []SentinelBinding,
	enableValues map[string]any,
	defaultBoolMap map[string]bool,
) (
	primary []SentinelBinding,
	optional []SentinelBinding,
	toggleScoped map[string][]SentinelBinding,
) {
	toggleScoped = map[string][]SentinelBinding{}
	for _, b := range all {
		// If EnableValues itself sets this param's HelmPath (scalar/collection toggle feature),
		// it must be probed as a primary binding so its sentinel replaces the EnableValues placeholder.
		if b.Spec.HelmPath != "" {
			if _, isEnablePath := GetHelmPath(enableValues, b.Spec.HelmPath); isEnablePath {
				primary = append(primary, b)
				continue
			}
		}
		// Defer TogglePath-scoped bindings when their gating boolean is OFF by default.
		if b.Spec.TogglePath != "" && !defaultBoolMap[b.Spec.TogglePath] {
			if !b.Spec.Required && isZeroOrEmptyParamDefault(b.Spec) && !isSecretOrRequiredSubfield(b.ParamName, b.Spec) {
				continue
			}
			toggleScoped[b.Spec.TogglePath] = append(toggleScoped[b.Spec.TogglePath], b)
			continue
		}
		if !b.Spec.Required && isZeroOrEmptyParamDefault(b.Spec) {
			optional = append(optional, b)
			continue
		}
		primary = append(primary, b)
	}
	return primary, optional, toggleScoped
}

// collectNonDeterministicPaths identifies leaf paths that differ between ProbeA and ProbeB without
// resolving to any `${params.<x>}` expression (such as Helm `randAlphaNum`, `genCA`, or `now` outputs).
func collectNonDeterministicPaths(
	mapA map[string]any,
	mapB map[string]any,
	paramMap map[string]any,
	prefix string,
	dst map[string]bool,
) {
	if mapA == nil || mapB == nil {
		return
	}
	for k, va := range mapA {
		vb, hasB := mapB[k]
		if !hasB || reflect.DeepEqual(va, vb) {
			continue
		}
		currPath := joinFieldPath(prefix, k)
		var vp any
		if paramMap != nil {
			vp = paramMap[k]
		}
		subA, okA := va.(map[string]any)
		subB, okB := vb.(map[string]any)
		if okA && okB {
			subP, _ := vp.(map[string]any)
			collectNonDeterministicPaths(subA, subB, subP, currPath, dst)
			continue
		}
		if !valueContainsParamRef(vp) {
			dst[currPath] = true
		}
	}
}

func valueContainsParamRef(v any) bool {
	refs := map[string]bool{}
	collectValueRefs(v, refs)
	return len(refs) > 0
}

func diffParameterizedMapsForPatches(
	baseMap map[string]any,
	subMap map[string]any,
	prefix string,
	whenExpr string,
	nonDetPaths map[string]bool,
	patches *[]fnv1alpha1.TemplatePatch,
) {
	keySet := map[string]bool{}
	for k := range baseMap {
		keySet[k] = true
	}
	for k := range subMap {
		keySet[k] = true
	}
	for _, k := range sortedStringKeys(keySet) {
		if strings.HasSuffix(prefix, "metadata.annotations") &&
			(strings.HasPrefix(k, "checksum/") || k == kilnv1alpha1.AnnotationChecksumTargets || k == kilnv1alpha1.AnnotationFeature) {
			continue
		}
		currPath := joinFieldPath(prefix, k)
		vb, hasBase := baseMap[k]
		vs, hasSub := subMap[k]

		if hasBase && hasSub && reflect.DeepEqual(vb, vs) {
			continue
		}
		if nonDetPaths[currPath] && !valueContainsParamRef(vs) {
			continue
		}
		if !hasSub && hasBase {
			if currPath == "metadata.annotations" || strings.HasSuffix(currPath, ".metadata.annotations") {
				if baseAnnoMap, ok := vb.(map[string]any); ok {
					for _, ak := range sortedStringKeys(baseAnnoMap) {
						if strings.HasPrefix(ak, "checksum/") || ak == kilnv1alpha1.AnnotationChecksumTargets || ak == kilnv1alpha1.AnnotationFeature {
							continue
						}
						*patches = append(*patches, fnv1alpha1.TemplatePatch{
							When: whenExpr,
							Op:   "remove",
							Path: joinFieldPath(currPath, ak),
						})
					}
					continue
				}
			}
			*patches = append(*patches, fnv1alpha1.TemplatePatch{
				When: whenExpr,
				Op:   "remove",
				Path: currPath,
			})
			continue
		}
		if hasSub && !hasBase {
			*patches = append(*patches, fnv1alpha1.TemplatePatch{
				When:  whenExpr,
				Op:    "set",
				Path:  currPath,
				Value: vs,
			})
			continue
		}

		bSub, okB := vb.(map[string]any)
		sSub, okS := vs.(map[string]any)
		if okB && okS {
			diffParameterizedMapsForPatches(bSub, sSub, currPath, whenExpr, nonDetPaths, patches)
			continue
		}

		bSlice, okBS := vb.([]any)
		sSlice, okSS := vs.([]any)
		if okBS && okSS && diffParameterizedSlicesForPatches(bSlice, sSlice, currPath, whenExpr, nonDetPaths, patches) {
			continue
		}

		*patches = append(*patches, fnv1alpha1.TemplatePatch{
			When:  whenExpr,
			Op:    "set",
			Path:  currPath,
			Value: vs,
		})
	}
}

func diffParameterizedSlicesForPatches(
	baseSlice []any,
	subSlice []any,
	slicePath string,
	whenExpr string,
	nonDetPaths map[string]bool,
	patches *[]fnv1alpha1.TemplatePatch,
) bool {
	if mergeKey := detectSliceMergeKey(baseSlice, subSlice); mergeKey != "" {
		baseByKey := indexSliceByKey(baseSlice, mergeKey)
		subByKey := indexSliceByKey(subSlice, mergeKey)
		allKeysSet := map[string]bool{}
		for k := range baseByKey {
			allKeysSet[k] = true
		}
		for k := range subByKey {
			allKeysSet[k] = true
		}
		for _, itemKey := range sortedStringKeys(allKeysSet) {
			bItem, inBase := baseByKey[itemKey]
			sItem, inSub := subByKey[itemKey]
			selPath := fmt.Sprintf("%s[%s=%s]", slicePath, mergeKey, itemKey)
			if inBase && inSub {
				diffParameterizedMapsForPatches(bItem, sItem, selPath, whenExpr, nonDetPaths, patches)
				continue
			}
			if inSub && !inBase {
				*patches = append(*patches, fnv1alpha1.TemplatePatch{
					When:  whenExpr,
					Op:    "listAppend",
					Path:  selPath,
					Value: sItem,
				})
				continue
			}
			if !inSub && inBase {
				*patches = append(*patches, fnv1alpha1.TemplatePatch{
					When: whenExpr,
					Op:   "remove",
					Path: selPath,
				})
			}
		}
		return true
	}

	if len(baseSlice) == len(subSlice) && len(baseSlice) > 0 {
		allMaps := true
		for i := range baseSlice {
			_, okB := baseSlice[i].(map[string]any)
			_, okS := subSlice[i].(map[string]any)
			if !okB || !okS {
				allMaps = false
				break
			}
		}
		if allMaps {
			for i := range baseSlice {
				elemPath := fmt.Sprintf("%s[%d]", slicePath, i)
				diffParameterizedMapsForPatches(
					baseSlice[i].(map[string]any),
					subSlice[i].(map[string]any),
					elemPath,
					whenExpr,
					nonDetPaths,
					patches,
				)
			}
			return true
		}
	}

	return false
}

func isZeroOrEmptyParamDefault(p kilnv1alpha1.ParamSpec) bool {
	if p.Default == nil {
		return true
	}
	switch v := p.Default.(type) {
	case string:
		return strings.TrimSpace(v) == ""
	case int:
		return v == 0
	case int64:
		return v == 0
	case float64:
		return v == 0
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	default:
		return false
	}
}

func buildOptionalProbeVariants(
	in GenerateInput,
	inactiveMap map[ResourceKey]*yaml.RNode,
	noSentinelSet *NormalizedSet,
	fSpec kilnv1alpha1.FeatureSpec,
	primaryBindings []SentinelBinding,
	optionalBindings []SentinelBinding,
	defaultBoolMap map[string]bool,
) []optionalProbeVariant {
	if len(optionalBindings) == 0 {
		return nil
	}

	combined := sortSentinelBindings(append(cloneBindings(primaryBindings), optionalBindings...))
	optA, optB, activeCombined, err := renderCompatibleProbes(
		in.Chart,
		in.BaseRequest,
		in.NormalizeOpts,
		inactiveMap,
		noSentinelSet,
		fSpec,
		combined,
		defaultBoolMap,
	)
	if err != nil || len(activeCombined) <= len(primaryBindings) {
		return nil
	}

	var variants []optionalProbeVariant
	singleName := ""
	if len(optionalBindings) == 1 {
		singleName = optionalBindings[0].ParamName
	}
	variants = append(variants, optionalProbeVariant{
		singleParam: singleName,
		setA:        optA,
		setB:        optB,
		bindings:    activeCombined,
	})

	// For compact features with mutually exclusive optional fields (such as PDB `minAvailable` vs
	// `maxUnavailable`), individually probe any optional binding shadowed during the combined run.
	if len(optionalBindings) > 1 && len(optionalBindings) <= maxIndividualOptionalShadowRuns {
		seenTokens := collectAppearingTokens(optA.Resources, optionalBindings)
		for _, ob := range optionalBindings {
			if seenTokens[ob.ParamName] {
				continue
			}
			solo := sortSentinelBindings(append(cloneBindings(primaryBindings), ob))
			soloA, soloB, activeSolo, soloErr := renderCompatibleProbes(
				in.Chart,
				in.BaseRequest,
				in.NormalizeOpts,
				inactiveMap,
				noSentinelSet,
				fSpec,
				solo,
				defaultBoolMap,
			)
			if soloErr != nil || len(activeSolo) <= len(primaryBindings) {
				continue
			}
			variants = append(variants, optionalProbeVariant{
				singleParam: ob.ParamName,
				setA:        soloA,
				setB:        soloB,
				bindings:    activeSolo,
			})
		}
	}

	return variants
}

func collectAppearingTokens(resources map[ResourceKey]*yaml.RNode, candidates []SentinelBinding) map[string]bool {
	found := map[string]bool{}
	for _, node := range resources {
		s, err := node.String()
		if err != nil {
			continue
		}
		for _, c := range candidates {
			if c.TokenA != "" && strings.Contains(s, c.TokenA) {
				found[c.ParamName] = true
			}
		}
	}
	return found
}

func reconcileOptionalMapDiffs(
	baseMap map[string]any,
	optMap map[string]any,
	prefix string,
	optSpecs map[string]kilnv1alpha1.ParamSpec,
	singleParam string,
	nonDetPaths map[string]bool,
	patches *[]fnv1alpha1.TemplatePatch,
) {
	keySet := map[string]bool{}
	for k := range baseMap {
		keySet[k] = true
	}
	for k := range optMap {
		keySet[k] = true
	}
	keys := sortedStringKeys(keySet)

	for _, k := range keys {
		if strings.HasSuffix(prefix, "metadata.annotations") &&
			(strings.HasPrefix(k, "checksum/") || k == kilnv1alpha1.AnnotationChecksumTargets || k == kilnv1alpha1.AnnotationFeature) {
			continue
		}
		currPath := joinFieldPath(prefix, k)
		vb, hasBase := baseMap[k]
		vo, hasOpt := optMap[k]

		if hasBase && hasOpt && reflect.DeepEqual(vb, vo) {
			continue
		}
		if nonDetPaths[currPath] && !valueContainsParamRef(vo) {
			continue
		}

		if hasOpt {
			oSub, okO := vo.(map[string]any)
			if okO {
				if bSub, okB := vb.(map[string]any); hasBase && okB {
					reconcileOptionalMapDiffs(bSub, oSub, currPath, optSpecs, singleParam, nonDetPaths, patches)
					continue
				}
				if (hasBase && vb == nil) || len(findReferencedOptParams(oSub, optSpecs)) > 1 {
					reconcileOptionalMapDiffs(map[string]any{}, oSub, currPath, optSpecs, singleParam, nonDetPaths, patches)
					continue
				}
			}
		}
		if hasBase && hasOpt {
			bSlice, okBS := vb.([]any)
			oSlice, okOS := vo.([]any)
			if okBS && okOS {
				if reconcileOptionalSlices(bSlice, oSlice, currPath, optSpecs, singleParam, nonDetPaths, patches) {
					continue
				}
			}
		}

		// Inline Equivalence Rule: if evaluating `vo` at optional parameter defaults yields `vb`,
		// place `vo` directly inline into `baseMap` rather than emitting an extra `when` patch.
		optRefs := findReferencedOptParams(vo, optSpecs)
		if hasBase && hasOpt && len(optRefs) > 0 && evaluatesToBaseAtDefault(vb, vo, optSpecs) {
			baseMap[k] = vo
			continue
		}

		gateParam := ""
		if len(optRefs) == 1 {
			gateParam = optRefs[0]
		} else if len(optRefs) == 0 && singleParam != "" {
			gateParam = singleParam
		}
		if gateParam == "" {
			continue
		}
		whenExpr := buildNonEmptyWhenExpr(gateParam, optSpecs[gateParam])
		if hasOpt {
			if k == "kiln-probe-k" && optSpecs[gateParam].Type == "object" && prefix != "" {
				*patches = append(*patches, fnv1alpha1.TemplatePatch{
					When:  whenExpr,
					Op:    "merge",
					Path:  prefix,
					Value: fmt.Sprintf("${params.%s}", gateParam),
				})
				continue
			}
			opName := "set"
			if optSpecs[gateParam].Type == "object" {
				if voStr, okStr := vo.(string); okStr && voStr == fmt.Sprintf("${params.%s}", gateParam) {
					opName = "merge"
				}
			}
			*patches = append(*patches, fnv1alpha1.TemplatePatch{
				When:  whenExpr,
				Op:    opName,
				Path:  currPath,
				Value: vo,
			})
		} else if hasBase {
			*patches = append(*patches, fnv1alpha1.TemplatePatch{
				When: whenExpr,
				Op:   "remove",
				Path: currPath,
			})
		}
	}
}

func reconcileOptionalSlices(
	baseSlice []any,
	optSlice []any,
	slicePath string,
	optSpecs map[string]kilnv1alpha1.ParamSpec,
	singleParam string,
	nonDetPaths map[string]bool,
	patches *[]fnv1alpha1.TemplatePatch,
) bool {
	if mergeKey := detectSliceMergeKey(baseSlice, optSlice); mergeKey != "" {
		baseByKey := indexSliceByKey(baseSlice, mergeKey)
		optByKey := indexSliceByKey(optSlice, mergeKey)
		allKeysSet := map[string]bool{}
		for k := range baseByKey {
			allKeysSet[k] = true
		}
		for k := range optByKey {
			allKeysSet[k] = true
		}
		for _, itemKey := range sortedStringKeys(allKeysSet) {
			bItem, inBase := baseByKey[itemKey]
			oItem, inOpt := optByKey[itemKey]
			selPath := fmt.Sprintf("%s[%s=%s]", slicePath, mergeKey, itemKey)
			if inBase && inOpt {
				reconcileOptionalMapDiffs(bItem, oItem, selPath, optSpecs, singleParam, nonDetPaths, patches)
				continue
			}
			if inOpt && !inBase {
				refs := findReferencedOptParams(oItem, optSpecs)
				gate := singleParam
				if len(refs) == 1 {
					gate = refs[0]
				}
				if gate != "" {
					if optSpecs[gate].Type == "array" && optSpecs[gate].ItemType == "object" && isProbeObjectItem(oItem, gate) {
						*patches = append(*patches, fnv1alpha1.TemplatePatch{
							ForEach: "params." + gate,
							Op:      "listAppend",
							Path:    slicePath,
							Value:   "${item}",
						})
						continue
					}
					*patches = append(*patches, fnv1alpha1.TemplatePatch{
						When:  buildNonEmptyWhenExpr(gate, optSpecs[gate]),
						Op:    "listAppend",
						Path:  selPath,
						Value: oItem,
					})
				}
			}
		}
		return true
	}

	if len(baseSlice) == len(optSlice) && len(baseSlice) > 0 {
		allMaps := true
		for i := range baseSlice {
			_, okB := baseSlice[i].(map[string]any)
			_, okO := optSlice[i].(map[string]any)
			if !okB || !okO {
				allMaps = false
				break
			}
		}
		if allMaps {
			for i := range baseSlice {
				elemPath := fmt.Sprintf("%s[%d]", slicePath, i)
				reconcileOptionalMapDiffs(
					baseSlice[i].(map[string]any),
					optSlice[i].(map[string]any),
					elemPath,
					optSpecs,
					singleParam,
					nonDetPaths,
					patches,
				)
			}
			return true
		}
	}

	return false
}

func findReferencedOptParams(val any, optSpecs map[string]kilnv1alpha1.ParamSpec) []string {
	refs := map[string]bool{}
	collectValueRefs(val, refs)
	var out []string
	for name := range refs {
		if _, isOpt := optSpecs[name]; isOpt {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func evaluatesToBaseAtDefault(vb, vo any, optSpecs map[string]kilnv1alpha1.ParamSpec) bool {
	voStr, ok := vo.(string)
	if !ok {
		return false
	}

	if m := paramPlaceholderRegex.FindStringSubmatch(voStr); len(m) == 2 && m[0] == voStr {
		if p, isOpt := optSpecs[m[1]]; isOpt && (p.Type == "integer" || p.Type == "number") {
			switch n := vb.(type) {
			case int:
				return n == 0
			case int64:
				return n == 0
			case float64:
				return n == 0
			}
		}
	}

	vbStr, okB := vb.(string)
	if !okB {
		return false
	}
	evaluated := paramPlaceholderRegex.ReplaceAllStringFunc(voStr, func(tok string) string {
		sub := paramPlaceholderRegex.FindStringSubmatch(tok)
		if len(sub) != 2 {
			return tok
		}
		p, isOpt := optSpecs[sub[1]]
		if !isOpt {
			return tok
		}
		if p.Type == "integer" || p.Type == "number" {
			return "0"
		}
		return ""
	})
	return evaluated == vbStr
}

func buildNonEmptyWhenExpr(paramName string, spec kilnv1alpha1.ParamSpec) string {
	if spec.Nullable && spec.Default == nil {
		return fmt.Sprintf("params.%s != null", paramName)
	}
	if spec.Type == "array" || spec.Type == "object" {
		return fmt.Sprintf("size(params.%s) > 0", paramName)
	}
	if spec.Type == "integer" || spec.Type == "number" {
		return fmt.Sprintf("params.%s != 0", paramName)
	}
	return fmt.Sprintf(`params.%s != ""`, paramName)
}

func isProbeObjectItem(item map[string]any, paramName string) bool {
	if len(item) != 1 {
		return false
	}
	n, ok := item["name"].(string)
	return ok && n == fmt.Sprintf("${params.%s}", paramName)
}

func extractSingleParamRef(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	if !strings.HasPrefix(s, "${params.") || !strings.HasSuffix(s, "}") {
		return "", false
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(s, "${params."), "}")
	if inner == "" || strings.Contains(inner, "${") {
		return "", false
	}
	return inner, true
}

func cloneBindings(in []SentinelBinding) []SentinelBinding {
	out := make([]SentinelBinding, len(in))
	copy(out, in)
	return out
}

func sortSentinelBindings(in []SentinelBinding) []SentinelBinding {
	sort.Slice(in, func(i, j int) bool {
		if len(in[i].TokenA) != len(in[j].TokenA) {
			return len(in[i].TokenA) > len(in[j].TokenA)
		}
		return in[i].ParamName < in[j].ParamName
	})
	return in
}

func lookupVariantResource(
	baseSet map[ResourceKey]*yaml.RNode,
	variantSet map[ResourceKey]*yaml.RNode,
	key ResourceKey,
) (ResourceKey, *yaml.RNode, bool) {
	if node, ok := variantSet[key]; ok {
		return key, node, true
	}
	// If an optional or toggle parameter altered `metadata.name`, match by Group+Kind+Namespace
	// when unambiguous (single resource of that Group+Kind in both sets).
	baseCount := 0
	for bk := range baseSet {
		if bk.Group == key.Group && bk.Kind == key.Kind && bk.Namespace == key.Namespace {
			baseCount++
		}
	}
	if baseCount != 1 {
		return ResourceKey{}, nil, false
	}
	var matchedKey ResourceKey
	var matchedNode *yaml.RNode
	variantCount := 0
	for vk, vn := range variantSet {
		if vk.Group == key.Group && vk.Kind == key.Kind && vk.Namespace == key.Namespace {
			matchedKey = vk
			matchedNode = vn
			variantCount++
		}
	}
	if variantCount == 1 {
		return matchedKey, matchedNode, true
	}
	return ResourceKey{}, nil, false
}

func lookupProbeBNode(
	resourcesB map[ResourceKey]*yaml.RNode,
	keyA ResourceKey,
	bindings []SentinelBinding,
) (*yaml.RNode, bool) {
	if node, ok := resourcesB[keyA]; ok {
		return node, true
	}
	keyB := ResourceKey{
		Group:     keyA.Group,
		Kind:      keyA.Kind,
		Namespace: TranslateTokensAtoB(keyA.Namespace, bindings),
		Name:      TranslateTokensAtoB(keyA.Name, bindings),
	}
	node, ok := resourcesB[keyB]
	return node, ok
}

func renderCompatibleProbes(
	chrt *chart.Chart,
	baseReq RenderRequest,
	normOpts NormalizeOptions,
	inactiveMap map[ResourceKey]*yaml.RNode,
	noSentinelSet *NormalizedSet,
	fSpec kilnv1alpha1.FeatureSpec,
	bindings []SentinelBinding,
	boolOverrides map[string]bool,
) (*NormalizedSet, *NormalizedSet, []SentinelBinding, error) {
	if len(bindings) == 0 {
		if noSentinelSet != nil {
			return noSentinelSet, noSentinelSet, nil, nil
		}
		setA, err := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("rendering feature variant: %w", err)
		}
		return setA, setA, nil, nil
	}

	var expectedKeys []ResourceKey
	emptySetA := noSentinelSet
	var baseErr error
	if emptySetA == nil {
		emptySetA, baseErr = renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, nil, false, boolOverrides)
	}
	if emptySetA != nil {
		expectedKeys = sortedResourceKeysDiff(emptySetA.Resources, inactiveMap)
	}

	setA, errA := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
	if errA != nil || (len(expectedKeys) > 0 && !containsAllExpectedResources(setA.Resources, expectedKeys)) {
		if errA != nil && emptySetA == nil && baseErr != nil {
			return nil, nil, nil, fmt.Errorf("rendering sentinel probe a: %w", errA)
		}
		bindings = filterWorkingBindings(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides, expectedKeys)
		if len(bindings) == 0 && emptySetA != nil {
			return emptySetA, emptySetA, nil, nil
		}
		setA, errA = renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
		if errA != nil {
			if emptySetA != nil {
				return emptySetA, emptySetA, nil, nil
			}
			return nil, nil, nil, fmt.Errorf("rendering sentinel probe a: %w", errA)
		}
	}

	if len(bindings) == 0 {
		return setA, setA, nil, nil
	}

	setB, errB := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides)
	if errB != nil || (len(expectedKeys) > 0 && !containsAllExpectedResources(setB.Resources, expectedKeys)) {
		bindings = filterWorkingBindings(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides, expectedKeys)
		if len(bindings) == 0 {
			if emptySetA != nil {
				return emptySetA, emptySetA, nil, nil
			}
			return nil, nil, nil, fmt.Errorf("rendering sentinel probe b: %w", errB)
		}
		reA, reErrA := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, false, boolOverrides)
		reB, reErrB := renderNormalizedVariant(chrt, baseReq, normOpts, fSpec, bindings, true, boolOverrides)
		if reErrA != nil || reErrB != nil {
			if emptySetA != nil {
				return emptySetA, emptySetA, nil, nil
			}
			return nil, nil, nil, fmt.Errorf("rendering sentinel probe b: %w", errB)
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
		containsAllExpectedResources(set.Resources, expectedKeys) {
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
			!containsAllExpectedResources(set.Resources, expectedKeys) {
			if len(left) >= len(right) {
				return left
			}
			return right
		}
	}
	return combined
}

func containsAllExpectedResources(resources map[ResourceKey]*yaml.RNode, required []ResourceKey) bool {
	if len(required) == 0 {
		return true
	}
	// Count by Group+Kind so parameters that legitimately rename `metadata.name` (e.g. `server.name`)
	// are not mistaken for missing resources.
	type gk struct {
		group string
		kind  string
	}
	haveGK := map[gk]int{}
	for k := range resources {
		haveGK[gk{group: k.Group, kind: k.Kind}]++
	}
	needGK := map[gk]int{}
	for _, k := range required {
		needGK[gk{group: k.Group, kind: k.Kind}]++
	}
	for g, count := range needGK {
		if haveGK[g] < count {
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
		collectWhenRefs(rt.ForEach, referenced)
		collectValueRefs(rt.Template, referenced)
		for _, p := range rt.Patches {
			collectWhenRefs(p.When, referenced)
			collectWhenRefs(p.ForEach, referenced)
			collectValueRefs(p.Value, referenced)
		}
	}
	for _, m := range mutations {
		collectWhenRefs(m.When, referenced)
		collectWhenRefs(m.ForEach, referenced)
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
	forEach      string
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
			paramVal := ParameterizeValue(va, vProbeB, bindings)
			if k == "kiln-probe-k" && prefix != "" {
				if pName, okRef := extractSingleParamRef(paramVal); okRef {
					out = append(out, fieldDiff{
						op:    "merge",
						path:  prefix,
						value: fmt.Sprintf("${params.%s}", pName),
					})
					continue
				}
			}
			opName := "set"
			if _, isMap := va.(map[string]any); isMap {
				if _, okRef := extractSingleParamRef(paramVal); okRef {
					opName = "merge"
				}
			}
			out = append(out, fieldDiff{
				op:    opName,
				path:  currPath,
				value: paramVal,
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
			if scalarDiffs, okAdditive := diffAdditiveScalarSlices(baseSlice, featSliceA, featSliceB, currPath, bindings); okAdditive {
				out = append(out, scalarDiffs...)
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
			paramItem := ParameterizeValue(aItem, bProbeItem, bindings)
			if mItem, okM := paramItem.(map[string]any); okM && len(mItem) == 1 {
				if pName, okRef := extractSingleParamRef(mItem["name"]); okRef {
					out = append(out, fieldDiff{
						forEach: "params." + pName,
						op:      "listAppend",
						path:    slicePath,
						value:   "${item}",
					})
					continue
				}
			}
			out = append(out, fieldDiff{
				op:    "listAppend",
				path:  selectorPath,
				value: paramItem,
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
			// Recurse into keyed map items (e.g. containers[name=...]) so sibling features
			// modifying different fields or appending args compose cleanly without clobbering each other.
			out = append(out, diffMaps(bItem, aItem, bProbeItem, selectorPath, bindings)...)
		}
	}
	return out, true
}

// diffAdditiveScalarSlices emits composable `listAppend` mutations when featSliceA strictly
// preserves all scalar items of baseSlice and only appends/inserts additional scalar items
// (such as container CLI `args`).
func diffAdditiveScalarSlices(
	baseSlice []any,
	featSliceA []any,
	featSliceB []any,
	slicePath string,
	bindings []SentinelBinding,
) ([]fieldDiff, bool) {
	if len(featSliceA) <= len(baseSlice) {
		return nil, false
	}
	if len(featSliceB) > 0 && len(featSliceB) != len(featSliceA) {
		return nil, false
	}

	// Ensure all items are scalars and every baseSlice element is preserved in featSliceA.
	baseCounts := map[string]int{}
	for _, elem := range baseSlice {
		s, ok := elem.(string)
		if !ok {
			return nil, false
		}
		baseCounts[s]++
	}
	remainingBase := make(map[string]int, len(baseCounts))
	for k, v := range baseCounts {
		remainingBase[k] = v
	}

	var added []fieldDiff
	for i, elem := range featSliceA {
		s, ok := elem.(string)
		if !ok {
			return nil, false
		}
		if remainingBase[s] > 0 {
			remainingBase[s]--
			continue
		}
		var elemB any
		if i < len(featSliceB) {
			elemB = featSliceB[i]
		}
		paramElem := ParameterizeValue(elem, elemB, bindings)
		if pName, okRef := extractSingleParamRef(paramElem); okRef && isArrayParamBinding(pName, bindings) {
			added = append(added, fieldDiff{
				forEach: "params." + pName,
				op:      "listAppend",
				path:    slicePath,
				value:   "${item}",
			})
			continue
		}
		added = append(added, fieldDiff{
			op:    "listAppend",
			path:  slicePath,
			value: paramElem,
		})
	}
	for _, rem := range remainingBase {
		if rem > 0 {
			return nil, false
		}
	}
	if len(added) == 0 {
		return nil, false
	}
	return added, true
}

func isArrayParamBinding(paramName string, bindings []SentinelBinding) bool {
	if len(bindings) == 0 {
		return paramName == "items"
	}
	for _, b := range bindings {
		if b.ParamName == paramName {
			return b.Spec.Type == "array"
		}
	}
	return false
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
			Nullable:    p.Nullable,
			Format:      p.Format,
			Pattern:     pattern,
			Description: p.Description,
			Default:     p.Default,
			Enum:        p.Enum,
		}
		if schemaType == "array" {
			itemType := p.ItemType
			if itemType == "" {
				itemType = "string"
			}
			prop.Items = &fnv1alpha1.JSONSchemaProps{Type: itemType}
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
			if p.Nullable {
				defVal = nil
			} else {
				switch p.Type {
				case "boolean":
					defVal = false
				case "integer":
					defVal = 0
				case "number":
					defVal = 0.0
				case "array":
					defVal = []any{}
				case "object":
					defVal = map[string]any{}
				default:
					defVal = ""
				}
			}
		}
		_ = SetHelmPath(out, name, defVal)
	}
	return out
}

func boolParamDefault(p kilnv1alpha1.ParamSpec) bool {
	b, ok := p.Default.(bool)
	return ok && b
}

func findProbedBooleans(fSpec kilnv1alpha1.FeatureSpec) []string {
	var out []string
	for name, p := range fSpec.Params {
		if p.Type != "boolean" {
			continue
		}
		out = append(out, name)
	}
	sort.Slice(out, func(i, j int) bool {
		pi := isPriorityBooleanName(out[i])
		pj := isPriorityBooleanName(out[j])
		if pi != pj {
			return pi && !pj
		}
		di := strings.Count(out[i], ".")
		dj := strings.Count(out[j], ".")
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	if len(out) > maxSubTogglesPerFeature {
		out = out[:maxSubTogglesPerFeature]
	}
	sort.Strings(out)
	return out
}

func isPriorityBooleanName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".enabled") ||
		strings.HasSuffix(lower, ".create") ||
		strings.HasSuffix(lower, ".install") ||
		lower == "tls" || strings.HasSuffix(lower, ".tls")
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
