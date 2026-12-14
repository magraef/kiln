package applyfeature

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/magraef/kiln/internal/pkgmodel"
)

type segmentKind int

const (
	segmentUnknown segmentKind = iota
	segmentField
	segmentIndex
	segmentKeyMatch
)

type pathSegment struct {
	kind  segmentKind
	key   string
	index int
	match string
}

// ParsePath parses a Kiln field mutation path supporting dot-separated keys,
// quoted map keys (`["a.b/c"]`), numeric indices (`[0]`), and keyed slice selectors (`[name=foo]`).
func ParsePath(raw string) ([]pathSegment, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("applyfeature: empty field path")
	}

	segs := []pathSegment{}
	i := 0
	n := len(trimmed)

	for i < n {
		switch trimmed[i] {
		case '.':
			i++
			continue
		case '[':
			seg, nextIdx, err := parseBracketSegment(trimmed, i)
			if err != nil {
				return nil, err
			}
			segs = append(segs, seg)
			i = nextIdx
		default:
			start := i
			for i < n && trimmed[i] != '.' && trimmed[i] != '[' {
				i++
			}
			key := trimmed[start:i]
			if key == "" {
				return nil, fmt.Errorf("applyfeature: invalid field path %q", raw)
			}
			segs = append(segs, pathSegment{
				kind: segmentField,
				key:  key,
			})
		}
	}

	if len(segs) == 0 {
		return nil, fmt.Errorf("applyfeature: invalid field path %q", raw)
	}
	return segs, nil
}

func parseBracketSegment(raw string, start int) (pathSegment, int, error) {
	n := len(raw)
	i := start + 1
	if i >= n {
		return pathSegment{}, 0, fmt.Errorf("applyfeature: unclosed '[' in path %q", raw)
	}

	// Quoted map key: ["foo.bar/baz"]
	if raw[i] == '"' {
		var sb strings.Builder
		i++
		escaped := false
		closed := false
		for i < n {
			ch := raw[i]
			i++
			if escaped {
				sb.WriteByte(ch)
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				closed = true
				break
			}
			sb.WriteByte(ch)
		}
		if !closed || i >= n || raw[i] != ']' {
			return pathSegment{}, 0, fmt.Errorf("applyfeature: malformed quoted key in path %q", raw)
		}
		return pathSegment{
			kind: segmentField,
			key:  sb.String(),
		}, i + 1, nil
	}

	closeIdx := strings.IndexByte(raw[i:], ']')
	if closeIdx < 0 {
		return pathSegment{}, 0, fmt.Errorf("applyfeature: unclosed '[' in path %q", raw)
	}
	inner := raw[i : i+closeIdx]
	nextIdx := i + closeIdx + 1

	if eqIdx := strings.IndexByte(inner, '='); eqIdx > 0 {
		return pathSegment{
			kind:  segmentKeyMatch,
			key:   strings.TrimSpace(inner[:eqIdx]),
			match: inner[eqIdx+1:],
		}, nextIdx, nil
	}

	idx, err := strconv.Atoi(strings.TrimSpace(inner))
	if err != nil || idx < 0 {
		return pathSegment{}, 0, fmt.Errorf("applyfeature: invalid slice selector [%s] in path %q", inner, raw)
	}
	return pathSegment{
		kind:  segmentIndex,
		index: idx,
	}, nextIdx, nil
}

// ApplyMutation mutates doc in place according to op ("set", "remove", "listAppend"), path, and value.
func ApplyMutation(doc map[string]any, op, path string, value any) error {
	segs, err := ParsePath(path)
	if err != nil {
		return err
	}

	updated, err := applySegments(doc, segs, op, pkgmodel.DeepCopyValue(value))
	if err != nil {
		return fmt.Errorf("applying %s at %q: %w", op, path, err)
	}
	if updatedMap, ok := updated.(map[string]any); ok {
		for k := range doc {
			if _, stillPresent := updatedMap[k]; !stillPresent {
				delete(doc, k)
			}
		}
		for k, v := range updatedMap {
			doc[k] = v
		}
	}
	return nil
}

