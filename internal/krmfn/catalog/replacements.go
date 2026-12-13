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

type applyReplacementsConfig struct {
	Replacements []replacementRule `yaml:"replacements"`
}

type replacementRule struct {
	Source  *replacementSource  `yaml:"source"`
	Targets []replacementTarget `yaml:"targets"`
}

type replacementSource struct {
	Group     string              `yaml:"group,omitempty"`
	Version   string              `yaml:"version,omitempty"`
	Kind      string              `yaml:"kind,omitempty"`
	Name      string              `yaml:"name,omitempty"`
	Namespace string              `yaml:"namespace,omitempty"`
	FieldPath string              `yaml:"fieldPath,omitempty"`
	Options   *replacementOptions `yaml:"options,omitempty"`
}

type replacementTarget struct {
	Select     *resourceSelector   `yaml:"select,omitempty"`
	Reject     []*resourceSelector `yaml:"reject,omitempty"`
	FieldPaths []string            `yaml:"fieldPaths,omitempty"`
	Options    *replacementOptions `yaml:"options,omitempty"`
}

type resourceSelector struct {
	Group     string `yaml:"group,omitempty"`
	Version   string `yaml:"version,omitempty"`
	Kind      string `yaml:"kind,omitempty"`
	Name      string `yaml:"name,omitempty"`
	Namespace string `yaml:"namespace,omitempty"`
}

type replacementOptions struct {
	Delimiter string `yaml:"delimiter,omitempty"`
	Index     int    `yaml:"index,omitempty"`
	Create    bool   `yaml:"create,omitempty"`
}

// NewApplyReplacements returns an in-process apply-replacements ResourceListProcessor
// implementing the Kpt fn.kpt.dev/v1alpha1 ApplyReplacements contract.
func NewApplyReplacements() framework.ResourceListProcessorFunc {
	return framework.ResourceListProcessorFunc(processApplyReplacements)
}

func processApplyReplacements(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("apply-replacements: missing functionConfig")
	}

	var cfg applyReplacementsConfig
	if err := rl.FunctionConfig.YNode().Decode(&cfg); err != nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:  fmt.Sprintf("apply-replacements: invalid functionConfig: %v", err),
			Severity: framework.Error,
		})
		return nil
	}

	for idx, rule := range cfg.Replacements {
		if err := applyReplacementRule(rl, idx, rule); err != nil {
			rl.Results = append(rl.Results, &framework.Result{
				Message:  err.Error(),
				Severity: framework.Error,
			})
		}
	}
	return nil
}

func applyReplacementRule(rl *framework.ResourceList, ruleIdx int, rule replacementRule) error {
	if rule.Source == nil {
		return fmt.Errorf("apply-replacements: replacement[%d] is missing source", ruleIdx)
	}

	srcSelector := &resourceSelector{
		Group:     rule.Source.Group,
		Version:   rule.Source.Version,
		Kind:      rule.Source.Kind,
		Name:      rule.Source.Name,
		Namespace: rule.Source.Namespace,
	}

	var matchedSources []*yaml.RNode
	for _, item := range rl.Items {
		if item == nil {
			continue
		}
		if matchesSelector(item, srcSelector) {
			matchedSources = append(matchedSources, item)
		}
	}
	if len(matchedSources) == 0 {
		return fmt.Errorf(
			"apply-replacements: replacement[%d] source %s matched no resources",
			ruleIdx,
			formatSelector(srcSelector),
		)
	}
	if len(matchedSources) > 1 {
		return fmt.Errorf(
			"apply-replacements: replacement[%d] source %s matched %d resources (expected 1)",
			ruleIdx,
			formatSelector(srcSelector),
			len(matchedSources),
		)
	}

	fieldPath := strings.TrimSpace(rule.Source.FieldPath)
	if fieldPath == "" {
		fieldPath = "metadata.name"
	}
	srcSegments, err := parseReplacementPath(fieldPath)
	if err != nil {
		return fmt.Errorf("apply-replacements: replacement[%d] invalid source fieldPath %q: %w", ruleIdx, fieldPath, err)
	}

	srcValues, err := lookupPathNodes(matchedSources[0].YNode(), srcSegments, false)
	if err != nil {
		return fmt.Errorf("apply-replacements: replacement[%d] lookup source %q: %w", ruleIdx, fieldPath, err)
	}
	if len(srcValues) == 0 {
		return fmt.Errorf(
			"apply-replacements: replacement[%d] source fieldPath %q not found on %s/%s",
			ruleIdx,
			fieldPath,
			matchedSources[0].GetKind(),
			matchedSources[0].GetName(),
		)
	}

	srcNode, err := extractSourceValue(srcValues[0], rule.Source.Options)
	if err != nil {
		return fmt.Errorf("apply-replacements: replacement[%d] extract source value: %w", ruleIdx, err)
	}

	for targetIdx, target := range rule.Targets {
		if err := applyReplacementTarget(rl.Items, srcNode, target); err != nil {
			return fmt.Errorf("apply-replacements: replacement[%d].targets[%d]: %w", ruleIdx, targetIdx, err)
		}
	}
	return nil
}

