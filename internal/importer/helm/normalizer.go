package helm

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	helmHookAnnotation             = "helm.sh/hook"
	helmHookWeightAnnotation       = "helm.sh/hook-weight"
	helmHookDeletePolicyAnnotation = "helm.sh/hook-delete-policy"
	helmResourcePolicyAnnotation   = "helm.sh/resource-policy"
	helmChartLabel                 = "helm.sh/chart"
	managedByLabel                 = "app.kubernetes.io/managed-by"
	legacyHeritageLabel            = "heritage"
	upstreamChartAnnotation        = "kiln.dev/upstream-chart"
)

var hexSHA256Regex = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)

// NormalizeOptions controls KRM sanitization, hook mapping, and namespace synthesis.
type NormalizeOptions struct {
	Namespace            string
	CreateNamespace      bool
	IncludeTests         bool
	HookPolicy           HookPolicy
	KeepOriginAnnotation bool
	ChartOrigin          string
}

// NormalizedSet holds a deterministic KRM resource map alongside normalization diagnostics and metadata.
type NormalizedSet struct {
	Resources          map[ResourceKey]*yaml.RNode
	StaticCRDKeys      map[ResourceKey]bool
	HooksFound         []HookInfo
	TestResources      map[ResourceKey]*yaml.RNode
	HasChecksumTargets bool
	Diagnostics        []importer.Diagnostic
}

// NormalizeRender parses raw Helm output and CRDs into sanitized, canonically ordered KRM RNodes.
func NormalizeRender(raw *RawRenderOutput, opts NormalizeOptions) (*NormalizedSet, error) {
	resMap := map[ResourceKey]*yaml.RNode{}
	staticCRDKeys := map[ResourceKey]bool{}
	testMap := map[ResourceKey]*yaml.RNode{}
	var hooksFound []HookInfo
	var diags []importer.Diagnostic
	var hasChecksum bool

	crdKeys := sortedStringKeys(raw.CRDs)
	for _, k := range crdKeys {
		nodes, err := parseYAMLNodes(raw.CRDs[k])
		if err != nil {
			return nil, fmt.Errorf("parsing crd %q: %w", k, err)
		}
		for _, node := range nodes {
			cleanNodeMetadata(node, opts)
			key, ok := extractResourceKey(node)
			if !ok {
				continue
			}
			canonicalizeTopLevelOrder(node)
			resMap[key] = node
			staticCRDKeys[key] = true
		}
	}

	manifestKeys := sortedStringKeys(raw.Manifests)
	for _, tmplPath := range manifestKeys {
		nodes, err := parseYAMLNodes(raw.Manifests[tmplPath])
		if err != nil {
			return nil, fmt.Errorf("parsing rendered template %q: %w", tmplPath, err)
		}

		for _, node := range nodes {
			key, ok := extractResourceKey(node)
			if !ok {
				continue
			}

			keep, isTest, hookInfo, hookDiag, err := processHelmHooks(node, key, opts)
			if err != nil {
				return nil, err
			}
			if hookInfo != nil {
				hooksFound = append(hooksFound, *hookInfo)
			}
			if hookDiag != nil {
				diags = append(diags, *hookDiag)
			}
			if !keep {
				continue
			}

			cleanNodeMetadata(node, opts)
			if detectAndMarkPodChecksum(node) {
				hasChecksum = true
			}
			canonicalizeTopLevelOrder(node)

			if isTest {
				testMap[key] = node
				continue
			}
			resMap[key] = node
		}
	}

	if opts.CreateNamespace && shouldSynthesizeNamespace(opts.Namespace, resMap) {
		nsNode, nsKey, err := buildNamespaceNode(opts.Namespace)
		if err != nil {
			return nil, err
		}
		resMap[nsKey] = nsNode
	}

	return &NormalizedSet{
		Resources:          resMap,
		StaticCRDKeys:      staticCRDKeys,
		HooksFound:         hooksFound,
		TestResources:      testMap,
		HasChecksumTargets: hasChecksum,
		Diagnostics:        diags,
	}, nil
}

