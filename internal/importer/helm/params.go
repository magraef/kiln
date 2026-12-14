package helm

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"helm.sh/helm/v3/pkg/chart"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	// ImageApplySetters is the default Kpt catalog apply-setters function image wired by the Helm importer.
	ImageApplySetters = "ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0"

	// ParamsConfigRelPath is the package-relative path for the user-owned parameter ConfigMap.
	ParamsConfigRelPath = "config/params.yaml"

	// ParamsMutatorName is the Kptfile mutator step name for importer-managed base parameter setters.
	ParamsMutatorName = "apply-params"

	// ParamsConfigMapName is the metadata.name of the generated package parameter ConfigMap.
	ParamsConfigMapName = "package-params"

	releaseNameParamKey = "name"
	maxAutoBaseParams   = 120
)

type baseParamBinding struct {
	paramName     string
	spec          kilnv1alpha1.ParamSpec
	isReleaseName bool
	probeA        any
	probeB        any
	tokenA        string
	tokenB        string
	defaultStr    string
}

// AnnotateBaseParamsInput bundles inputs for dual-probe base parameter tracing.
type AnnotateBaseParamsInput struct {
	Chart              *chart.Chart
	BaseRequest        RenderRequest
	NormalizeOpts      NormalizeOptions
	BaseResources      map[ResourceKey]*yaml.RNode
	Features           []GeneratedFeature
	ParamSpecs         map[string]kilnv1alpha1.ParamSpec
	AutoParams         map[string]bool
	ExtractReleaseName bool
}

// BaseParamResult holds resolved parameter defaults and diagnostics from base parameter tracing.
type BaseParamResult struct {
	Defaults         map[string]string
	ActiveParamSpecs map[string]kilnv1alpha1.ParamSpec
	MatchedCounts    map[string]int
	Diagnostics      []importer.Diagnostic
}

// DiscoverAutoBaseParams scans effectiveValues and chart templates to discover non-feature scalar
// base Helm values (strings, integers, numbers) that can be safely parameterized via `# kpt-set:`
// and `config/params.yaml`.
func DiscoverAutoBaseParams(
	chrt *chart.Chart,
	effectiveValues map[string]any,
	featureSpecs map[string]kilnv1alpha1.FeatureSpec,
	extractReleaseName bool,
) map[string]ParamInput {
	if chrt == nil || len(effectiveValues) == 0 {
		return map[string]ParamInput{}
	}

	featurePrefixes := collectFeatureOwnedPrefixes(featureSpecs)
	usages := scanTemplateValueUsages(chrt)

	type candidate struct {
		path string
		val  any
	}
	var candidates []candidate
	walkScalarBaseValues("", effectiveValues, func(path string, val any) {
		if isPathOwnedByFeature(path, featurePrefixes) {
			return
		}
		if extractReleaseName && (path == "fullnameOverride" || path == "nameOverride") {
			return
		}
		usage, used := usages[path]
		if !used || usage.inToYaml || usage.inBase64 || usage.inRange || usage.inMapRange {
			return
		}
		candidates = append(candidates, candidate{path: path, val: val})
	})

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].path < candidates[j].path
	})
	if len(candidates) > maxAutoBaseParams {
		candidates = candidates[:maxAutoBaseParams]
	}

	out := make(map[string]ParamInput, len(candidates))
	for _, c := range candidates {
		out[c.path] = ParamInput{
			HelmPath: c.path,
			Default:  c.val,
			Type:     inferParamType(c.val),
		}
	}
	return out
}