func applyReplacementTarget(items []*yaml.RNode, srcNode *yaml.Node, target replacementTarget) error {
	if target.Select == nil {
		return fmt.Errorf("missing select")
	}

	fieldPaths := target.FieldPaths
	if len(fieldPaths) == 0 {
		fieldPaths = []string{"metadata.name"}
	}

	parsedPaths := make([][]pathToken, 0, len(fieldPaths))
	for _, fp := range fieldPaths {
		tokens, err := parseReplacementPath(fp)
		if err != nil {
			return fmt.Errorf("invalid fieldPath %q: %w", fp, err)
		}
		parsedPaths = append(parsedPaths, tokens)
	}

	allowLocalConfig := target.Select.Kind != ""
	createMissing := target.Options != nil && target.Options.Create

	for _, item := range items {
		if item == nil {
			continue
		}
		if pkgmodel.IsLocalConfig(item) && !allowLocalConfig {
			continue
		}
		if !matchesSelector(item, target.Select) {
			continue
		}
		if matchesAnySelector(item, target.Reject) {
			continue
		}

		for _, tokens := range parsedPaths {
			nodes, err := lookupPathNodes(item.YNode(), tokens, createMissing)
			if err != nil {
				return err
			}
			for _, dst := range nodes {
				if err := writeReplacementValue(dst, srcNode, target.Options); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func extractSourceValue(node *yaml.Node, opts *replacementOptions) (*yaml.Node, error) {
	if node == nil {
		return nil, fmt.Errorf("nil source node")
	}
	if opts == nil || opts.Delimiter == "" {
		return yaml.CopyYNode(node), nil
	}
	if node.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("delimiter option requires a scalar source value")
	}
	parts := strings.Split(node.Value, opts.Delimiter)
	idx := opts.Index
	if idx < 0 {
		idx = len(parts) + idx
	}
	if idx < 0 || idx >= len(parts) {
		return nil, fmt.Errorf(
			"delimiter index %d out of bounds for %q split by %q (%d parts)",
			opts.Index,
			node.Value,
			opts.Delimiter,
			len(parts),
		)
	}
	return &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: parts[idx],
	}, nil
}

func writeReplacementValue(dst *yaml.Node, src *yaml.Node, opts *replacementOptions) error {
	if dst == nil || src == nil {
		return nil
	}
	lineComment := dst.LineComment
	headComment := dst.HeadComment
	footComment := dst.FootComment

	if opts != nil && opts.Delimiter != "" {
		if src.Kind != yaml.ScalarNode {
			return fmt.Errorf("delimiter option requires a scalar source value")
		}
		if dst.Kind != yaml.ScalarNode {
			return fmt.Errorf("delimiter option requires a scalar target value")
		}
		parts := strings.Split(dst.Value, opts.Delimiter)
		idx := opts.Index
		if idx < 0 {
			idx = len(parts) + idx
		}
		if idx < 0 || idx >= len(parts) {
			return fmt.Errorf(
				"delimiter index %d out of bounds for target %q split by %q (%d parts)",
				opts.Index,
				dst.Value,
				opts.Delimiter,
				len(parts),
			)
		}
		parts[idx] = src.Value
		dst.Value = strings.Join(parts, opts.Delimiter)
		dst.Tag = "!!str"
		dst.LineComment = lineComment
		dst.HeadComment = headComment
		dst.FootComment = footComment
		return nil
	}

	copied := yaml.CopyYNode(src)
	if dst.Kind == yaml.ScalarNode && copied.Kind == yaml.ScalarNode {
		coerceReplacementScalar(dst, copied)
	}
	*dst = *copied
	dst.LineComment = lineComment
	dst.HeadComment = headComment
	dst.FootComment = footComment
	return nil
}

// coerceReplacementScalar preserves the target's YAML scalar type (int/float/bool)
// when copying from a string source such as a ConfigMap data entry.
func coerceReplacementScalar(dst *yaml.Node, copied *yaml.Node) {
	if dst.Tag == "" || dst.Tag == "!!str" || dst.Tag == "!!null" {
		return
	}
	switch dst.Tag {
	case "!!int":
		if _, err := strconv.ParseInt(copied.Value, 10, 64); err == nil {
			copied.Tag = "!!int"
			copied.Style = 0
		}
	case "!!float":
		if _, err := strconv.ParseFloat(copied.Value, 64); err == nil {
			copied.Tag = "!!float"
			copied.Style = 0
		}
	case "!!bool":
		if copied.Value == "true" || copied.Value == "false" {
			copied.Tag = "!!bool"
			copied.Style = 0
		}
	}
}

func matchesAnySelector(item *yaml.RNode, selectors []*resourceSelector) bool {
	for _, sel := range selectors {
		if sel != nil && matchesSelector(item, sel) {
			return true
		}
	}
	return false
}

func matchesSelector(item *yaml.RNode, sel *resourceSelector) bool {
	if sel == nil {
		return true
	}
	group, version := splitAPIVersion(item.GetApiVersion())
	if sel.Group != "" && sel.Group != group {
		return false
	}
	if sel.Version != "" && sel.Version != version {
		return false
	}
	if sel.Kind != "" && sel.Kind != item.GetKind() {
		return false
	}
	if sel.Name != "" && sel.Name != item.GetName() {
		return false
	}
	if sel.Namespace != "" && sel.Namespace != item.GetNamespace() {
		return false
	}
	return true
}

func splitAPIVersion(apiVersion string) (group string, version string) {
	if idx := strings.IndexByte(apiVersion, '/'); idx >= 0 {
		return apiVersion[:idx], apiVersion[idx+1:]
	}
	return "", apiVersion
}

func formatSelector(sel *resourceSelector) string {
	var parts []string
	if sel.Group != "" {
		parts = append(parts, "group="+sel.Group)
	}
	if sel.Version != "" {
		parts = append(parts, "version="+sel.Version)
	}
	if sel.Kind != "" {
		parts = append(parts, "kind="+sel.Kind)
	}
	if sel.Namespace != "" {
		parts = append(parts, "namespace="+sel.Namespace)
	}
	if sel.Name != "" {
		parts = append(parts, "name="+sel.Name)
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

type pathTokenKind int

const (
	pathTokenKindUnknown pathTokenKind = iota
	tokenKey
	tokenIndex
	tokenWildcard
	tokenBracketExpr
)

type pathToken struct {
	kind  pathTokenKind
	value string
	index int
}

// parseReplacementPath parses Kpt/Kustomize field paths supporting:
//   - dot-separated keys: spec.template.spec.containers
//   - escaped dots: metadata.annotations.cert-manager\.io/inject-ca-from
//   - bracketed/quoted map keys: metadata.annotations["cert-manager.io/inject-ca-from"]
//   - numeric indices: containers.0 or containers[0]
//   - wildcards: containers.* or containers[*]
//   - keyed/regex sequence selectors: containers.[name=web] or args.[--flag=.*]
func parseReplacementPath(raw string) ([]pathToken, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty fieldPath")
	}

	var tokens []pathToken
	var buf strings.Builder

	flushKey := func() {
		if buf.Len() == 0 {
			return
		}
		val := buf.String()
		buf.Reset()
		switch {
		case val == "*":
			tokens = append(tokens, pathToken{kind: tokenWildcard})
		default:
			tokens = append(tokens, pathToken{kind: tokenKey, value: val})
		}
	}

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '\\':
			if i+1 < len(s) {
				i++
				buf.WriteByte(s[i])
			} else {
				buf.WriteByte(ch)
			}
		case '.':
			flushKey()
		case '[':
			flushKey()
			end, expr, isQuoted, err := readBracketExpr(s, i)
			if err != nil {
				return nil, err
			}
			i = end
			if isQuoted {
				tokens = append(tokens, pathToken{kind: tokenKey, value: expr})
			} else if expr == "*" {
				tokens = append(tokens, pathToken{kind: tokenWildcard})
			} else if idx, err := strconv.Atoi(expr); err == nil {
				tokens = append(tokens, pathToken{kind: tokenIndex, index: idx})
			} else {
				tokens = append(tokens, pathToken{kind: tokenBracketExpr, value: expr})
			}
		default:
			buf.WriteByte(ch)
		}
	}
	flushKey()

	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty fieldPath")
	}
	return tokens, nil
}

