package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	"github.com/magraef/kiln/internal/krmfn/applyfeature"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/spf13/cobra"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

func newFeatureCommand() *cobra.Command {
	featureCmd := &cobra.Command{
		Use:   "feature",
		Short: "Inspect and toggle generated KRM features in a Kpt package",
	}

	featureCmd.AddCommand(
		newFeatureListCommand(),
		newFeatureEnableCommand(),
		newFeatureDisableCommand(),
	)
	return featureCmd
}

type featureSummary struct {
	Name          string                      `json:"name"`
	Enabled       bool                        `json:"enabled"`
	ConfigPath    string                      `json:"configPath"`
	DefinitionRef string                      `json:"definitionRef"`
	Description   string                      `json:"description,omitempty"`
	Required      []string                    `json:"required,omitempty"`
	Params        map[string]any              `json:"params,omitempty"`
	Schema        *fnv1alpha1.JSONSchemaProps `json:"schema,omitempty"`
}

func newFeatureListCommand() *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:   "list <pkg-dir>",
		Short: "List all ApplyFeature configs and FeatureDefinition schemas in a package",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkg, err := pkgmodel.LoadPackage(args[0])
			if err != nil {
				return err
			}

			summaries := collectFeatureSummaries(pkg)
			return writeFeatureList(cmd.OutOrStdout(), summaries, outputFormat)
		},
	}

	cmd.Flags().StringVarP(&outputFormat, "output", "o", "text", "Output format: text | yaml | json")
	return cmd
}

func newFeatureEnableCommand() *cobra.Command {
	var params []string

	cmd := &cobra.Command{
		Use:   "enable <pkg-dir> <feature>",
		Short: "Enable a package feature, apply parameter values, and validate against its schema",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkgDir := args[0]
			featureName := args[1]
			return toggleFeature(cmd.OutOrStdout(), pkgDir, featureName, true, params)
		},
	}

	cmd.Flags().StringArrayVar(&params, "param", nil, "Feature parameter assignment (key=value, supports nested dot paths)")
	return cmd
}

func newFeatureDisableCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "disable <pkg-dir> <feature>",
		Short: "Disable a package feature while preserving its configured parameters",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkgDir := args[0]
			featureName := args[1]
			return toggleFeature(cmd.OutOrStdout(), pkgDir, featureName, false, nil)
		},
	}
	return cmd
}

func toggleFeature(out io.Writer, pkgDir, featureName string, enable bool, paramFlags []string) error {
	pkg, err := pkgmodel.LoadPackage(pkgDir)
	if err != nil {
		return err
	}

	cfgNode, cfg, err := findApplyFeature(pkg.Resources, featureName)
	if err != nil {
		return err
	}
	cfgRelPath := pkgmodel.PathAnnotation(cfgNode)
	if cfgRelPath == "" {
		cfgRelPath = fmt.Sprintf("config/%s.yaml", cfg.Metadata.Name)
	}

	def, err := applyfeature.FindFeatureDefinition(pkg.Resources, cfg.Spec.DefinitionRef, cfg.Metadata.Name)
	if err != nil {
		return err
	}

	if cfg.Spec.Params == nil {
		cfg.Spec.Params = map[string]any{}
	}

	for _, assignment := range paramFlags {
		key, rawVal, ok := strings.Cut(assignment, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf("cli: invalid --param %q (expected key=value)", assignment)
		}
		propSchema := lookupSchemaProp(def.Spec.Schema.OpenAPIV3Schema, key)
		typedVal, err := coerceParamValue(rawVal, propSchema)
		if err != nil {
			return fmt.Errorf("parsing --param %q: %w", assignment, err)
		}
		if err := setNestedMapPath(cfg.Spec.Params, key, typedVal); err != nil {
			return fmt.Errorf("setting --param %q: %w", assignment, err)
		}
	}

	cfg.Spec.Enabled = enable

	if enable {
		ref := &yaml.ResourceIdentifier{
			TypeMeta: yaml.TypeMeta{
				APIVersion: cfg.APIVersion,
				Kind:       cfg.Kind,
			},
			NameMeta: yaml.NameMeta{
				Name:      cfg.Metadata.Name,
				Namespace: cfg.Metadata.Namespace,
			},
		}
		file := &framework.File{Path: cfgRelPath}
		_, valResults := applyfeature.ValidateParams(def.Spec.Schema.OpenAPIV3Schema, cfg.Spec.Params, ref, file)
		if len(valResults) > 0 {
			return &pipeline.ValidationError{Results: valResults}
		}
	}

	raw, err := sigsyaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", cfgRelPath, err)
	}

	absPath := filepath.Join(pkgDir, filepath.FromSlash(cfgRelPath))
	if err := os.WriteFile(absPath, raw, 0o644); err != nil {
		return fmt.Errorf("writing %q: %w", absPath, err)
	}

	verb := "Disabled"
	if enable {
		verb = "Enabled"
	}
	_, _ = fmt.Fprintf(out, "%s feature %q (%s)\n", verb, cfg.Metadata.Name, cfgRelPath)
	return nil
}

