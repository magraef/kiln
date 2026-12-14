package applyfeature

import (
	"fmt"
	"strconv"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

var _ framework.ResourceListProcessor = (*Processor)(nil)

// Processor executes ApplyFeature functionConfigs against a KRM ResourceList in memory.
type Processor struct{}

// New returns a new apply-feature ResourceListProcessor.
func New() *Processor {
	return &Processor{}
}

type resourceKey struct {
	group     string
	kind      string
	namespace string
	name      string
}

// Process implements framework.ResourceListProcessor for ghcr.io/magraef/kiln-fn/apply-feature.
func (p *Processor) Process(rl *framework.ResourceList) error {
	if rl == nil {
		return fmt.Errorf("applyfeature: nil resource list")
	}
	if rl.FunctionConfig == nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:  "apply-feature requires a functionConfig of kind ApplyFeature",
			Severity: framework.Error,
		})
		return nil
	}

	cfg, err := ParseApplyFeature(rl.FunctionConfig)
	if err != nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:  fmt.Sprintf("parsing ApplyFeature functionConfig: %v", err),
			Severity: framework.Error,
		})
		return nil
	}

	ref := resourceIDForNode(rl.FunctionConfig, cfg.APIVersion, cfg.Kind, cfg.Metadata.Name, cfg.Metadata.Namespace)
	file := fileForNode(rl.FunctionConfig)

	def, defNode, err := findFeatureDefinitionNode(rl.Items, cfg.Spec.DefinitionRef, cfg.Metadata.Name)
	if err != nil {
		rl.Results = append(rl.Results, &framework.Result{
			Message:     err.Error(),
			Severity:    framework.Error,
			ResourceRef: ref,
			Field:       &framework.Field{Path: "spec.definitionRef"},
			File:        file,
		})
		return nil
	}

	featureName := def.Metadata.Name
	if featureName == "" {
		featureName = cfg.Metadata.Name
	}

	if !cfg.Spec.Enabled {
		params := MergeDefaults(def.Spec.Schema.OpenAPIV3Schema, cfg.Spec.Params)
		p.disableFeature(rl, featureName, def, params, ref, file)
		return nil
	}

	mergedParams, valResults := ValidateParams(def.Spec.Schema.OpenAPIV3Schema, cfg.Spec.Params, ref, file)
	if len(valResults) > 0 {
		rl.Results = append(rl.Results, valResults...)
		return nil
	}

	p.enableFeature(rl, featureName, def, defNode, mergedParams, ref, file)
	return nil
}

func (p *Processor) disableFeature(
	rl *framework.ResourceList,
	featureName string,
	def *fnv1alpha1.FeatureDefinition,
	params map[string]any,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
) {
	kept := make([]*yaml.RNode, 0, len(rl.Items))
	for _, item := range rl.Items {
		if item == nil {
			continue
		}
		if !pkgmodel.IsLocalConfig(item) && item.GetAnnotations()[kilnv1alpha1.AnnotationFeature] == featureName {
			continue
		}
		kept = append(kept, item)
	}
	rl.Items = kept

	// Revert field mutations in reverse order so dependent mutations unwind cleanly.
	// Track paths already restored via DefaultValue so an earlier listAppend/set on the
	// same keyed path (e.g., replacing an emptyDir volume with a PVC volume) does not
	// delete the baseline value that was just restored.
	restoredPaths := map[string]bool{}
	for i := len(def.Spec.Mutations) - 1; i >= 0; i-- {
		mut := def.Spec.Mutations[i]
		scopes, err := ExpandForEach(mut.ForEach, params)
		if err != nil {
			continue
		}
		for sIdx := len(scopes) - 1; sIdx >= 0; sIdx-- {
			scope := scopes[sIdx]
			resolvedPath := mut.Path
			if subPath, unresolved := SubstituteScope(mut.Path, params, scope); len(unresolved) == 0 {
				if s, ok := subPath.(string); ok {
					resolvedPath = s
				}
			}
			if mut.DefaultValue == nil && restoredPaths[resolvedPath] {
				continue
			}
			resolvedValue := mut.Value
			if subVal, unresolved := SubstituteScope(mut.Value, params, scope); len(unresolved) == 0 {
				resolvedValue = subVal
			}
			// Conditional sub-mutations (`when != ""`) capture their DefaultValue against the
			// feature-enabled state, not the feature-disabled baseline; never stamp that
			// enabled-state DefaultValue onto a resource when disabling the feature.
			revertDefault := mut.DefaultValue
			if strings.TrimSpace(mut.When) != "" {
				revertDefault = nil
			}
			for idx, item := range rl.Items {
				if !matchesTarget(item, mut.Target) {
					continue
				}
				updated, err := mutateNode(item, func(doc map[string]any) error {
					return RevertMutation(doc, mut.Op, resolvedPath, resolvedValue, revertDefault, strings.TrimSpace(mut.When) != "")
				})
				if err != nil {
					rl.Results = append(rl.Results, &framework.Result{
						Message:     fmt.Sprintf("reverting mutation on %s/%s: %v", mut.Target.Kind, mut.Target.Name, err),
						Severity:    framework.Error,
						ResourceRef: ref,
						Field:       &framework.Field{Path: mut.Path},
						File:        file,
					})
					continue
				}
				rl.Items[idx] = updated
			}
			if revertDefault != nil {
				restoredPaths[resolvedPath] = true
			}
		}
	}
}

