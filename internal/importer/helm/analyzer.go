package helm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"helm.sh/helm/v3/pkg/chart"
)

var (
	lookupCallPattern   = regexp.MustCompile(`\blookup\s+["']`)
	checksumCallPattern = regexp.MustCompile(`\b(sha256sum|sha1sum)\b`)
	apiVersionsHasRegex = regexp.MustCompile(`\.Capabilities\.APIVersions\.Has\s+["']([^"']+)["']`)
	requiredGuardRegex  = regexp.MustCompile(`\b(required|fail)\b`)
	helmDocsParamRegex  = regexp.MustCompile(`^#\s*@param\s+([A-Za-z0-9_.\[\]-]+)\s*(.*)$`)
	quantityValueRegex  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T)?$`)
)

// freeformK8sMapKeys lists Kubernetes pod/resource boilerplate maps that should not be flattened
// into scalar ApplyFeature parameters or treated as standalone feature groups.
var freeformK8sMapKeys = map[string]bool{
	"annotations":               true,
	"podAnnotations":            true,
	"serviceAnnotations":        true,
	"labels":                    true,
	"podLabels":                 true,
	"serviceLabels":             true,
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

	lookups := sortedStringKeys(lookupSet)
	apiVers := sortedStringKeys(apiVerSet)

	return TemplateHazards{
		LookupTemplates:       lookups,
		HasChecksumIdiom:      hasChecksum,
		DiscoveredAPIVersions: apiVers,
		HasRequiredGuard:      hasRequiredGuard,
	}
}

// DiscoverCandidateFeatures inspects chart values, values.schema.json, and helm-docs comments
// to discover top-level and nested boolean `.enabled` / `.install` feature groups with their parameters.
func DiscoverCandidateFeatures(chrt *chart.Chart, rawValuesYAML string) []CandidateFeature {
	return DiscoverCandidateFeaturesWithValues(chrt, chrt.Values, rawValuesYAML)
}

// DiscoverCandidateFeaturesWithValues discovers candidate boolean feature groups against an effective
// values map (such as chart defaults merged with user base values).
func DiscoverCandidateFeaturesWithValues(
	chrt *chart.Chart,
	effectiveValues map[string]any,
	rawValuesYAML string,
) []CandidateFeature {
	comments := parseValuesComments(rawValuesYAML)
	schemaRoot := parseJSONSchema(chrt.Schema)

	candidates := []CandidateFeature{}
	discoverFeaturesInMap(effectiveValues, "", 0, comments, schemaRoot, &candidates)

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Name < candidates[j].Name
	})
	return candidates
}

// ResolveFeatureSpecs enriches caller-provided FeatureInputs using chart values, JSON schema metadata,
// doc comments, discovered API versions, and dynamic `required` guard probing.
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
	comments := parseValuesComments(rawValuesYAML)
	schemaRoot := parseJSONSchema(chrt.Schema)
	mergedDefaults := MergeMaps(chrt.Values, baseReq.Values)

	resolved := make(map[string]kilnv1alpha1.FeatureSpec, len(inputs))
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		in := inputs[name]
		spec, err := resolveSingleFeature(chrt, hazards, mergedDefaults, comments, schemaRoot, baseReq, name, in)
		if err != nil {
			return nil, fmt.Errorf("resolving feature %q: %w", name, err)
		}
		resolved[name] = spec
	}
	return resolved, nil
}

func resolveSingleFeature(
	chrt *chart.Chart,
	hazards TemplateHazards,
	mergedDefaults map[string]any,
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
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
	if toggleKey == "" {
		toggleKey = "enabled"
	}

	defaultEnabled := false
	if in.DefaultEnable != nil {
		defaultEnabled = *in.DefaultEnable
	} else if prefix != "" {
		if rawEnabled, ok := GetHelmPath(mergedDefaults, prefix+"."+toggleKey); ok {
			if b, isBool := rawEnabled.(bool); isBool {
				defaultEnabled = b
			}
		}
	}
	if defaultEnabled && len(disableVals) == 0 && prefix != "" {
		if err := SetHelmPath(disableVals, prefix+"."+toggleKey, false); err != nil {
			return kilnv1alpha1.FeatureSpec{}, err
		}
	}

	desc := strings.TrimSpace(in.Description)
	if desc == "" && prefix != "" {
		desc = firstNonEmpty(
			comments[prefix+"."+toggleKey],
			comments[prefix],
			lookupSchemaDescription(schemaRoot, prefix),
			fmt.Sprintf("Enable %s capability", featureName),
		)
	}

	params := map[string]kilnv1alpha1.ParamSpec{}
	if prefix != "" {
		if subVal, ok := GetHelmPath(mergedDefaults, prefix); ok {
			if subMap, isMap := subVal.(map[string]any); isMap {
				collectAutoParams(subMap, prefix, "", toggleKey, defaultEnabled, comments, schemaRoot, params)
			}
		}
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
		if pDef == nil {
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
			Format:      pFmt,
			Pattern:     existing.Pattern,
			Description: firstNonEmpty(pIn.Description, existing.Description, comments[helmPath]),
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
		if p.Type == "string" && isEmptyDefault(p.Default) {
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

	// Verify baselineValues renders cleanly first so mutually exclusive chart guards
	// do not falsely mark every empty string parameter as required.
	checkReq := RenderRequest{
		ReleaseName: baseReq.ReleaseName,
		Namespace:   baseReq.Namespace,
		KubeVersion: baseReq.KubeVersion,
		APIVersions: apis,
		Values:      baselineValues,
		IncludeCRDs: false,
		IsStrict:    baseReq.IsStrict,
	}
	if _, err := RenderChart(chrt, checkReq); err != nil {
		return
	}

	paramNames := sortedStringKeys(params)
	for _, name := range paramNames {
		p := params[name]
		if p.Required || p.Type != "string" || !isEmptyDefault(p.Default) {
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
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
	out *[]CandidateFeature,
) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if !isValidParamKeySegment(k) || freeformK8sMapKeys[k] || k == "tls" {
			continue
		}
		subMap, ok := m[k].(map[string]any)
		if !ok {
			continue
		}
		currPath := k
		if prefix != "" {
			currPath = prefix + "." + k
		}

		toggleKey, toggleDefault, hasToggle := detectMapFeatureToggle(subMap, depth)
		if hasToggle {
			paramMap := map[string]kilnv1alpha1.ParamSpec{}
			collectAutoParams(subMap, currPath, "", toggleKey, toggleDefault, comments, schemaRoot, paramMap)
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
					comments[currPath+"."+toggleKey],
					comments[currPath],
					lookupSchemaDescription(schemaRoot, currPath),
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
			discoverFeaturesInMap(subMap, currPath, depth+1, comments, schemaRoot, out)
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
	return "", false, false
}

func collectAutoParams(
	m map[string]any,
	helmPrefix string,
	paramPrefix string,
	rootToggleKey string,
	skipChildFeatures bool,
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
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
		if !isValidParamKeySegment(k) || freeformK8sMapKeys[k] {
			continue
		}

		val := m[k]
		fullHelmPath := helmPrefix + "." + k
		pName := k
		if paramPrefix != "" {
			pName = paramPrefix + "." + k
		}

		switch typed := val.(type) {
		case string, int, int64, float64, bool:
			if paramPrefix != "" && k == "enabled" {
				// Nested sub-toggle (e.g. tls.enabled or serviceMonitor.enabled)
				dst[pName] = buildScalarParamSpec(pName, fullHelmPath, typed, "", comments, schemaRoot)
				continue
			}
			togglePath := ""
			if paramPrefix != "" {
				if _, hasToggle := m["enabled"].(bool); hasToggle {
					togglePath = paramPrefix + ".enabled"
				}
			}
			dst[pName] = buildScalarParamSpec(pName, fullHelmPath, typed, togglePath, comments, schemaRoot)

		case []any:
			collectSliceParam(k, pName, fullHelmPath, typed, comments, schemaRoot, dst)

		case map[string]any:
			if len(typed) == 0 {
				continue
			}
			// When a parent feature is enabled by default, child maps with their own `.enabled`
			// toggle are extracted as dedicated features (e.g. `server-ingress` under `server`),
			// so do not duplicate their parameters onto the parent feature.
			if skipChildFeatures && k != "tls" {
				if _, hasChildToggle := typed["enabled"].(bool); hasChildToggle {
					continue
				}
			}
			if strings.Count(pName, ".") >= 3 {
				continue
			}
			collectAutoParams(typed, fullHelmPath, pName, rootToggleKey, skipChildFeatures, comments, schemaRoot, dst)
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
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
	dst map[string]kilnv1alpha1.ParamSpec,
) {
	if len(items) == 0 {
		// Common Helm pattern: `hosts: []` or `tls: []` under `ingress`
		if key == "hosts" {
			hostKey := "host"
			if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
				hostKey = pName[:idx] + ".host"
			}
			hostPath := fullHelmPath + "[0]"
			dst[hostKey] = kilnv1alpha1.ParamSpec{
				HelmPath:    hostPath,
				Type:        "string",
				Format:      "hostname",
				Description: firstNonEmpty(comments[fullHelmPath], "Primary hostname"),
			}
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
			dst[hostKey] = buildScalarParamSpec(
				hostKey,
				fullHelmPath+"[0]",
				first,
				"",
				comments,
				schemaRoot,
			)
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
			Default:     strItems,
			Description: comments[fullHelmPath],
		}

	case map[string]any:
		// Common Helm pattern: `ingress.hosts[0].host` or `ingress.tls[0].secretName`
		if key == "hosts" {
			if hostVal, hasHost := first["host"]; hasHost {
				hostKey := "host"
				if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
					hostKey = pName[:idx] + ".host"
				}
				dst[hostKey] = buildScalarParamSpec(
					hostKey,
					fullHelmPath+"[0].host",
					hostVal,
					"",
					comments,
					schemaRoot,
				)
			}
			return
		}
		if key == "tls" {
			if secVal, hasSec := first["secretName"]; hasSec {
				secKey := "tlsSecretName"
				if idx := strings.LastIndexByte(pName, '.'); idx > 0 {
					secKey = pName[:idx] + ".tlsSecretName"
				}
				dst[secKey] = buildScalarParamSpec(
					secKey,
					fullHelmPath+"[0].secretName",
					secVal,
					"",
					comments,
					schemaRoot,
				)
			}
		}
	}
}

func buildScalarParamSpec(
	paramName string,
	helmPath string,
	defaultVal any,
	togglePath string,
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
) kilnv1alpha1.ParamSpec {
	sNode, isRequired := lookupSchemaProperty(schemaRoot, helmPath)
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
		Format:      pFormat,
		Pattern:     pattern,
		Description: firstNonEmpty(comments[helmPath], schemaDesc),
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
	return featureName, "enabled"
}

func findNestedTogglePath(m map[string]any, prefix string) (string, string) {
	for _, toggleKey := range []string{"enabled", "install"} {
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
		for _, toggleKey := range []string{"enabled", "install"} {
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

func parseValuesComments(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}

	lines := strings.Split(raw, "\n")
	indentStack := []struct {
		indent int
		key    string
	}{}
	var pendingComment []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			pendingComment = nil
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if matches := helmDocsParamRegex.FindStringSubmatch(trimmed); len(matches) == 3 {
				out[matches[1]] = strings.TrimSpace(matches[2])
				continue
			}
			clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trimmed, "#"), "--"))
			if clean != "" {
				pendingComment = append(pendingComment, clean)
			}
			continue
		}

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
		indentStack = append(indentStack, struct {
			indent int
			key    string
		}{indent: indent, key: key})

		parts := make([]string, len(indentStack))
		for i, item := range indentStack {
			parts[i] = item.key
		}
		fullPath := strings.Join(parts, ".")
		if len(pendingComment) > 0 {
			out[fullPath] = strings.Join(pendingComment, " ")
			pendingComment = nil
		}
	}
	return out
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
	if root == nil {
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