func collectFeatureSummaries(pkg *pkgmodel.Package) []featureSummary {
	summaries := []featureSummary{}
	for _, node := range pkg.Resources {
		if node == nil || node.GetKind() != fnv1alpha1.KindApplyFeature {
			continue
		}
		cfg, err := applyfeature.ParseApplyFeature(node)
		if err != nil {
			continue
		}
		s := featureSummary{
			Name:          cfg.Metadata.Name,
			Enabled:       cfg.Spec.Enabled,
			ConfigPath:    pkgmodel.PathAnnotation(node),
			DefinitionRef: cfg.Spec.DefinitionRef,
			Params:        cfg.Spec.Params,
		}
		if def, err := applyfeature.FindFeatureDefinition(pkg.Resources, cfg.Spec.DefinitionRef, cfg.Metadata.Name); err == nil {
			s.Description = def.Spec.Description
			s.Required = collectRequiredPaths(def.Spec.Schema.OpenAPIV3Schema, "")
			schemaCopy := def.Spec.Schema.OpenAPIV3Schema
			s.Schema = &schemaCopy
		}
		summaries = append(summaries, s)
	}
	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].Name < summaries[j].Name
	})
	return summaries
}

func collectRequiredPaths(schema fnv1alpha1.JSONSchemaProps, prefix string) []string {
	var out []string
	for _, req := range schema.Required {
		p := req
		if prefix != "" {
			p = prefix + "." + req
		}
		out = append(out, p)
	}
	propNames := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		propNames = append(propNames, k)
	}
	sort.Strings(propNames)
	for _, k := range propNames {
		childPrefix := k
		if prefix != "" {
			childPrefix = prefix + "." + k
		}
		out = append(out, collectRequiredPaths(schema.Properties[k], childPrefix)...)
	}
	sort.Strings(out)
	return out
}

func writeFeatureList(w io.Writer, summaries []featureSummary, format string) error {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(summaries)
	case "yaml":
		raw, err := sigsyaml.Marshal(summaries)
		if err != nil {
			return fmt.Errorf("marshaling features: %w", err)
		}
		_, err = w.Write(raw)
		return err
	case "", "text":
		if len(summaries) == 0 {
			_, err := fmt.Fprintln(w, "No features found in package.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "FEATURE\tENABLED\tREQUIRED\tDESCRIPTION")
		for _, s := range summaries {
			req := "-"
			if len(s.Required) > 0 {
				req = strings.Join(s.Required, ",")
			}
			_, _ = fmt.Fprintf(tw, "%s\t%t\t%s\t%s\n", s.Name, s.Enabled, req, s.Description)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("cli: unsupported --output format %q (expected text, yaml, or json)", format)
	}
}

func findApplyFeature(nodes []*yaml.RNode, featureName string) (*yaml.RNode, *fnv1alpha1.ApplyFeature, error) {
	wantPath := pkgmodel.NormalizePackagePath("config/" + featureName + ".yaml")
	for _, node := range nodes {
		if node == nil || node.GetKind() != fnv1alpha1.KindApplyFeature {
			continue
		}
		if node.GetName() == featureName || pkgmodel.PathAnnotation(node) == wantPath {
			cfg, err := applyfeature.ParseApplyFeature(node)
			if err != nil {
				return nil, nil, err
			}
			return node, cfg, nil
		}
	}
	return nil, nil, fmt.Errorf("cli: feature %q not found in package", featureName)
}

func lookupSchemaProp(root fnv1alpha1.JSONSchemaProps, dottedPath string) *fnv1alpha1.JSONSchemaProps {
	curr := root
	parts := strings.Split(dottedPath, ".")
	for _, part := range parts {
		if curr.Properties == nil {
			return nil
		}
		next, ok := curr.Properties[part]
		if !ok {
			return nil
		}
		curr = next
	}
	return &curr
}

func coerceParamValue(raw string, prop *fnv1alpha1.JSONSchemaProps) (any, error) {
	if prop == nil || prop.Type == "" {
		return raw, nil
	}
	switch prop.Type {
	case "string":
		return raw, nil
	case "boolean":
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("expected boolean, got %q", raw)
		}
		return b, nil
	case "integer":
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", raw)
		}
		return v, nil
	case "number":
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return nil, fmt.Errorf("expected number, got %q", raw)
		}
		return v, nil
	case "array":
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return []any{}, nil
		}
		if strings.HasPrefix(trimmed, "[") {
			var parsed []any
			if err := sigsyaml.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return nil, fmt.Errorf("expected array, got %q: %w", raw, err)
			}
			return parsed, nil
		}
		parts := strings.Split(trimmed, ",")
		out := make([]any, 0, len(parts))
		for _, p := range parts {
			item := strings.TrimSpace(p)
			if prop.Items != nil {
				typedItem, err := coerceParamValue(item, prop.Items)
				if err != nil {
					return nil, err
				}
				out = append(out, typedItem)
			} else {
				out = append(out, item)
			}
		}
		return out, nil
	case "object":
		var parsed map[string]any
		if err := sigsyaml.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, fmt.Errorf("expected object, got %q: %w", raw, err)
		}
		if parsed == nil {
			parsed = map[string]any{}
		}
		return parsed, nil
	default:
		return raw, nil
	}
}

func setNestedMapPath(m map[string]any, dottedPath string, val any) error {
	parts := strings.Split(dottedPath, ".")
	curr := m
	for i := 0; i < len(parts)-1; i++ {
		key := parts[i]
		next, exists := curr[key]
		if !exists || next == nil {
			sub := map[string]any{}
			curr[key] = sub
			curr = sub
			continue
		}
		sub, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("path segment %q is not an object", key)
		}
		curr = sub
	}
	curr[parts[len(parts)-1]] = val
	return nil
}