func collectFeatureOwnedPrefixes(featureSpecs map[string]kilnv1alpha1.FeatureSpec) []string {
	seen := map[string]bool{}
	var addNested func(prefix string, m map[string]any)
	addNested = func(prefix string, m map[string]any) {
		for k, v := range m {
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
				addNested(full, sub)
				continue
			}
			// Own the parent toggle prefix (e.g. "metrics.prometheus.enabled" -> "metrics.prometheus").
			if idx := strings.LastIndexByte(full, '.'); idx > 0 {
				seen[full[:idx]] = true
			} else {
				seen[full] = true
			}
		}
	}
	for _, fs := range featureSpecs {
		addNested("", fs.EnableValues)
		for _, p := range fs.Params {
			if p.HelmPath != "" {
				seen[p.HelmPath] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	return out
}

func isPathOwnedByFeature(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if path == prefix || strings.HasPrefix(path, prefix+".") {
			return true
		}
	}
	return false
}

func walkScalarBaseValues(prefix string, m map[string]any, fn func(path string, val any)) {
	for k, v := range m {
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		switch typed := v.(type) {
		case map[string]any:
			walkScalarBaseValues(full, typed, fn)
		case string:
			if strings.TrimSpace(typed) != "" && !strings.Contains(typed, "\n") {
				fn(full, typed)
			}
		case int, int32, int64, uint, uint32, uint64, float32, float64:
			fn(full, typed)
		}
	}
}

// ResolveBaseParamSpecs normalizes user-requested base parameter bindings against chart values.
func ResolveBaseParamSpecs(
	effectiveValues map[string]any,
	baseReleaseName string,
	extractReleaseName bool,
	inputs map[string]ParamInput,
) map[string]kilnv1alpha1.ParamSpec {
	resolved := map[string]kilnv1alpha1.ParamSpec{}

	if extractReleaseName {
		if _, exists := inputs[releaseNameParamKey]; !exists {
			resolved[releaseNameParamKey] = kilnv1alpha1.ParamSpec{
				Type:        "string",
				Default:     baseReleaseName,
				Description: "Release name propagated across resources",
			}
		}
	}

	for rawName, in := range inputs {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		helmPath := strings.TrimSpace(in.HelmPath)
		if helmPath == "" {
			helmPath = name
		}
		defVal := in.Default
		if defVal == nil {
			if foundVal, ok := GetHelmPath(effectiveValues, helmPath); ok {
				defVal = foundVal
			}
		}
		paramType := strings.TrimSpace(in.Type)
		if paramType == "" {
			paramType = inferParamType(defVal)
		}
		resolved[name] = kilnv1alpha1.ParamSpec{
			HelmPath:    helmPath,
			Type:        paramType,
			Format:      in.Format,
			Description: in.Description,
			Default:     defVal,
		}
	}
	return resolved
}

// AnnotateBaseParams traces each requested base parameter via dual-probe sentinel rendering
// and attaches `# kpt-set: ...` line comments directly onto matching YAML nodes in BaseResources
// and in generated FeatureDefinition resource templates.
func AnnotateBaseParams(in AnnotateBaseParamsInput) (*BaseParamResult, error) {
	if len(in.ParamSpecs) == 0 && !in.ExtractReleaseName {
		return &BaseParamResult{
			Defaults:         map[string]string{},
			ActiveParamSpecs: map[string]kilnv1alpha1.ParamSpec{},
			MatchedCounts:    map[string]int{},
		}, nil
	}

	bindings := buildBaseParamBindings(in.ParamSpecs, in.BaseRequest.ReleaseName, in.ExtractReleaseName)
	if len(bindings) == 0 {
		return &BaseParamResult{
			Defaults:         map[string]string{},
			ActiveParamSpecs: map[string]kilnv1alpha1.ParamSpec{},
			MatchedCounts:    map[string]int{},
		}, nil
	}

	reqA, reqB, normA, normB, bindings, err := renderBaseParamProbesResilient(in, bindings)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return &BaseParamResult{
			Defaults:         map[string]string{},
			ActiveParamSpecs: map[string]kilnv1alpha1.ParamSpec{},
			MatchedCounts:    map[string]int{},
		}, nil
	}

	// Infer effective rendered defaults for empty-default override params (e.g. fullnameOverride: "").
	inferEmptyParamDefaults(bindings, in.BaseResources, normA.Resources, normB.Resources)

	matchedCounts := map[string]int{}
	pairs := pairBaseResourcesWithProbes(in.BaseResources, normA.Resources, normB.Resources, bindings)
	for _, pair := range pairs {
		annotateNodeTree(pair.baseNode.YNode(), pair.nodeA.YNode(), pair.nodeB.YNode(), bindings, matchedCounts)
	}

	// Also annotate generated FeatureDefinition resource templates so apply-setters
	// propagates config/params.yaml values across both core and feature-synthesized resources.
	annotateFeatureDefinitions(in.Chart, reqA, reqB, in.NormalizeOpts, in.Features, bindings, matchedCounts)

	defaults := make(map[string]string, len(bindings))
	activeSpecs := make(map[string]kilnv1alpha1.ParamSpec, len(bindings))
	var diags []importer.Diagnostic
	for _, b := range bindings {
		if matchedCounts[b.paramName] == 0 {
			if in.AutoParams[b.paramName] {
				continue
			}
			diags = append(diags, importer.Diagnostic{
				Severity: importer.SeverityWarning,
				Resource: ParamsConfigRelPath,
				Message: fmt.Sprintf(
					"extracted parameter %q (helmPath=%q) did not match any base resource fields",
					b.paramName,
					b.spec.HelmPath,
				),
			})
		}
		defaults[b.paramName] = b.defaultStr
		if spec, ok := in.ParamSpecs[b.paramName]; ok {
			activeSpecs[b.paramName] = spec
		}
	}

	return &BaseParamResult{
		Defaults:         defaults,
		ActiveParamSpecs: activeSpecs,
		MatchedCounts:    matchedCounts,
		Diagnostics:      diags,
	}, nil
}