func (p *Processor) enableFeature(
	rl *framework.ResourceList,
	featureName string,
	def *fnv1alpha1.FeatureDefinition,
	defNode *yaml.RNode,
	params map[string]any,
	ref *yaml.ResourceIdentifier,
	file *framework.File,
) {
	synthesizedKeys := map[resourceKey]bool{}
	templateNodes := extractFeatureResourceTemplateNodes(defNode)

	for resIdx, rt := range def.Spec.Resources {
		scopes, err := ExpandForEach(rt.ForEach, params)
		if err != nil {
			rl.Results = append(rl.Results, &framework.Result{
				Message:     fmt.Sprintf("expanding resource forEach %q: %v", rt.ForEach, err),
				Severity:    framework.Error,
				ResourceRef: ref,
				File:        file,
			})
			continue
		}
		for _, scope := range scopes {
			ok, err := EvaluateWhenWithScope(rt.When, params, scope)
			if err != nil {
				rl.Results = append(rl.Results, &framework.Result{
					Message:     fmt.Sprintf("evaluating resource condition %q: %v", rt.When, err),
					Severity:    framework.Error,
					ResourceRef: ref,
					File:        file,
				})
				continue
			}
			if !ok {
				continue
			}

			subVal, unresolved := SubstituteScope(rt.Template, params, scope)
			if len(unresolved) > 0 {
				for _, u := range unresolved {
					rl.Results = append(rl.Results, &framework.Result{
						Message:     fmt.Sprintf("unresolved parameter placeholder ${params.%s} in feature %q template", u, featureName),
						Severity:    framework.Error,
						ResourceRef: ref,
						Field:       &framework.Field{Path: "spec.params." + u},
						File:        file,
					})
				}
				continue
			}

			renderedMap, okMap := subVal.(map[string]any)
			if !okMap {
				rl.Results = append(rl.Results, &framework.Result{
					Message:     fmt.Sprintf("feature %q resource template did not evaluate to an object", featureName),
					Severity:    framework.Error,
					ResourceRef: ref,
					File:        file,
				})
				continue
			}

			patchFailed := false
			for _, patch := range rt.Patches {
				patchScopes := []map[string]any{scope}
				if strings.TrimSpace(patch.ForEach) != "" {
					var feErr error
					patchScopes, feErr = ExpandForEach(patch.ForEach, params)
					if feErr != nil {
						rl.Results = append(rl.Results, &framework.Result{
							Message:     fmt.Sprintf("expanding template patch forEach %q: %v", patch.ForEach, feErr),
							Severity:    framework.Error,
							ResourceRef: ref,
							Field:       &framework.Field{Path: patch.Path},
							File:        file,
						})
						patchFailed = true
						continue
					}
				}
				for _, pScope := range patchScopes {
					pOK, pErr := EvaluateWhenWithScope(patch.When, params, pScope)
					if pErr != nil {
						rl.Results = append(rl.Results, &framework.Result{
							Message:     fmt.Sprintf("evaluating patch condition %q: %v", patch.When, pErr),
							Severity:    framework.Error,
							ResourceRef: ref,
							Field:       &framework.Field{Path: patch.Path},
							File:        file,
						})
						patchFailed = true
						continue
					}
					if !pOK {
						continue
					}

					resolvedPatchVal, patchUnresolved := SubstituteScope(patch.Value, params, pScope)
					if len(patchUnresolved) > 0 {
						for _, u := range patchUnresolved {
							rl.Results = append(rl.Results, &framework.Result{
								Message:     fmt.Sprintf("unresolved parameter placeholder ${params.%s} in feature %q patch", u, featureName),
								Severity:    framework.Error,
								ResourceRef: ref,
								Field:       &framework.Field{Path: "spec.params." + u},
								File:        file,
							})
						}
						patchFailed = true
						continue
					}

					resolvedPatchPath := patch.Path
					if subP, pUnres := SubstituteScope(patch.Path, params, pScope); len(pUnres) == 0 {
						if ps, okStr := subP.(string); okStr {
							resolvedPatchPath = ps
						}
					}
					if err := ApplyMutation(renderedMap, patch.Op, resolvedPatchPath, resolvedPatchVal); err != nil {
						rl.Results = append(rl.Results, &framework.Result{
							Message:     fmt.Sprintf("applying template patch %q: %v", resolvedPatchPath, err),
							Severity:    framework.Error,
							ResourceRef: ref,
							Field:       &framework.Field{Path: resolvedPatchPath},
							File:        file,
						})
						patchFailed = true
					}
				}
			}
			if patchFailed {
				continue
			}

			ensureFeatureAnnotation(renderedMap, featureName)

			node, err := pkgmodel.MapToNode(renderedMap)
			if err != nil {
				rl.Results = append(rl.Results, &framework.Result{
					Message:     fmt.Sprintf("encoding synthesized resource for feature %q: %v", featureName, err),
					Severity:    framework.Error,
					ResourceRef: ref,
					File:        file,
				})
				continue
			}
			if resIdx < len(templateNodes) && templateNodes[resIdx] != nil {
				copyYAMLComments(templateNodes[resIdx], node.YNode())
			}

			rk := extractResourceKey(node)
			synthesizedKeys[rk] = true
			upsertResource(rl, rk, node)
		}
	}

	// Prune any previously synthesized resources owned by this feature that are no longer active.
	pruned := make([]*yaml.RNode, 0, len(rl.Items))
	for _, item := range rl.Items {
		if item == nil {
			continue
		}
		if !pkgmodel.IsLocalConfig(item) && item.GetAnnotations()[kilnv1alpha1.AnnotationFeature] == featureName {
			if !synthesizedKeys[extractResourceKey(item)] {
				continue
			}
		}
		pruned = append(pruned, item)
	}
	rl.Items = pruned

	// Apply field mutations onto baseline resources.
	for _, mut := range def.Spec.Mutations {
		scopes, err := ExpandForEach(mut.ForEach, params)
		if err != nil {
			rl.Results = append(rl.Results, &framework.Result{
				Message:     fmt.Sprintf("expanding mutation forEach %q: %v", mut.ForEach, err),
				Severity:    framework.Error,
				ResourceRef: ref,
				Field:       &framework.Field{Path: mut.Path},
				File:        file,
			})
			continue
		}
		for _, scope := range scopes {
			ok, err := EvaluateWhenWithScope(mut.When, params, scope)
			if err != nil {
				rl.Results = append(rl.Results, &framework.Result{
					Message:     fmt.Sprintf("evaluating mutation condition %q: %v", mut.When, err),
					Severity:    framework.Error,
					ResourceRef: ref,
					Field:       &framework.Field{Path: mut.Path},
					File:        file,
				})
				continue
			}
			if !ok {
				continue
			}

			resolvedPath := mut.Path
			if subPath, pathUnresolved := SubstituteScope(mut.Path, params, scope); len(pathUnresolved) > 0 {
				for _, u := range pathUnresolved {
					rl.Results = append(rl.Results, &framework.Result{
						Message:     fmt.Sprintf("unresolved parameter placeholder ${params.%s} in feature %q mutation path", u, featureName),
						Severity:    framework.Error,
						ResourceRef: ref,
						Field:       &framework.Field{Path: mut.Path},
						File:        file,
					})
				}
				continue
			} else if s, okStr := subPath.(string); okStr {
				resolvedPath = s
			}

			resolvedVal, unresolved := SubstituteScope(mut.Value, params, scope)
			if len(unresolved) > 0 {
				for _, u := range unresolved {
					rl.Results = append(rl.Results, &framework.Result{
						Message:     fmt.Sprintf("unresolved parameter placeholder ${params.%s} in feature %q mutation", u, featureName),
						Severity:    framework.Error,
						ResourceRef: ref,
						Field:       &framework.Field{Path: "spec.params." + u},
						File:        file,
					})
				}
				continue
			}

			for idx, item := range rl.Items {
				if !matchesTarget(item, mut.Target) {
					continue
				}
				updated, err := mutateNode(item, func(doc map[string]any) error {
					return ApplyMutation(doc, mut.Op, resolvedPath, resolvedVal)
				})
				if err != nil {
					rl.Results = append(rl.Results, &framework.Result{
						Message:     fmt.Sprintf("applying mutation on %s/%s: %v", mut.Target.Kind, mut.Target.Name, err),
						Severity:    framework.Error,
						ResourceRef: ref,
						Field:       &framework.Field{Path: resolvedPath},
						File:        file,
					})
					continue
				}
				rl.Items[idx] = updated
			}
		}
	}
}