func readBracketExpr(s string, start int) (endIdx int, expr string, isQuoted bool, err error) {
	if start >= len(s) || s[start] != '[' {
		return 0, "", false, fmt.Errorf("expected '[' at index %d", start)
	}
	i := start + 1
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		quote := s[i]
		i++
		var buf strings.Builder
		for i < len(s) && s[i] != quote {
			if s[i] == '\\' && i+1 < len(s) {
				i++
			}
			buf.WriteByte(s[i])
			i++
		}
		if i >= len(s) || s[i] != quote {
			return 0, "", false, fmt.Errorf("unterminated quote in fieldPath %q", s)
		}
		i++
		if i >= len(s) || s[i] != ']' {
			return 0, "", false, fmt.Errorf("expected ']' after quoted key in fieldPath %q", s)
		}
		return i, buf.String(), true, nil
	}

	depth := 1
	var buf strings.Builder
	for i < len(s) {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				buf.WriteByte(s[i])
				i++
				buf.WriteByte(s[i])
			}
		case '[':
			depth++
			buf.WriteByte(s[i])
		case ']':
			depth--
			if depth == 0 {
				return i, buf.String(), false, nil
			}
			buf.WriteByte(s[i])
		default:
			buf.WriteByte(s[i])
		}
		i++
	}
	return 0, "", false, fmt.Errorf("unterminated '[' in fieldPath %q", s)
}

