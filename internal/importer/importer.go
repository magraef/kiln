// Package importer defines shared result and diagnostic types for Kiln package import adapters.
package importer

// Severity classifies the importance of an import diagnostic.
type Severity int

const (
	// SeverityUnknown is the zero-value sentinel for uninitialized severities.
	SeverityUnknown Severity = iota
	// SeverityInfo indicates an informational import event.
	SeverityInfo
	// SeverityWarning indicates a non-fatal condition requiring author attention.
	SeverityWarning
	// SeverityError indicates a fatal validation or import failure.
	SeverityError
)

// String returns the lowercase KRM-compatible severity string.
func (s Severity) String() string {
	switch s {
	case SeverityInfo:
		return "info"
	case SeverityWarning:
		return "warning"
	case SeverityError:
		return "error"
	default:
		return "unknown"
	}
}

// Diagnostic represents a structured message emitted during package import or update.
type Diagnostic struct {
	Severity  Severity `json:"severity"`
	Resource  string   `json:"resource,omitempty"`
	FieldPath string   `json:"fieldPath,omitempty"`
	Message   string   `json:"message"`
}

// Result summarizes a completed package import or upstream update operation.
type Result struct {
	PackageDir         string       `json:"packageDir"`
	PackageName        string       `json:"packageName"`
	SourceType         string       `json:"sourceType,omitempty"`
	SourceRef          string       `json:"sourceRef,omitempty"`
	ChartName          string       `json:"chartName,omitempty"`
	ChartVersion       string       `json:"chartVersion,omitempty"`
	Digest             string       `json:"digest"`
	ResourceCount      int          `json:"resourceCount"`
	FeatureNames       []string     `json:"featureNames"`
	HasChecksumMutator bool         `json:"hasChecksumMutator"`
	ManagedPaths       []string     `json:"managedPaths"`
	ManagedTreeHash    string       `json:"managedTreeHash"`
	IsDryRun           bool         `json:"isDryRun,omitempty"`
	Diagnostics        []Diagnostic `json:"diagnostics"`
}