func renderBaseParamProbesResilient(
	in AnnotateBaseParamsInput,
	bindings []baseParamBinding,
) (RenderRequest, RenderRequest, *NormalizedSet, *NormalizedSet, []baseParamBinding, error) {
	tryRender := func(cand []baseParamBinding) (RenderRequest, RenderRequest, *NormalizedSet, *NormalizedSet, error) {
		reqA, reqB, err := buildBaseParamRequests(in.BaseRequest, cand)
		if err != nil {
			return RenderRequest{}, RenderRequest{}, nil, nil, fmt.Errorf("preparing base parameter probes: %w", err)
		}
		rawA, err := RenderChart(in.Chart, reqA)
		if err != nil {
			return RenderRequest{}, RenderRequest{}, nil, nil, fmt.Errorf("rendering base parameter probe A: %w", err)
		}
		rawB, err := RenderChart(in.Chart, reqB)
		if err != nil {
			return RenderRequest{}, RenderRequest{}, nil, nil, fmt.Errorf("rendering base parameter probe B: %w", err)
		}
		normA, err := NormalizeRender(rawA, in.NormalizeOpts)
		if err != nil {
			return RenderRequest{}, RenderRequest{}, nil, nil, fmt.Errorf("normalizing base parameter probe A: %w", err)
		}
		normB, err := NormalizeRender(rawB, in.NormalizeOpts)
		if err != nil {
			return RenderRequest{}, RenderRequest{}, nil, nil, fmt.Errorf("normalizing base parameter probe B: %w", err)
		}
		return reqA, reqB, normA, normB, nil
	}

	reqA, reqB, normA, normB, err := tryRender(bindings)
	if err == nil || len(in.AutoParams) == 0 {
		return reqA, reqB, normA, normB, bindings, err
	}

	// If an auto-discovered scalar broke Helm template validation (e.g. strict enum check),
	// drop only the incompatible auto-discovered bindings and retry.
	filtered := make([]baseParamBinding, 0, len(bindings))
	for _, b := range bindings {
		if !in.AutoParams[b.paramName] {
			filtered = append(filtered, b)
			continue
		}
		if _, _, _, _, singleErr := tryRender([]baseParamBinding{b}); singleErr == nil {
			filtered = append(filtered, b)
		}
	}
	if len(filtered) == 0 {
		return RenderRequest{}, RenderRequest{}, nil, nil, nil, nil
	}
	reqA, reqB, normA, normB, err = tryRender(filtered)
	return reqA, reqB, normA, normB, filtered, err
}

