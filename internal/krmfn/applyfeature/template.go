package applyfeature

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/magraef/kiln/internal/pkgmodel"
)

// ParamPlaceholderRegex matches `${params.<path>}` tokens inside rendered feature templates.
var ParamPlaceholderRegex = regexp.MustCompile(`\$\{params\.([A-Za-z0-9_.-]+)\}`)

// scopePlaceholderRegex matches `${params.<path>}`, `${item}`, `${item.<path>}`, `${key}`, and `${index}`.
var scopePlaceholderRegex = regexp.MustCompile(`\$\{(params\.[A-Za-z0-9_.-]+|item(?:\.[A-Za-z0-9_.-]+)?|key|index)\}`)

// LookupParam traverses a dot-separated parameter path within a nested params map.
func LookupParam(params map[string]any, dottedPath string) (any, bool) {
	if params == nil || dottedPath == "" {
		return nil, false
	}
	parts := strings.Split(dottedPath, ".")
	var curr any = params
	for _, part := range parts {
		m, ok := curr.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[part]
		if !exists {
			return nil, false
		}
		curr = next
	}
	return curr, true
}

// ExpandForEach resolves a flat `forEach` expression (such as `params.env` or `params.plugins`)
// into per-item iteration scopes containing `item` and either `index` (for lists) or `key` (for maps).
func ExpandForEach(forEach string, params map[string]any) ([]map[string]any, error) {
	trimmed := strings.TrimSpace(forEach)
	if trimmed == "" {
		return []map[string]any{nil}, nil
	}
	trimmed = strings.TrimPrefix(trimmed, "params.")
	raw, found := LookupParam(params, trimmed)
	if !found || raw == nil {
		return nil, nil
	}

	switch typed := raw.(type) {
	case []any:
		scopes := make([]map[string]any, 0, len(typed))
		for i, elem := range typed {
			scopes = append(scopes, map[string]any{
				"item":  elem,
				"index": int64(i),
			})
		}
		return scopes, nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		scopes := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			scopes = append(scopes, map[string]any{
				"key":  k,
				"item": typed[k],
			})
		}
		return scopes, nil
	default:
		return nil, fmt.Errorf("forEach %q must reference a list or map, got %T", forEach, raw)
	}
}

// SubstituteParams recursively resolves `${params.<path>}` tokens inside val.
// When an entire string equals a single placeholder, the native typed parameter value is returned.
// Any unresolved parameter paths are returned in the second slice.
func SubstituteParams(val any, params map[string]any) (any, []string) {
	return SubstituteScope(val, params, nil)
}

// SubstituteScope recursively resolves `${params.<path>}` and flat `forEach` loop tokens
// (`${item}`, `${item.<path>}`, `${key}`, `${index}`) inside val.
func SubstituteScope(val any, params map[string]any, scope map[string]any) (any, []string) {
	var unresolved []string
	out := substituteRecursive(val, params, scope, &unresolved)
	return out, unresolved
}

func substituteRecursive(val any, params map[string]any, scope map[string]any, unresolved *[]string) any {
	switch typed := val.(type) {
	case string:
		return substituteString(typed, params, scope, unresolved)
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			newKey := k
			if strings.Contains(k, "${") {
				if ks, ok := substituteString(k, params, scope, unresolved).(string); ok {
					newKey = ks
				}
			}
			out[newKey] = substituteRecursive(v, params, scope, unresolved)
		}
		return out
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			sub := substituteRecursive(item, params, scope, unresolved)
			// If a single placeholder inside a multi-element list resolves to a slice
			// (e.g. `args: ["check", "api", "${params.extraArgs}"]`), splice its elements inline.
			if len(typed) > 1 {
				if s, isStr := item.(string); isStr && strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") {
					if subSlice, isSlice := sub.([]any); isSlice {
						out = append(out, subSlice...)
						continue
					}
				}
			}
			out = append(out, sub)
		}
		return out
	default:
		return typed
	}
}

func lookupScopedToken(expr string, params map[string]any, scope map[string]any) (any, bool) {
	if strings.HasPrefix(expr, "params.") {
		return LookupParam(params, strings.TrimPrefix(expr, "params."))
	}
	if scope == nil {
		return nil, false
	}
	if expr == "key" || expr == "index" || expr == "item" {
		v, ok := scope[expr]
		return v, ok
	}
	if strings.HasPrefix(expr, "item.") {
		itemMap, ok := scope["item"].(map[string]any)
		if !ok {
			return nil, false
		}
		return LookupParam(itemMap, strings.TrimPrefix(expr, "item."))
	}
	return nil, false
}

func substituteString(s string, params map[string]any, scope map[string]any, unresolved *[]string) any {
	if !strings.Contains(s, "${") {
		return s
	}

	// Exact single placeholder: preserve native YAML scalar/composite type.
	if match := scopePlaceholderRegex.FindStringSubmatch(s); len(match) == 2 && match[0] == s {
		if val, found := lookupScopedToken(match[1], params, scope); found {
			return pkgmodel.DeepCopyValue(val)
		}
		*unresolved = append(*unresolved, strings.TrimPrefix(match[1], "params."))
		return s
	}

	return scopePlaceholderRegex.ReplaceAllStringFunc(s, func(tok string) string {
		match := scopePlaceholderRegex.FindStringSubmatch(tok)
		if len(match) != 2 {
			return tok
		}
		val, found := lookupScopedToken(match[1], params, scope)
		if !found {
			*unresolved = append(*unresolved, strings.TrimPrefix(match[1], "params."))
			return tok
		}
		return fmt.Sprint(val)
	})
}
