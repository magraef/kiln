package helm

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
)

const maxScalarBindingsPerFeature = 45

// SentinelBinding stores the dual-probe sentinel values injected for a single feature parameter
// so AST diffs can trace exact scalar and substring dataflow without false-positive constant matches.
type SentinelBinding struct {
	ParamName string
	Spec      kilnv1alpha1.ParamSpec
	ProbeA    any
	ProbeB    any
	TokenA    string
	TokenB    string
}

// BuildSentinelBindings creates deterministic dual-probe sentinel bindings for non-boolean parameters
// in a FeatureSpec, sorted longest-token-first to prevent prefix shadowing during replacement.
func BuildSentinelBindings(featureName string, spec kilnv1alpha1.FeatureSpec) []SentinelBinding {
	names := make([]string, 0, len(spec.Params))
	for name, p := range spec.Params {
		if p.Type == "boolean" || p.HelmPath == "" {
			continue
		}
		names = append(names, name)
	}

	// Prioritize required and shallow parameters first if a large subchart exceeds the binding cap.
	sort.Slice(names, func(i, j int) bool {
		pi := spec.Params[names[i]]
		pj := spec.Params[names[j]]
		if pi.Required != pj.Required {
			return pi.Required && !pj.Required
		}
		di := strings.Count(names[i], ".")
		dj := strings.Count(names[j], ".")
		if di != dj {
			return di < dj
		}
		return names[i] < names[j]
	})
	if len(names) > maxScalarBindingsPerFeature {
		names = names[:maxScalarBindingsPerFeature]
	}
	sort.Strings(names)

	bindings := make([]SentinelBinding, 0, len(names))
	for idx, name := range names {
		p := spec.Params[name]
		b := makeSentinelBinding(featureName, name, idx, p)
		bindings = append(bindings, b)
	}

	sort.Slice(bindings, func(i, j int) bool {
		if len(bindings[i].TokenA) != len(bindings[j].TokenA) {
			return len(bindings[i].TokenA) > len(bindings[j].TokenA)
		}
		return bindings[i].ParamName < bindings[j].ParamName
	})
	return bindings
}

// InjectSentinels overlays enable values, sub-toggle states, and either ProbeA or ProbeB sentinels
// onto baseValues for differential rendering.
func InjectSentinels(
	baseValues map[string]any,
	spec kilnv1alpha1.FeatureSpec,
	bindings []SentinelBinding,
	useProbeB bool,
	boolOverrides map[string]bool,
) (map[string]any, error) {
	vals := MergeMaps(baseValues, spec.EnableValues)

	effectiveBools := map[string]bool{}
	paramNames := make([]string, 0, len(spec.Params))
	for name := range spec.Params {
		paramNames = append(paramNames, name)
	}
	sort.Strings(paramNames)
	for _, name := range paramNames {
		p := spec.Params[name]
		if p.Type != "boolean" {
			continue
		}
		boolVal := false
		if defB, ok := p.Default.(bool); ok {
			boolVal = defB
		}
		if override, hasOverride := boolOverrides[name]; hasOverride {
			boolVal = override
		}
		effectiveBools[name] = boolVal
		if p.HelmPath == "" {
			continue
		}
		// Preserve nullable/omitted Helm boolean defaults (e.g. deployment.hostUsers: null)
		// when rendering at the default false state so charts checking `kindIs "invalid"`
		// or `ne .Values.<key> nil` do not synthesize explicit `false` fields.
		if !boolVal {
			if existing, exists := GetHelmPath(vals, p.HelmPath); !exists || existing == nil {
				continue
			}
		}
		if err := SetHelmPath(vals, p.HelmPath, boolVal); err != nil {
			return nil, err
		}
	}

	var hostProbe any
	for _, b := range bindings {
		if b.ParamName == "host" || b.ParamName == "hostname" || strings.HasSuffix(b.ParamName, ".host") {
			if useProbeB {
				hostProbe = b.ProbeB
			} else {
				hostProbe = b.ProbeA
			}
			break
		}
	}

	for _, b := range bindings {
		if b.Spec.HelmPath == "" {
			continue
		}
		if b.Spec.TogglePath != "" && !effectiveBools[b.Spec.TogglePath] && strings.Contains(b.Spec.HelmPath, "[") {
			continue
		}
		probeVal := b.ProbeA
		if useProbeB {
			probeVal = b.ProbeB
		}
		if err := SetHelmPath(vals, b.Spec.HelmPath, probeVal); err != nil {
			return nil, err
		}
		if strings.HasSuffix(b.Spec.HelmPath, ".tls[0].secretName") && hostProbe != nil {
			hostsPath := strings.TrimSuffix(b.Spec.HelmPath, ".secretName") + ".hosts[0]"
			_ = SetHelmPath(vals, hostsPath, hostProbe)
		}
	}
	return vals, nil
}