func annotateFeatureDefinitions(
	chrt *chart.Chart,
	baseReqA RenderRequest,
	baseReqB RenderRequest,
	normOpts NormalizeOptions,
	features []GeneratedFeature,
	bindings []baseParamBinding,
	matchedCounts map[string]int,
) {
	if chrt == nil || len(features) == 0 || len(bindings) == 0 {
		return
	}

	for i := range features {
		feat := &features[i]
		if len(feat.Definition.Spec.Resources) == 0 || len(feat.EnableValues) == 0 {
			continue
		}

		featReqA := baseReqA
		featReqA.Values = MergeMaps(CloneMap(baseReqA.Values), feat.EnableValues)
		featReqB := baseReqB
		featReqB.Values = MergeMaps(CloneMap(baseReqB.Values), feat.EnableValues)

		rawA, errA := RenderChart(chrt, featReqA)
		rawB, errB := RenderChart(chrt, featReqB)
		if errA != nil || errB != nil {
			continue
		}
		normA, errA := NormalizeRender(rawA, normOpts)
		normB, errB := NormalizeRender(rawB, normOpts)
		if errA != nil || errB != nil {
			continue
		}

		defBytes, err := sigsyaml.Marshal(feat.Definition)
		if err != nil {
			continue
		}
		defNode, err := yaml.Parse(string(defBytes))
		if err != nil {
			continue
		}

		resSeq, err := defNode.Pipe(yaml.Lookup("spec", "resources"))
		if err != nil || resSeq == nil || resSeq.YNode() == nil || resSeq.YNode().Kind != yaml.SequenceNode {
			continue
		}

		for resIdx, item := range resSeq.YNode().Content {
			if item == nil || item.Kind != yaml.MappingNode {
				continue
			}
			var tmplYNode *yaml.Node
			for j := 0; j+1 < len(item.Content); j += 2 {
				if item.Content[j].Value == "template" {
					tmplYNode = item.Content[j+1]
					break
				}
			}
			if tmplYNode == nil || resIdx >= len(feat.Definition.Spec.Resources) {
				continue
			}

			tmplRNode := yaml.NewRNode(tmplYNode)
			baseKey, ok := extractResourceKey(tmplRNode)
			if !ok {
				continue
			}
			pairs := pairBaseResourcesWithProbes(
				map[ResourceKey]*yaml.RNode{baseKey: tmplRNode},
				normA.Resources,
				normB.Resources,
				bindings,
			)
			if len(pairs) != 1 {
				continue
			}
			annotateNodeTree(tmplYNode, pairs[0].nodeA.YNode(), pairs[0].nodeB.YNode(), bindings, matchedCounts)
		}

		feat.DefinitionNode = defNode
	}
}

type resourceProbePair struct {
	baseKey  ResourceKey
	baseNode *yaml.RNode
	nodeA    *yaml.RNode
	nodeB    *yaml.RNode
}

func buildBaseParamBindings(
	specs map[string]kilnv1alpha1.ParamSpec,
	baseReleaseName string,
	extractReleaseName bool,
) []baseParamBinding {
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)

	bindings := make([]baseParamBinding, 0, len(names))
	for idx, name := range names {
		spec := specs[name]
		isRel := extractReleaseName && name == releaseNameParamKey && spec.HelmPath == ""
		b := makeBaseParamBinding(name, spec, idx, baseReleaseName, isRel)
		bindings = append(bindings, b)
	}

	// Longest TokenA first to prevent substring shadowing.
	sort.Slice(bindings, func(i, j int) bool {
		if len(bindings[i].tokenA) != len(bindings[j].tokenA) {
			return len(bindings[i].tokenA) > len(bindings[j].tokenA)
		}
		return bindings[i].paramName < bindings[j].paramName
	})
	return bindings
}