// ParseApplyFeature decodes an RNode into a typed ApplyFeature struct.
func ParseApplyFeature(node *yaml.RNode) (*fnv1alpha1.ApplyFeature, error) {
	if node == nil {
		return nil, fmt.Errorf("applyfeature: nil node")
	}
	raw, err := node.String()
	if err != nil {
		return nil, fmt.Errorf("serializing ApplyFeature node: %w", err)
	}
	var cfg fnv1alpha1.ApplyFeature
	if err := sigsyaml.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling ApplyFeature: %w", err)
	}
	if cfg.Kind != fnv1alpha1.KindApplyFeature {
		return nil, fmt.Errorf("expected kind %q, got %q", fnv1alpha1.KindApplyFeature, cfg.Kind)
	}
	return &cfg, nil
}

// ParseFeatureDefinition decodes an RNode into a typed FeatureDefinition struct.
func ParseFeatureDefinition(node *yaml.RNode) (*fnv1alpha1.FeatureDefinition, error) {
	if node == nil {
		return nil, fmt.Errorf("applyfeature: nil node")
	}
	raw, err := node.String()
	if err != nil {
		return nil, fmt.Errorf("serializing FeatureDefinition node: %w", err)
	}
	var def fnv1alpha1.FeatureDefinition
	if err := sigsyaml.Unmarshal([]byte(raw), &def); err != nil {
		return nil, fmt.Errorf("unmarshaling FeatureDefinition: %w", err)
	}
	if def.Kind != fnv1alpha1.KindFeatureDefinition {
		return nil, fmt.Errorf("expected kind %q, got %q", fnv1alpha1.KindFeatureDefinition, def.Kind)
	}
	return &def, nil
}