// TranslateTokensAtoB replaces ProbeA sentinel tokens with ProbeB tokens in a string
// (such as a Kubernetes resource name or namespace) so resources can be paired across probes.
func TranslateTokensAtoB(raw string, bindings []SentinelBinding) string {
	if raw == "" || len(bindings) == 0 {
		return raw
	}
	out := raw
	for _, bind := range bindings {
		if bind.TokenA != "" && bind.TokenB != "" && strings.Contains(out, bind.TokenA) {
			out = strings.ReplaceAll(out, bind.TokenA, bind.TokenB)
		}
	}
	return out
}

func makeSentinelBinding(featureName, paramName string, idx int, p kilnv1alpha1.ParamSpec) SentinelBinding {
	slug := sanitizeSentinelSlug(featureName + "-" + paramName)
	offset := (idx * 10) % 20000

	// Enum-constrained parameters cannot always use synthetic strings if templates assert on enum values.
	if len(p.Enum) >= 2 {
		tokA := fmt.Sprint(p.Enum[0])
		tokB := fmt.Sprint(p.Enum[1])
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    p.Enum[0],
			ProbeB:    p.Enum[1],
			TokenA:    tokA,
			TokenB:    tokB,
		}
	}

	switch {
	case p.Type == "integer":
		a := 31801 + offset
		b := 31802 + offset
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    a,
			ProbeB:    b,
			TokenA:    strconv.Itoa(a),
			TokenB:    strconv.Itoa(b),
		}

	case p.Type == "number":
		a := 31801.25 + float64(offset)
		b := 31802.25 + float64(offset)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    a,
			ProbeB:    b,
			TokenA:    fmt.Sprintf("%g", a),
			TokenB:    fmt.Sprintf("%g", b),
		}

	case p.Format == "quantity" || p.Type == "quantity":
		a := fmt.Sprintf("%dMi", 98701+offset)
		b := fmt.Sprintf("%dMi", 98702+offset)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    a,
			ProbeB:    b,
			TokenA:    a,
			TokenB:    b,
		}

	case p.Type == "array":
		if p.ItemType == "object" {
			tokA := fmt.Sprintf("kiln-a-%s", slug)
			tokB := fmt.Sprintf("kiln-b-%s", slug)
			return SentinelBinding{
				ParamName: paramName,
				Spec:      p,
				ProbeA:    []any{map[string]any{"name": tokA}},
				ProbeB:    []any{map[string]any{"name": tokB}},
				TokenA:    tokA,
				TokenB:    tokB,
			}
		}
		tokA := fmt.Sprintf("__kiln_arr_a_%s__", slug)
		tokB := fmt.Sprintf("__kiln_arr_b_%s__", slug)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    []any{tokA},
			ProbeB:    []any{tokB},
			TokenA:    tokA,
			TokenB:    tokB,
		}

	case p.Type == "object":
		tokA := fmt.Sprintf("kiln-a-%s", slug)
		tokB := fmt.Sprintf("kiln-b-%s", slug)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    map[string]any{"kiln-probe-k": tokA},
			ProbeB:    map[string]any{"kiln-probe-k": tokB},
			TokenA:    tokA,
			TokenB:    tokB,
		}

	case p.Format == "hostname":
		tokA := fmt.Sprintf("kiln-a-%s.kiln.invalid", slug)
		tokB := fmt.Sprintf("kiln-b-%s.kiln.invalid", slug)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    tokA,
			ProbeB:    tokB,
			TokenA:    tokA,
			TokenB:    tokB,
		}

	default:
		tokA := sentinelValueA(paramName, p)
		tokB := strings.Replace(tokA, "kiln-a-", "kiln-b-", 1)
		return SentinelBinding{
			ParamName: paramName,
			Spec:      p,
			ProbeA:    tokA,
			ProbeB:    tokB,
			TokenA:    tokA,
			TokenB:    tokB,
		}
	}
}

