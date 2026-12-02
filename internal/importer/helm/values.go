package helm

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

type pathSegment struct {
	key   string
	index int // -1 when segment is a map key only
}

// LoadValuesFile reads a YAML values file into a string-keyed map.
func LoadValuesFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading values file %q: %w", path, err)
	}

	out := map[string]any{}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return out, nil
	}
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("unmarshaling values file %q: %w", path, err)
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// CloneMap performs a deep copy of an arbitrary JSON/YAML-compatible map[string]any.
func CloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return CloneMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = cloneValue(item)
		}
		return cp
	case []string:
		cp := make([]string, len(val))
		copy(cp, val)
		return cp
	default:
		return val
	}
}

// MergeMaps recursively overlays src onto a clone of base without mutating either input.
func MergeMaps(base, overlay map[string]any) map[string]any {
	out := CloneMap(base)
	for k, v := range overlay {
		existing, hasExisting := out[k]
		if !hasExisting {
			out[k] = cloneValue(v)
			continue
		}
		existingMap, ok1 := existing.(map[string]any)
		overlayMap, ok2 := v.(map[string]any)
		if ok1 && ok2 {
			out[k] = MergeMaps(existingMap, overlayMap)
			continue
		}
		out[k] = cloneValue(v)
	}
	return out
}

// SetHelmPath sets a dotted/indexed Helm path (such as `ingress.hosts[0].host` or `prometheus.enabled`)
// inside root, creating intermediate maps and slices as needed.
func SetHelmPath(root map[string]any, path string, value any) error {
	segments, err := parseHelmPath(path)
	if err != nil {
		return err
	}
	if len(segments) == 0 {
		return fmt.Errorf("helm: empty value path")
	}

	updated, err := setSegments(root, segments, cloneValue(value))
	if err != nil {
		return fmt.Errorf("setting path %q: %w", path, err)
	}
	updatedMap, ok := updated.(map[string]any)
	if !ok {
		return fmt.Errorf("helm: root must remain a map for path %q", path)
	}
	for k, v := range updatedMap {
		root[k] = v
	}
	return nil
}

// GetHelmPath retrieves the value at a dotted/indexed Helm path if present.
func GetHelmPath(root map[string]any, path string) (any, bool) {
	segments, err := parseHelmPath(path)
	if err != nil || len(segments) == 0 {
		return nil, false
	}

	var curr any = root
	for _, seg := range segments {
		m, ok := curr.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg.key]
		if !exists {
			return nil, false
		}
		if seg.index >= 0 {
			slice, isSlice := next.([]any)
			if !isSlice || seg.index >= len(slice) {
				return nil, false
			}
			curr = slice[seg.index]
			continue
		}
		curr = next
	}
	return curr, true
}

func setSegments(curr any, segments []pathSegment, value any) (any, error) {
	seg := segments[0]
	m, ok := curr.(map[string]any)
	if !ok || m == nil {
		m = map[string]any{}
	}

	if seg.index < 0 {
		if len(segments) == 1 {
			m[seg.key] = value
			return m, nil
		}
		next, err := setSegments(m[seg.key], segments[1:], value)
		if err != nil {
			return nil, err
		}
		m[seg.key] = next
		return m, nil
	}

	var slice []any
	if existing, isSlice := m[seg.key].([]any); isSlice {
		slice = existing
	} else {
		slice = []any{}
	}
	for len(slice) <= seg.index {
		slice = append(slice, nil)
	}

	if len(segments) == 1 {
		slice[seg.index] = value
		m[seg.key] = slice
		return m, nil
	}

	elem, err := setSegments(slice[seg.index], segments[1:], value)
	if err != nil {
		return nil, err
	}
	slice[seg.index] = elem
	m[seg.key] = slice
	return m, nil
}

func parseHelmPath(path string) ([]pathSegment, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("helm: empty path")
	}

	parts := strings.Split(trimmed, ".")
	segments := make([]pathSegment, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, fmt.Errorf("helm: invalid empty path segment in %q", path)
		}
		bracketStart := strings.IndexByte(part, '[')
		if bracketStart < 0 {
			segments = append(segments, pathSegment{key: part, index: -1})
			continue
		}
		if !strings.HasSuffix(part, "]") || bracketStart == 0 {
			return nil, fmt.Errorf("helm: malformed slice segment %q in path %q", part, path)
		}
		key := part[:bracketStart]
		idxStr := part[bracketStart+1 : len(part)-1]
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			return nil, fmt.Errorf("helm: invalid slice index %q in path %q", idxStr, path)
		}
		segments = append(segments, pathSegment{key: key, index: idx})
	}
	return segments, nil
}

// ExpandDottedMap expands keys that may contain dotted Helm paths (e.g. `{"ingress.enabled": true}`)
// into a nested map[string]any structure.
func ExpandDottedMap(flatOrNested map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for k, v := range flatOrNested {
		if strings.Contains(k, ".") || strings.Contains(k, "[") {
			if err := SetHelmPath(out, k, v); err != nil {
				return nil, err
			}
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			expandedSub, err := ExpandDottedMap(sub)
			if err != nil {
				return nil, err
			}
			out = MergeMaps(out, map[string]any{k: expandedSub})
			continue
		}
		out[k] = cloneValue(v)
	}
	return out, nil
}