// RevertMutation undoes a FieldMutation when a feature is disabled.
func RevertMutation(doc map[string]any, op, path string, value, defaultValue any, hasWhen bool) error {
	if defaultValue != nil {
		if err := ApplyMutation(doc, "set", path, defaultValue); err != nil {
			if strings.Contains(err.Error(), "no list element matches") {
				return nil
			}
			return err
		}
		return nil
	}

	segs, err := ParsePath(path)
	if err != nil {
		return err
	}

	switch op {
	case "listAppend":
		last := segs[len(segs)-1]
		if last.kind == segmentKeyMatch {
			return ApplyMutation(doc, "remove", path, nil)
		}
		// Unkeyed listAppend: remove any element matching value.
		updated, err := removeMatchingSliceValue(doc, segs, value)
		if err != nil {
			return err
		}
		if updatedMap, ok := updated.(map[string]any); ok {
			for k, v := range updatedMap {
				doc[k] = v
			}
		}
		return nil
	case "merge":
		if valMap, ok := value.(map[string]any); ok {
			if cur, found := lookupSegments(doc, segs); found {
				if curMap, okCur := cur.(map[string]any); okCur {
					subtractMergedMap(curMap, valMap)
				}
			}
		}
		return nil
	case "set":
		// Unconditional set without defaultValue means the field was absent in baseline.
		if !hasWhen {
			return ApplyMutation(doc, "remove", path, nil)
		}
		// Conditional set without defaultValue: remove only if the current value matches
		// what the mutation would have set (guards against deleting baseline fields).
		if cur, ok := lookupSegments(doc, segs); ok && reflect.DeepEqual(cur, value) {
			return ApplyMutation(doc, "remove", path, nil)
		}
		return nil
	default:
		return nil
	}
}

func applySegments(curr any, segs []pathSegment, op string, val any) (any, error) {
	head := segs[0]
	isLast := len(segs) == 1

	switch head.kind {
	case segmentField:
		m, ok := curr.(map[string]any)
		if !ok || m == nil {
			if op == "remove" {
				return curr, nil
			}
			m = map[string]any{}
		}

		if isLast {
			switch op {
			case "set":
				m[head.key] = val
				return m, nil
			case "merge":
				overlay, okOverlay := val.(map[string]any)
				if !okOverlay {
					m[head.key] = val
					return m, nil
				}
				existing, okExisting := m[head.key].(map[string]any)
				if !okExisting || existing == nil {
					existing = map[string]any{}
				}
				deepMergeMap(existing, overlay)
				m[head.key] = existing
				return m, nil
			case "remove":
				delete(m, head.key)
				return m, nil
			case "listAppend":
				var slice []any
				if existing, okSlice := m[head.key].([]any); okSlice {
					slice = existing
				}
				if !sliceContainsEqual(slice, val) {
					slice = append(slice, val)
				}
				m[head.key] = slice
				return m, nil
			default:
				return nil, fmt.Errorf("unsupported mutation op %q", op)
			}
		}

		child, exists := m[head.key]
		if !exists || child == nil {
			if op == "remove" {
				return m, nil
			}
			if segs[1].kind == segmentField {
				child = map[string]any{}
			} else {
				child = []any{}
			}
		}
		updatedChild, err := applySegments(child, segs[1:], op, val)
		if err != nil {
			return nil, err
		}
		m[head.key] = updatedChild
		return m, nil

	case segmentIndex:
		slice, ok := curr.([]any)
		if !ok {
			if op == "remove" {
				return curr, nil
			}
			return nil, fmt.Errorf("expected list for index [%d], got %T", head.index, curr)
		}
		if head.index < 0 || head.index >= len(slice) {
			if op == "remove" {
				return slice, nil
			}
			return nil, fmt.Errorf("index [%d] out of range (len=%d)", head.index, len(slice))
		}

		if isLast {
			switch op {
			case "set":
				slice[head.index] = val
				return slice, nil
			case "remove":
				return append(slice[:head.index], slice[head.index+1:]...), nil
			case "listAppend":
				slice[head.index] = val
				return slice, nil
			default:
				return nil, fmt.Errorf("unsupported mutation op %q", op)
			}
		}

		updatedElem, err := applySegments(slice[head.index], segs[1:], op, val)
		if err != nil {
			return nil, err
		}
		slice[head.index] = updatedElem
		return slice, nil

	case segmentKeyMatch:
		var slice []any
		if curr != nil {
			s, ok := curr.([]any)
			if !ok {
				if op == "remove" {
					return curr, nil
				}
				return nil, fmt.Errorf("expected list for selector [%s=%s], got %T", head.key, head.match, curr)
			}
			slice = s
		}

		matchIdx := findSliceItemByKey(slice, head.key, head.match)

		if isLast {
			switch op {
			case "set", "listAppend":
				if matchIdx >= 0 {
					slice[matchIdx] = val
					return slice, nil
				}
				return append(slice, val), nil
			case "remove":
				if matchIdx < 0 {
					return slice, nil
				}
				return append(slice[:matchIdx], slice[matchIdx+1:]...), nil
			default:
				return nil, fmt.Errorf("unsupported mutation op %q", op)
			}
		}

		if matchIdx < 0 {
			if op == "remove" {
				return slice, nil
			}
			return nil, fmt.Errorf("no list element matches [%s=%s]", head.key, head.match)
		}
		updatedElem, err := applySegments(slice[matchIdx], segs[1:], op, val)
		if err != nil {
			return nil, err
		}
		slice[matchIdx] = updatedElem
		return slice, nil

	default:
		return nil, fmt.Errorf("unknown path segment kind")
	}
}

