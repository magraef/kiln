// Package catalog provides native in-process Go implementations of common Kpt
// KRM catalog mutators (set-namespace, set-labels, set-annotations, search-replace).
package catalog

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var clusterScopedKinds = map[string]bool{
	"APIService":                     true,
	"CertificateSigningRequest":      true,
	"ClusterRole":                    true,
	"ClusterRoleBinding":             true,
	"CSIDriver":                      true,
	"CSINode":                        true,
	"CustomResourceDefinition":       true,
	"FlowSchema":                     true,
	"IngressClass":                   true,
	"MutatingWebhookConfiguration":   true,
	"Namespace":                      true,
	"Node":                           true,
	"PersistentVolume":               true,
	"PriorityClass":                  true,
	"PriorityLevelConfiguration":     true,
	"RuntimeClass":                   true,
	"StorageClass":                   true,
	"TokenReview":                    true,
	"ValidatingAdmissionPolicy":      true,
	"ValidatingWebhookConfiguration": true,
	"VolumeAttachment":               true,
}

// NewSetNamespace returns an in-process set-namespace ResourceListProcessor.
func NewSetNamespace() framework.ResourceListProcessor {
	return framework.ResourceListProcessorFunc(processSetNamespace)
}

// NewSetLabels returns an in-process set-labels ResourceListProcessor.
func NewSetLabels() framework.ResourceListProcessor {
	return framework.ResourceListProcessorFunc(processSetLabels)
}

// NewSetAnnotations returns an in-process set-annotations ResourceListProcessor.
func NewSetAnnotations() framework.ResourceListProcessor {
	return framework.ResourceListProcessorFunc(processSetAnnotations)
}

// NewSearchReplace returns an in-process search-replace ResourceListProcessor.
func NewSearchReplace() framework.ResourceListProcessor {
	return framework.ResourceListProcessorFunc(processSearchReplace)
}

func processSetNamespace(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("set-namespace: missing functionConfig")
	}

	targetNS := extractTargetNamespace(rl.FunctionConfig)
	if targetNS == "" {
		rl.Results = append(rl.Results, &framework.Result{
			Message:  "set-namespace requires a non-empty namespace in functionConfig",
			Severity: framework.Error,
		})
		return nil
	}

	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		kind := item.GetKind()
		if kind == "Namespace" {
			if err := item.PipeE(yaml.SetK8sName(targetNS)); err != nil {
				return fmt.Errorf("set-namespace renaming Namespace: %w", err)
			}
			continue
		}

		if kind == "RoleBinding" || kind == "ClusterRoleBinding" {
			updateSubjectNamespaces(item, targetNS)
		}
		if kind == "ValidatingWebhookConfiguration" || kind == "MutatingWebhookConfiguration" {
			updateWebhookServiceNamespaces(item, targetNS)
		}
		if kind == "CustomResourceDefinition" {
			updateCRDConversionNamespace(item, targetNS)
		}
		if kind == "APIService" {
			updateAPIServiceNamespace(item, targetNS)
		}

		if clusterScopedKinds[kind] {
			continue
		}

		if err := item.PipeE(yaml.SetK8sNamespace(targetNS)); err != nil {
			return fmt.Errorf("set-namespace setting namespace on %s/%s: %w", kind, item.GetName(), err)
		}
	}
	return nil
}

func extractTargetNamespace(cfg *yaml.RNode) string {
	data := readConfigMapData(cfg)
	if ns := strings.TrimSpace(data["namespace"]); ns != "" {
		return ns
	}
	if cfg.GetKind() == "SetNamespace" {
		if ns := strings.TrimSpace(cfg.GetName()); ns != "" {
			return ns
		}
	}
	return ""
}

func updateSubjectNamespaces(item *yaml.RNode, targetNS string) {
	subjectsNode, err := item.Pipe(yaml.Lookup("subjects"))
	if err != nil || subjectsNode == nil {
		return
	}
	elems, err := subjectsNode.Elements()
	if err != nil {
		return
	}
	for _, elem := range elems {
		if elem.Field("namespace") != nil {
			_ = elem.PipeE(yaml.SetField("namespace", yaml.NewStringRNode(targetNS)))
		}
	}
}

func updateWebhookServiceNamespaces(item *yaml.RNode, targetNS string) {
	webhooksNode, err := item.Pipe(yaml.Lookup("webhooks"))
	if err != nil || webhooksNode == nil {
		return
	}
	elems, err := webhooksNode.Elements()
	if err != nil {
		return
	}
	for _, elem := range elems {
		svcNode, err := elem.Pipe(yaml.Lookup("clientConfig", "service"))
		if err != nil || svcNode == nil {
			continue
		}
		if svcNode.Field("namespace") != nil {
			_ = svcNode.PipeE(yaml.SetField("namespace", yaml.NewStringRNode(targetNS)))
		}
	}
}