func makeBaseParamBinding(
	name string,
	spec kilnv1alpha1.ParamSpec,
	idx int,
	baseReleaseName string,
	isReleaseName bool,
) baseParamBinding {
	defStr := formatParamDefault(spec.Default)
	if isReleaseName {
		if defStr == "" {
			defStr = baseReleaseName
		}
		// Embed baseReleaseName inside the probe tokens so Helm's `contains $chartName .Release.Name`
		// branch in `_helpers.tpl` takes the exact same path as the real release name.
		suffix := sanitizeSentinelSlug(baseReleaseName)
		if len(suffix) > 32 {
			suffix = suffix[:32]
		}
		if suffix == "" {
			suffix = "rn"
		}
		tokA := "kiln-a-" + suffix
		tokB := "kiln-b-" + suffix
		return baseParamBinding{
			paramName:     name,
			spec:          spec,
			isReleaseName: true,
			probeA:        tokA,
			probeB:        tokB,
			tokenA:        tokA,
			tokenB:        tokB,
			defaultStr:    defStr,
		}
	}

	offset := (idx * 10) % 20000
	switch spec.Type {
	case "integer":
		a := 31801 + offset
		b := 31802 + offset
		return baseParamBinding{
			paramName:  name,
			spec:       spec,
			probeA:     a,
			probeB:     b,
			tokenA:     strconv.Itoa(a),
			tokenB:     strconv.Itoa(b),
			defaultStr: defStr,
		}
	case "number":
		a := 31801.25 + float64(offset)
		b := 31802.25 + float64(offset)
		return baseParamBinding{
			paramName:  name,
			spec:       spec,
			probeA:     a,
			probeB:     b,
			tokenA:     fmt.Sprintf("%g", a),
			tokenB:     fmt.Sprintf("%g", b),
			defaultStr: defStr,
		}
	case "boolean":
		return baseParamBinding{
			paramName:  name,
			spec:       spec,
			probeA:     true,
			probeB:     false,
			tokenA:     "true",
			tokenB:     "false",
			defaultStr: defStr,
		}
	default:
		tokA := fmt.Sprintf("kiln-a-p%d", idx)
		tokB := fmt.Sprintf("kiln-b-p%d", idx)
		return baseParamBinding{
			paramName:  name,
			spec:       spec,
			probeA:     tokA,
			probeB:     tokB,
			tokenA:     tokA,
			tokenB:     tokB,
			defaultStr: defStr,
		}
	}
}

func buildBaseParamRequests(base RenderRequest, bindings []baseParamBinding) (RenderRequest, RenderRequest, error) {
	reqA := base
	reqB := base
	valsA := MergeMaps(base.Values, nil)
	valsB := MergeMaps(base.Values, nil)

	for _, b := range bindings {
		if b.isReleaseName {
			reqA.ReleaseName = b.tokenA
			reqB.ReleaseName = b.tokenB
			continue
		}
		if b.spec.HelmPath == "" {
			continue
		}
		if err := SetHelmPath(valsA, b.spec.HelmPath, b.probeA); err != nil {
			return RenderRequest{}, RenderRequest{}, err
		}
		if err := SetHelmPath(valsB, b.spec.HelmPath, b.probeB); err != nil {
			return RenderRequest{}, RenderRequest{}, err
		}
	}

	reqA.Values = valsA
	reqB.Values = valsB
	return reqA, reqB, nil
}