// FindFeatureDefinition locates a FeatureDefinition in items by `config.kubernetes.io/path`
// matching defRef, falling back to `metadata.name` matching featureName.
func FindFeatureDefinition(items []*yaml.RNode, defRef, featureName string) (*fnv1alpha1.FeatureDefinition, error) {
	def, _, err := findFeatureDefinitionNode(items, defRef, featureName)
	return def, err
}

func findFeatureDefinitionNode(items []*yaml.RNode, defRef, featureName string) (*fnv1alpha1.FeatureDefinition, *yaml.RNode, error) {
	normRef := pkgmodel.NormalizePackagePath(defRef)
	var nameMatch *yaml.RNode

	for _, item := range items {
		if item == nil || item.GetKind() != fnv1alpha1.KindFeatureDefinition {
			continue
		}
		if normRef != "" && pkgmodel.PathAnnotation(item) == normRef {
			def, err := ParseFeatureDefinition(item)
			return def, item, err
		}
		if featureName != "" && item.GetName() == featureName && nameMatch == nil {
			nameMatch = item
		}
	}
	if nameMatch != nil {
		def, err := ParseFeatureDefinition(nameMatch)
		return def, nameMatch, err
	}
	return nil, nil, fmt.Errorf("feature definition %q (feature %q) not found in package", defRef, featureName)
}

