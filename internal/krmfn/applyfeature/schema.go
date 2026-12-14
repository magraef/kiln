// Package applyfeature implements the in-process KRM ResourceListProcessor for
// ghcr.io/magraef/kiln-fn/apply-feature.
package applyfeature

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"cel.dev/cel-go/cel"
	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var (
	hostnameRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)
	dns1123Regex  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	uuidRegex     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	emailRegex    = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

// MergeDefaults returns a new parameter map combining provided params with schema defaults
// and normalizing integer/number types for deterministic CEL evaluation.
func MergeDefaults(schema fnv1alpha1.JSONSchemaProps, params map[string]any) map[string]any {
	merged := map[string]any{}
	if params != nil {
		merged = pkgmodel.DeepCopyMap(params)
	}
	mergeObjectDefaults(schema, merged)
	return merged
}

func mergeObjectDefaults(schema fnv1alpha1.JSONSchemaProps, target map[string]any) {
	if schema.AdditionalProperties != nil && len(target) > 0 {
		keys := make([]string, 0, len(target))
		for k := range target {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if schema.AdditionalProperties.Type == "object" {
				if subMap, ok := target[k].(map[string]any); ok {
					mergeObjectDefaults(*schema.AdditionalProperties, subMap)
				}
			} else {
				target[k] = normalizeTypedValue(schema.AdditionalProperties.Type, target[k])
			}
		}
	}
	if len(schema.Properties) == 0 {
		return
	}

	propNames := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		propNames = append(propNames, k)
	}
	sort.Strings(propNames)

	for _, name := range propNames {
		prop := schema.Properties[name]
		val, exists := target[name]

		if prop.Type == "object" {
			subMap, ok := val.(map[string]any)
			if !exists || val == nil {
				subMap = map[string]any{}
				target[name] = subMap
				ok = true
			}
			if ok {
				mergeObjectDefaults(prop, subMap)
			}
			continue
		}

		if !exists || val == nil {
			if prop.Default != nil {
				target[name] = normalizeTypedValue(prop.Type, pkgmodel.DeepCopyValue(prop.Default))
			} else if prop.Nullable {
				target[name] = nil
			} else {
				target[name] = zeroValueForSchemaType(prop.Type)
			}
			continue
		}

		target[name] = normalizeTypedValue(prop.Type, val)
	}
}

func zeroValueForSchemaType(schemaType string) any {
	switch schemaType {
	case "boolean":
		return false
	case "integer":
		return int64(0)
	case "number":
		return float64(0)
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return ""
	}
}

func normalizeTypedValue(schemaType string, val any) any {
	switch schemaType {
	case "integer":
		switch n := val.(type) {
		case int:
			return int64(n)
		case int64:
			return n
		case float64:
			if math.Trunc(n) == n {
				return int64(n)
			}
			return n
		}
	case "number":
		switch n := val.(type) {
		case int:
			return float64(n)
		case int64:
			return float64(n)
		case float64:
			return n
		}
	}
	return normalizeNumbersRecursive(val)
}

func normalizeNumbersRecursive(val any) any {
	switch typed := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = normalizeNumbersRecursive(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = normalizeNumbersRecursive(v)
		}
		return out
	case int:
		return int64(typed)
	case float64:
		if math.Trunc(typed) == typed && !math.IsInf(typed, 0) && !math.IsNaN(typed) {
			return int64(typed)
		}
		return typed
	default:
		return typed
	}
}

// ValidateParams merges defaults into rawParams and validates the result against the
// OpenAPI v3 structural schema and any x-kubernetes-validations CEL rules.
func ValidateParams(
	schema fnv1alpha1.JSONSchemaProps,
	rawParams map[string]any,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
) (map[string]any, framework.Results) {
	merged := MergeDefaults(schema, rawParams)
	var results framework.Results

	validateSchemaNode(schema, merged, "spec.params", false, ref, file, &results)
	if len(results) == 0 {
		validateCELRules(schema, merged, "spec.params", ref, file, &results)
	}
	return merged, results
}

