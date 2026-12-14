// Package components contains reusable templ UI components for the Kiln controller dashboard.
package components

// NavState carries shared header metadata rendered across all UI pages.
type NavState struct {
	ActiveTab       string
	Version         string
	CSSVersion      string
	DeploymentCount int
	SourceCount     int
	IsReadOnly      bool
}

// DeploymentFilter holds active query filter state for the deployments overview.
type DeploymentFilter struct {
	Query      string
	Namespace  string
	Status     string
	Namespaces []string
}

// DeploymentSummary aggregates status totals for the overview metric strip.
type DeploymentSummary struct {
	Total     int
	Synced    int
	OutOfSync int
	Syncing   int
	Failed    int
	Suspended int
}

// DependencyRef represents a PackageDeployment dependency and its current status.
type DependencyRef struct {
	Name      string
	Namespace string
	Status    string
	Href      string
}

// DeploymentCard holds display fields for a single application card on the overview page.
type DeploymentCard struct {
	Name             string
	Namespace        string
	Status           string
	StatusReason     string
	StatusMessage    string
	IsOutOfSync      bool
	OutOfSyncMessage string
	SourceType       string
	SourceSummary    string
	Revision         string
	ResourceCount    int
	WaveCount        int
	LastReconcile    string
	IsSuspended      bool
	IsPinned         bool
	PinnedRevision   string
	DependsOn        []DependencyRef
	Href             string
}

// DeploymentsView is the view model for the deployments overview page and partial.
type DeploymentsView struct {
	Nav     NavState
	Filter  DeploymentFilter
	Summary DeploymentSummary
	Cards   []DeploymentCard
}

// ConditionRow represents a Kubernetes status condition row.
type ConditionRow struct {
	Type           string
	Status         string
	Reason         string
	Message        string
	LastTransition string
}

// OverrideRow represents a formatted ConfigOverride entry.
type OverrideRow struct {
	APIVersion string
	Kind       string
	Name       string
	Namespace  string
	PatchYAML  string
}

// EventRow represents a formatted Kubernetes Event row.
type EventRow struct {
	Object    string
	Type      string
	Reason    string
	Message   string
	Count     int32
	LastSeen  string
	Component string
}

// RolloutHistoryRow represents a single successful historical rollout shown in the History tab.
type RolloutHistoryRow struct {
	Index         int
	Revision      string
	ShortRevision string
	Digest        string
	DigestShort   string
	Message       string
	Author        string
	DeployedAt    string
	IsCurrent     bool
	RollbackURL   string
}

// ResourceCardData holds live health and identity for a single deployed inventory resource.
type ResourceCardData struct {
	Group         string
	Version       string
	Kind          string
	Namespace     string
	Name          string
	Wave          int
	Health        string
	HealthMessage string
	IsSecret      bool
	InspectURL    string
}

// WaveColumn groups deployed resources belonging to a single apply wave.
type WaveColumn struct {
	Wave      int
	Label     string
	Resources []ResourceCardData
}

// PodSummary describes a Pod backing a workload resource for log and status inspection.
type PodSummary struct {
	Name       string
	Phase      string
	StateLabel string
	Ready      string
	Restarts   int32
	IsHealthy  bool
	Containers []string
}

// ResourceLogsData holds pod/container log selection state and rendered log text.
type ResourceLogsData struct {
	LogsURL           string
	Pods              []PodSummary
	SelectedPod       string
	SelectedContainer string
	Containers        []string
	TailLines         int64
	IsPrevious        bool
	Logs              string
	Error             string
}

// ResourceInspectorData holds the live YAML, conditions, events, and optional logs for the inspector drawer.
type ResourceInspectorData struct {
	Kind         string
	APIVersion   string
	Namespace    string
	Name         string
	Health       string
	Message      string
	IsSecret     bool
	ActiveTab    string
	SupportsLogs bool
	YAMLTabURL   string
	EventsTabURL string
	LogsTabURL   string
	YAML         string
	Conditions   []ConditionRow
	Events       []EventRow
	Pods         []PodSummary
	Logs         *ResourceLogsData
	Error        string
}

// DiffLine represents a single formatted line in a unified diff block.
type DiffLine struct {
	Class string
	Text  string
}

// DiffEntryView represents a single changed resource in a live SSA dry-run diff.
type DiffEntryView struct {
	Kind      string
	Namespace string
	Name      string
	Action    string
	Lines     []DiffLine
}

// DiffView holds the result of an on-demand live SSA dry-run diff.
type DiffView struct {
	CreatedCount   int
	UpdatedCount   int
	PrunedCount    int
	UnchangedCount int
	Entries        []DiffEntryView
	Error          string
}

// DeploymentDetail holds full metadata for a PackageDeployment detail page.
type DeploymentDetail struct {
	Nav               NavState
	Name              string
	Namespace         string
	Status            string
	StatusReason      string
	StatusMessage     string
	IsOutOfSync       bool
	OutOfSyncMessage  string
	SourceName        string
	SourceNS          string
	SourceType        string
	SourceURL         string
	SourceRefLabel    string
	SourcePullURL     string
	CanPullSource     bool
	IsSourceSuspended bool
	GitCommitShort    string
	GitCommitFull     string
	GitCommitMessage  string
	GitCommitAuthor   string
	Path              string
	TargetNS          string
	Interval          string
	Revision          string
	LastReconcile     string
	IsSuspended       bool
	IsPinned          bool
	PinnedRevision    string
	Prune             bool
	Wait              bool
	Force             bool
	ResourceCount     int
	OverrideCount     int
	HistoryCount      int
	ActiveTab         string
	DependsOn         []DependencyRef
	Conditions        []ConditionRow
	Overrides         []OverrideRow
	History           []RolloutHistoryRow
	Waves             []WaveColumn
	Events            []EventRow
	Diff              *DiffView
	SSEEventName      string
	SyncURL           string
	SuspendURL        string
	ResumeURL         string
}

// SourceCardData holds display fields for a single PackageSource row.
type SourceCardData struct {
	Name            string
	Namespace       string
	SourceType      string
	URL             string
	RefLabel        string
	Revision        string
	CommitShort     string
	CommitFull      string
	CommitMessage   string
	CommitAuthor    string
	DigestShort     string
	ArtifactSize    string
	LastUpdate      string
	Interval        string
	Status          string
	StatusReason    string
	StatusMessage   string
	IsSuspended     bool
	DeploymentCount int
	SyncURL         string
	SuspendURL      string
}

// FunctionSourceCard holds display fields for a single FunctionSource row.
type FunctionSourceCard struct {
	Name            string
	Namespace       string
	Registry        string
	SecretPolicy    string
	IsRequireDigest bool
	IsInsecure      bool
	IsGlobal        bool
	SecretRefLabel  string
	Status          string
	IsSuspended     bool
	SuspendURL      string
}

// SourcesView is the view model for the sources page and partial.
type SourcesView struct {
	Nav             NavState
	Query           string
	KindFilter      string
	Sources         []SourceCardData
	FunctionSources []FunctionSourceCard
}

// ToastData configures a transient feedback toast swapped out-of-band via HTMX.
type ToastData struct {
	Variant string
	Message string
}
