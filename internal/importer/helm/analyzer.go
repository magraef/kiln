package helm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"helm.sh/helm/v3/pkg/chart"
)

var (
	lookupCallPattern   = regexp.MustCompile(`\blookup\s+["']`)
	checksumCallPattern = regexp.MustCompile(`\b(sha256sum|sha1sum)\b`)
	apiVersionsHasRegex = regexp.MustCompile(`\.Capabilities\.APIVersions\.Has\s+["']([^"']+)["']`)
	requiredGuardRegex  = regexp.MustCompile(`\b(required|fail)\b`)
	helmDocsParamRegex  = regexp.MustCompile(`^#+\s*@param\s+([A-Za-z0-9_.\[\]-]+)\s*(.*)$`)
	quantityValueRegex  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T)?$`)

	tmplActionRegex     = regexp.MustCompile(`\{\{-?\s*(.*?)\s*-?\}\}`)
	valuesRefRegex      = regexp.MustCompile(`(?:\$|\.)Values\.([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*)`)
	relFieldRefRegex    = regexp.MustCompile(`(?:^|[\s(|])\.([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)*)`)
	yamlIdentKeyRegex   = regexp.MustCompile(`^[a-z][A-Za-z0-9_-]*$`)
	comparisonCallRegex = regexp.MustCompile(`\b(eq|ne|lt|le|gt|ge|has|hasKey|contains|regexMatch)\b`)
)

// freeformK8sMapKeys lists Kubernetes pod/resource boilerplate maps and Helm naming overrides
// that should not be flattened into scalar ApplyFeature parameters or standalone feature groups.
var freeformK8sMapKeys = map[string]bool{
	"annotations":               true,
	"podAnnotations":            true,
	"serviceAnnotations":        true,
	"serviceAccountAnnotations": true,
	"labels":                    true,
	"podLabels":                 true,
	"serviceLabels":             true,
	"additionalLabels":          true,
	"extraLabels":               true,
	"commonLabels":              true,
	"nodeSelector":              true,
	"tolerations":               true,
	"affinity":                  true,
	"topologySpreadConstraints": true,
	"resources":                 true,
	"securityContext":           true,
	"containerSecurityContext":  true,
	"podSecurityContext":        true,
	"livenessProbe":             true,
	"readinessProbe":            true,
	"startupProbe":              true,
	"customLivenessProbe":       true,
	"customReadinessProbe":      true,
	"customStartupProbe":        true,
	"extraEnv":                  true,
	"env":                       true,
	"extraVolumes":              true,
	"volumes":                   true,
	"extraVolumeMounts":         true,
	"volumeMounts":              true,
	"initContainers":            true,
	"extraContainers":           true,
	"sidecars":                  true,
	"lifecycle":                 true,
	"imagePullSecrets":          true,
	"extraArgs":                 true,
	"extraObjects":              true,
	"nameOverride":              true,
	"fullnameOverride":          true,
}

var proseCommentStopKeys = map[string]bool{
	"ref":     true,
	"http":    true,
	"https":   true,
	"note":    true,
	"warning": true,
	"todo":    true,
	"fixme":   true,
	"see":     true,
	"example": true,
	"default": true,
	"eg":      true,
	"ie":      true,
}

// TemplateHazards summarizes static template findings across a chart and its subcharts.
type TemplateHazards struct {
	LookupTemplates       []string
	HasChecksumIdiom      bool
	DiscoveredAPIVersions []string
	HasRequiredGuard      bool
}

type jsonSchemaNode struct {
	Type        any                       `json:"type"`
	Format      string                    `json:"format"`
	Pattern     string                    `json:"pattern"`
	Description string                    `json:"description"`
	Default     any                       `json:"default"`
	Enum        []any                     `json:"enum"`
	Required    []string                  `json:"required"`
	Properties  map[string]jsonSchemaNode `json:"properties"`
	Items       *jsonSchemaNode           `json:"items"`
}

type commentedExample struct {
	kind        string // "boolean", "integer", "number", "quantity", "string", "stringSlice", "mapSlice"
	description string
}

type templatePathUsage struct {
	seenInCondition   bool
	seenInComparison  bool
	interpolated      bool
	interpolatedPlain bool
	inBase64          bool
	inRange           bool
	inMapRange        bool
	rangeHasHostField bool
	rangeHasSecret    bool
	rangeHasOther     bool
	inToYaml          bool
}

type valuesAnalysisContext struct {
	comments map[string]string
	examples map[string]commentedExample
	usages   map[string]*templatePathUsage
	schema   *jsonSchemaNode
}

// ScanTemplates inspects all chart and subchart templates for `lookup` calls, `sha256sum` idioms,
// `.Capabilities.APIVersions.Has` checks, and `required`/`fail` guards.
func ScanTemplates(chrt *chart.Chart) TemplateHazards {
	lookupSet := map[string]bool{}
	apiVerSet := map[string]bool{}
	var hasChecksum bool
	var hasRequiredGuard bool

	var walk func(c *chart.Chart)
	walk = func(c *chart.Chart) {
		for _, tmpl := range c.Templates {
			if tmpl == nil {
				continue
			}
			text := string(tmpl.Data)
			fullName := c.ChartFullPath() + "/" + tmpl.Name
			if lookupCallPattern.MatchString(text) {
				lookupSet[fullName] = true
			}
			if checksumCallPattern.MatchString(text) && strings.Contains(text, "checksum/") {
				hasChecksum = true
			}
			if requiredGuardRegex.MatchString(text) {
				hasRequiredGuard = true
			}
			for _, match := range apiVersionsHasRegex.FindAllStringSubmatch(text, -1) {
				if len(match) == 2 && strings.TrimSpace(match[1]) != "" {
					apiVerSet[strings.TrimSpace(match[1])] = true
				}
			}
		}
		for _, sub := range c.Dependencies() {
			walk(sub)
		}
	}
	walk(chrt)

	return TemplateHazards{
		LookupTemplates:       sortedStringKeys(lookupSet),
		HasChecksumIdiom:      hasChecksum,
		DiscoveredAPIVersions: sortedStringKeys(apiVerSet),
		HasRequiredGuard:      hasRequiredGuard,
	}
}

// CoalesceChartValues merges subchart defaults under each dependency's name beneath the parent chart's Values.
func CoalesceChartValues(chrt *chart.Chart) map[string]any {
	if chrt == nil {
		return map[string]any{}
	}
	subMerged := map[string]any{}
	for _, sub := range chrt.Dependencies() {
		if sub == nil || sub.Name() == "" {
			continue
		}
		subMerged[sub.Name()] = CoalesceChartValues(sub)
	}
	return MergeMaps(subMerged, chrt.Values)
}

// DiscoverCandidateFeatures inspects chart values, subchart defaults, templates, values.schema.json,
// and comments to discover boolean feature groups with their configurable parameters.
func DiscoverCandidateFeatures(chrt *chart.Chart, rawValuesYAML string) []CandidateFeature {
	return DiscoverCandidateFeaturesWithValues(chrt, CoalesceChartValues(chrt), rawValuesYAML)
}

// DiscoverCandidateFeaturesWithValues discovers candidate boolean feature groups against an effective
// values map (such as chart defaults merged with user base values).
func DiscoverCandidateFeaturesWithValues(
	chrt *chart.Chart,
	effectiveValues map[string]any,
	rawValuesYAML string,
) []CandidateFeature {
	mergedEffective := MergeMaps(CoalesceChartValues(chrt), effectiveValues)
	actx := buildValuesAnalysisContext(chrt, rawValuesYAML)

	candidates := []CandidateFeature{}
	discoverFeaturesInMap(mergedEffective, "", 0, actx, &candidates)

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Name < candidates[j].Name
	})
	return candidates
}

// ResolveFeatureSpecs enriches caller-provided FeatureInputs using chart values, subchart defaults,
// template `.Values` references, JSON schema metadata, doc comments, and `required` guard probing.
func ResolveFeatureSpecs(
	chrt *chart.Chart,
	rawValuesYAML string,
	baseReq RenderRequest,
	inputs map[string]FeatureInput,
) (map[string]kilnv1alpha1.FeatureSpec, error) {
	if len(inputs) == 0 {
		return map[string]kilnv1alpha1.FeatureSpec{}, nil
	}

	hazards := ScanTemplates(chrt)
	actx := buildValuesAnalysisContext(chrt, rawValuesYAML)
	mergedDefaults := MergeMaps(CoalesceChartValues(chrt), baseReq.Values)

	resolved := make(map[string]kilnv1alpha1.FeatureSpec, len(inputs))
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		in := inputs[name]
		spec, err := resolveSingleFeature(chrt, hazards, mergedDefaults, actx, baseReq, name, in)
		if err != nil {
			return nil, fmt.Errorf("resolving feature %q: %w", name, err)
		}
		resolved[name] = spec
	}
	return resolved, nil
}

func buildValuesAnalysisContext(chrt *chart.Chart, rawValuesYAML string) valuesAnalysisContext {
	comments, examples := collectAllValuesMetadata(chrt, rawValuesYAML)
	var schemaRoot *jsonSchemaNode
	var usages map[string]*templatePathUsage
	if chrt != nil {
		schemaRoot = parseJSONSchema(chrt.Schema)
		usages = scanTemplateValueUsages(chrt)
	} else {
		usages = map[string]*templatePathUsage{}
	}
	return valuesAnalysisContext{
		comments: comments,
		examples: examples,
		usages:   usages,
		schema:   schemaRoot,
	}
}

func resolveSingleFeature(
	chrt *chart.Chart,
	hazards TemplateHazards,
	mergedDefaults map[string]any,
	actx valuesAnalysisContext,
	baseReq RenderRequest,
	featureName string,
	in FeatureInput,
) (kilnv1alpha1.FeatureSpec, error) {
	enableVals, err := ExpandDottedMap(in.EnableValues)
	if err != nil {
		return kilnv1alpha1.FeatureSpec{}, fmt.Errorf("expanding enable values: %w", err)
	}
	if len(enableVals) == 0 {
		enableVals = map[string]any{
			featureName: map[string]any{"enabled": true},
		}
	}

	disableVals, err := ExpandDottedMap(in.DisableValues)
	if err != nil {
		return kilnv1alpha1.FeatureSpec{}, fmt.Errorf("expanding disable values: %w", err)
	}

	prefix, toggleKey := inferFeatureToggle(featureName, enableVals)
	isMapToggle := toggleKey == "enabled" || toggleKey == "install" || toggleKey == "create"
	fullTogglePath := toggleKey
	if prefix != "" && toggleKey != "" {
		fullTogglePath = prefix + "." + toggleKey
	} else if prefix != "" {
		fullTogglePath = prefix
	}

	defaultEnabled := false
	if in.DefaultEnable != nil {
		defaultEnabled = *in.DefaultEnable
	} else if fullTogglePath != "" {
		if rawEnabled, ok := GetHelmPath(mergedDefaults, fullTogglePath); ok {
			if b, isBool := rawEnabled.(bool); isBool {
				defaultEnabled = b
			}
		}
	}
	if defaultEnabled && len(disableVals) == 0 && fullTogglePath != "" {
		if err := SetHelmPath(disableVals, fullTogglePath, false); err != nil {
			return kilnv1alpha1.FeatureSpec{}, err
		}
	}

	desc := strings.TrimSpace(in.Description)
	if desc == "" && fullTogglePath != "" {
		desc = firstNonEmpty(
			actx.comments[fullTogglePath],
			actx.comments[prefix],
			lookupSchemaDescription(actx.schema, fullTogglePath),
			lookupSchemaDescription(actx.schema, prefix),
			fmt.Sprintf("Enable %s capability", featureName),
		)
	}

	params := map[string]kilnv1alpha1.ParamSpec{}
	var featureSubMap map[string]any
	if prefix != "" && isMapToggle {
		if subVal, ok := GetHelmPath(mergedDefaults, prefix); ok {
			if subMap, isMap := subVal.(map[string]any); isMap {
				featureSubMap = subMap
				collectAutoParams(subMap, prefix, "", toggleKey, defaultEnabled, actx, params)
			}
		}
		collectTemplateReferencedParams(prefix, toggleKey, defaultEnabled, featureSubMap, actx, params)
	}

	for paramName, pIn := range in.Params {
		helmPath := strings.TrimSpace(pIn.HelmPath)
		if helmPath == "" && prefix != "" {
			helmPath = prefix + "." + paramName
		}
		existing := params[paramName]
		pType := firstNonEmpty(pIn.Type, existing.Type, inferValueType(paramName, pIn.Default))
		pFmt := firstNonEmpty(pIn.Format, existing.Format, inferValueFormat(paramName, pType))
		pDef := pIn.Default
		if pDef == nil {
			pDef = existing.Default
		}
		if pDef == nil && helmPath != "" {
			if v, ok := GetHelmPath(mergedDefaults, helmPath); ok {
				pDef = v
			}
		}
		isReq := existing.Required
		if pIn.Required != nil {
			isReq = *pIn.Required
		}
		params[paramName] = kilnv1alpha1.ParamSpec{
			HelmPath:    helmPath,
			Type:        pType,
			ItemType:    firstNonEmpty(pIn.ItemType, existing.ItemType),
			Nullable:    pIn.Nullable || existing.Nullable,
			Format:      pFmt,
			Pattern:     existing.Pattern,
			Description: firstNonEmpty(pIn.Description, existing.Description, actx.comments[helmPath]),
			Default:     pDef,
			Enum:        existing.Enum,
			Required:    isReq,
			TogglePath:  existing.TogglePath,
		}
	}

	featureAPIs := mergeUniqueStrings(in.APIVersions, hazards.DiscoveredAPIVersions)
	if hazards.HasRequiredGuard {
		probeRequiredGuards(chrt, baseReq, enableVals, featureAPIs, params)
	}

	return kilnv1alpha1.FeatureSpec{
		Description:   desc,
		DefaultEnable: defaultEnabled,
		APIVersions:   featureAPIs,
		EnableValues:  enableVals,
		DisableValues: disableVals,
		Params:        params,
	}, nil
}

func probeRequiredGuards(
	chrt *chart.Chart,
	baseReq RenderRequest,
	enableVals map[string]any,
	extraAPIs []string,
	params map[string]kilnv1alpha1.ParamSpec,
) {
	if len(params) == 0 {
		return
	}

	hasCandidate := false
	baselineValues := MergeMaps(baseReq.Values, enableVals)
	for name, p := range params {
		if p.HelmPath == "" {
			continue
		}
		if p.Type == "string" && isEmptyDefault(p.Default) {
			if p.TogglePath != "" && strings.Contains(p.HelmPath, "[") {
				continue
			}
			_ = SetHelmPath(baselineValues, p.HelmPath, sentinelValueA(name, p))
			if !p.Required && p.TogglePath == "" {
				hasCandidate = true
			}
		}
	}
	if !hasCandidate {
		return
	}

	apis := mergeUniqueStrings(baseReq.APIVersions, extraAPIs)

	// Fast path: if enabling the feature with default empty strings already renders without error,
	// no `required`/`fail` guard blocks default activation.
	defaultEnableReq := RenderRequest{
		ReleaseName: baseReq.ReleaseName,
		Namespace:   baseReq.Namespace,
		KubeVersion: baseReq.KubeVersion,
		APIVersions: apis,
		Values:      MergeMaps(baseReq.Values, enableVals),
		IncludeCRDs: false,
		IsStrict:    baseReq.IsStrict,
	}
	if _, err := RenderChart(chrt, defaultEnableReq); err == nil {
		return
	}

	// Verify baselineValues renders cleanly first so mutually exclusive chart guards
	// do not falsely mark every empty string parameter as required.
	checkReq := defaultEnableReq
	checkReq.Values = baselineValues
	if _, err := RenderChart(chrt, checkReq); err != nil {
		return
	}

	paramNames := sortedStringKeys(params)
	for _, name := range paramNames {
		p := params[name]
		if p.Required || p.HelmPath == "" || p.Type != "string" || !isEmptyDefault(p.Default) {
			continue
		}
		if p.TogglePath != "" {
			continue
		}
		probeVals := CloneMap(baselineValues)
		if err := SetHelmPath(probeVals, p.HelmPath, ""); err != nil {
			continue
		}
		req := checkReq
		req.Values = probeVals
		if _, err := RenderChart(chrt, req); err != nil {
			p.Required = true
			p.RequiredMsg = extractTemplateGuardMessage(err.Error())
			params[name] = p
		}
	}
}

func extractTemplateGuardMessage(errText string) string {
	idx := strings.LastIndex(errText, ":")
	if idx >= 0 && idx+1 < len(errText) {
		msg := strings.TrimSpace(errText[idx+1:])
		if msg != "" {
			return msg
		}
	}
	return errText
}

func isEmptyDefault(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) == ""
}

const maxFeatureDiscoveryDepth = 2

func discoverFeaturesInMap(
	m map[string]any,
	prefix string,
	depth int,
	actx valuesAnalysisContext,
	out *[]CandidateFeature,
) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if !isValidParamKeySegment(k) || k == "tls" || k == "nameOverride" || k == "fullnameOverride" {
			continue
		}
		currPath := k
		if prefix != "" {
			currPath = prefix + "." + k
		}

		// Template-assisted standalone boolean toggle discovery (e.g. enableCertificateOwnerRef,
		// dns01RecursiveNameserversOnly) when a chart template explicitly branches on it.
		if boolVal, isBool := m[k].(bool); isBool {
			if depth <= 1 && k != "enabled" && k != "install" && k != "create" {
				if u := actx.usages[currPath]; u != nil && u.seenInCondition && !u.inRange && !u.inMapRange {
					*out = append(*out, CandidateFeature{
						Name:           strings.ReplaceAll(currPath, ".", "-"),
						ToggleHelmPath: currPath,
						DefaultEnabled: boolVal,
						Description: firstNonEmpty(
							actx.comments[currPath],
							lookupSchemaDescription(actx.schema, currPath),
						),
					})
				}
			}
			continue
		}

		// Template-assisted optional empty-string scalar toggles (e.g. dns01RecursiveNameservers: "")
		// where a top-level template guards rendering on the value being non-empty and interpolates it.
		if strVal, isStr := m[k].(string); isStr {
			if depth == 0 && strings.TrimSpace(strVal) == "" {
				if u := actx.usages[currPath]; u != nil && u.seenInCondition && u.interpolated &&
					!u.inToYaml && !u.inBase64 && !u.inRange && !u.inMapRange && !u.seenInComparison {
					*out = append(*out, CandidateFeature{
						Name:           strings.ReplaceAll(currPath, ".", "-"),
						ToggleHelmPath: currPath,
						DefaultEnabled: false,
						IsScalarToggle: true,
						Description: firstNonEmpty(
							actx.comments[currPath],
							lookupSchemaDescription(actx.schema, currPath),
						),
						Params: []CandidateParam{
							{
								Name:        "value",
								HelmPath:    currPath,
								Type:        "string",
								Default:     "",
								Description: firstNonEmpty(actx.comments[currPath], lookupSchemaDescription(actx.schema, currPath)),
							},
						},
					})
				}
			}
			continue
		}

		// Template-assisted top-level list collection hooks (e.g. env, additionalVolumeMounts,
		// extraVolumes, extraVolumeMounts, extraArgs, tolerations, imagePullSecrets).
		if sliceVal, isSlice := m[k].([]any); isSlice {
			if depth == 0 && len(sliceVal) == 0 {
				if u := actx.usages[currPath]; u != nil && !u.inBase64 {
					itemType := inferArrayItemType(k, currPath, actx)
					desc := firstNonEmpty(actx.comments[currPath], lookupSchemaDescription(actx.schema, currPath))
					*out = append(*out, CandidateFeature{
						Name:           strings.ReplaceAll(currPath, ".", "-"),
						ToggleHelmPath: currPath,
						DefaultEnabled: false,
						CollectionKind: "array",
						ItemType:       itemType,
						Description:    desc,
						Params: []CandidateParam{
							{
								Name:        "items",
								HelmPath:    currPath,
								Type:        "array",
								Default:     []any{},
								Description: desc,
							},
						},
					})
				}
			}
			continue
		}

		subMap, ok := m[k].(map[string]any)
		if !ok {
			continue
		}

		// Template-assisted empty-map collection hooks (e.g. experimental.plugins, nodeSelector,
		// podAnnotations, podLabels, resources, securityContext).
		if len(subMap) == 0 {
			if depth <= 1 {
				if u := actx.usages[currPath]; u != nil && !u.inBase64 {
					desc := firstNonEmpty(actx.comments[currPath], lookupSchemaDescription(actx.schema, currPath))
					*out = append(*out, CandidateFeature{
						Name:           strings.ReplaceAll(currPath, ".", "-"),
						ToggleHelmPath: currPath,
						DefaultEnabled: false,
						CollectionKind: "object",
						Description:    desc,
						Params: []CandidateParam{
							{
								Name:        "items",
								HelmPath:    currPath,
								Type:        "object",
								Default:     map[string]any{},
								Description: desc,
							},
						},
					})
				}
			}
			continue
		}

		if freeformK8sMapKeys[k] {
			continue
		}

		toggleKey, toggleDefault, hasToggle := detectMapFeatureToggle(subMap, depth)
		if hasToggle {
			paramMap := map[string]kilnv1alpha1.ParamSpec{}
			collectAutoParams(subMap, currPath, "", toggleKey, toggleDefault, actx, paramMap)
			collectTemplateReferencedParams(currPath, toggleKey, toggleDefault, subMap, actx, paramMap)

			candParams := make([]CandidateParam, 0, len(paramMap))
			for _, pn := range sortedStringKeys(paramMap) {
				ps := paramMap[pn]
				candParams = append(candParams, CandidateParam{
					Name:        pn,
					HelmPath:    ps.HelmPath,
					Type:        ps.Type,
					Format:      ps.Format,
					Default:     ps.Default,
					Required:    ps.Required,
					Description: ps.Description,
				})
			}

			*out = append(*out, CandidateFeature{
				Name:           strings.ReplaceAll(currPath, ".", "-"),
				ToggleHelmPath: currPath + "." + toggleKey,
				DefaultEnabled: toggleDefault,
				Description: firstNonEmpty(
					actx.comments[currPath+"."+toggleKey],
					actx.comments[currPath],
					lookupSchemaDescription(actx.schema, currPath),
				),
				Params: candParams,
			})

			// If this feature is disabled by default, keep its nested sub-toggles (such as
			// `tls.enabled` or `serviceMonitor.enabled`) inside this feature rather than
			// splitting them into standalone features that cannot render while the parent is off.
			if !toggleDefault {
				continue
			}
		}

		if depth < maxFeatureDiscoveryDepth {
			discoverFeaturesInMap(subMap, currPath, depth+1, actx, out)
		}
	}
}

func detectMapFeatureToggle(m map[string]any, depth int) (string, bool, bool) {
	if enabledRaw, hasEnabled := m["enabled"]; hasEnabled {
		if enabledBool, isBool := enabledRaw.(bool); isBool {
			return "enabled", enabledBool, true
		}
	}
	if depth == 0 {
		if installRaw, hasInstall := m["install"]; hasInstall {
			if installBool, isBool := installRaw.(bool); isBool {
				return "install", installBool, true
			}
		}
	}
	if createRaw, hasCreate := m["create"]; hasCreate {
		if createBool, isBool := createRaw.(bool); isBool && !createBool {
			return "create", false, true
		}
	}
	return "", false, false
}

func hasChildFeatureToggle(m map[string]any) bool {
	if _, ok := m["enabled"].(bool); ok {
		return true
	}
	if createBool, ok := m["create"].(bool); ok && !createBool {
		return true
	}
	return false
}

func collectAutoParams(
	m map[string]any,
	helmPrefix string,
	paramPrefix string,
	rootToggleKey string,
	skipChildFeatures bool,
	actx valuesAnalysisContext,
	dst map[string]kilnv1alpha1.ParamSpec,
) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if paramPrefix == "" && (k == rootToggleKey || k == "enabled") {
			continue
		}
		if !isValidParamKeySegment(k) || k == "nameOverride" || k == "fullnameOverride" {
			continue
		}

		val := m[k]
		fullHelmPath := helmPrefix + "." + k
		pName := k
		if paramPrefix != "" {
			pName = paramPrefix + "." + k
		}

		switch typed := val.(type) {
		case nil:
			sNode, isReq := lookupSchemaProperty(actx.schema, fullHelmPath)
			pType := "string"
			var enumVals []any
			var schemaDesc string
			if sNode != nil {
				if st := schemaNodeType(sNode); st != "" {
					pType = st
				}
				enumVals = sNode.Enum
				schemaDesc = sNode.Description
			} else if ex, okEx := actx.examples[fullHelmPath]; okEx && ex.kind != "" {
				pType = ex.kind
			}
			dst[pName] = kilnv1alpha1.ParamSpec{
				HelmPath:    fullHelmPath,
				Type:        pType,
				Nullable:    true,
				Default:     nil,
				Enum:        enumVals,
				Required:    isReq,
				Description: firstNonEmpty(actx.comments[fullHelmPath], schemaDesc),
			}

		case string, int, int64, float64, bool:
			if paramPrefix != "" && k == "enabled" {
				dst[pName] = buildScalarParamSpec(pName, fullHelmPath, typed, "", actx)
				continue
			}
			if _, isBool := typed.(bool); !isBool {
				if u := actx.usages[fullHelmPath]; u != nil {
					// Skip base64-only Secret parameters (`b64enc`) that cannot hold plaintext `${params.x}` in `Secret.data`.
					if u.inBase64 && !u.interpolatedPlain {
						continue
					}
					// Skip template-branching selector strings (e.g. `eq .Values.mode "standalone"`)
					// unless `values.schema.json` provides explicit `enum` values.
					if u.seenInComparison && !u.interpolated {
						if sNode, _ := lookupSchemaProperty(actx.schema, fullHelmPath); sNode == nil || len(sNode.Enum) < 2 {
							continue
						}
					}
				}
			}
			togglePath := ""
			if paramPrefix != "" {
				if _, hasToggle := m["enabled"].(bool); hasToggle {
					togglePath = paramPrefix + ".enabled"
				}
			}
			dst[pName] = buildScalarParamSpec(pName, fullHelmPath, typed, togglePath, actx)

		case []any:
			collectSliceParam(k, pName, fullHelmPath, typed, actx, dst)

		case map[string]any:
			if len(typed) == 0 {
				dst[pName] = kilnv1alpha1.ParamSpec{
					HelmPath:    fullHelmPath,
					Type:        "object",
					Default:     map[string]any{},
					Description: firstNonEmpty(actx.comments[fullHelmPath], lookupSchemaDescription(actx.schema, fullHelmPath)),
				}
				continue
			}
			// When a parent feature is enabled by default, child maps with their own toggle
			// are extracted as dedicated features (e.g. `server-ingress` under `server`),
			// so do not duplicate their parameters onto the parent feature.
			if skipChildFeatures && k != "tls" && hasChildFeatureToggle(typed) {
				continue
			}
			if strings.Count(pName, ".") >= 3 {
				continue
			}
			collectAutoParams(typed, fullHelmPath, pName, rootToggleKey, skipChildFeatures, actx, dst)
		}
	}
}

// collectTemplateReferencedParams discovers feature parameters referenced directly in chart templates
// (`{{ .Values.<prefix>.<param> }}`) that were commented out or omitted from `values.yaml`.
func collectTemplateReferencedParams(
	prefix string,
	rootToggleKey string,
	skipChildFeatures bool,
	featureSubMap map[string]any,
	actx valuesAnalysisContext,
	dst map[string]kilnv1alpha1.ParamSpec,
) {
	if len(actx.usages) == 0 || prefix == "" {
		return
	}

	dotPrefix := prefix + "."
	usagePaths := make([]string, 0)
	for p := range actx.usages {
		if strings.HasPrefix(p, dotPrefix) {
			usagePaths = append(usagePaths, p)
		}
	}
	sort.Strings(usagePaths)
	if len(usagePaths) == 0 {
		return
	}

	// Build lookup sets for already-collected HelmPaths and non-leaf prefixes.
	coveredHelmPaths := map[string]bool{}
	for _, spec := range dst {
		if spec.HelmPath == "" {
			continue
		}
		coveredHelmPaths[spec.HelmPath] = true
		if bracketIdx := strings.IndexByte(spec.HelmPath, '['); bracketIdx > 0 {
			coveredHelmPaths[spec.HelmPath[:bracketIdx]] = true
		}
	}

	hasDeeperUsage := map[string]bool{}
	for _, p := range usagePaths {
		parts := strings.Split(strings.TrimPrefix(p, dotPrefix), ".")
		for i := 1; i < len(parts); i++ {
			parent := prefix + "." + strings.Join(parts[:i], ".")
			hasDeeperUsage[parent] = true
		}
	}

	for _, fullPath := range usagePaths {
		if coveredHelmPaths[fullPath] {
			continue
		}
		rel := strings.TrimPrefix(fullPath, dotPrefix)
		if rel == "" || rel == rootToggleKey || rel == "enabled" {
			continue
		}
		if strings.Count(rel, ".") >= 3 {
			continue
		}

		segments := strings.Split(rel, ".")
		skip := false
		for _, seg := range segments {
			if !isValidParamKeySegment(seg) || freeformK8sMapKeys[seg] {
				skip = true
				break
			}
		}
		if skip {
			continue
		}

		// Do not absorb parameters belonging to standalone child features of default-enabled parents.
		if skipChildFeatures && featureSubMap != nil && segments[0] != "tls" {
			if childMap, ok := featureSubMap[segments[0]].(map[string]any); ok && hasChildFeatureToggle(childMap) {
				continue
			}
		}
		// Skip if values.yaml already defines a non-nil map at this path.
		if featureSubMap != nil {
			if existingVal, exists := GetHelmPath(featureSubMap, rel); exists {
				if _, isMap := existingVal.(map[string]any); isMap {
					continue
				}
			}
		}

		usage := actx.usages[fullPath]
		leaf := segments[len(segments)-1]

		// Handle commented/omitted `hosts` slice under ingress features.
		if leaf == "hosts" {
			hostKey := "host"
			if len(segments) > 1 {
				hostKey = strings.Join(segments[:len(segments)-1], ".") + ".host"
			}
			if _, exists := dst[hostKey]; exists {
				continue
			}
			hostHelmPath := fullPath + "[0]"
			if usage.rangeHasHostField || actx.examples[fullPath].kind == "mapSlice" {
				hostHelmPath = fullPath + "[0].host"
			}
			dst[hostKey] = kilnv1alpha1.ParamSpec{
				HelmPath:    hostHelmPath,
				Type:        "string",
				Format:      "hostname",
				Default:     "",
				Description: firstNonEmpty(actx.comments[fullPath], actx.examples[fullPath].description, "Primary hostname"),
			}
			coveredHelmPaths[fullPath] = true
			continue
		}

		// Handle commented/omitted `tls` slice under ingress features.
		if leaf == "tls" && isIngressLikePrefix(prefix) {
			if _, hasBoolTLS := dst[rel]; hasBoolTLS {
				continue
			}
			// If template uses `tls` purely as a boolean condition (without `toYaml` or `range`)
			// and values.yaml comments don't show a slice of maps, expose it as boolean.
			ex := actx.examples[fullPath]
			if usage.seenInCondition && !usage.inToYaml && !usage.inRange && ex.kind != "mapSlice" && !usage.rangeHasSecret {
				dst[rel] = kilnv1alpha1.ParamSpec{
					HelmPath:    fullPath,
					Type:        "boolean",
					Default:     false,
					Description: firstNonEmpty(actx.comments[fullPath], ex.description),
				}
				continue
			}
			addSliceBackedIngressTLSParams(rel, fullPath, actx, dst)
			coveredHelmPaths[fullPath] = true
			continue
		}

		if hasDeeperUsage[fullPath] || usage.inMapRange || usage.inToYaml || (usage.inBase64 && !usage.interpolatedPlain) {
			continue
		}
		if usage.inRange {
			// Skip object slices (e.g. `paths: [{serviceName, servicePort}]`) that cannot take scalar sentinels.
			continue
		}
		if usage.seenInComparison && !usage.interpolated {
			continue
		}

		if _, exists := dst[rel]; exists {
			continue
		}
		dst[rel] = inferTemplateScalarParam(rel, fullPath, usage, actx)
	}
}

func inferTemplateScalarParam(
	paramName string,
	fullHelmPath string,
	usage *templatePathUsage,
	actx valuesAnalysisContext,
) kilnv1alpha1.ParamSpec {
	sNode, isRequired := lookupSchemaProperty(actx.schema, fullHelmPath)
	ex := actx.examples[fullHelmPath]

	pType := ""
	pFormat := ""
	var pattern string
	var enumVals []any
	var schemaDesc string

	if sNode != nil {
		pType = schemaNodeType(sNode)
		pFormat = sNode.Format
		pattern = sNode.Pattern
		enumVals = sNode.Enum
		schemaDesc = sNode.Description
	}
	if pType == "" && ex.kind != "" && ex.kind != "stringSlice" && ex.kind != "mapSlice" {
		pType = ex.kind
	}
	if pType == "" {
		if usage != nil && usage.seenInCondition && !usage.seenInComparison && !usage.interpolated {
			pType = "boolean"
		} else {
			pType = inferTemplateParamTypeByName(paramName)
		}
	}
	if pType == "quantity" {
		pType = "string"
		pFormat = "quantity"
		if pattern == "" {
			pattern = `^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei)?$`
		}
	}
	if pFormat == "" {
		pFormat = inferValueFormat(paramName, pType)
	}

	var defVal any
	switch pType {
	case "boolean":
		defVal = false
	case "integer":
		defVal = 0
	case "number":
		defVal = 0.0
	default:
		defVal = ""
	}

	return kilnv1alpha1.ParamSpec{
		HelmPath:    fullHelmPath,
		Type:        pType,
		Format:      pFormat,
		Pattern:     pattern,
		Description: firstNonEmpty(actx.comments[fullHelmPath], ex.description, schemaDesc),
		Default:     defVal,
		Enum:        enumVals,
		Required:    isRequired,
	}
}

func inferTemplateParamTypeByName(paramName string) string {
	leaf := paramName
	if idx := strings.LastIndexByte(paramName, '.'); idx >= 0 {
		leaf = paramName[idx+1:]
	}
	lower := strings.ToLower(leaf)
	switch {
	case lower == "minavailable" || lower == "maxunavailable" ||
		lower == "port" || lower == "targetport" || lower == "nodeport" ||
		lower == "replicas" || lower == "replicacount" || lower == "parallelism":
		return "integer"
	case strings.HasSuffix(lower, "port") || strings.HasSuffix(lower, "seconds") ||
		strings.HasSuffix(lower, "count") || strings.HasSuffix(lower, "replicas"):
		return "integer"
	case strings.HasPrefix(lower, "enable") || strings.HasPrefix(lower, "use") ||
		strings.HasPrefix(lower, "allow") || strings.HasPrefix(lower, "disable") ||
		lower == "insecure" || lower == "secure":
		return "boolean"
	case lower == "size" || lower == "storage":
		return "quantity"
	default:
		return "string"
	}
}

func isIngressLikePrefix(prefix string) bool {
	lower := strings.ToLower(prefix)
	return lower == "ingress" || strings.HasSuffix(lower, ".ingress") || strings.Contains(lower, "ingress")
}

func addSliceBackedIngressTLSParams(
	tlsParamPrefix string,
	fullTLSHelmPath string,
	actx valuesAnalysisContext,
	dst map[string]kilnv1alpha1.ParamSpec,
) {
	enabledKey := tlsParamPrefix + ".enabled"
	secretKey := tlsParamPrefix + ".secretName"
	if _, exists := dst[enabledKey]; !exists {
		dst[enabledKey] = kilnv1alpha1.ParamSpec{
			Type:        "boolean",
			Default:     false,
			Description: firstNonEmpty(actx.comments[fullTLSHelmPath], actx.examples[fullTLSHelmPath].description, "Enable TLS termination"),
		}
	}
	if _, exists := dst[secretKey]; !exists {
		dst[secretKey] = kilnv1alpha1.ParamSpec{
			HelmPath:    fullTLSHelmPath + "[0].secretName",
			Type:        "string",
			Default:     "",
			TogglePath:  enabledKey,
			Description: "Kubernetes TLS Secret name",
		}
	}
}

func isValidParamKeySegment(k string) bool {
	if k == "" {
		return false
	}
	return !strings.ContainsAny(k, "./[] \t\r\n")
}

func collectSliceParam(
	key string,
	pName string,
	fullHelmPath string,
	items []any,
	actx valuesAnalysisContext,
	dst map[string]kilnv1alpha1.ParamSpec,
) {
	if len(items) == 0 {
		if key == "hosts" {
			hostKey := "host"
			if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
				hostKey = pName[:idx] + ".host"
			}
			hostPath := fullHelmPath + "[0]"
			if u := actx.usages[fullHelmPath]; u != nil && u.rangeHasHostField {
				hostPath = fullHelmPath + "[0].host"
			}
			dst[hostKey] = kilnv1alpha1.ParamSpec{
				HelmPath:    hostPath,
				Type:        "string",
				Format:      "hostname",
				Default:     "",
				Description: firstNonEmpty(actx.comments[fullHelmPath], "Primary hostname"),
			}
			return
		}
		if key == "tls" && isIngressLikePrefix(fullHelmPath) {
			addSliceBackedIngressTLSParams(pName, fullHelmPath, actx, dst)
			return
		}
		dst[pName] = kilnv1alpha1.ParamSpec{
			HelmPath:    fullHelmPath,
			Type:        "array",
			ItemType:    inferArrayItemType(key, fullHelmPath, actx),
			Default:     []any{},
			Description: firstNonEmpty(actx.comments[fullHelmPath], lookupSchemaDescription(actx.schema, fullHelmPath)),
		}
		return
	}

	switch first := items[0].(type) {
	case string:
		if key == "hosts" && len(items) == 1 {
			hostKey := "host"
			if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
				hostKey = pName[:idx] + ".host"
			}
			dst[hostKey] = buildScalarParamSpec(hostKey, fullHelmPath+"[0]", first, "", actx)
			return
		}
		strItems := make([]any, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok {
				strItems = append(strItems, s)
			}
		}
		dst[pName] = kilnv1alpha1.ParamSpec{
			HelmPath:    fullHelmPath,
			Type:        "array",
			ItemType:    "string",
			Default:     strItems,
			Description: firstNonEmpty(actx.comments[fullHelmPath], lookupSchemaDescription(actx.schema, fullHelmPath)),
		}

	case map[string]any:
		// Common Helm pattern: `ingress.hosts[0].host` (+ optional `paths[0].path` / `pathType`)
		if key == "hosts" {
			prefix := ""
			if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
				prefix = pName[:idx] + "."
			}
			if hostVal, hasHost := first["host"]; hasHost {
				dst[prefix+"host"] = buildScalarParamSpec(prefix+"host", fullHelmPath+"[0].host", hostVal, "", actx)
			}
			if pathsSlice, hasPaths := first["paths"].([]any); hasPaths && len(pathsSlice) > 0 {
				if firstPath, ok := pathsSlice[0].(map[string]any); ok {
					if pathVal, hasP := firstPath["path"]; hasP {
						dst[prefix+"path"] = buildScalarParamSpec(prefix+"path", fullHelmPath+"[0].paths[0].path", pathVal, "", actx)
					}
					if ptVal, hasPT := firstPath["pathType"]; hasPT {
						dst[prefix+"pathType"] = buildScalarParamSpec(prefix+"pathType", fullHelmPath+"[0].paths[0].pathType", ptVal, "", actx)
					}
				}
			}
			return
		}
		if key == "tls" {
			if secVal, hasSec := first["secretName"]; hasSec {
				secKey := "tlsSecretName"
				if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
					secKey = pName[:idx] + ".tlsSecretName"
				}
				dst[secKey] = buildScalarParamSpec(secKey, fullHelmPath+"[0].secretName", secVal, "", actx)
			}
			return
		}
		dst[pName] = kilnv1alpha1.ParamSpec{
			HelmPath:    fullHelmPath,
			Type:        "array",
			ItemType:    "object",
			Default:     cloneValue(items),
			Description: firstNonEmpty(actx.comments[fullHelmPath], lookupSchemaDescription(actx.schema, fullHelmPath)),
		}
	}
}

func inferArrayItemType(key, fullHelmPath string, actx valuesAnalysisContext) string {
	if sNode, _ := lookupSchemaProperty(actx.schema, fullHelmPath); sNode != nil && sNode.Items != nil {
		if it := schemaNodeType(sNode.Items); it != "" {
			return it
		}
	}
	if ex, ok := actx.examples[fullHelmPath]; ok {
		if ex.kind == "stringSlice" {
			return "string"
		}
		if ex.kind == "mapSlice" {
			return "object"
		}
	}
	lower := strings.ToLower(key)
	if strings.Contains(lower, "args") || strings.Contains(lower, "argument") || strings.Contains(lower, "entrypoints") || strings.Contains(lower, "command") {
		return "string"
	}
	return "object"
}

func buildScalarParamSpec(
	paramName string,
	helmPath string,
	defaultVal any,
	togglePath string,
	actx valuesAnalysisContext,
) kilnv1alpha1.ParamSpec {
	sNode, isRequired := lookupSchemaProperty(actx.schema, helmPath)
	pType := inferValueType(paramName, defaultVal)
	pFormat := inferValueFormat(paramName, pType)
	var pattern string
	var enumVals []any
	var schemaDesc string

	if sNode != nil {
		if st := schemaNodeType(sNode); st != "" {
			pType = st
		}
		if sNode.Format != "" {
			pFormat = sNode.Format
		}
		pattern = sNode.Pattern
		enumVals = sNode.Enum
		schemaDesc = sNode.Description
	}
	if pType == "quantity" {
		pType = "string"
		if pattern == "" {
			pattern = `^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei)?$`
		}
		pFormat = "quantity"
	}

	return kilnv1alpha1.ParamSpec{
		HelmPath:    helmPath,
		Type:        pType,
		Nullable:    schemaNodeNullable(sNode),
		Format:      pFormat,
		Pattern:     pattern,
		Description: firstNonEmpty(actx.comments[helmPath], schemaDesc),
		Default:     defaultVal,
		Enum:        enumVals,
		Required:    isRequired,
		TogglePath:  togglePath,
	}
}

func inferFeatureToggle(featureName string, enableVals map[string]any) (string, string) {
	if pfx, key := findNestedTogglePath(enableVals, ""); pfx != "" {
		return pfx, key
	}
	if pfx, key, ok := findSingleLeafPath(enableVals, ""); ok {
		return pfx, key
	}
	return featureName, "enabled"
}

func findSingleLeafPath(m map[string]any, prefix string) (string, string, bool) {
	if len(m) != 1 {
		return "", "", false
	}
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			nextPrefix := k
			if prefix != "" {
				nextPrefix = prefix + "." + k
			}
			return findSingleLeafPath(sub, nextPrefix)
		}
		if idx := strings.LastIndexByte(k, '.'); idx > 0 {
			p := k[:idx]
			if prefix != "" {
				p = prefix + "." + p
			}
			return p, k[idx+1:], true
		}
		return prefix, k, true
	}
	return "", "", false
}

func findNestedTogglePath(m map[string]any, prefix string) (string, string) {
	for _, toggleKey := range []string{"enabled", "install", "create"} {
		if _, ok := m[toggleKey].(bool); ok && prefix != "" {
			return prefix, toggleKey
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, toggleKey := range []string{"enabled", "install", "create"} {
			suffix := "." + toggleKey
			if strings.HasSuffix(k, suffix) {
				p := strings.TrimSuffix(k, suffix)
				if prefix != "" {
					p = prefix + "." + p
				}
				return p, toggleKey
			}
		}
		if sub, ok := m[k].(map[string]any); ok {
			nextPrefix := k
			if prefix != "" {
				nextPrefix = prefix + "." + k
			}
			if foundPfx, foundKey := findNestedTogglePath(sub, nextPrefix); foundPfx != "" {
				return foundPfx, foundKey
			}
		}
	}
	return "", ""
}

func mergeUniqueStrings(slices ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, sl := range slices {
		for _, item := range sl {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return out
}

func inferValueType(paramName string, val any) string {
	lower := strings.ToLower(paramName)
	switch typed := val.(type) {
	case bool:
		return "boolean"
	case int, int64:
		return "integer"
	case float64:
		if typed == float64(int64(typed)) {
			return "integer"
		}
		return "number"
	case []any, []string:
		return "array"
	case string:
		if (strings.Contains(lower, "size") || strings.Contains(lower, "storage") ||
			strings.Contains(lower, "memory")) && (typed == "" || quantityValueRegex.MatchString(typed)) {
			return "quantity"
		}
		return "string"
	default:
		if strings.Contains(lower, "size") || strings.Contains(lower, "storage") {
			return "quantity"
		}
		return "string"
	}
}

func inferValueFormat(paramName, pType string) string {
	if pType == "quantity" {
		return "quantity"
	}
	if pType != "string" {
		return ""
	}
	lower := strings.ToLower(paramName)
	if lower == "host" || strings.HasSuffix(lower, ".host") || strings.HasSuffix(lower, "hostname") || strings.HasSuffix(lower, "domain") {
		return "hostname"
	}
	return ""
}

func scanTemplateValueUsages(chrt *chart.Chart) map[string]*templatePathUsage {
	usages := map[string]*templatePathUsage{}
	getUsage := func(p string) *templatePathUsage {
		u, exists := usages[p]
		if !exists {
			u = &templatePathUsage{}
			usages[p] = u
		}
		return u
	}

	type blockScope struct {
		kind       string // "with", "range", "other"
		valuesPath string
	}

	var walk func(c *chart.Chart, subPrefix string)
	walk = func(c *chart.Chart, subPrefix string) {
		for _, tmpl := range c.Templates {
			if tmpl == nil {
				continue
			}
			text := string(tmpl.Data)
			matches := tmplActionRegex.FindAllStringSubmatch(text, -1)
			var stack []blockScope

			qualify := func(p string) string {
				if subPrefix == "" {
					return p
				}
				return subPrefix + "." + p
			}

			currentWithPrefix := func() string {
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i].kind == "with" && stack[i].valuesPath != "" {
						return stack[i].valuesPath
					}
					if stack[i].kind == "range" {
						return ""
					}
				}
				return ""
			}

			currentRangePath := func() string {
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i].kind == "range" {
						return stack[i].valuesPath
					}
				}
				return ""
			}

			for _, m := range matches {
				if len(m) < 2 {
					continue
				}
				expr := strings.TrimSpace(m[1])
				if expr == "" || strings.HasPrefix(expr, "/*") {
					continue
				}

				switch {
				case expr == "end" || strings.HasPrefix(expr, "end "):
					if len(stack) > 0 {
						stack = stack[:len(stack)-1]
					}
					continue

				case strings.HasPrefix(expr, "with "):
					valRefs := valuesRefRegex.FindAllStringSubmatch(expr, -1)
					wPath := ""
					if len(valRefs) == 1 {
						wPath = qualify(valRefs[0][1])
						getUsage(wPath).seenInCondition = true
					}
					stack = append(stack, blockScope{kind: "with", valuesPath: wPath})
					continue

				case strings.HasPrefix(expr, "range "):
					valRefs := valuesRefRegex.FindAllStringSubmatch(expr, -1)
					rPath := ""
					if len(valRefs) == 1 {
						rPath = qualify(valRefs[0][1])
						u := getUsage(rPath)
						u.inRange = true
						if assignIdx := strings.Index(expr, ":="); assignIdx > 0 && strings.Contains(expr[:assignIdx], ",") {
							u.inMapRange = true
						}
					}
					stack = append(stack, blockScope{kind: "range", valuesPath: rPath})
					continue

				case strings.HasPrefix(expr, "if "):
					stack = append(stack, blockScope{kind: "other"})

				case strings.HasPrefix(expr, "define ") || strings.HasPrefix(expr, "block "):
					stack = append(stack, blockScope{kind: "other"})
				}

				isCond := strings.HasPrefix(expr, "if ") || strings.HasPrefix(expr, "else if ")
				hasComp := comparisonCallRegex.MatchString(expr)
				hasToYaml := strings.Contains(expr, "toYaml")
				hasB64 := strings.Contains(expr, "b64enc")

				for _, vm := range valuesRefRegex.FindAllStringSubmatch(expr, -1) {
					fullP := qualify(vm[1])
					u := getUsage(fullP)
					if isCond {
						u.seenInCondition = true
						if hasComp {
							u.seenInComparison = true
						}
					} else {
						u.interpolated = true
						if hasB64 {
							u.inBase64 = true
						} else {
							u.interpolatedPlain = true
						}
					}
					if hasToYaml {
						u.inToYaml = true
					}
				}

				// Inspect active `range` body field accesses (e.g. `.host` vs `.secretName` vs scalar `.`)
				if rPath := currentRangePath(); rPath != "" {
					ru := getUsage(rPath)
					for _, fm := range relFieldRefRegex.FindAllStringSubmatch(expr, -1) {
						fld := fm[1]
						if strings.HasPrefix(fld, "Values.") || strings.HasPrefix(fld, "Release.") ||
							strings.HasPrefix(fld, "Chart.") || strings.HasPrefix(fld, "Capabilities.") ||
							strings.HasPrefix(fld, "Template.") {
							continue
						}
						switch fld {
						case "host":
							ru.rangeHasHostField = true
						case "secretName":
							ru.rangeHasSecret = true
						case "hosts":
							// part of IngressTLS
						default:
							ru.rangeHasOther = true
						}
					}
				}

				// Inspect active `with .Values.<X>` scalar dot or relative field references
				if wPfx := currentWithPrefix(); wPfx != "" {
					wu := getUsage(wPfx)
					if hasToYaml && (strings.Contains(expr, "toYaml .") || strings.Contains(expr, "| toYaml")) {
						wu.inToYaml = true
					}
					if expr == "." || strings.HasPrefix(expr, ". |") || strings.Contains(expr, "tpl .") {
						wu.interpolated = true
						if hasB64 {
							wu.inBase64 = true
						} else {
							wu.interpolatedPlain = true
						}
					}
					for _, fm := range relFieldRefRegex.FindAllStringSubmatch(expr, -1) {
						fld := fm[1]
						if strings.HasPrefix(fld, "Values.") || strings.HasPrefix(fld, "Release.") ||
							strings.HasPrefix(fld, "Chart.") || strings.HasPrefix(fld, "Capabilities.") ||
							strings.HasPrefix(fld, "Template.") {
							continue
						}
						subU := getUsage(wPfx + "." + fld)
						if isCond {
							subU.seenInCondition = true
							if hasComp {
								subU.seenInComparison = true
							}
						} else {
							subU.interpolated = true
							if hasB64 {
								subU.inBase64 = true
							} else {
								subU.interpolatedPlain = true
							}
						}
						if hasToYaml {
							subU.inToYaml = true
						}
					}
				}
			}
		}

		for _, sub := range c.Dependencies() {
			if sub == nil || sub.Name() == "" {
				continue
			}
			nextPrefix := sub.Name()
			if subPrefix != "" {
				nextPrefix = subPrefix + "." + sub.Name()
			}
			walk(sub, nextPrefix)
		}
	}

	walk(chrt, "")
	return usages
}

func collectAllValuesMetadata(chrt *chart.Chart, topRaw string) (map[string]string, map[string]commentedExample) {
	comments := map[string]string{}
	examples := map[string]commentedExample{}

	parseValuesMetadataInto(topRaw, "", comments, examples)

	if chrt != nil {
		var walkDeps func(c *chart.Chart, pfx string)
		walkDeps = func(c *chart.Chart, pfx string) {
			for _, sub := range c.Dependencies() {
				if sub == nil || sub.Name() == "" {
					continue
				}
				subPfx := sub.Name()
				if pfx != "" {
					subPfx = pfx + "." + sub.Name()
				}
				for _, f := range sub.Raw {
					if f != nil && f.Name == "values.yaml" {
						parseValuesMetadataInto(string(f.Data), subPfx, comments, examples)
						break
					}
				}
				walkDeps(sub, subPfx)
			}
		}
		walkDeps(chrt, "")
	}
	return comments, examples
}

func parseValuesMetadataInto(
	raw string,
	rootPrefix string,
	comments map[string]string,
	examples map[string]commentedExample,
) {
	if strings.TrimSpace(raw) == "" {
		return
	}

	type stackEntry struct {
		indent int
		key    string
	}

	qualify := func(p string) string {
		if rootPrefix == "" {
			return p
		}
		return rootPrefix + "." + p
	}

	lines := strings.Split(raw, "\n")
	var indentStack []stackEntry
	var commentStack []stackEntry
	var pendingComment []string
	lastCommentedSlicePath := ""

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			pendingComment = nil
			lastCommentedSlicePath = ""
			continue
		}

		if strings.HasPrefix(trimmed, "#") {
			if matches := helmDocsParamRegex.FindStringSubmatch(trimmed); len(matches) == 3 {
				k := qualify(matches[1])
				if _, exists := comments[k]; !exists {
					comments[k] = strings.TrimSpace(matches[2])
				}
				continue
			}

			// Check for single-`#` commented-out YAML example lines (e.g. `# minAvailable: 1`, `#   - argo.domain.com`).
			if !strings.HasPrefix(trimmed, "##") && !strings.HasPrefix(trimmed, "# --") {
				hashIdx := strings.IndexByte(line, '#')
				afterHash := line[hashIdx+1:]
				uncommentedTrimmed := strings.TrimSpace(afterHash)
				virtualIndent := hashIdx + (len(afterHash) - len(strings.TrimLeft(afterHash, " ")))

				if strings.HasPrefix(uncommentedTrimmed, "- ") && lastCommentedSlicePath != "" {
					itemStr := strings.TrimSpace(strings.TrimPrefix(uncommentedTrimmed, "-"))
					ex := examples[lastCommentedSlicePath]
					if colonIdx := strings.IndexByte(itemStr, ':'); colonIdx > 0 {
						itemKey := strings.TrimSpace(itemStr[:colonIdx])
						if yamlIdentKeyRegex.MatchString(itemKey) && !proseCommentStopKeys[strings.ToLower(itemKey)] {
							ex.kind = "mapSlice"
							examples[lastCommentedSlicePath] = ex
							continue
						}
					}
					if ex.kind == "" {
						ex.kind = "stringSlice"
						examples[lastCommentedSlicePath] = ex
					}
					continue
				}

				if colonIdx := strings.IndexByte(uncommentedTrimmed, ':'); colonIdx > 0 && !strings.HasPrefix(uncommentedTrimmed, "-") {
					candKey := strings.TrimSpace(uncommentedTrimmed[:colonIdx])
					candVal := strings.TrimSpace(uncommentedTrimmed[colonIdx+1:])
					if yamlIdentKeyRegex.MatchString(candKey) && !proseCommentStopKeys[strings.ToLower(candKey)] {
						// Build combined active + commented path by indentation.
						var activeBase []stackEntry
						for _, e := range indentStack {
							if e.indent < virtualIndent {
								activeBase = append(activeBase, e)
							}
						}
						for len(commentStack) > 0 && commentStack[len(commentStack)-1].indent >= virtualIndent {
							commentStack = commentStack[:len(commentStack)-1]
						}
						// Drop commentStack entries shallower than activeBase's deepest indent.
						if len(activeBase) > 0 {
							minCommentIndent := activeBase[len(activeBase)-1].indent
							filtered := commentStack[:0]
							for _, ce := range commentStack {
								if ce.indent > minCommentIndent {
									filtered = append(filtered, ce)
								}
							}
							commentStack = filtered
						}
						commentStack = append(commentStack, stackEntry{indent: virtualIndent, key: candKey})

						parts := make([]string, 0, len(activeBase)+len(commentStack))
						for _, e := range activeBase {
							parts = append(parts, e.key)
						}
						for _, e := range commentStack {
							parts = append(parts, e.key)
						}
						fullExPath := qualify(strings.Join(parts, "."))

						var desc string
						if len(pendingComment) > 0 {
							desc = strings.Join(pendingComment, " ")
							pendingComment = nil
						}

						if candVal == "" {
							lastCommentedSlicePath = fullExPath
							if _, exists := examples[fullExPath]; !exists {
								examples[fullExPath] = commentedExample{description: desc}
							}
						} else {
							lastCommentedSlicePath = ""
							examples[fullExPath] = commentedExample{
								kind:        inferCommentedScalarKind(candKey, candVal),
								description: desc,
							}
						}
						continue
					}
				}
			}

			// Prose documentation comment: strip all leading `#` and optional `--`.
			clean := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			clean = strings.TrimSpace(strings.TrimPrefix(clean, "--"))
			if clean != "" {
				pendingComment = append(pendingComment, clean)
			}
			continue
		}

		commentStack = nil
		lastCommentedSlicePath = ""

		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx <= 0 || strings.HasPrefix(trimmed, "-") {
			pendingComment = nil
			continue
		}

		indent := len(line) - len(strings.TrimLeft(line, " "))
		key := strings.TrimSpace(trimmed[:colonIdx])
		for len(indentStack) > 0 && indentStack[len(indentStack)-1].indent >= indent {
			indentStack = indentStack[:len(indentStack)-1]
		}
		indentStack = append(indentStack, stackEntry{indent: indent, key: key})

		parts := make([]string, len(indentStack))
		for i, item := range indentStack {
			parts[i] = item.key
		}
		fullPath := qualify(strings.Join(parts, "."))
		if len(pendingComment) > 0 {
			if _, exists := comments[fullPath]; !exists {
				comments[fullPath] = strings.Join(pendingComment, " ")
			}
			pendingComment = nil
		}
	}
}

