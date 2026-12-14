// Package v1alpha1 defines core Kiln KRM metadata and provenance lock schemas.
package v1alpha1

const (
	// APIVersion is the group/version for core Kiln KRM resources.
	APIVersion = "kiln.dev/v1alpha1"

	// KindImportLock is the KRM kind for import-lock.yaml files.
	KindImportLock = "ImportLock"

	// AnnotationLocalConfig marks a KRM resource as package-local configuration
	// per the Kpt v1 specification so it is never applied to a cluster.
	AnnotationLocalConfig = "config.kubernetes.io/local-config"

	// AnnotationFeature marks synthesized KRM resources owned by a generated feature.
	AnnotationFeature = "kiln.dev/feature"

	// AnnotationApplyWave orders resource application during Server-Side Apply.
	AnnotationApplyWave = "kiln.dev/apply-wave"

	// AnnotationReplaceImmutable instructs the SSA engine to recreate immutable resources (such as Jobs).
	AnnotationReplaceImmutable = "kiln.dev/replace-immutable"

	// AnnotationChecksumTargets records ConfigMap/Secret names whose content hashes drive pod rollouts.
	AnnotationChecksumTargets = "kiln.dev/checksum-targets"

	// LabelManagedBy identifies Kubernetes resources applied by Kiln.
	LabelManagedBy = "kiln.dev/managed-by"

	// LabelInventory marks ConfigMaps used to store CLI/CI package inventories.
	LabelInventory = "kiln.dev/inventory"

	// AnnotationOwner identifies the owning PackageDeployment or CLI inventory (`<namespace>/<name>`).
	AnnotationOwner = "kiln.dev/owner"

	// AnnotationPrune controls pruning behavior on a resource (set to "disabled" to opt out of pruning).
	AnnotationPrune = "kiln.dev/prune"

	// AnnotationSpecHash records the desired spec hash for replace-immutable resources such as Jobs.
	AnnotationSpecHash = "kiln.dev/spec-hash"
)

// TypeMeta describes the API version and kind of a KRM resource.
type TypeMeta struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
}

// ObjectMeta holds standard KRM object metadata.
type ObjectMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ImportLock records complete upstream provenance and integrity hashes for deterministic updates.
type ImportLock struct {
	TypeMeta      `json:",inline"`
	Metadata      ObjectMeta    `json:"metadata"`
	Upstream      Upstream      `json:"upstream"`
	RenderOptions RenderOptions `json:"renderOptions"`
	Integrity     LockIntegrity `json:"integrity"`
}

// Upstream identifies the external source from which a Kpt package was imported.
type Upstream struct {
	Type      string   `json:"type"`
	Repo      string   `json:"repo,omitempty"`
	Chart     string   `json:"chart,omitempty"`
	Version   string   `json:"version,omitempty"`
	Digest    string   `json:"digest"`
	OCIRef    string   `json:"ociRef,omitempty"`
	Source    string   `json:"source,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	Subpath   string   `json:"subpath,omitempty"`
	Ref       string   `json:"ref,omitempty"`
	Revision  string   `json:"revision,omitempty"`
	BuildDeps bool     `json:"buildDeps,omitempty"`
}

// RenderOptions stores the deterministic rendering inputs replayed on `kiln import update`.
type RenderOptions struct {
	ReleaseName          string                 `json:"releaseName,omitempty"`
	Namespace            string                 `json:"namespace,omitempty"`
	CreateNamespace      bool                   `json:"createNamespace,omitempty"`
	KubeVersion          string                 `json:"kubeVersion,omitempty"`
	APIVersions          []string               `json:"apiVersions,omitempty"`
	IncludeCRDs          bool                   `json:"includeCRDs,omitempty"`
	CRDsAsFeature        bool                   `json:"crdsAsFeature,omitempty"`
	IncludeTests         bool                   `json:"includeTests,omitempty"`
	HookPolicy           string                 `json:"hookPolicy,omitempty"`
	BaseValues           map[string]any         `json:"baseValues,omitempty"`
	BaseValuesFiles      []string               `json:"baseValuesFiles,omitempty"`
	FeatureSpecs         map[string]FeatureSpec `json:"featureSpecs,omitempty"`
	ParamSpecs           map[string]ParamSpec   `json:"paramSpecs,omitempty"`
	ExtractReleaseName   bool                   `json:"extractReleaseName,omitempty"`
	LoadRestrictor       string                 `json:"loadRestrictor,omitempty"`
	EnableHelm           bool                   `json:"enableHelm,omitempty"`
	Recursive            bool                   `json:"recursive,omitempty"`
	KeepOriginAnnotation bool                   `json:"keepOriginAnnotation,omitempty"`
}

// FeatureSpec records how an extracted Helm capability maps to `.Values` during differential rendering.
type FeatureSpec struct {
	Description   string               `json:"description,omitempty"`
	DefaultEnable bool                 `json:"default,omitempty"`
	APIVersions   []string             `json:"apiVersions,omitempty"`
	EnableValues  map[string]any       `json:"enableValues,omitempty"`
	DisableValues map[string]any       `json:"disableValues,omitempty"`
	Params        map[string]ParamSpec `json:"params,omitempty"`
}

// ParamSpec binds a KRM parameter name on ApplyFeature to a Helm `.Values` path.
type ParamSpec struct {
	HelmPath    string   `json:"helmPath,omitempty"`
	Type        string   `json:"type"`
	ItemType    string   `json:"itemType,omitempty"`
	Nullable    bool     `json:"nullable,omitempty"`
	Format      string   `json:"format,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
	Description string   `json:"description,omitempty"`
	Default     any      `json:"default,omitempty"`
	Enum        []any    `json:"enum,omitempty"`
	Required    bool     `json:"required,omitempty"`
	RequiredMsg string   `json:"requiredMessage,omitempty"`
	TogglePath  string   `json:"togglePath,omitempty"`
	DependsOn   []string `json:"dependsOn,omitempty"`
}

// LockIntegrity records cryptographic checksums and ownership metadata over importer-managed package files.
type LockIntegrity struct {
	ManagedTreeHash string   `json:"managedTreeHash"`
	ManagedPaths    []string `json:"managedPaths"`
	ManagedFiles    []string `json:"managedFiles,omitempty"`
	ManagedMutators []string `json:"managedMutators,omitempty"`
}