func updateCRDConversionNamespace(item *yaml.RNode, targetNS string) {
	svcNode, err := item.Pipe(yaml.Lookup("spec", "conversion", "webhook", "clientConfig", "service"))
	if err != nil || svcNode == nil {
		return
	}
	if svcNode.Field("namespace") != nil {
		_ = svcNode.PipeE(yaml.SetField("namespace", yaml.NewStringRNode(targetNS)))
	}
}

func updateAPIServiceNamespace(item *yaml.RNode, targetNS string) {
	svcNode, err := item.Pipe(yaml.Lookup("spec", "service"))
	if err != nil || svcNode == nil {
		return
	}
	if svcNode.Field("namespace") != nil {
		_ = svcNode.PipeE(yaml.SetField("namespace", yaml.NewStringRNode(targetNS)))
	}
}

func processSetLabels(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("set-labels: missing functionConfig")
	}

	labels := readConfigMapData(rl.FunctionConfig)
	if len(labels) == 0 {
		return nil
	}

	sortedKeys := sortedMapKeys(labels)
	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		existing := item.GetLabels()
		if existing == nil {
			existing = map[string]string{}
		}
		for _, k := range sortedKeys {
			existing[k] = labels[k]
		}
		if err := item.SetLabels(existing); err != nil {
			return fmt.Errorf("set-labels on %s/%s: %w", item.GetKind(), item.GetName(), err)
		}
	}
	return nil
}

func processSetAnnotations(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("set-annotations: missing functionConfig")
	}

	annos := readConfigMapData(rl.FunctionConfig)
	if len(annos) == 0 {
		return nil
	}

	sortedKeys := sortedMapKeys(annos)
	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		existing := item.GetAnnotations()
		if existing == nil {
			existing = map[string]string{}
		}
		for _, k := range sortedKeys {
			existing[k] = annos[k]
		}
		if err := item.SetAnnotations(existing); err != nil {
			return fmt.Errorf("set-annotations on %s/%s: %w", item.GetKind(), item.GetName(), err)
		}
	}
	return nil
}

func processSearchReplace(rl *framework.ResourceList) error {
	if rl == nil || rl.FunctionConfig == nil {
		return fmt.Errorf("search-replace: missing functionConfig")
	}

	data := readConfigMapData(rl.FunctionConfig)
	byValue := data["by-value"]
	byValueRegex := data["by-value-regex"]
	byPath := data["by-path"]
	putValue, hasPutValue := data["put-value"]

	if !hasPutValue {
		return nil
	}

	var valueRe *regexp.Regexp
	if byValueRegex != "" {
		re, err := regexp.Compile(byValueRegex)
		if err != nil {
			rl.Results = append(rl.Results, &framework.Result{
				Message:  fmt.Sprintf("search-replace invalid by-value-regex %q: %v", byValueRegex, err),
				Severity: framework.Error,
			})
			return nil
		}
		valueRe = re
	}

	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		walkScalars(item.YNode(), "", func(fieldPath string, scalar *yaml.Node) {
			if byPath != "" && fieldPath != byPath {
				return
			}
			if byValue != "" {
				if scalar.Value == byValue {
					scalar.Value = putValue
				}
				return
			}
			if valueRe != nil {
				if valueRe.MatchString(scalar.Value) {
					scalar.Value = valueRe.ReplaceAllString(scalar.Value, putValue)
				}
				return
			}
			if byPath != "" {
				scalar.Value = putValue
			}
		})
	}
	return nil
}

func walkScalars(node *yaml.Node, prefix string, fn func(path string, scalar *yaml.Node)) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkScalars(child, prefix, fn)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i].Value
			childPath := k
			if prefix != "" {
				childPath = prefix + "." + k
			}
			walkScalars(node.Content[i+1], childPath, fn)
		}
	case yaml.SequenceNode:
		for _, elem := range node.Content {
			walkScalars(elem, prefix, fn)
		}
	case yaml.ScalarNode:
		fn(prefix, node)
	}
}

func readConfigMapData(cfg *yaml.RNode) map[string]string {
	out := map[string]string{}
	dataNode, err := cfg.Pipe(yaml.Lookup("data"))
	if err == nil && dataNode != nil {
		_ = dataNode.VisitFields(func(mn *yaml.MapNode) error {
			out[yaml.GetValue(mn.Key)] = yaml.GetValue(mn.Value)
			return nil
		})
	}
	return out
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