func findSliceItemByKey(slice []any, key, want string) int {
	for i, elem := range slice {
		m, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if v, exists := m[key]; exists && fmt.Sprint(v) == want {
			return i
		}
	}
	return -1
}

func sliceContainsEqual(slice []any, target any) bool {
	for _, elem := range slice {
		if reflect.DeepEqual(elem, target) {
			return true
		}
	}
	return false
}

func lookupSegments(curr any, segs []pathSegment) (any, bool) {
	if len(segs) == 0 {
		return curr, true
	}
	head := segs[0]
	switch head.kind {
	case segmentField:
		m, ok := curr.(map[string]any)
		if !ok {
			return nil, false
		}
		child, exists := m[head.key]
		if !exists {
			return nil, false
		}
		return lookupSegments(child, segs[1:])
	case segmentIndex:
		slice, ok := curr.([]any)
		if !ok || head.index < 0 || head.index >= len(slice) {
			return nil, false
		}
		return lookupSegments(slice[head.index], segs[1:])
	case segmentKeyMatch:
		slice, ok := curr.([]any)
		if !ok {
			return nil, false
		}
		idx := findSliceItemByKey(slice, head.key, head.match)
		if idx < 0 {
			return nil, false
		}
		return lookupSegments(slice[idx], segs[1:])
	default:
		return nil, false
	}
}

func removeMatchingSliceValue(curr any, segs []pathSegment, target any) (any, error) {
	head := segs[0]
	isLast := len(segs) == 1

	switch head.kind {
	case segmentField:
		m, ok := curr.(map[string]any)
		if !ok {
			return curr, nil
		}
		child, exists := m[head.key]
		if !exists {
			return m, nil
		}
		if isLast {
			slice, okSlice := child.([]any)
			if !okSlice {
				return m, nil
			}
			filtered := make([]any, 0, len(slice))
			for _, elem := range slice {
				if !reflect.DeepEqual(elem, target) {
					filtered = append(filtered, elem)
				}
			}
			m[head.key] = filtered
			return m, nil
		}
		updated, err := removeMatchingSliceValue(child, segs[1:], target)
		if err != nil {
			return nil, err
		}
		m[head.key] = updated
		return m, nil
	case segmentIndex:
		slice, ok := curr.([]any)
		if !ok || head.index < 0 || head.index >= len(slice) {
			return curr, nil
		}
		updated, err := removeMatchingSliceValue(slice[head.index], segs[1:], target)
		if err != nil {
			return nil, err
		}
		slice[head.index] = updated
		return slice, nil
	case segmentKeyMatch:
		slice, ok := curr.([]any)
		if !ok {
			return curr, nil
		}
		idx := findSliceItemByKey(slice, head.key, head.match)
		if idx < 0 {
			return curr, nil
		}
		updated, err := removeMatchingSliceValue(slice[idx], segs[1:], target)
		if err != nil {
			return nil, err
		}
		slice[idx] = updated
		return slice, nil
	default:
		return curr, nil
	}
}

func deepMergeMap(dst, src map[string]any) {
	for k, v := range src {
		if srcSub, okSrc := v.(map[string]any); okSrc {
			if dstSub, okDst := dst[k].(map[string]any); okDst && dstSub != nil {
				deepMergeMap(dstSub, srcSub)
				continue
			}
		}
		dst[k] = pkgmodel.DeepCopyValue(v)
	}
}

func subtractMergedMap(dst, overlay map[string]any) {
	for k, ov := range overlay {
		cur, exists := dst[k]
		if !exists {
			continue
		}
		if ovSub, okOv := ov.(map[string]any); okOv {
			if curSub, okCur := cur.(map[string]any); okCur {
				subtractMergedMap(curSub, ovSub)
				if len(curSub) == 0 {
					delete(dst, k)
				}
				continue
			}
		}
		if reflect.DeepEqual(cur, ov) {
			delete(dst, k)
		}
	}
}
