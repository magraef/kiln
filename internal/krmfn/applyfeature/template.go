package applyfeature

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/magraef/kiln/internal/pkgmodel"
)

// ParamPlaceholderRegex matches `${params.<path>}` tokens inside rendered feature templates.
var ParamPlaceholderRegex = regexp.MustCompile(`\$\{params\.([A-Za-z0-9_.-]+)\}`)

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

// SubstituteParams recursively resolves `${params.<path>}` tokens inside val.
// When an entire string equals a single placeholder, the native typed parameter value is returned.
// Any unresolved parameter paths are returned in the second slice.
func SubstituteParams(val any, params map[string]any) (any, []string) {
	var unresolved []string
	out := substituteRecursive(val, params, &unresolved)
	return out, unresolved
}

func substituteRecursive(val any, params map[string]any, unresolved *[]string) any {
	switch typed := val.(type) {
	case string:
		return substituteString(typed, params, unresolved)
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			newKey := k
			if strings.Contains(k, "${params.") {
				if ks, ok := substituteString(k, params, unresolved).(string); ok {
					newKey = ks
				}
			}
			out[newKey] = substituteRecursive(v, params, unresolved)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = substituteRecursive(item, params, unresolved)
		}
		return out
	default:
		return typed
	}
}

func substituteString(s string, params map[string]any, unresolved *[]string) any {
	if !strings.Contains(s, "${params.") {
		return s
	}

	// Exact single placeholder: preserve native YAML scalar/composite type.
	if match := ParamPlaceholderRegex.FindStringSubmatch(s); len(match) == 2 && match[0] == s {
		if val, found := LookupParam(params, match[1]); found {
			return pkgmodel.DeepCopyValue(val)
		}
		*unresolved = append(*unresolved, match[1])
		return s
	}

	return ParamPlaceholderRegex.ReplaceAllStringFunc(s, func(tok string) string {
		match := ParamPlaceholderRegex.FindStringSubmatch(tok)
		if len(match) != 2 {
			return tok
		}
		val, found := LookupParam(params, match[1])
		if !found {
			*unresolved = append(*unresolved, match[1])
			return tok
		}
		return fmt.Sprint(val)
	})
}
