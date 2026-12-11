package cli

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/spf13/pflag"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

type overrideFlags struct {
	overrideFiles []string
	setFeatures   []string
	setParams     []string
}

func (f *overrideFlags) bind(fs *pflag.FlagSet) {
	fs.StringArrayVar(
		&f.overrideFiles,
		"override-file",
		nil,
		"YAML file with ConfigOverride entries or a PackageDeployment manifest containing spec.configOverrides",
	)
	fs.StringArrayVar(
		&f.setFeatures,
		"set-feature",
		nil,
		"Override an ApplyFeature enabled flag (<feature>.enabled=true|false or <feature>=true|false)",
	)
	fs.StringArrayVar(
		&f.setParams,
		"set-param",
		nil,
		"Override a parameter value (<key>=<val> for ConfigMap/package-params, <name>:<key>=<val>, or <Kind>/<Name>:<key>=<val>)",
	)
}

func (f *overrideFlags) build(pkg *pkgmodel.Package) ([]pkgmodel.ConfigOverride, error) {
	var out []pkgmodel.ConfigOverride

	for _, filePath := range f.overrideFiles {
		loaded, err := loadOverridesFile(filePath)
		if err != nil {
			return nil, err
		}
		out = append(out, loaded...)
	}

	for _, raw := range f.setFeatures {
		ov, err := parseSetFeatureFlag(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, ov)
	}

	for _, raw := range f.setParams {
		ov, err := parseSetParamFlag(raw, pkg)
		if err != nil {
			return nil, err
		}
		out = append(out, ov)
	}

	return out, nil
}

func loadOverridesFile(path string) ([]pkgmodel.ConfigOverride, error) {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, fmt.Errorf("reading --override-file %q: %w", path, err)
	}

	docs := splitYAMLDocuments(raw)
	var out []pkgmodel.ConfigOverride
	for _, doc := range docs {
		trimmed := bytes.TrimSpace(doc)
		if len(trimmed) == 0 {
			continue
		}

		// Case 1: YAML list of ConfigOverride objects.
		if trimmed[0] == '-' || trimmed[0] == '[' {
			var list []pkgmodel.ConfigOverride
			if err := sigsyaml.Unmarshal(trimmed, &list); err != nil {
				return nil, fmt.Errorf("parsing --override-file %q list: %w", path, err)
			}
			out = append(out, list...)
			continue
		}

		// Case 2: PackageDeployment manifest containing spec.configOverrides.
		var envelope struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Spec       struct {
				ConfigOverrides []pkgmodel.ConfigOverride `json:"configOverrides"`
			} `json:"spec"`
			Name      string         `json:"name"`
			Namespace string         `json:"namespace"`
			Subpath   string         `json:"subpath"`
			Patch     map[string]any `json:"patch"`
		}
		if err := sigsyaml.Unmarshal(trimmed, &envelope); err != nil {
			return nil, fmt.Errorf("parsing --override-file %q: %w", path, err)
		}

		if envelope.Kind == kilnv1alpha1.KindPackageDeployment && len(envelope.Spec.ConfigOverrides) > 0 {
			out = append(out, envelope.Spec.ConfigOverrides...)
			continue
		}
		if envelope.Kind == kilnv1alpha1.KindPackageDeployment {
			continue
		}

		// Case 3: Single ConfigOverride document.
		if envelope.Kind != "" && envelope.Name != "" {
			out = append(out, pkgmodel.ConfigOverride{
				APIVersion: envelope.APIVersion,
				Kind:       envelope.Kind,
				Name:       envelope.Name,
				Namespace:  envelope.Namespace,
				Subpath:    envelope.Subpath,
				Patch:      envelope.Patch,
			})
			continue
		}

		return nil, fmt.Errorf(
			"cli: unrecognized document in --override-file %q (expected ConfigOverride list/object or PackageDeployment)",
			path,
		)
	}
	return out, nil
}

func splitYAMLDocuments(raw []byte) [][]byte {
	lines := strings.Split(string(raw), "\n")
	var docs [][]byte
	var cur []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "---" {
			if len(cur) > 0 {
				docs = append(docs, []byte(strings.Join(cur, "\n")))
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		docs = append(docs, []byte(strings.Join(cur, "\n")))
	}
	return docs
}

func parseSetFeatureFlag(raw string) (pkgmodel.ConfigOverride, error) {
	trimmed := strings.TrimSpace(raw)
	left, right, ok := strings.Cut(trimmed, "=")
	if !ok {
		return pkgmodel.ConfigOverride{}, fmt.Errorf(
			"cli: invalid --set-feature %q (expected <feature>.enabled=true|false)",
			raw,
		)
	}
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)

	featName := strings.TrimSuffix(left, ".enabled")
	if featName == "" {
		return pkgmodel.ConfigOverride{}, fmt.Errorf(
			"cli: invalid --set-feature %q: empty feature name",
			raw,
		)
	}
	enabled, err := strconv.ParseBool(right)
	if err != nil {
		return pkgmodel.ConfigOverride{}, fmt.Errorf(
			"cli: invalid boolean %q in --set-feature %q: %w",
			right,
			raw,
			err,
		)
	}

	return pkgmodel.ConfigOverride{
		Kind: fnv1alpha1.KindApplyFeature,
		Name: featName,
		Patch: map[string]any{
			"spec": map[string]any{
				"enabled": enabled,
			},
		},
	}, nil
}