// inferEmptyParamDefaults handles Helm override values whose default is "" (like fullnameOverride)
// by matching single-resource kinds or exact suffix patterns in BaseResources against probeA/probeB.
func inferEmptyParamDefaults(
	bindings []baseParamBinding,
	baseRes map[ResourceKey]*yaml.RNode,
	resA map[ResourceKey]*yaml.RNode,
	resB map[ResourceKey]*yaml.RNode,
) {
	for i := range bindings {
		if bindings[i].defaultStr != "" || bindings[i].spec.Type == "boolean" {
			continue
		}
		tokA := bindings[i].tokenA
		tokB := bindings[i].tokenB

		// Group baseline names by (Group, Kind, Namespace).
		type gkn struct{ group, kind, ns string }
		baseNamesByGKN := map[gkn][]string{}
		for k := range baseRes {
			id := gkn{k.Group, k.Kind, k.Namespace}
			baseNamesByGKN[id] = append(baseNamesByGKN[id], k.Name)
		}

		for keyA := range resA {
			if !strings.Contains(keyA.Name, tokA) {
				continue
			}
			keyB := keyA
			keyB.Name = strings.ReplaceAll(keyA.Name, tokA, tokB)
			if _, ok := resB[keyB]; !ok {
				continue
			}
			id := gkn{keyA.Group, keyA.Kind, keyA.Namespace}
			candidates := baseNamesByGKN[id]
			if len(candidates) == 1 && keyA.Name == tokA {
				bindings[i].defaultStr = candidates[0]
				break
			}
			prefix, suffix, ok := strings.Cut(keyA.Name, tokA)
			if !ok {
				continue
			}
			var matched []string
			for _, cand := range candidates {
				if strings.HasPrefix(cand, prefix) && strings.HasSuffix(cand, suffix) && len(cand) > len(prefix)+len(suffix) {
					middle := cand[len(prefix) : len(cand)-len(suffix)]
					if middle != "" {
						matched = append(matched, middle)
					}
				}
			}
			if len(matched) == 1 {
				bindings[i].defaultStr = matched[0]
				break
			}
		}
	}
}

func pairBaseResourcesWithProbes(
	baseRes map[ResourceKey]*yaml.RNode,
	resA map[ResourceKey]*yaml.RNode,
	resB map[ResourceKey]*yaml.RNode,
	bindings []baseParamBinding,
) []resourceProbePair {
	var pairs []resourceProbePair
	usedBase := map[ResourceKey]bool{}

	keysA := make([]ResourceKey, 0, len(resA))
	for k := range resA {
		keysA = append(keysA, k)
	}
	sortResourceKeys(keysA)

	for _, keyA := range keysA {
		keyB := translateKeyAtoB(keyA, bindings)
		nodeB, okB := resB[keyB]
		if !okB {
			continue
		}

		expectedBase := translateKeyAtoDefault(keyA, bindings)
		baseNode, okBase := baseRes[expectedBase]
		if !okBase || usedBase[expectedBase] {
			continue
		}
		usedBase[expectedBase] = true
		pairs = append(pairs, resourceProbePair{
			baseKey:  expectedBase,
			baseNode: baseNode,
			nodeA:    resA[keyA],
			nodeB:    nodeB,
		})
	}
	return pairs
}

func translateKeyAtoB(k ResourceKey, bindings []baseParamBinding) ResourceKey {
	out := k
	for _, b := range bindings {
		if b.spec.Type == "boolean" || b.tokenA == "" {
			continue
		}
		out.Name = strings.ReplaceAll(out.Name, b.tokenA, b.tokenB)
		out.Namespace = strings.ReplaceAll(out.Namespace, b.tokenA, b.tokenB)
	}
	return out
}

func translateKeyAtoDefault(k ResourceKey, bindings []baseParamBinding) ResourceKey {
	out := k
	for _, b := range bindings {
		if b.spec.Type == "boolean" || b.tokenA == "" || b.defaultStr == "" {
			continue
		}
		out.Name = strings.ReplaceAll(out.Name, b.tokenA, b.defaultStr)
		out.Namespace = strings.ReplaceAll(out.Namespace, b.tokenA, b.defaultStr)
	}
	return out
}

