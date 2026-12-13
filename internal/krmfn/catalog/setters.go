package catalog

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var (
	setterPlaceholderPattern = regexp.MustCompile(`\$\{([A-Za-z0-9._-]+)\}`)
	singleSetterPattern      = regexp.MustCompile(`^\$\{([A-Za-z0-9._-]+)\}$`)
)

// NewApplySetters returns an in-process apply-setters ResourceListProcessor
// implementing the Kpt apply-setters (`# kpt-set: ...`) contract.
func NewApplySetters() framework.ResourceListProcessorFunc {
	return framework.ResourceListProcessorFunc(processApplySetters)
}

func processApplySetters(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("apply-setters: missing functionConfig")
	}

	setters := readConfigMapData(rl.FunctionConfig)
	if len(setters) == 0 {
		return nil
	}

	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		applySettersToNode(item.YNode(), setters)
	}
	return nil
}

func applySettersToNode(node *yaml.Node, setters map[string]string) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			applySettersToNode(child, setters)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			applySettersToNode(node.Content[i+1], setters)
		}
	case yaml.SequenceNode:
		for _, elem := range node.Content {
			applySettersToNode(elem, setters)
		}
	case yaml.ScalarNode:
		applySetterComment(node, setters)
	}
}

func applySetterComment(scalar *yaml.Node, setters map[string]string) {
	pattern, ok := parseKptSetComment(scalar.LineComment)
	if !ok {
		return
	}

	if m := singleSetterPattern.FindStringSubmatch(pattern); len(m) == 2 {
		val, exists := setters[m[1]]
		if !exists {
			return
		}
		applySingleSetterValue(scalar, val)
		return
	}

	matches := setterPlaceholderPattern.FindAllStringSubmatch(pattern, -1)
	if len(matches) == 0 {
		return
	}
	// Only apply interpolated replacement if all referenced keys exist in setters.
	for _, m := range matches {
		if _, exists := setters[m[1]]; !exists {
			return
		}
	}

	resolved := setterPlaceholderPattern.ReplaceAllStringFunc(pattern, func(token string) string {
		name := token[2 : len(token)-1]
		return setters[name]
	})
	scalar.Value = resolved
	scalar.Tag = "!!str"
}

func applySingleSetterValue(scalar *yaml.Node, val string) {
	switch scalar.Tag {
	case "!!int":
		if _, err := strconv.ParseInt(val, 10, 64); err == nil {
			scalar.Value = val
			scalar.Style = 0
			return
		}
	case "!!float":
		if _, err := strconv.ParseFloat(val, 64); err == nil {
			scalar.Value = val
			scalar.Style = 0
			return
		}
	case "!!bool":
		if val == "true" || val == "false" {
			scalar.Value = val
			scalar.Style = 0
			return
		}
	}
	scalar.Value = val
	scalar.Tag = "!!str"
}

// parseKptSetComment extracts the setter pattern from a YAML line comment such as
// "# kpt-set: ${name}-webhook" or "# kpt-set: ${replicas} # trailing note".
func parseKptSetComment(comment string) (string, bool) {
	trimmed := strings.TrimSpace(comment)
	if trimmed == "" {
		return "", false
	}
	trimmed = strings.TrimPrefix(trimmed, "#")
	trimmed = strings.TrimSpace(trimmed)

	const prefix = "kpt-set:"
	idx := strings.Index(trimmed, prefix)
	if idx < 0 {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[idx+len(prefix):])
	if hashIdx := strings.Index(rest, " #"); hashIdx >= 0 {
		rest = strings.TrimSpace(rest[:hashIdx])
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}
