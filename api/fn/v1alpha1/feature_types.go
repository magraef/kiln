// Package v1alpha1 defines KRM functionConfig and FeatureDefinition schemas for Kiln Kpt functions.
package v1alpha1

import kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"

const (
	// APIVersion is the KRM API group/version for Kiln Kpt function configs.
	APIVersion = "fn.kiln.dev/v1alpha1"

	// KindApplyFeature is the user-facing functionConfig kind referenced by Kptfile mutators.
	KindApplyFeature = "ApplyFeature"

	// KindFeatureDefinition is the importer-generated KRM blueprint kind describing a package feature.
	KindFeatureDefinition = "FeatureDefinition"

	// ImageApplyFeature is the canonical OCI image URI for the apply-feature KRM mutator.
	ImageApplyFeature = "ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0"

	// ImagePodChecksum is the canonical OCI image URI for the pod rollout checksum KRM mutator.
	ImagePodChecksum = "ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0"

	// ImageValidateFeatures is the canonical OCI image URI for the feature schema validator.
	ImageValidateFeatures = "ghcr.io/magraef/kiln-fn/validate-features:v0.1.0"
)

// ApplyFeature is the KRM functionConfig consumed by the apply-feature Kpt mutator.
type ApplyFeature struct {
	kilnv1alpha1.TypeMeta `json:",inline"`
	Metadata              kilnv1alpha1.ObjectMeta `json:"metadata"`
	Spec                  ApplyFeatureSpec        `json:"spec"`
}

// ApplyFeatureSpec configures whether a package feature is enabled and provides its parameter values.
type ApplyFeatureSpec struct {
	DefinitionRef string         `json:"definitionRef"`
	Enabled       bool           `json:"enabled"`
	Params        map[string]any `json:"params,omitempty"`
}

// FeatureDefinition is an importer-generated local-config KRM blueprint encoding parameter schemas,
// conditional resource templates, and reversible field mutations.
type FeatureDefinition struct {
	kilnv1alpha1.TypeMeta `json:",inline"`
	Metadata              kilnv1alpha1.ObjectMeta `json:"metadata"`
	Spec                  FeatureDefinitionSpec   `json:"spec"`
}

// FeatureDefinitionSpec holds the full declarative specification of a generated feature function.
type FeatureDefinitionSpec struct {
	Description string             `json:"description,omitempty"`
	Schema      FeatureSchema      `json:"schema"`
	Resources   []ResourceTemplate `json:"resources,omitempty"`
	Mutations   []FieldMutation    `json:"mutations,omitempty"`
}

// FeatureSchema wraps an OpenAPI v3 parameter schema with optional CEL validation rules.
type FeatureSchema struct {
	OpenAPIV3Schema JSONSchemaProps `json:"openAPIV3Schema"`
}

// JSONSchemaProps describes an OpenAPI v3 / Kubernetes structural schema node with CEL validations.
type JSONSchemaProps struct {
	Type                   string                     `json:"type"`
	Nullable               bool                       `json:"nullable,omitempty"`
	Format                 string                     `json:"format,omitempty"`
	Pattern                string                     `json:"pattern,omitempty"`
	Description            string                     `json:"description,omitempty"`
	Default                any                        `json:"default,omitempty"`
	Enum                   []any                      `json:"enum,omitempty"`
	Required               []string                   `json:"required,omitempty"`
	Properties             map[string]JSONSchemaProps `json:"properties,omitempty"`
	AdditionalProperties   *JSONSchemaProps           `json:"additionalProperties,omitempty"`
	Items                  *JSONSchemaProps           `json:"items,omitempty"`
	XKubernetesValidations []CELValidationRule        `json:"x-kubernetes-validations,omitempty"`
}

// CELValidationRule defines a Kubernetes-compatible CEL validation expression and message.
type CELValidationRule struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// ResourceTemplate defines a parameterized KRM resource synthesized when a feature is enabled.
type ResourceTemplate struct {
	When     string          `json:"when,omitempty"`
	ForEach  string          `json:"forEach,omitempty"`
	Template map[string]any  `json:"template"`
	Patches  []TemplatePatch `json:"patches,omitempty"`
}

// TemplatePatch applies a conditional field mutation to a synthesized ResourceTemplate.
type TemplatePatch struct {
	When    string `json:"when,omitempty"`
	ForEach string `json:"forEach,omitempty"`
	Op      string `json:"op"`
	Path    string `json:"path"`
	Value   any    `json:"value,omitempty"`
}

// FieldMutation describes a reversible mutation applied to a baseline resource in resources/.
type FieldMutation struct {
	Target       TargetSelector `json:"target"`
	When         string         `json:"when,omitempty"`
	ForEach      string         `json:"forEach,omitempty"`
	Op           string         `json:"op"`
	Path         string         `json:"path"`
	Value        any            `json:"value,omitempty"`
	DefaultValue any            `json:"defaultValue,omitempty"`
}

// TargetSelector identifies a KRM resource in ResourceList.items.
type TargetSelector struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}