func annotateNodeTree(
	baseNode *yaml.Node,
	nodeA *yaml.Node,
	nodeB *yaml.Node,
	bindings []baseParamBinding,
	matchedCounts map[string]int,
) {
	if baseNode == nil || nodeA == nil || nodeB == nil {
		return
	}
	if baseNode.Kind == yaml.DocumentNode && len(baseNode.Content) > 0 {
		baseNode = baseNode.Content[0]
	}
	if nodeA.Kind == yaml.DocumentNode && len(nodeA.Content) > 0 {
		nodeA = nodeA.Content[0]
	}
	if nodeB.Kind == yaml.DocumentNode && len(nodeB.Content) > 0 {
		nodeB = nodeB.Content[0]
	}
	if baseNode.Kind != nodeA.Kind || baseNode.Kind != nodeB.Kind {
		return
	}

	switch baseNode.Kind {
	case yaml.MappingNode:
		mapA := indexMappingChildren(nodeA)
		mapB := indexMappingChildren(nodeB)
		for i := 0; i+1 < len(baseNode.Content); i += 2 {
			key := baseNode.Content[i].Value
			childBase := baseNode.Content[i+1]
			childA, okA := mapA[key]
			childB, okB := mapB[key]
			if okA && okB {
				annotateNodeTree(childBase, childA, childB, bindings, matchedCounts)
			}
		}

	case yaml.SequenceNode:
		if len(baseNode.Content) == len(nodeA.Content) && len(baseNode.Content) == len(nodeB.Content) {
			for i := range baseNode.Content {
				annotateNodeTree(baseNode.Content[i], nodeA.Content[i], nodeB.Content[i], bindings, matchedCounts)
			}
		}

	case yaml.ScalarNode:
		// Never overwrite a feature-owned `${params.*}` placeholder with a base `# kpt-set:`.
		if strings.Contains(baseNode.Value, "${params.") {
			return
		}
		pattern, matchedParams := detectScalarSetterPattern(baseNode.Value, nodeA.Value, nodeB.Value, bindings)
		if pattern == "" {
			return
		}
		baseNode.LineComment = "# kpt-set: " + pattern
		for _, p := range matchedParams {
			matchedCounts[p]++
		}
	}
}

func indexMappingChildren(m *yaml.Node) map[string]*yaml.Node {
	out := make(map[string]*yaml.Node, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		out[m.Content[i].Value] = m.Content[i+1]
	}
	return out
}

func detectScalarSetterPattern(
	baseVal string,
	valA string,
	valB string,
	bindings []baseParamBinding,
) (string, []string) {
	if valA == valB {
		return "", nil
	}

	// Exact boolean match (only if single boolean binding toggled true -> false).
	if (valA == "true" && valB == "false") || (valA == "false" && valB == "true") {
		var boolBindings []baseParamBinding
		for _, b := range bindings {
			if b.spec.Type == "boolean" {
				boolBindings = append(boolBindings, b)
			}
		}
		if len(boolBindings) == 1 && valA == "true" && valB == "false" && (baseVal == "true" || baseVal == "false") {
			return fmt.Sprintf("${%s}", boolBindings[0].paramName), []string{boolBindings[0].paramName}
		}
	}

	outA := valA
	outB := valB
	var matched []string

	for _, b := range bindings {
		if b.spec.Type == "boolean" || b.tokenA == "" {
			continue
		}
		if !strings.Contains(outA, b.tokenA) || !strings.Contains(outB, b.tokenB) {
			continue
		}
		placeholder := fmt.Sprintf("${%s}", b.paramName)
		outA = strings.ReplaceAll(outA, b.tokenA, placeholder)
		outB = strings.ReplaceAll(outB, b.tokenB, placeholder)
		matched = append(matched, b.paramName)
	}

	if len(matched) == 0 || outA != outB {
		return "", nil
	}

	// Sanity check: substituting defaults into the discovered pattern must reproduce baseVal.
	reconstructed := outA
	for _, b := range bindings {
		placeholder := fmt.Sprintf("${%s}", b.paramName)
		if strings.Contains(reconstructed, placeholder) {
			reconstructed = strings.ReplaceAll(reconstructed, placeholder, b.defaultStr)
		}
	}
	if reconstructed != baseVal {
		return "", nil
	}

	return outA, matched
}

