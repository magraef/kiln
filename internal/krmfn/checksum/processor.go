// Package checksum implements the in-process KRM ResourceListProcessor for
// ghcr.io/magraef/kiln-fn/pod-checksum.
package checksum

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var _ framework.ResourceListProcessor = (*Processor)(nil)

// Processor recomputes pod template `checksum/<target>` annotations on workloads
// carrying `kiln.dev/checksum-targets`.
type Processor struct{}

// New returns a new pod-checksum ResourceListProcessor.
func New() *Processor {
	return &Processor{}
}

type configObject struct {
	kind      string
	namespace string
	name      string
	digest    string
}

// Process implements framework.ResourceListProcessor for ghcr.io/magraef/kiln-fn/pod-checksum.
func (p *Processor) Process(rl *framework.ResourceList) error {
	if rl == nil {
		return fmt.Errorf("checksum: nil resource list")
	}

	configs := collectConfigObjects(rl.Items)
	if len(configs) == 0 {
		return nil
	}

	for _, item := range rl.Items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		if !isWorkloadKind(item.GetKind()) {
			continue
		}

		rawTargets := strings.TrimSpace(item.GetAnnotations()[kilnv1alpha1.AnnotationChecksumTargets])
		if rawTargets == "" {
			continue
		}

		targets := splitTargets(rawTargets)
		for _, target := range targets {
			matched := matchConfigObjects(configs, item.GetNamespace(), item.GetName(), target)
			if len(matched) == 0 {
				continue
			}

			sum := combineDigests(matched)
			if err := setPodChecksumAnnotation(item, target, sum); err != nil {
				rl.Results = append(rl.Results, &framework.Result{
					Message:  fmt.Sprintf("updating checksum/%s on %s/%s: %v", target, item.GetKind(), item.GetName(), err),
					Severity: framework.Error,
				})
			}
		}
	}

	return nil
}

func collectConfigObjects(items []*yaml.RNode) []configObject {
	out := []configObject{}
	for _, item := range items {
		if item == nil || pkgmodel.IsLocalConfig(item) {
			continue
		}
		kind := item.GetKind()
		if kind != "ConfigMap" && kind != "Secret" {
			continue
		}
		digest, err := hashConfigNode(item)
		if err != nil {
			continue
		}
		out = append(out, configObject{
			kind:      kind,
			namespace: item.GetNamespace(),
			name:      item.GetName(),
			digest:    digest,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].kind != out[j].kind {
			return out[i].kind < out[j].kind
		}
		if out[i].namespace != out[j].namespace {
			return out[i].namespace < out[j].namespace
		}
		return out[i].name < out[j].name
	})
	return out
}

func hashConfigNode(node *yaml.RNode) (string, error) {
	m, err := pkgmodel.NodeToMap(node)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"kind":       m["kind"],
		"data":       m["data"],
		"binaryData": m["binaryData"],
		"stringData": m["stringData"],
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func matchConfigObjects(all []configObject, ns, workloadName, target string) []configObject {
	scoped := make([]configObject, 0, len(all))
	for _, obj := range all {
		if ns != "" && obj.namespace != "" && obj.namespace != ns {
			continue
		}
		scoped = append(scoped, obj)
	}

	// 1. Exact name match
	var exact []configObject
	for _, obj := range scoped {
		if obj.name == target {
			exact = append(exact, obj)
		}
	}
	if len(exact) > 0 {
		return exact
	}

	// 2. `<workloadName>-<target>` match
	prefixedName := workloadName + "-" + target
	var prefixed []configObject
	for _, obj := range scoped {
		if obj.name == prefixedName {
			prefixed = append(prefixed, obj)
		}
	}
	if len(prefixed) > 0 {
		return prefixed
	}

	// 3. Suffix `-<target>` or semantic default (`config`/`configmap` -> ConfigMap, `secret` -> Secret)
	lowerTarget := strings.ToLower(target)
	wantKind := ""
	switch {
	case strings.Contains(lowerTarget, "secret"):
		wantKind = "Secret"
	case strings.Contains(lowerTarget, "config"):
		wantKind = "ConfigMap"
	}

	var semantic []configObject
	for _, obj := range scoped {
		if wantKind != "" && obj.kind != wantKind {
			continue
		}
		if strings.HasSuffix(obj.name, "-"+target) || obj.name == workloadName {
			semantic = append(semantic, obj)
		}
	}
	return semantic
}

func combineDigests(matched []configObject) string {
	if len(matched) == 1 {
		return matched[0].digest
	}
	h := sha256.New()
	for _, obj := range matched {
		_, _ = fmt.Fprintf(h, "%s/%s/%s:%s\n", obj.kind, obj.namespace, obj.name, obj.digest)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func setPodChecksumAnnotation(node *yaml.RNode, target, sum string) error {
	path := []string{"spec", "template", "metadata", "annotations"}
	if node.GetKind() == "CronJob" {
		path = []string{"spec", "jobTemplate", "spec", "template", "metadata", "annotations"}
	}
	return node.PipeE(
		yaml.LookupCreate(yaml.MappingNode, path...),
		yaml.SetField("checksum/"+target, yaml.NewStringRNode(sum)),
	)
}

func isWorkloadKind(kind string) bool {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob":
		return true
	default:
		return false
	}
}

func splitTargets(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
