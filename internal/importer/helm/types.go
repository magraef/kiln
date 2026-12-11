// Package helm implements the client-only Helm-to-Kpt package and KRM function generator adapter.
package helm

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// DefaultKubeVersion is the default target Kubernetes version pinned during client-only Helm renders.
	DefaultKubeVersion = "v1.32.0"

	// LockFileName is the filename of the local-config ImportLock KRM manifest.
	LockFileName = "import-lock.yaml"
)

var (
	// ErrManagedTreeModified is returned on update when importer-managed files were edited manually.
	ErrManagedTreeModified = errors.New("helm: managed package files were modified outside importer")

	// ErrMissingImportLock is returned when `kiln import update` targets a directory without import-lock.yaml.
	ErrMissingImportLock = errors.New("helm: import-lock.yaml not found in package directory")

	// ErrHookPolicyFailed is returned when HookPolicyFail encounters a Helm lifecycle hook.
	ErrHookPolicyFailed = errors.New("helm: chart contains helm hooks disallowed by hook policy")

	// ErrNonDeterministicChart is returned when NonDetPolicyError detects non-deterministic template output.
	ErrNonDeterministicChart = errors.New("helm: chart produced non-deterministic output across renders")

	// ErrMissingDependencies is returned when an unpacked chart directory has unvendored dependencies.
	ErrMissingDependencies = errors.New("helm: chart has unbuilt dependencies in Chart.yaml")
)

// SourceType identifies how an upstream Helm chart is fetched.
type SourceType int

const (
	// SourceUnknown is the zero-value sentinel for uninitialized chart sources.
	SourceUnknown SourceType = iota
	// SourceRepo fetches a packaged chart from an HTTP(S) Helm chart repository index.yaml.
	SourceRepo
	// SourceOCI pulls a packaged chart from an OCI-compliant registry (`oci://...`).
	SourceOCI
	// SourceArchive loads a local `.tgz` or `.tar.gz` chart archive.
	SourceArchive
	// SourceDir loads an unpacked local chart directory.
	SourceDir
)

// String returns the canonical lockfile identifier for the source type.
func (s SourceType) String() string {
	switch s {
	case SourceRepo:
		return "helm"
	case SourceOCI:
		return "oci"
	case SourceArchive:
		return "archive"
	case SourceDir:
		return "directory"
	default:
		return "unknown"
	}
}

// HookPolicy controls how `helm.sh/hook` resources are processed during KRM normalization.
type HookPolicy int

const (
	// HookPolicyUnknown is the zero-value sentinel; defaults to HookPolicyTranslate.
	HookPolicyUnknown HookPolicy = iota
	// HookPolicyTranslate maps pre/post install/upgrade hooks to `kiln.dev/apply-wave` annotations and drops tests.
	HookPolicyTranslate
	// HookPolicyStrip removes `helm.sh/hook*` annotations and drops test hooks without adding apply waves.
	HookPolicyStrip
	// HookPolicyFail aborts the import if any non-test lifecycle hook is encountered.
	HookPolicyFail
)

// ParseHookPolicy parses a CLI/lockfile string into a HookPolicy.
func ParseHookPolicy(raw string) (HookPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "translate":
		return HookPolicyTranslate, nil
	case "strip":
		return HookPolicyStrip, nil
	case "fail":
		return HookPolicyFail, nil
	default:
		return HookPolicyUnknown, fmt.Errorf("helm: unsupported hook policy %q", raw)
	}
}

// String returns the canonical string representation of a HookPolicy.
func (p HookPolicy) String() string {
	switch p {
	case HookPolicyStrip:
		return "strip"
	case HookPolicyFail:
		return "fail"
	case HookPolicyTranslate, HookPolicyUnknown:
		return "translate"
	default:
		return "translate"
	}
}

// NonDetPolicy controls behavior when double-render verification detects non-deterministic templates.
type NonDetPolicy int

const (
	// NonDetPolicyUnknown is the zero-value sentinel; defaults to NonDetPolicyWarn.
	NonDetPolicyUnknown NonDetPolicy = iota
	// NonDetPolicyWarn emits a warning diagnostic identifying the non-deterministic resource and field.
	NonDetPolicyWarn
	// NonDetPolicyError aborts the import with ErrNonDeterministicChart.
	NonDetPolicyError
	// NonDetPolicyIgnore suppresses non-determinism checks.
	NonDetPolicyIgnore
)

// ParseNonDetPolicy parses a CLI flag value into a NonDetPolicy.
func ParseNonDetPolicy(raw string) (NonDetPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "warn":
		return NonDetPolicyWarn, nil
	case "error":
		return NonDetPolicyError, nil
	case "ignore":
		return NonDetPolicyIgnore, nil
	default:
		return NonDetPolicyUnknown, fmt.Errorf("helm: unsupported non-determinism policy %q", raw)
	}
}