// BuildParamsConfigMapYAML serializes the default package-params ConfigMap (`config/params.yaml`).
func BuildParamsConfigMapYAML(defaults map[string]string) ([]byte, error) {
	cm := yaml.NewMapRNode(nil)
	if err := cm.PipeE(yaml.SetField("apiVersion", yaml.NewStringRNode("v1"))); err != nil {
		return nil, err
	}
	if err := cm.PipeE(yaml.SetField("kind", yaml.NewStringRNode("ConfigMap"))); err != nil {
		return nil, err
	}

	meta := yaml.NewMapRNode(nil)
	if err := meta.PipeE(yaml.SetField("name", yaml.NewStringRNode(ParamsConfigMapName))); err != nil {
		return nil, err
	}
	annos := yaml.NewMapRNode(nil)
	if err := annos.PipeE(yaml.SetField(kilnv1alpha1.AnnotationLocalConfig, yaml.NewStringRNode("true"))); err != nil {
		return nil, err
	}
	if err := meta.PipeE(yaml.SetField("annotations", annos)); err != nil {
		return nil, err
	}
	if err := cm.PipeE(yaml.SetField("metadata", meta)); err != nil {
		return nil, err
	}

	dataNode := yaml.NewMapRNode(nil)
	for _, k := range sortedStringKeys(defaults) {
		if err := dataNode.PipeE(yaml.SetField(k, newQuotedStringRNode(defaults[k]))); err != nil {
			return nil, err
		}
	}
	if err := cm.PipeE(yaml.SetField("data", dataNode)); err != nil {
		return nil, err
	}

	return FormatNode(cm)
}

// MergeParamsConfigMap merges newly introduced default keys into an existing `config/params.yaml`
// without ever overwriting keys already present on disk.
func MergeParamsConfigMap(existingPath string, defaults map[string]string) ([]byte, bool, error) {
	if len(defaults) == 0 {
		return nil, false, nil
	}
	raw, err := os.ReadFile(existingPath)
	if err != nil {
		return nil, false, err
	}
	node, err := yaml.Parse(string(raw))
	if err != nil {
		return nil, false, fmt.Errorf("parsing existing %q: %w", existingPath, err)
	}
	dataNode, err := node.Pipe(yaml.LookupCreate(yaml.MappingNode, "data"))
	if err != nil {
		return nil, false, fmt.Errorf("looking up data in %q: %w", existingPath, err)
	}

	added := false
	for _, k := range sortedStringKeys(defaults) {
		if dataNode.Field(k) != nil {
			continue
		}
		if err := dataNode.PipeE(yaml.SetField(k, newQuotedStringRNode(defaults[k]))); err != nil {
			return nil, false, fmt.Errorf("setting default param %q: %w", k, err)
		}
		added = true
	}
	if !added {
		return raw, false, nil
	}

	updated, err := FormatNode(node)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

func newQuotedStringRNode(val string) *yaml.RNode {
	n := yaml.NewStringRNode(val)
	n.YNode().Style = yaml.DoubleQuotedStyle
	return n
}

func inferParamType(val any) string {
	switch val.(type) {
	case bool:
		return "boolean"
	case int, int64, int32:
		return "integer"
	case float64:
		if f, ok := val.(float64); ok && f == float64(int64(f)) {
			return "integer"
		}
		return "number"
	default:
		return "string"
	}
}

func formatParamDefault(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}