func validateSchemaNode(
	schema fnv1alpha1.JSONSchemaProps,
	val any,
	fieldPath string,
	isRequired bool,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
	results *framework.Results,
) {
	if val == nil && schema.Nullable {
		return
	}
	if schema.Type != "" && !matchesSchemaType(schema.Type, val) {
		*results = append(*results, newValidationError(
			fmt.Sprintf("field %s expected type %q, got %T", fieldPath, schema.Type, val),
			fieldPath,
			ref,
			file,
		))
		return
	}

	if len(schema.Enum) > 0 && !matchesEnum(val, schema.Enum, isRequired) {
		*results = append(*results, newValidationError(
			fmt.Sprintf("field %s value %v must be one of %v", fieldPath, val, schema.Enum),
			fieldPath,
			ref,
			file,
		))
	}

	if s, ok := val.(string); ok {
		if isRequired && strings.TrimSpace(s) == "" {
			*results = append(*results, newValidationError(
				fmt.Sprintf("required parameter %s must not be empty", fieldPath),
				fieldPath,
				ref,
				file,
			))
			return
		}
		if s != "" {
			if schema.Pattern != "" {
				re, err := regexp.Compile(schema.Pattern)
				if err != nil {
					*results = append(*results, newValidationError(
						fmt.Sprintf("invalid schema regex pattern %q for %s: %v", schema.Pattern, fieldPath, err),
						fieldPath,
						ref,
						file,
					))
				} else if !re.MatchString(s) {
					*results = append(*results, newValidationError(
						fmt.Sprintf("field %s value %q does not match pattern %q", fieldPath, s, schema.Pattern),
						fieldPath,
						ref,
						file,
					))
				}
			}
			if schema.Format != "" {
				if err := validateStringFormat(schema.Format, s); err != nil {
					*results = append(*results, newValidationError(
						fmt.Sprintf("field %s invalid %s: %v", fieldPath, schema.Format, err),
						fieldPath,
						ref,
						file,
					))
				}
			}
		}
	}

	if schema.Type == "object" {
		obj, ok := val.(map[string]any)
		if !ok {
			return
		}
		reqSet := make(map[string]bool, len(schema.Required))
		reqSorted := append([]string{}, schema.Required...)
		sort.Strings(reqSorted)
		for _, r := range reqSorted {
			reqSet[r] = true
			rv, exists := obj[r]
			childPath := fieldPath + "." + r
			if !exists || rv == nil {
				*results = append(*results, newValidationError(
					fmt.Sprintf("required parameter %s is missing", childPath),
					childPath,
					ref,
					file,
				))
				continue
			}
			if s, isStr := rv.(string); isStr && strings.TrimSpace(s) == "" {
				*results = append(*results, newValidationError(
					fmt.Sprintf("required parameter %s is required and must not be empty", childPath),
					childPath,
					ref,
					file,
				))
			}
		}

		propNames := make([]string, 0, len(schema.Properties))
		for k := range schema.Properties {
			propNames = append(propNames, k)
		}
		sort.Strings(propNames)

		for _, name := range propNames {
			prop := schema.Properties[name]
			childVal, exists := obj[name]
			if !exists {
				continue
			}
			// Skip duplicate empty-required error already emitted above for required strings.
			if reqSet[name] {
				if s, isStr := childVal.(string); isStr && strings.TrimSpace(s) == "" {
					continue
				}
			}
			validateSchemaNode(
				prop,
				childVal,
				fieldPath+"."+name,
				reqSet[name],
				ref,
				file,
				results,
			)
		}
		if schema.AdditionalProperties != nil {
			keys := make([]string, 0, len(obj))
			for k := range obj {
				if _, isKnown := schema.Properties[k]; !isKnown {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			for _, k := range keys {
				validateSchemaNode(
					*schema.AdditionalProperties,
					obj[k],
					fieldPath+"."+k,
					false,
					ref,
					file,
					results,
				)
			}
		}
		return
	}

	if schema.Type == "array" && schema.Items != nil {
		arr, ok := val.([]any)
		if !ok {
			return
		}
		for i, elem := range arr {
			validateSchemaNode(
				*schema.Items,
				elem,
				fmt.Sprintf("%s[%d]", fieldPath, i),
				false,
				ref,
				file,
				results,
			)
		}
	}
}

func validateCELRules(
	schema fnv1alpha1.JSONSchemaProps,
	val any,
	fieldPath string,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
	results *framework.Results,
) {
	for _, rule := range schema.XKubernetesValidations {
		passed, err := EvaluateCELExpression(rule.Rule, "self", val)
		if err != nil {
			*results = append(*results, newValidationError(
				fmt.Sprintf("evaluating cel rule %q on %s: %v", rule.Rule, fieldPath, err),
				fieldPath,
				ref,
				file,
			))
			continue
		}
		if !passed {
			msg := rule.Message
			if msg == "" {
				msg = fmt.Sprintf("validation rule %q failed", rule.Rule)
			}
			*results = append(*results, newValidationError(msg, fieldPath, ref, file))
		}
	}

	if schema.Type == "object" {
		obj, ok := val.(map[string]any)
		if !ok {
			return
		}
		propNames := make([]string, 0, len(schema.Properties))
		for k := range schema.Properties {
			propNames = append(propNames, k)
		}
		sort.Strings(propNames)
		for _, name := range propNames {
			if childVal, exists := obj[name]; exists {
				validateCELRules(schema.Properties[name], childVal, fieldPath+"."+name, ref, file, results)
			}
		}
	}
}

// EvaluateWhen evaluates a FeatureDefinition `when` boolean CEL expression against `params`.
// An empty expression always returns true.
func EvaluateWhen(expr string, params map[string]any) (bool, error) {
	return EvaluateWhenWithScope(expr, params, nil)
}

// EvaluateWhenWithScope evaluates a `when` boolean CEL expression with `params` plus any
// flat `forEach` loop bindings (`item`, `key`, `index`).
func EvaluateWhenWithScope(expr string, params map[string]any, scope map[string]any) (bool, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return true, nil
	}
	if len(scope) == 0 {
		return EvaluateCELExpression(trimmed, "params", normalizeNumbersRecursive(params))
	}

	opts := []cel.EnvOption{cel.Variable("params", cel.DynType)}
	bindings := map[string]any{"params": normalizeNumbersRecursive(params)}
	for _, name := range []string{"item", "key", "index"} {
		if v, ok := scope[name]; ok {
			opts = append(opts, cel.Variable(name, cel.DynType))
			bindings[name] = normalizeNumbersRecursive(v)
		}
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return false, fmt.Errorf("creating cel environment: %w", err)
	}
	ast, iss := env.Compile(trimmed)
	if iss != nil && iss.Err() != nil {
		return false, fmt.Errorf("compiling cel expression %q: %w", trimmed, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		return false, fmt.Errorf("building cel program %q: %w", trimmed, err)
	}
	out, _, err := prg.Eval(bindings)
	if err != nil {
		return false, fmt.Errorf("evaluating cel expression %q: %w", trimmed, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("cel expression %q returned non-boolean type %T", trimmed, out.Value())
	}
	return b, nil
}

// EvaluateCELExpression compiles and evaluates a boolean CEL expression binding varName to varVal.
func EvaluateCELExpression(expr, varName string, varVal any) (bool, error) {
	env, err := cel.NewEnv(cel.Variable(varName, cel.DynType))
	if err != nil {
		return false, fmt.Errorf("creating cel environment: %w", err)
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return false, fmt.Errorf("compiling cel expression %q: %w", expr, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		return false, fmt.Errorf("building cel program %q: %w", expr, err)
	}
	out, _, err := prg.Eval(map[string]any{varName: normalizeNumbersRecursive(varVal)})
	if err != nil {
		return false, fmt.Errorf("evaluating cel expression %q: %w", expr, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("cel expression %q returned non-boolean type %T", expr, out.Value())
	}
	return b, nil
}

func matchesSchemaType(schemaType string, val any) bool {
	switch schemaType {
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "integer":
		switch n := val.(type) {
		case int, int64, int32:
			return true
		case float64:
			return math.Trunc(n) == n
		default:
			return false
		}
	case "number":
		switch val.(type) {
		case int, int64, int32, float64, float32:
			return true
		default:
			return false
		}
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true
	}
}

func matchesEnum(val any, allowed []any, isRequired bool) bool {
	if s, ok := val.(string); ok && s == "" && !isRequired {
		for _, a := range allowed {
			if as, okA := a.(string); okA && as == "" {
				return true
			}
		}
		// Allow empty string on optional enum fields when user did not set an override.
		return true
	}
	normVal := normalizeNumbersRecursive(val)
	for _, item := range allowed {
		if fmt.Sprint(normVal) == fmt.Sprint(normalizeNumbersRecursive(item)) {
			return true
		}
	}
	return false
}

func validateStringFormat(format, val string) error {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "hostname":
		if len(val) > 253 || !hostnameRegex.MatchString(val) {
			return fmt.Errorf("%q is not a valid hostname", val)
		}
	case "dns1123-subdomain":
		if len(val) > 253 || !dns1123Regex.MatchString(val) {
			return fmt.Errorf("%q is not a valid dns1123 subdomain", val)
		}
	case "uri":
		u, err := url.Parse(val)
		if err != nil || u.Scheme == "" {
			return fmt.Errorf("%q is not a valid uri", val)
		}
	case "ipv4":
		ip := net.ParseIP(val)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("%q is not a valid ipv4 address", val)
		}
	case "ipv6":
		ip := net.ParseIP(val)
		if ip == nil || ip.To4() != nil {
			return fmt.Errorf("%q is not a valid ipv6 address", val)
		}
	case "uuid":
		if !uuidRegex.MatchString(val) {
			return fmt.Errorf("%q is not a valid uuid", val)
		}
	case "email":
		if !emailRegex.MatchString(val) {
			return fmt.Errorf("%q is not a valid email", val)
		}
	}
	return nil
}

func newValidationError(
	msg string,
	fieldPath string,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
) *framework.Result {
	return &framework.Result{
		Message:     msg,
		Severity:    framework.Error,
		ResourceRef: ref,
		Field:       &framework.Field{Path: fieldPath},
		File:        file,
	}
}