// ChartSource specifies where to locate an upstream Helm chart.
type ChartSource struct {
	Repo              string
	Chart             string
	Version           string
	BuildDependencies bool
}

// FeatureInput describes a feature requested for extraction into a KRM FeatureDefinition.
type FeatureInput struct {
	Name             string
	Description      string
	DefaultEnable    *bool
	APIVersions      []string
	EnableValues     map[string]any
	DisableValues    map[string]any
	Params           map[string]ParamInput
	IsAutoDiscovered bool
}

// ParamInput allows callers to explicitly declare or override a feature parameter binding.
type ParamInput struct {
	HelmPath    string
	Type        string
	Format      string
	Description string
	Default     any
	Required    *bool
}

// Spec configures a `kiln import helm` operation.
type Spec struct {
	Source               ChartSource
	OutputDir            string
	PackageName          string
	ReleaseName          string
	Namespace            string
	CreateNamespace      bool
	KubeVersion          string
	APIVersions          []string
	SkipCRDs             bool
	CRDsAsFeature        bool
	IncludeTests         bool
	HookPolicy           HookPolicy
	NonDetPolicy         NonDetPolicy
	BaseValues           map[string]any
	ValuesFiles          []string
	Features             map[string]FeatureInput
	Params               map[string]ParamInput
	ExtractReleaseName   bool
	AutoExtractFeatures  bool
	IsStrict             bool
	KeepOriginAnnotation bool
}

// UpdateSpec configures a `kiln import update` operation against an existing package directory.
type UpdateSpec struct {
	PackageDir   string
	Version      string
	NonDetPolicy NonDetPolicy
	IsDryRun     bool
	IsForce      bool
}

// InspectSpec configures a pre-import `kiln import inspect helm` discovery run.
type InspectSpec struct {
	Source      ChartSource
	KubeVersion string
	Namespace   string
}

// InspectionReport summarizes CRDs, hooks, template hazards, and candidate features in a Helm chart.
type InspectionReport struct {
	ChartName         string             `json:"chartName"`
	ChartVersion      string             `json:"chartVersion"`
	AppVersion        string             `json:"appVersion,omitempty"`
	Description       string             `json:"description,omitempty"`
	Digest            string             `json:"digest"`
	CRDs              []CRDInfo          `json:"crds"`
	Hooks             []HookInfo         `json:"hooks"`
	LookupTemplates   []string           `json:"lookupTemplates"`
	HasChecksumIdiom  bool               `json:"hasChecksumIdiom"`
	NonDeterministic  []string           `json:"nonDeterministic"`
	CandidateFeatures []CandidateFeature `json:"candidateFeatures"`
}

// CRDInfo describes a CustomResourceDefinition discovered in a chart.
type CRDInfo struct {
	Name   string `json:"name"`
	Origin string `json:"origin"` // "crds/" or "templates/"
}

// HookInfo describes a Helm hook resource discovered during chart inspection.
type HookInfo struct {
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	Events       []string `json:"events"`
	DeletePolicy string   `json:"deletePolicy,omitempty"`
}

// CandidateFeature represents a boolean toggle group discovered in values.yaml / values.schema.json.
type CandidateFeature struct {
	Name           string           `json:"name"`
	ToggleHelmPath string           `json:"toggleHelmPath"`
	DefaultEnabled bool             `json:"defaultEnabled"`
	Description    string           `json:"description,omitempty"`
	Params         []CandidateParam `json:"params"`
}

// CandidateParam describes a sibling parameter discovered alongside a CandidateFeature toggle.
type CandidateParam struct {
	Name        string `json:"name"`
	HelmPath    string `json:"helmPath"`
	Type        string `json:"type"`
	Format      string `json:"format,omitempty"`
	Default     any    `json:"default,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// ResourceKey uniquely identifies a Kubernetes resource within a rendered package.
type ResourceKey struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
}

// String returns a human-readable identifier for diagnostics and deterministic sorting.
func (k ResourceKey) String() string {
	var b strings.Builder
	if k.Group != "" {
		b.WriteString(k.Group)
		b.WriteByte('/')
	}
	b.WriteString(k.Kind)
	b.WriteByte('/')
	if k.Namespace != "" {
		b.WriteString(k.Namespace)
		b.WriteByte('/')
	}
	b.WriteString(k.Name)
	return b.String()
}

// ModifiedTreeError lists specific files inside managedPaths that diverged from managedTreeHash.
type ModifiedTreeError struct {
	Modified []string
}

// Error implements the error interface.
func (e *ModifiedTreeError) Error() string {
	return fmt.Sprintf(
		"%s: %s (place custom resources in extra/ or secrets/, or pass --force to overwrite)",
		ErrManagedTreeModified.Error(),
		strings.Join(e.Modified, ", "),
	)
}

// Unwrap allows errors.Is(err, ErrManagedTreeModified) to succeed.
func (e *ModifiedTreeError) Unwrap() error {
	return ErrManagedTreeModified
}
