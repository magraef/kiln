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
	helmDocsParamRegex  = regexp.MustCompile(`^#\s*@param\s+([A-Za-z0-9_.\[\]-]+)\s*(.*)$`)
	quantityValueRegex  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(m|Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T)?$`)
)

// TemplateHazards summarizes static template findings across a chart and its subcharts.
type TemplateHazards struct {
	LookupTemplates  []string
	HasChecksumIdiom bool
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

// ScanTemplates inspects all chart and subchart templates for `lookup` calls and `sha256sum` idioms.
func ScanTemplates(chrt *chart.Chart) TemplateHazards {
	lookupSet := map[string]bool{}
	var hasChecksum bool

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
		}
		for _, sub := range c.Dependencies() {
			walk(sub)
		}
	}
	walk(chrt)

	lookups := make([]string, 0, len(lookupSet))
	for name := range lookupSet {
		lookups = append(lookups, name)
	}
	sort.Strings(lookups)

	return TemplateHazards{
		LookupTemplates:  lookups,
		HasChecksumIdiom: hasChecksum,
	}
}

// DiscoverCandidateFeatures inspects chart values, values.schema.json, and helm-docs comments
// to discover top-level and nested boolean `.enabled` feature groups with their sibling parameters.
func DiscoverCandidateFeatures(chrt *chart.Chart, rawValuesYAML string) []CandidateFeature {
	comments := parseValuesComments(rawValuesYAML)
	schemaRoot := parseJSONSchema(chrt.Schema)

	var candidates []CandidateFeature
	discoverFeaturesInMap(chrt.Values, "", comments, schemaRoot, &candidates)

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Name < candidates[j].Name
	})
	return candidates
}

// ResolveFeatureSpecs enriches caller-provided FeatureInputs using chart values, JSON schema metadata,
// doc comments, and dynamic `required` guard probing against the Helm template engine.
func ResolveFeatureSpecs(
	chrt *chart.Chart,
	rawValuesYAML string,
	baseReq RenderRequest,
	inputs map[string]FeatureInput,
) (map[string]kilnv1alpha1.FeatureSpec, error) {
	if len(inputs) == 0 {
		return map[string]kilnv1alpha1.FeatureSpec{}, nil
	}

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
		spec, err := resolveSingleFeature(chrt, mergedDefaults, comments, schemaRoot, baseReq, name, in)
		if err != nil {
			return nil, fmt.Errorf("resolving feature %q: %w", name, err)
		}
		resolved[name] = spec
	}
	return resolved, nil
}

func resolveSingleFeature(
	chrt *chart.Chart,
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

	prefix := inferFeaturePrefix(featureName, in.EnableValues)
	defaultEnabled := false
	if in.DefaultEnable != nil {
		defaultEnabled = *in.DefaultEnable
	} else if prefix != "" {
		if rawEnabled, ok := GetHelmPath(mergedDefaults, prefix+".enabled"); ok {
			if b, isBool := rawEnabled.(bool); isBool {
				defaultEnabled = b
			}
		}
	}
	if defaultEnabled && len(disableVals) == 0 && prefix != "" {
		if err := SetHelmPath(disableVals, prefix+".enabled", false); err != nil {
			return kilnv1alpha1.FeatureSpec{}, err
		}
	}

	desc := strings.TrimSpace(in.Description)
	if desc == "" && prefix != "" {
		desc = firstNonEmpty(
			comments[prefix+".enabled"],
			comments[prefix],
			lookupSchemaDescription(schemaRoot, prefix),
			fmt.Sprintf("Enable %s capability", featureName),
		)
	}

	params := map[string]kilnv1alpha1.ParamSpec{}
	if prefix != "" {
		if subVal, ok := GetHelmPath(mergedDefaults, prefix); ok {
			if subMap, isMap := subVal.(map[string]any); isMap {
				collectAutoParams(subMap, prefix, "", comments, schemaRoot, params)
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

	probeRequiredGuards(chrt, baseReq, enableVals, in.APIVersions, params)

	return kilnv1alpha1.FeatureSpec{
		Description:   desc,
		DefaultEnable: defaultEnabled,
		APIVersions:   in.APIVersions,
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

	baselineValues := MergeMaps(baseReq.Values, enableVals)
	for name, p := range params {
		if p.Type == "string" && isEmptyDefault(p.Default) {
			_ = SetHelmPath(baselineValues, p.HelmPath, sentinelValueA(name, p))
		}
	}

	apis := append([]string{}, baseReq.APIVersions...)
	apis = append(apis, extraAPIs...)

	for name, p := range params {
		if p.Required || p.Type != "string" {
			continue
		}
		if p.TogglePath != "" {
			continue
		}
		probeVals := CloneMap(baselineValues)
		if err := SetHelmPath(probeVals, p.HelmPath, ""); err != nil {
			continue
		}
		req := RenderRequest{
			ReleaseName: baseReq.ReleaseName,
			Namespace:   baseReq.Namespace,
			KubeVersion: baseReq.KubeVersion,
			APIVersions: apis,
			Values:      probeVals,
			IncludeCRDs: false,
			IsStrict:    baseReq.IsStrict,
		}
		_, err := RenderChart(chrt, req)
		if err != nil {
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

func discoverFeaturesInMap(
	m map[string]any,
	prefix string,
	comments map[string]string,
	schemaRoot *jsonSchemaNode,
	out *[]CandidateFeature,
) {
	for k, v := range m {
		subMap, ok := v.(map[string]any)
		if !ok {
			continue
		}
		currPath := k
		if prefix != "" {
			currPath = prefix + "." + k
		}
		if enabledRaw, hasEnabled := subMap["enabled"]; hasEnabled {
			if enabledBool, isBool := enabledRaw.(bool); isBool {
				paramMap := map[string]kilnv1alpha1.ParamSpec{}
				collectAutoParams(subMap, currPath, "", comments, schemaRoot, paramMap)
				candParams := make([]CandidateParam, 0, len(paramMap))
				pNames := make([]string, 0, len(paramMap))
				for pn := range paramMap {
					pNames = append(pNames, pn)
				}
				sort.Strings(pNames)
				for _, pn := range pNames {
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
					ToggleHelmPath: currPath + ".enabled",
					DefaultEnabled: enabledBool,
					Description: firstNonEmpty(
						comments[currPath+".enabled"],
						comments[currPath],
						lookupSchemaDescription(schemaRoot, currPath),
					),
					Params: candParams,
				})
				continue
			}
		}
		if prefix == "" {
			discoverFeaturesInMap(subMap, currPath, comments, schemaRoot, out)
		}
	}
}

func collectAutoParams(
	m map[string]any,
	helmPrefix string,
	paramPrefix string,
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
		if paramPrefix == "" && k == "enabled" {
			continue
		}
		if k == "annotations" || k == "labels" || k == "extraLabels" {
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
				// Nested sub-toggle (e.g. tls.enabled)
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
			collectAutoParams(typed, fullHelmPath, pName, comments, schemaRoot, dst)
		}
	}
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
			hostPath := fullHelmPath + "[0]"
			dst["host"] = kilnv1alpha1.ParamSpec{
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
			dst["host"] = buildScalarParamSpec(
				"host",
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
				dst["host"] = buildScalarParamSpec(
					"host",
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
				dst["tlsSecretName"] = buildScalarParamSpec(
					"tlsSecretName",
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

func inferFeaturePrefix(featureName string, enableVals map[string]any) string {
	for k := range enableVals {
		if strings.HasSuffix(k, ".enabled") {
			return strings.TrimSuffix(k, ".enabled")
		}
		if sub, ok := enableVals[k].(map[string]any); ok {
			if _, hasEnabled := sub["enabled"]; hasEnabled {
				return k
			}
		}
	}
	return featureName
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