func extractFeatureResourceTemplateNodes(defNode *yaml.RNode) []*yaml.Node {
	if defNode == nil {
		return nil
	}
	resSeq, err := defNode.Pipe(yaml.Lookup("spec", "resources"))
	if err != nil || resSeq == nil || resSeq.YNode() == nil || resSeq.YNode().Kind != yaml.SequenceNode {
		return nil
	}
	out := make([]*yaml.Node, len(resSeq.YNode().Content))
	for i, item := range resSeq.YNode().Content {
		if item == nil || item.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(item.Content); j += 2 {
			if item.Content[j].Value == "template" {
				out[i] = item.Content[j+1]
				break
			}
		}
	}
	return out
}

func mutateNode(item *yaml.RNode, fn func(doc map[string]any) error) (*yaml.RNode, error) {
	origPath := pkgmodel.PathAnnotation(item)
	origIdx := item.GetAnnotations()[kioutil.IndexAnnotation]

	doc, err := pkgmodel.NodeToMap(item)
	if err != nil {
		return nil, err
	}
	if err := fn(doc); err != nil {
		return nil, err
	}
	rebuilt, err := pkgmodel.MapToNode(doc)
	if err != nil {
		return nil, err
	}
	if origPath != "" {
		idx, _ := strconv.Atoi(origIdx)
		if err := pkgmodel.SetPathAnnotation(rebuilt, origPath, idx); err != nil {
			return nil, err
		}
	}
	copyYAMLComments(item.YNode(), rebuilt.YNode())
	return rebuilt, nil
}

// copyYAMLComments recursively preserves HeadComment, LineComment, and FootComment
// from src onto structurally matching nodes in dst so directives such as `# kpt-set:`
// survive map-based feature mutations.
func copyYAMLComments(src, dst *yaml.Node) {
	if src == nil || dst == nil {
		return
	}
	if src.Kind == yaml.DocumentNode && len(src.Content) > 0 {
		src = src.Content[0]
	}
	if dst.Kind == yaml.DocumentNode && len(dst.Content) > 0 {
		dst = dst.Content[0]
	}
	copyNodeCommentFields(src, dst)
	if src.Kind != dst.Kind {
		return
	}

	switch src.Kind {
	case yaml.MappingNode:
		srcKeys := make(map[string]int, len(src.Content)/2)
		for i := 0; i+1 < len(src.Content); i += 2 {
			srcKeys[src.Content[i].Value] = i
		}
		for i := 0; i+1 < len(dst.Content); i += 2 {
			si, ok := srcKeys[dst.Content[i].Value]
			if !ok {
				continue
			}
			copyNodeCommentFields(src.Content[si], dst.Content[i])
			copyYAMLComments(src.Content[si+1], dst.Content[i+1])
		}

	case yaml.SequenceNode:
		// Build lookup by mapping "name" field and by scalar value so inserted/reordered
		// list items still preserve comments on unchanged entries.
		srcByName := make(map[string]*yaml.Node)
		srcByScalar := make(map[string][]*yaml.Node)
		for _, elem := range src.Content {
			switch elem.Kind {
			case yaml.MappingNode:
				if name := mappingScalarField(elem, "name"); name != "" {
					if _, exists := srcByName[name]; !exists {
						srcByName[name] = elem
					}
				}
			case yaml.ScalarNode:
				srcByScalar[elem.Value] = append(srcByScalar[elem.Value], elem)
			}
		}

		scalarCursor := make(map[string]int)
		for i, dstElem := range dst.Content {
			switch dstElem.Kind {
			case yaml.MappingNode:
				if name := mappingScalarField(dstElem, "name"); name != "" {
					if srcElem, ok := srcByName[name]; ok {
						copyYAMLComments(srcElem, dstElem)
						continue
					}
				}
				if i < len(src.Content) && src.Content[i].Kind == yaml.MappingNode {
					copyYAMLComments(src.Content[i], dstElem)
				}
			case yaml.ScalarNode:
				if matches := srcByScalar[dstElem.Value]; scalarCursor[dstElem.Value] < len(matches) {
					srcElem := matches[scalarCursor[dstElem.Value]]
					scalarCursor[dstElem.Value]++
					copyYAMLComments(srcElem, dstElem)
					continue
				}
				if i < len(src.Content) && src.Content[i].Kind == yaml.ScalarNode && len(src.Content) == len(dst.Content) {
					copyYAMLComments(src.Content[i], dstElem)
				}
			default:
				if i < len(src.Content) {
					copyYAMLComments(src.Content[i], dstElem)
				}
			}
		}
	}
}