func parseSetParamFlag(raw string, pkg *pkgmodel.Package) (pkgmodel.ConfigOverride, error) {
	trimmed := strings.TrimSpace(raw)
	lhs, valStr, ok := strings.Cut(trimmed, "=")
	if !ok {
		return pkgmodel.ConfigOverride{}, fmt.Errorf(
			"cli: invalid --set-param %q (expected <key>=<val> or <name>:<key>=<val>)",
			raw,
		)
	}
	lhs = strings.TrimSpace(lhs)

	targetSpec := ""
	keyPath := lhs
	if colonIdx := strings.IndexByte(lhs, ':'); colonIdx >= 0 {
		targetSpec = strings.TrimSpace(lhs[:colonIdx])
		keyPath = strings.TrimSpace(lhs[colonIdx+1:])
	}
	if keyPath == "" {
		return pkgmodel.ConfigOverride{}, fmt.Errorf("cli: invalid --set-param %q: empty parameter key", raw)
	}

	var kind, name string
	if targetSpec == "" {
		kind = "ConfigMap"
		name = "package-params"
	} else if slashIdx := strings.IndexByte(targetSpec, '/'); slashIdx >= 0 {
		kind = strings.TrimSpace(targetSpec[:slashIdx])
		name = strings.TrimSpace(targetSpec[slashIdx+1:])
	} else {
		name = targetSpec
		kind = resolveParamTargetKind(pkg, name)
	}

	if kind == "" || name == "" {
		return pkgmodel.ConfigOverride{}, fmt.Errorf("cli: invalid --set-param target in %q", raw)
	}

	var patch map[string]any
	switch kind {
	case "ConfigMap":
		// ConfigMap data values are always strings.
		patch = map[string]any{
			"data": map[string]any{
				keyPath: valStr,
			},
		}
	case fnv1alpha1.KindApplyFeature:
		typedVal := parseTypedScalar(valStr)
		patch = map[string]any{
			"spec": map[string]any{
				"params": buildNestedMap(keyPath, typedVal),
			},
		}
	default:
		typedVal := parseTypedScalar(valStr)
		patch = buildNestedMap(keyPath, typedVal)
	}

	return pkgmodel.ConfigOverride{
		Kind:  kind,
		Name:  name,
		Patch: patch,
	}, nil
}

func resolveParamTargetKind(pkg *pkgmodel.Package, name string) string {
	if pkg == nil {
		return fnv1alpha1.KindApplyFeature
	}
	if hasResourceKindAndName(pkg, fnv1alpha1.KindApplyFeature, name) {
		return fnv1alpha1.KindApplyFeature
	}
	if hasResourceKindAndName(pkg, "ConfigMap", name) {
		return "ConfigMap"
	}
	return fnv1alpha1.KindApplyFeature
}

func hasResourceKindAndName(pkg *pkgmodel.Package, kind, name string) bool {
	if pkg == nil {
		return false
	}
	for _, n := range pkg.Resources {
		if n != nil && n.GetKind() == kind && n.GetName() == name {
			return true
		}
	}
	for _, sub := range pkg.Subpackages {
		if hasResourceKindAndName(sub, kind, name) {
			return true
		}
	}
	return false
}

func parseTypedScalar(raw string) any {
	if raw == "true" {
		return true
	}
	if raw == "false" {
		return false
	}
	if iv, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return iv
	}
	if fv, err := strconv.ParseFloat(raw, 64); err == nil {
		return fv
	}
	return raw
}

func buildNestedMap(dottedPath string, val any) map[string]any {
	parts := strings.Split(dottedPath, ".")
	root := map[string]any{}
	curr := root
	for i := 0; i < len(parts)-1; i++ {
		next := map[string]any{}
		curr[parts[i]] = next
		curr = next
	}
	curr[parts[len(parts)-1]] = val
	return root
}

func packageHasEncryptedLocalConfig(pkg *pkgmodel.Package) bool {
	if pkg == nil {
		return false
	}
	if secrets.HasEncryptedLocalConfigNodes(pkg.Resources) {
		return true
	}
	for _, sub := range pkg.Subpackages {
		if packageHasEncryptedLocalConfig(sub) {
			return true
		}
	}
	return false
}

func collectAllPackageResources(pkg *pkgmodel.Package) []*yaml.RNode {
	if pkg == nil {
		return nil
	}
	out := append([]*yaml.RNode{}, pkg.Resources...)
	for _, sub := range pkg.Subpackages {
		out = append(out, collectAllPackageResources(sub)...)
	}
	return out
}