func sentinelValueA(paramName string, p kilnv1alpha1.ParamSpec) string {
	slug := sanitizeSentinelSlug(paramName)
	if p.Format == "hostname" {
		return fmt.Sprintf("kiln-a-%s.kiln.invalid", slug)
	}
	if p.Format == "quantity" || p.Type == "quantity" {
		return "98701Mi"
	}
	return fmt.Sprintf("kiln-a-%s-sentinel", slug)
}

func sanitizeSentinelSlug(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ParameterizeMap replaces sentinel values inside a decoded YAML mapping with `${params.<name>}` expressions.
func ParameterizeMap(a, b map[string]any, bindings []SentinelBinding) map[string]any {
	out := make(map[string]any, len(a))
	for k, va := range a {
		var vb any
		if b != nil {
			vb = b[k]
		}
		out[k] = ParameterizeValue(va, vb, bindings)
	}
	return out
}

// ParameterizeValue replaces sentinel values inside an arbitrary decoded YAML structure (`valA` compared
// against `valB` from the second probe) with `${params.<name>}` expressions.
func ParameterizeValue(valA, valB any, bindings []SentinelBinding) any {
	switch a := valA.(type) {
	case map[string]any:
		bMap, _ := valB.(map[string]any)
		if len(a) == 1 && len(bMap) == 1 {
			if sa, ok1 := a["kiln-probe-k"].(string); ok1 {
				if sb, ok2 := bMap["kiln-probe-k"].(string); ok2 {
					for _, bind := range bindings {
						if bind.Spec.Type == "object" && sa == bind.TokenA && sb == bind.TokenB {
							return fmt.Sprintf("${params.%s}", bind.ParamName)
						}
					}
				}
			}
		}
		return ParameterizeMap(a, bMap, bindings)

	case []any:
		bSlice, _ := valB.([]any)
		if len(a) == 1 && len(bSlice) == 1 {
			if sa, ok1 := a[0].(string); ok1 {
				if sb, ok2 := bSlice[0].(string); ok2 {
					for _, bind := range bindings {
						if bind.Spec.Type == "array" && sa == bind.TokenA && sb == bind.TokenB {
							return fmt.Sprintf("${params.%s}", bind.ParamName)
						}
					}
				}
			}
			if ma, ok1 := a[0].(map[string]any); ok1 && len(ma) == 1 {
				if mb, ok2 := bSlice[0].(map[string]any); ok2 && len(mb) == 1 {
					if sa, okS1 := ma["name"].(string); okS1 {
						if sb, okS2 := mb["name"].(string); okS2 {
							for _, bind := range bindings {
								if bind.Spec.Type == "array" && bind.Spec.ItemType == "object" && sa == bind.TokenA && sb == bind.TokenB {
									return fmt.Sprintf("${params.%s}", bind.ParamName)
								}
							}
						}
					}
				}
			}
		}
		out := make([]any, len(a))
		for i, va := range a {
			var vb any
			if i < len(bSlice) {
				vb = bSlice[i]
			}
			out[i] = ParameterizeValue(va, vb, bindings)
		}
		return out

	case string:
		bStr, isBStr := valB.(string)
		return parameterizeString(a, bStr, isBStr, bindings)

	case int, int64, float64:
		aStr := fmt.Sprint(a)
		bStr := fmt.Sprint(valB)
		for _, bind := range bindings {
			if aStr == bind.TokenA && (bStr == bind.TokenB || valB == nil) {
				return fmt.Sprintf("${params.%s}", bind.ParamName)
			}
		}
		return a

	default:
		return valA
	}
}

func parameterizeString(a, b string, hasB bool, bindings []SentinelBinding) string {
	outA := a
	outB := b
	replaced := false

	for _, bind := range bindings {
		if bind.TokenA == "" || !strings.Contains(outA, bind.TokenA) {
			continue
		}
		if hasB && bind.TokenB != "" && !strings.Contains(outB, bind.TokenB) {
			continue
		}
		expr := fmt.Sprintf("${params.%s}", bind.ParamName)
		outA = strings.ReplaceAll(outA, bind.TokenA, expr)
		if hasB && bind.TokenB != "" {
			outB = strings.ReplaceAll(outB, bind.TokenB, expr)
		}
		replaced = true
	}

	if replaced {
		return outA
	}
	return a
}