func parseYAMLNodes(content string) ([]*yaml.RNode, error) {
	reader := &kio.ByteReader{
		Reader:                strings.NewReader(content),
		OmitReaderAnnotations: true,
	}
	nodes, err := reader.Read()
	if err != nil {
		return nil, err
	}

	out := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.IsNilOrEmpty() {
			continue
		}
		if strings.TrimSpace(n.GetKind()) == "" || strings.TrimSpace(n.GetApiVersion()) == "" {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

func extractResourceKey(node *yaml.RNode) (ResourceKey, bool) {
	kind := strings.TrimSpace(node.GetKind())
	name := strings.TrimSpace(node.GetName())
	apiVer := strings.TrimSpace(node.GetApiVersion())
	if kind == "" || name == "" || apiVer == "" {
		return ResourceKey{}, false
	}

	group := ""
	if slashIdx := strings.IndexByte(apiVer, '/'); slashIdx > 0 {
		group = apiVer[:slashIdx]
	}
	return ResourceKey{
		Group:     group,
		Kind:      kind,
		Namespace: strings.TrimSpace(node.GetNamespace()),
		Name:      name,
	}, true
}

func processHelmHooks(
	node *yaml.RNode,
	key ResourceKey,
	opts NormalizeOptions,
) (keep bool, isTest bool, info *HookInfo, diag *importer.Diagnostic, err error) {
	annos := node.GetAnnotations()
	rawHook, hasHook := annos[helmHookAnnotation]
	if !hasHook || strings.TrimSpace(rawHook) == "" {
		return true, false, nil, nil, nil
	}

	events := splitCSVLower(rawHook)
	delPolicy := annos[helmHookDeletePolicyAnnotation]
	hookRecord := &HookInfo{
		Kind:         key.Kind,
		Name:         key.Name,
		Events:       events,
		DeletePolicy: delPolicy,
	}

	if isOnlyTestHook(events) {
		stripHookAnnotations(annos)
		_ = node.SetAnnotations(annos)
		if opts.IncludeTests {
			return true, true, hookRecord, nil, nil
		}
		return false, true, hookRecord, nil, nil
	}

	policy := opts.HookPolicy
	if policy == HookPolicyUnknown {
		policy = HookPolicyTranslate
	}
	if policy == HookPolicyFail {
		return false, false, hookRecord, nil, fmt.Errorf(
			"%w: %s has %s=%q",
			ErrHookPolicyFailed,
			key.String(),
			helmHookAnnotation,
			rawHook,
		)
	}

	if isOnlyDeleteHook(events) {
		d := &importer.Diagnostic{
			Severity: importer.SeverityWarning,
			Resource: key.String(),
			Message: fmt.Sprintf(
				"skipping helm delete hook %q (%s); kiln handles deletion declaratively via inventory pruning",
				key.String(),
				rawHook,
			),
		}
		return false, false, hookRecord, d, nil
	}

	stripHookAnnotations(annos)
	if policy == HookPolicyTranslate {
		wave := classifyHookWave(events)
		if wave != "" {
			annos[kilnv1alpha1.AnnotationApplyWave] = wave
		}
		if key.Kind == "Job" && strings.Contains(strings.ToLower(delPolicy), "before-hook-creation") {
			annos[kilnv1alpha1.AnnotationReplaceImmutable] = "true"
		}
	}
	_ = node.SetAnnotations(annos)
	return true, false, hookRecord, nil, nil
}

func stripHookAnnotations(annos map[string]string) {
	delete(annos, helmHookAnnotation)
	delete(annos, helmHookWeightAnnotation)
	delete(annos, helmHookDeletePolicyAnnotation)
}

func classifyHookWave(events []string) string {
	for _, ev := range events {
		if ev == "crd-install" {
			return "-10"
		}
	}
	for _, ev := range events {
		if ev == "pre-install" || ev == "pre-upgrade" {
			return "-5"
		}
	}
	for _, ev := range events {
		if ev == "post-install" || ev == "post-upgrade" {
			return "5"
		}
	}
	return ""
}

func isOnlyTestHook(events []string) bool {
	if len(events) == 0 {
		return false
	}
	for _, ev := range events {
		if ev != "test" && ev != "test-success" && ev != "test-failure" {
			return false
		}
	}
	return true
}

func isOnlyDeleteHook(events []string) bool {
	if len(events) == 0 {
		return false
	}
	for _, ev := range events {
		if ev != "pre-delete" && ev != "post-delete" {
			return false
		}
	}
	return true
}

func cleanNodeMetadata(node *yaml.RNode, opts NormalizeOptions) {
	if strings.TrimSpace(node.GetNamespace()) == "" {
		if metaNode, err := node.Pipe(yaml.Lookup("metadata")); err == nil && metaNode != nil {
			_ = metaNode.PipeE(yaml.Clear("namespace"))
		}
	}

	labels := node.GetLabels()
	if len(labels) > 0 {
		if strings.EqualFold(labels[managedByLabel], "helm") {
			delete(labels, managedByLabel)
		}
		if strings.EqualFold(labels[legacyHeritageLabel], "helm") || strings.EqualFold(labels[legacyHeritageLabel], "tiller") {
			delete(labels, legacyHeritageLabel)
		}
		delete(labels, helmChartLabel)
		_ = node.SetLabels(labels)
	}

	annos := node.GetAnnotations()
	annosChanged := false
	if strings.EqualFold(strings.TrimSpace(annos[helmResourcePolicyAnnotation]), "keep") {
		if annos == nil {
			annos = map[string]string{}
		}
		if _, exists := annos[kilnv1alpha1.AnnotationPrune]; !exists {
			annos[kilnv1alpha1.AnnotationPrune] = "disabled"
			annosChanged = true
		}
	}
	if opts.KeepOriginAnnotation && opts.ChartOrigin != "" {
		if annos == nil {
			annos = map[string]string{}
		}
		annos[upstreamChartAnnotation] = opts.ChartOrigin
		annosChanged = true
	}
	if annosChanged {
		_ = node.SetAnnotations(annos)
	}

	cleanPodTemplateLabels(node)
	cleanEmptySubjectNamespaces(node)
}

func cleanEmptySubjectNamespaces(node *yaml.RNode) {
	subjectsNode, err := node.Pipe(yaml.Lookup("subjects"))
	if err != nil || subjectsNode == nil {
		return
	}
	elems, err := subjectsNode.Elements()
	if err != nil {
		return
	}
	for _, elem := range elems {
		nsField := elem.Field("namespace")
		if nsField == nil || nsField.Value == nil || nsField.Value.YNode() == nil {
			continue
		}
		yn := nsField.Value.YNode()
		if yn.Tag == yaml.NodeTagNull || strings.TrimSpace(yn.Value) == "" {
			_ = elem.PipeE(yaml.Clear("namespace"))
		}
	}
}

func cleanPodTemplateLabels(node *yaml.RNode) {
	selectorLabels := map[string]string{}
	if matchNode, err := node.Pipe(yaml.Lookup("spec", "selector", "matchLabels")); err == nil && matchNode != nil {
		_ = matchNode.VisitFields(func(mn *yaml.MapNode) error {
			selectorLabels[yaml.GetValue(mn.Key)] = yaml.GetValue(mn.Value)
			return nil
		})
	}

	podLabelsNode, err := node.Pipe(yaml.Lookup("spec", "template", "metadata", "labels"))
	if err != nil || podLabelsNode == nil {
		return
	}

	for _, candidate := range []string{managedByLabel, legacyHeritageLabel, helmChartLabel} {
		if _, usedInSelector := selectorLabels[candidate]; usedInSelector {
			continue
		}
		_ = podLabelsNode.PipeE(yaml.Clear(candidate))
	}
}

func detectAndMarkPodChecksum(node *yaml.RNode) bool {
	kind := node.GetKind()
	if kind != "Deployment" && kind != "StatefulSet" && kind != "DaemonSet" {
		return false
	}

	podAnnosNode, err := node.Pipe(yaml.Lookup("spec", "template", "metadata", "annotations"))
	if err != nil || podAnnosNode == nil {
		return false
	}

	var checksumKeys []string
	_ = podAnnosNode.VisitFields(func(mn *yaml.MapNode) error {
		k := yaml.GetValue(mn.Key)
		v := strings.TrimSpace(yaml.GetValue(mn.Value))
		if strings.HasPrefix(k, "checksum/") && hexSHA256Regex.MatchString(v) {
			checksumKeys = append(checksumKeys, strings.TrimPrefix(k, "checksum/"))
		}
		return nil
	})
	if len(checksumKeys) == 0 {
		return false
	}

	sort.Strings(checksumKeys)
	annos := node.GetAnnotations()
	if annos == nil {
		annos = map[string]string{}
	}
	annos[kilnv1alpha1.AnnotationChecksumTargets] = strings.Join(checksumKeys, ",")
	_ = node.SetAnnotations(annos)
	return true
}

func shouldSynthesizeNamespace(ns string, resources map[ResourceKey]*yaml.RNode) bool {
	trimmed := strings.TrimSpace(ns)
	if trimmed == "" || trimmed == "default" || trimmed == "kube-system" || trimmed == "kube-public" {
		return false
	}
	nsKey := ResourceKey{Kind: "Namespace", Name: trimmed}
	_, exists := resources[nsKey]
	return !exists
}

func buildNamespaceNode(ns string) (*yaml.RNode, ResourceKey, error) {
	manifest := fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", ns)
	node, err := yaml.Parse(manifest)
	if err != nil {
		return nil, ResourceKey{}, fmt.Errorf("synthesizing namespace %q: %w", ns, err)
	}
	return node, ResourceKey{Kind: "Namespace", Name: ns}, nil
}

func canonicalizeTopLevelOrder(node *yaml.RNode) {
	if node == nil || node.YNode() == nil || node.YNode().Kind != yaml.MappingNode {
		return
	}

	priority := map[string]int{
		"apiVersion": 1,
		"kind":       2,
		"metadata":   3,
		"type":       4,
		"spec":       5,
		"data":       6,
		"stringData": 7,
		"binaryData": 8,
		"rules":      9,
		"roleRef":    10,
		"subjects":   11,
	}

	content := node.YNode().Content
	type kvPair struct {
		kNode *yaml.Node
		vNode *yaml.Node
		key   string
		rank  int
		orig  int
	}
	pairs := make([]kvPair, 0, len(content)/2)
	for i := 0; i+1 < len(content); i += 2 {
		k := content[i].Value
		r, ok := priority[k]
		if !ok {
			r = 100
		}
		pairs = append(pairs, kvPair{
			kNode: content[i],
			vNode: content[i+1],
			key:   k,
			rank:  r,
			orig:  i,
		})
	}

	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].rank != pairs[j].rank {
			return pairs[i].rank < pairs[j].rank
		}
		return pairs[i].key < pairs[j].key
	})

	rebuilt := make([]*yaml.Node, 0, len(content))
	for _, p := range pairs {
		rebuilt = append(rebuilt, p.kNode, p.vNode)
	}
	node.YNode().Content = rebuilt
}

// NodeToMap decodes an RNode into a plain map[string]any for structural diffing and templating.
func NodeToMap(node *yaml.RNode) (map[string]any, error) {
	s, err := node.String()
	if err != nil {
		return nil, fmt.Errorf("serializing rnode: %w", err)
	}
	out := map[string]any{}
	if err := sigsyaml.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("decoding rnode yaml: %w", err)
	}
	return out, nil
}

// FormatNode serializes an RNode to clean, deterministic KRM YAML bytes.
func FormatNode(node *yaml.RNode) ([]byte, error) {
	canonicalizeTopLevelOrder(node)
	var buf bytes.Buffer
	writer := kio.ByteWriter{
		Writer: &buf,
	}
	if err := writer.Write([]*yaml.RNode{node}); err != nil {
		return nil, fmt.Errorf("formatting krm node: %w", err)
	}
	return buf.Bytes(), nil
}

func splitCSVLower(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.ToLower(strings.TrimSpace(p))
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func sortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