func lookupPathNodes(root *yaml.Node, tokens []pathToken, create bool) ([]*yaml.Node, error) {
	if root == nil {
		return nil, nil
	}
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil, nil
		}
		root = root.Content[0]
	}

	current := []*yaml.Node{root}
	for pos, tok := range tokens {
		isLast := pos == len(tokens)-1
		var next []*yaml.Node
		for _, node := range current {
			matched, err := stepPathToken(node, tok, create, isLast)
			if err != nil {
				return nil, err
			}
			next = append(next, matched...)
		}
		if len(next) == 0 {
			return nil, nil
		}
		current = next
	}
	return current, nil
}

func stepPathToken(node *yaml.Node, tok pathToken, create bool, isLast bool) ([]*yaml.Node, error) {
	if node == nil {
		return nil, nil
	}
	switch node.Kind {
	case yaml.MappingNode:
		return stepMappingNode(node, tok, create, isLast)
	case yaml.SequenceNode:
		return stepSequenceNode(node, tok)
	default:
		return nil, nil
	}
}

func stepMappingNode(node *yaml.Node, tok pathToken, create bool, isLast bool) ([]*yaml.Node, error) {
	if tok.kind == tokenWildcard {
		out := make([]*yaml.Node, 0, len(node.Content)/2)
		for i := 1; i < len(node.Content); i += 2 {
			out = append(out, node.Content[i])
		}
		return out, nil
	}

	key := tok.value
	if tok.kind == tokenIndex {
		key = strconv.Itoa(tok.index)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return []*yaml.Node{node.Content[i+1]}, nil
		}
	}
	if !create {
		return nil, nil
	}

	keyNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: key,
	}
	var valNode *yaml.Node
	if isLast {
		valNode = &yaml.Node{
			Kind:  yaml.ScalarNode,
			Tag:   "!!str",
			Value: "",
		}
	} else {
		valNode = &yaml.Node{
			Kind: yaml.MappingNode,
			Tag:  "!!map",
		}
	}
	node.Content = append(node.Content, keyNode, valNode)
	return []*yaml.Node{valNode}, nil
}

func stepSequenceNode(node *yaml.Node, tok pathToken) ([]*yaml.Node, error) {
	switch tok.kind {
	case tokenWildcard:
		return node.Content, nil
	case tokenIndex:
		idx := tok.index
		if idx < 0 {
			idx = len(node.Content) + idx
		}
		if idx < 0 || idx >= len(node.Content) {
			return nil, nil
		}
		return []*yaml.Node{node.Content[idx]}, nil
	case tokenKey:
		if idx, err := strconv.Atoi(tok.value); err == nil {
			if idx >= 0 && idx < len(node.Content) {
				return []*yaml.Node{node.Content[idx]}, nil
			}
		}
		return nil, nil
	case tokenBracketExpr:
		return matchSequenceBracketExpr(node, tok.value)
	default:
		return nil, nil
	}
}

func matchSequenceBracketExpr(seq *yaml.Node, expr string) ([]*yaml.Node, error) {
	var out []*yaml.Node

	eqIdx := strings.IndexByte(expr, '=')
	var re *regexp.Regexp
	var reErr error

	for _, elem := range seq.Content {
		switch elem.Kind {
		case yaml.MappingNode:
			if eqIdx <= 0 {
				continue
			}
			k := expr[:eqIdx]
			v := expr[eqIdx+1:]
			if mappingFieldValue(elem, k) == v {
				out = append(out, elem)
			}
		case yaml.ScalarNode:
			if re == nil && reErr == nil {
				re, reErr = regexp.Compile("^(?:" + expr + ")$")
				if reErr != nil {
					return nil, fmt.Errorf("invalid sequence selector regex %q: %w", expr, reErr)
				}
			}
			if re.MatchString(elem.Value) {
				out = append(out, elem)
			}
		}
	}
	return out, nil
}

func mappingFieldValue(node *yaml.Node, key string) string {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1].Value
		}
	}
	return ""
}
