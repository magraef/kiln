// Package validate implements the in-process KRM ResourceListProcessor for
// ghcr.io/magraef/kiln-fn/validate-features.
package validate

import (
	"fmt"
	"sort"
	"strconv"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	"github.com/magraef/kiln/internal/krmfn/applyfeature"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var _ framework.ResourceListProcessor = (*Processor)(nil)

// Processor validates all ApplyFeature configurations against their referenced FeatureDefinitions
// and ensures no unresolved `${params.*}` tokens remain in rendered KRM resources.
type Processor struct{}

// New returns a new validate-features ResourceListProcessor.
func New() *Processor {
	return &Processor{}
}

// Process implements framework.ResourceListProcessor for ghcr.io/magraef/kiln-fn/validate-features.
func (p *Processor) Process(rl *framework.ResourceList) error {
	if rl == nil {
		return fmt.Errorf("validate: nil resource list")
	}

	for _, item := range rl.Items {
		if item == nil {
			continue
		}

		if item.GetKind() == fnv1alpha1.KindApplyFeature {
			p.validateApplyFeature(rl, item)
			continue
		}

		if pkgmodel.IsLocalConfig(item) {
			continue
		}

		p.checkUnresolvedPlaceholders(rl, item)
	}

	return nil
}

func (p *Processor) validateApplyFeature(rl *framework.ResourceList, item *yaml.RNode) {
	ref := &yaml.ResourceIdentifier{
		TypeMeta: yaml.TypeMeta{
			APIVersion: item.GetApiVersion(),
			Kind:       item.GetKind(),
		},
		NameMeta: yaml.NameMeta{
			Name:      item.GetName(),
			Namespace: item.GetNamespace(),
		},
	}
	file := fileForNode(item)

	cfg, err := applyfeature.ParseApplyFeature(item)
	if err != nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:     fmt.Sprintf("invalid ApplyFeature resource: %v", err),
			Severity:    framework.Error,
			ResourceRef: ref,
			File:        file,
		})
		return
	}

	def, err := applyfeature.FindFeatureDefinition(rl.Items, cfg.Spec.DefinitionRef, cfg.Metadata.Name)
	if err != nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:     err.Error(),
			Severity:    framework.Error,
			ResourceRef: ref,
			Field:       &framework.Field{Path: "spec.definitionRef"},
			File:        file,
		})
		return
	}

	if !cfg.Spec.Enabled {
		return
	}

	_, valResults := applyfeature.ValidateParams(def.Spec.Schema.OpenAPIV3Schema, cfg.Spec.Params, ref, file)
	rl.Results = append(rl.Results, valResults...)
}

func (p *Processor) checkUnresolvedPlaceholders(rl *framework.ResourceList, item *yaml.RNode) {
	doc, err := pkgmodel.NodeToMap(item)
	if err != nil {
		return
	}
	ref := &yaml.ResourceIdentifier{
		TypeMeta: yaml.TypeMeta{
			APIVersion: item.GetApiVersion(),
			Kind:       item.GetKind(),
		},
		NameMeta: yaml.NameMeta{
			Name:      item.GetName(),
			Namespace: item.GetNamespace(),
		},
	}
	file := fileForNode(item)

	scanPlaceholders(doc, "", func(fieldPath, token string) {
		rl.Results = append(rl.Results, &framework.Result{
			Message:     fmt.Sprintf("unresolved parameter placeholder %q in rendered manifest", token),
			Severity:    framework.Error,
			ResourceRef: ref,
			Field:       &framework.Field{Path: fieldPath},
			File:        file,
		})
	})
}

func scanPlaceholders(val any, prefix string, onFound func(fieldPath, token string)) {
	switch typed := val.(type) {
	case string:
		for _, tok := range applyfeature.ParamPlaceholderRegex.FindAllString(typed, -1) {
			onFound(prefix, tok)
		}
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPath := k
			if prefix != "" {
				childPath = prefix + "." + k
			}
			for _, tok := range applyfeature.ParamPlaceholderRegex.FindAllString(k, -1) {
				onFound(childPath, tok)
			}
			scanPlaceholders(typed[k], childPath, onFound)
		}
	case []any:
		for i, elem := range typed {
			scanPlaceholders(elem, fmt.Sprintf("%s[%d]", prefix, i), onFound)
		}
	}
}

func fileForNode(node *yaml.RNode) *framework.File {
	p := pkgmodel.PathAnnotation(node)
	if p == "" {
		return nil
	}
	idx, _ := strconv.Atoi(node.GetAnnotations()[kioutil.IndexAnnotation])
	return &framework.File{
		Path:  p,
		Index: idx,
	}
}