func copyNodeCommentFields(src, dst *yaml.Node) {
	if dst.HeadComment == "" && src.HeadComment != "" {
		dst.HeadComment = src.HeadComment
	}
	if dst.LineComment == "" && src.LineComment != "" {
		dst.LineComment = src.LineComment
	}
	if dst.FootComment == "" && src.FootComment != "" {
		dst.FootComment = src.FootComment
	}
}

func mappingScalarField(m *yaml.Node, key string) string {
	if m == nil || m.Kind != yaml.MappingNode {
		return ""
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key && m.Content[i+1].Kind == yaml.ScalarNode {
			return m.Content[i+1].Value
		}
	}
	return ""
}

func upsertResource(rl *framework.ResourceList, key resourceKey, node *yaml.RNode) {
	for i, existing := range rl.Items {
		if existing == nil || pkgmodel.IsLocalConfig(existing) {
			continue
		}
		if extractResourceKey(existing) == key {
			if origPath := pkgmodel.PathAnnotation(existing); origPath != "" {
				origIdx, _ := strconv.Atoi(existing.GetAnnotations()[kioutil.IndexAnnotation])
				_ = pkgmodel.SetPathAnnotation(node, origPath, origIdx)
			}
			rl.Items[i] = node
			return
		}
	}

	if pkgmodel.PathAnnotation(node) == "" {
		relPath := fmt.Sprintf("resources/%s-%s.yaml", strings.ToLower(key.kind), key.name)
		_ = pkgmodel.SetPathAnnotation(node, relPath, 0)
	}
	rl.Items = append(rl.Items, node)
}

func matchesTarget(node *yaml.RNode, target fnv1alpha1.TargetSelector) bool {
	if node == nil || pkgmodel.IsLocalConfig(node) {
		return false
	}
	if node.GetKind() != target.Kind || node.GetName() != target.Name {
		return false
	}
	if target.APIVersion != "" && node.GetApiVersion() != target.APIVersion {
		return false
	}
	if target.Namespace != "" && node.GetNamespace() != target.Namespace {
		return false
	}
	return true
}

func extractResourceKey(node *yaml.RNode) resourceKey {
	apiVer := strings.TrimSpace(node.GetApiVersion())
	group := ""
	if idx := strings.IndexByte(apiVer, '/'); idx > 0 {
		group = apiVer[:idx]
	}
	return resourceKey{
		group:     group,
		kind:      strings.TrimSpace(node.GetKind()),
		namespace: strings.TrimSpace(node.GetNamespace()),
		name:      strings.TrimSpace(node.GetName()),
	}
}

func ensureFeatureAnnotation(doc map[string]any, featureName string) {
	meta, _ := doc["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		doc["metadata"] = meta
	}
	annos, _ := meta["annotations"].(map[string]any)
	if annos == nil {
		annos = map[string]any{}
		meta["annotations"] = annos
	}
	annos[kilnv1alpha1.AnnotationFeature] = featureName
}

func resourceIDForNode(
	node *yaml.RNode,
	apiVersion string,
	kind string,
	name string,
	namespace string,
) *yaml.ResourceIdentifier {
	if apiVersion == "" && node != nil {
		apiVersion = node.GetApiVersion()
	}
	if kind == "" && node != nil {
		kind = node.GetKind()
	}
	if name == "" && node != nil {
		name = node.GetName()
	}
	if namespace == "" && node != nil {
		namespace = node.GetNamespace()
	}
	return &yaml.ResourceIdentifier{
		TypeMeta: yaml.TypeMeta{
			APIVersion: apiVersion,
			Kind:       kind,
		},
		NameMeta: yaml.NameMeta{
			Name:      name,
			Namespace: namespace,
		},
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