func inferCommentedScalarKind(key, rawVal string) string {
	val := rawVal
	if hashIdx := strings.Index(val, " #"); hashIdx >= 0 {
		val = strings.TrimSpace(val[:hashIdx])
	}
	val = strings.Trim(val, `"'`)
	switch strings.ToLower(val) {
	case "true", "false":
		return "boolean"
	}
	if _, err := strconv.ParseInt(val, 10, 64); err == nil {
		return "integer"
	}
	if _, err := strconv.ParseFloat(val, 64); err == nil {
		return "number"
	}
	lowerKey := strings.ToLower(key)
	if (strings.Contains(lowerKey, "size") || strings.Contains(lowerKey, "storage") || strings.Contains(lowerKey, "memory")) &&
		quantityValueRegex.MatchString(val) {
		return "quantity"
	}
	return "string"
}

func parseJSONSchema(raw []byte) *jsonSchemaNode {
	if len(raw) == 0 {
		return nil
	}
	var root jsonSchemaNode
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil
	}
	return &root
}

func lookupSchemaDescription(root *jsonSchemaNode, path string) string {
	node, _ := lookupSchemaProperty(root, path)
	if node == nil {
		return ""
	}
	return node.Description
}

func lookupSchemaProperty(root *jsonSchemaNode, path string) (*jsonSchemaNode, bool) {
	if root == nil || path == "" {
		return nil, false
	}
	segments, err := parseHelmPath(path)
	if err != nil {
		return nil, false
	}

	curr := root
	var isRequired bool
	for _, seg := range segments {
		if curr.Properties == nil {
			return nil, false
		}
		isRequired = containsString(curr.Required, seg.key)
		next, ok := curr.Properties[seg.key]
		if !ok {
			return nil, false
		}
		if seg.index >= 0 {
			if next.Items == nil {
				return nil, false
			}
			curr = next.Items
			continue
		}
		curr = &next
	}
	return curr, isRequired
}

func schemaNodeType(n *jsonSchemaNode) string {
	switch t := n.Type.(type) {
	case string:
		return t
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "null" {
				return s
			}
		}
	}
	return ""
}

func schemaNodeNullable(n *jsonSchemaNode) bool {
	if n == nil {
		return false
	}
	if arr, ok := n.Type.([]any); ok {
		for _, item := range arr {
			if s, okStr := item.(string); okStr && s == "null" {
				return true
			}
		}
	}
	return false
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
