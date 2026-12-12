package ui

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/ui/components"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sigsyaml "sigs.k8s.io/yaml"
)

func classifyDeploymentStatus(pd *kilnv1alpha1.PackageDeployment) (status, reason, message string) {
	if pd.Spec.Suspend {
		return "Suspended", "Suspended", "reconciliation is paused"
	}

	reconcilingCond := apimeta.FindStatusCondition(pd.Status.Conditions, kilnv1alpha1.ConditionReconciling)
	if reconcilingCond != nil && reconcilingCond.Status == metav1.ConditionTrue {
		return "Syncing", reconcilingCond.Reason, reconcilingCond.Message
	}

	if pd.Annotations != nil {
		reqAt := pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation]
		if reqAt != "" && reqAt != pd.Status.LastHandledReconcileAt {
			return "Syncing", "SyncRequested", "manual sync queued"
		}
	}

	readyCond := apimeta.FindStatusCondition(pd.Status.Conditions, kilnv1alpha1.ConditionReady)
	if readyCond != nil {
		if readyCond.Status == metav1.ConditionTrue {
			return "Ready", readyCond.Reason, readyCond.Message
		}
		return "Failed", readyCond.Reason, readyCond.Message
	}

	return "Syncing", "Initializing", "waiting for initial reconciliation"
}

func classifySourceStatus(src *kilnv1alpha1.PackageSource) (status, reason, message string) {
	if src.Spec.Suspend {
		return "Suspended", "Suspended", "polling is paused"
	}

	reconcilingCond := apimeta.FindStatusCondition(src.Status.Conditions, kilnv1alpha1.ConditionReconciling)
	if reconcilingCond != nil && reconcilingCond.Status == metav1.ConditionTrue {
		return "Syncing", reconcilingCond.Reason, reconcilingCond.Message
	}

	if src.Annotations != nil {
		reqAt := src.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation]
		if reqAt != "" && reqAt != src.Status.LastHandledReconcileAt {
			return "Syncing", "RefreshRequested", "source refresh queued"
		}
	}

	readyCond := apimeta.FindStatusCondition(src.Status.Conditions, kilnv1alpha1.ConditionReady)
	if readyCond != nil {
		if readyCond.Status == metav1.ConditionTrue {
			return "ArtifactReady", readyCond.Reason, readyCond.Message
		}
		return "Failed", readyCond.Reason, readyCond.Message
	}

	return "Syncing", "Initializing", "waiting for initial fetch"
}

func buildDeploymentsView(
	deployments []kilnv1alpha1.PackageDeployment,
	sources []kilnv1alpha1.PackageSource,
	filter components.DeploymentFilter,
	nav components.NavState,
	now time.Time,
) components.DeploymentsView {
	srcIndex := make(map[types.NamespacedName]kilnv1alpha1.PackageSource, len(sources))
	for _, src := range sources {
		srcIndex[types.NamespacedName{Namespace: src.Namespace, Name: src.Name}] = src
	}

	depStatusIndex := make(map[types.NamespacedName]string, len(deployments))
	nsSet := make(map[string]struct{}, len(deployments))
	summary := components.DeploymentSummary{Total: len(deployments)}

	for i := range deployments {
		pd := &deployments[i]
		nsSet[pd.Namespace] = struct{}{}
		st, _, _ := classifyDeploymentStatus(pd)
		depStatusIndex[types.NamespacedName{Namespace: pd.Namespace, Name: pd.Name}] = st
		switch st {
		case "Ready":
			summary.Ready++
		case "Syncing":
			summary.Syncing++
		case "Failed":
			summary.Failed++
		case "Suspended":
			summary.Suspended++
		}
	}

	namespaces := make([]string, 0, len(nsSet))
	for ns := range nsSet {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	filter.Namespaces = namespaces

	sortedDeps := make([]kilnv1alpha1.PackageDeployment, len(deployments))
	copy(sortedDeps, deployments)
	sort.Slice(sortedDeps, func(i, j int) bool {
		if sortedDeps[i].Namespace != sortedDeps[j].Namespace {
			return sortedDeps[i].Namespace < sortedDeps[j].Namespace
		}
		return sortedDeps[i].Name < sortedDeps[j].Name
	})

	queryLower := strings.ToLower(strings.TrimSpace(filter.Query))
	cards := make([]components.DeploymentCard, 0, len(sortedDeps))

	for i := range sortedDeps {
		pd := &sortedDeps[i]
		status, reason, msg := classifyDeploymentStatus(pd)

		if filter.Namespace != "" && pd.Namespace != filter.Namespace {
			continue
		}
		if filter.Status != "" && !strings.EqualFold(status, filter.Status) {
			continue
		}

		srcNS := effectiveNamespace(pd.Spec.SourceRef.Namespace, pd.Namespace)
		src, hasSrc := srcIndex[types.NamespacedName{Namespace: srcNS, Name: pd.Spec.SourceRef.Name}]
		sourceType, sourceSummary := formatSourceSummary(pd, src, hasSrc)

		if queryLower != "" {
			matchesName := strings.Contains(strings.ToLower(pd.Name), queryLower)
			matchesNS := strings.Contains(strings.ToLower(pd.Namespace), queryLower)
			matchesSrc := strings.Contains(strings.ToLower(sourceSummary), queryLower)
			if !matchesName && !matchesNS && !matchesSrc {
				continue
			}
		}

		deps := make([]components.DependencyRef, 0, len(pd.Spec.DependsOn))
		for _, dep := range pd.Spec.DependsOn {
			depNS := effectiveNamespace(dep.Namespace, pd.Namespace)
			depSt := depStatusIndex[types.NamespacedName{Namespace: depNS, Name: dep.Name}]
			if depSt == "" {
				depSt = "Missing"
			}
			deps = append(deps, components.DependencyRef{
				Name:      dep.Name,
				Namespace: depNS,
				Status:    depSt,
				Href:      deploymentDetailPath(depNS, dep.Name),
			})
		}

		lastReconcile := "Never synced"
		switch {
		case pd.Spec.Suspend:
			lastReconcile = "Paused"
		case status == "Syncing":
			lastReconcile = "Reconciling..."
		case pd.Status.LastReconcileTime != nil:
			lastReconcile = "Synced " + formatRelativeTime(pd.Status.LastReconcileTime.Time, now)
		}

		isPinned := pd.Spec.PinnedRevision != nil && strings.TrimSpace(pd.Spec.PinnedRevision.Revision) != ""
		pinnedRev := ""
		if isPinned {
			pinnedRev = shortRevision(pd.Spec.PinnedRevision.Revision)
		}

		cards = append(cards, components.DeploymentCard{
			Name:           pd.Name,
			Namespace:      pd.Namespace,
			Status:         status,
			StatusReason:   reason,
			StatusMessage:  msg,
			SourceType:     sourceType,
			SourceSummary:  sourceSummary,
			Revision:       shortRevision(pd.Status.LastAppliedRevision),
			ResourceCount:  len(pd.Status.Inventory),
			WaveCount:      countDistinctWaves(pd.Status.Inventory),
			LastReconcile:  lastReconcile,
			IsSuspended:    pd.Spec.Suspend,
			IsPinned:       isPinned,
			PinnedRevision: pinnedRev,
			DependsOn:      deps,
			Href:           deploymentDetailPath(pd.Namespace, pd.Name),
		})
	}

	return components.DeploymentsView{
		Nav:     nav,
		Filter:  filter,
		Summary: summary,
		Cards:   cards,
	}
}

func buildDeploymentDetailBase(
	pd *kilnv1alpha1.PackageDeployment,
	src *kilnv1alpha1.PackageSource,
	allDeps []kilnv1alpha1.PackageDeployment,
	nav components.NavState,
	activeTab string,
	now time.Time,
) components.DeploymentDetail {
	status, reason, msg := classifyDeploymentStatus(pd)
	srcNS := effectiveNamespace(pd.Spec.SourceRef.Namespace, pd.Namespace)

	sourceType := ""
	sourceURL := ""
	if src != nil {
		if src.Spec.Git != nil {
			sourceType = "git"
			sourceURL = src.Spec.Git.URL
		} else if src.Spec.OCI != nil {
			sourceType = "oci"
			sourceURL = src.Spec.OCI.URL
		}
	}

	depStatuses := make(map[types.NamespacedName]string, len(allDeps))
	for i := range allDeps {
		d := &allDeps[i]
		st, _, _ := classifyDeploymentStatus(d)
		depStatuses[types.NamespacedName{Namespace: d.Namespace, Name: d.Name}] = st
	}

	deps := make([]components.DependencyRef, 0, len(pd.Spec.DependsOn))
	for _, dep := range pd.Spec.DependsOn {
		depNS := effectiveNamespace(dep.Namespace, pd.Namespace)
		depSt := depStatuses[types.NamespacedName{Namespace: depNS, Name: dep.Name}]
		if depSt == "" {
			depSt = "Missing"
		}
		deps = append(deps, components.DependencyRef{
			Name:      dep.Name,
			Namespace: depNS,
			Status:    depSt,
			Href:      deploymentDetailPath(depNS, dep.Name),
		})
	}

	conditions := make([]components.ConditionRow, 0, len(pd.Status.Conditions))
	for _, c := range pd.Status.Conditions {
		conditions = append(conditions, components.ConditionRow{
			Type:           c.Type,
			Status:         string(c.Status),
			Reason:         c.Reason,
			Message:        c.Message,
			LastTransition: formatRelativeTime(c.LastTransitionTime.Time, now),
		})
	}

	overrides := make([]components.OverrideRow, 0, len(pd.Spec.ConfigOverrides))
	for _, ov := range pd.Spec.ConfigOverrides {
		patchYAML := "{}"
		if len(ov.Patch.Raw) > 0 {
			if converted, err := sigsyaml.JSONToYAML(ov.Patch.Raw); err == nil {
				patchYAML = strings.TrimSpace(string(converted))
			} else {
				patchYAML = string(ov.Patch.Raw)
			}
		}
		overrides = append(overrides, components.OverrideRow{
			APIVersion: ov.APIVersion,
			Kind:       ov.Kind,
			Name:       ov.Name,
			Namespace:  ov.Namespace,
			PatchYAML:  patchYAML,
		})
	}

	revision := pd.Status.LastAppliedRevision
	if revision == "" {
		revision = pd.Status.LastAttemptedRevision
	}
	if revision != "" && sourceType != "" {
		revision = sourceType + " · " + shortRevision(revision)
	} else {
		revision = shortRevision(revision)
	}

	lastReconcile := "never"
	if pd.Status.LastReconcileTime != nil {
		lastReconcile = formatRelativeTime(pd.Status.LastReconcileTime.Time, now)
	}

	escNS := url.PathEscape(pd.Namespace)
	escName := url.PathEscape(pd.Name)

	isPinned := pd.Spec.PinnedRevision != nil && strings.TrimSpace(pd.Spec.PinnedRevision.Revision) != ""
	pinnedRev := ""
	if isPinned {
		pinnedRev = shortRevision(pd.Spec.PinnedRevision.Revision)
	}

	historyRows := make([]components.RolloutHistoryRow, 0, len(pd.Status.History))
	for i, h := range pd.Status.History {
		q := url.Values{}
		q.Set("revision", h.Revision)
		if h.Digest != "" {
			q.Set("digest", h.Digest)
		}
		isCurrent := pd.Status.LastAppliedRevision != "" && h.Revision == pd.Status.LastAppliedRevision
		if isPinned {
			isCurrent = h.Revision == strings.TrimSpace(pd.Spec.PinnedRevision.Revision)
		}
		historyRows = append(historyRows, components.RolloutHistoryRow{
			Index:         i + 1,
			Revision:      h.Revision,
			ShortRevision: shortRevision(h.Revision),
			Digest:        h.Digest,
			DigestShort:   shortDigest(h.Digest),
			Message:       h.Message,
			Author:        h.Author,
			DeployedAt:    formatRelativeTime(h.DeployedAt.Time, now),
			IsCurrent:     isCurrent,
			RollbackURL:   fmt.Sprintf("/actions/deployments/%s/%s/rollback?%s", escNS, escName, q.Encode()),
		})
	}

	return components.DeploymentDetail{
		Nav:            nav,
		Name:           pd.Name,
		Namespace:      pd.Namespace,
		Status:         status,
		StatusReason:   reason,
		StatusMessage:  msg,
		SourceName:     pd.Spec.SourceRef.Name,
		SourceNS:       srcNS,
		SourceType:     sourceType,
		SourceURL:      sourceURL,
		Path:           pd.Spec.Path,
		TargetNS:       pd.Spec.TargetNamespace,
		Interval:       pd.Spec.EffectiveInterval().String(),
		Revision:       revision,
		LastReconcile:  lastReconcile,
		IsSuspended:    pd.Spec.Suspend,
		IsPinned:       isPinned,
		PinnedRevision: pinnedRev,
		Prune:          pd.Spec.ShouldPrune(),
		Wait:           pd.Spec.ShouldWait(),
		Force:          pd.Spec.Force,
		ResourceCount:  len(pd.Status.Inventory),
		OverrideCount:  len(pd.Spec.ConfigOverrides),
		HistoryCount:   len(historyRows),
		ActiveTab:      activeTab,
		DependsOn:      deps,
		Conditions:     conditions,
		Overrides:      overrides,
		History:        historyRows,
		Waves:          []components.WaveColumn{},
		Events:         []components.EventRow{},
		SSEEventName:   deploymentSSEEvent(pd.Namespace, pd.Name),
		SyncURL:        fmt.Sprintf("/actions/deployments/%s/%s/sync", escNS, escName),
		SyncWithSrcURL: fmt.Sprintf("/actions/deployments/%s/%s/sync?withSource=true", escNS, escName),
		SuspendURL:     fmt.Sprintf("/actions/deployments/%s/%s/suspend", escNS, escName),
		ResumeURL:      fmt.Sprintf("/actions/deployments/%s/%s/resume-latest", escNS, escName),
	}
}

func buildSourcesView(
	sources []kilnv1alpha1.PackageSource,
	deployments []kilnv1alpha1.PackageDeployment,
	query string,
	nav components.NavState,
	now time.Time,
) components.SourcesView {
	depCounts := make(map[types.NamespacedName]int, len(sources))
	for _, pd := range deployments {
		srcNS := effectiveNamespace(pd.Spec.SourceRef.Namespace, pd.Namespace)
		depCounts[types.NamespacedName{Namespace: srcNS, Name: pd.Spec.SourceRef.Name}]++
	}

	sorted := make([]kilnv1alpha1.PackageSource, len(sources))
	copy(sorted, sources)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Namespace != sorted[j].Namespace {
			return sorted[i].Namespace < sorted[j].Namespace
		}
		return sorted[i].Name < sorted[j].Name
	})

	queryLower := strings.ToLower(strings.TrimSpace(query))
	rows := make([]components.SourceCardData, 0, len(sorted))

	for i := range sorted {
		src := &sorted[i]
		sourceType, srcURL, refLabel := describeSourceSpec(src)

		if queryLower != "" {
			matchesName := strings.Contains(strings.ToLower(src.Name), queryLower)
			matchesNS := strings.Contains(strings.ToLower(src.Namespace), queryLower)
			matchesURL := strings.Contains(strings.ToLower(srcURL), queryLower)
			if !matchesName && !matchesNS && !matchesURL {
				continue
			}
		}

		status, reason, msg := classifySourceStatus(src)
		revision := ""
		digestShort := ""
		sizeLabel := ""
		lastUpdate := ""
		if src.Status.Artifact != nil {
			revision = shortRevision(src.Status.Artifact.Revision)
			digestShort = shortDigest(src.Status.Artifact.Digest)
			sizeLabel = formatBytes(src.Status.Artifact.Size)
			lastUpdate = formatRelativeTime(src.Status.Artifact.LastUpdateTime.Time, now)
		}

		escNS := url.PathEscape(src.Namespace)
		escName := url.PathEscape(src.Name)
		key := types.NamespacedName{Namespace: src.Namespace, Name: src.Name}

		rows = append(rows, components.SourceCardData{
			Name:            src.Name,
			Namespace:       src.Namespace,
			SourceType:      sourceType,
			URL:             srcURL,
			RefLabel:        refLabel,
			Revision:        revision,
			DigestShort:     digestShort,
			ArtifactSize:    sizeLabel,
			LastUpdate:      lastUpdate,
			Interval:        src.Spec.EffectiveInterval().String(),
			Status:          status,
			StatusReason:    reason,
			StatusMessage:   msg,
			IsSuspended:     src.Spec.Suspend,
			DeploymentCount: depCounts[key],
			SyncURL:         fmt.Sprintf("/actions/sources/%s/%s/sync", escNS, escName),
			SuspendURL:      fmt.Sprintf("/actions/sources/%s/%s/suspend", escNS, escName),
		})
	}

	return components.SourcesView{
		Nav:     nav,
		Query:   query,
		Sources: rows,
	}
}

func describeSourceSpec(src *kilnv1alpha1.PackageSource) (sourceType, srcURL, refLabel string) {
	if src.Spec.Git != nil {
		ref := src.Spec.Git.Ref
		switch {
		case ref.Branch != "":
			refLabel = "branch: " + ref.Branch
		case ref.Tag != "":
			refLabel = "tag: " + ref.Tag
		case ref.Commit != "":
			refLabel = "commit: " + shortRevision(ref.Commit)
		}
		return "git", src.Spec.Git.URL, refLabel
	}
	if src.Spec.OCI != nil {
		ref := src.Spec.OCI.Ref
		switch {
		case ref.Semver != "":
			refLabel = "semver: " + ref.Semver
		case ref.Tag != "":
			refLabel = "tag: " + ref.Tag
		case ref.Digest != "":
			refLabel = "digest: " + shortDigest(ref.Digest)
		}
		return "oci", src.Spec.OCI.URL, refLabel
	}
	return "unknown", "", ""
}

func formatSourceSummary(
	pd *kilnv1alpha1.PackageDeployment,
	src kilnv1alpha1.PackageSource,
	hasSrc bool,
) (string, string) {
	rev := shortRevision(pd.Status.LastAppliedRevision)
	if rev == "" {
		rev = shortRevision(pd.Status.LastAttemptedRevision)
	}
	if !hasSrc {
		if rev != "" {
			return "", fmt.Sprintf("%s (%s)", pd.Spec.SourceRef.Name, rev)
		}
		return "", pd.Spec.SourceRef.Name
	}

	if src.Spec.Git != nil {
		ref := src.Spec.Git.Ref.Branch
		if ref == "" {
			ref = src.Spec.Git.Ref.Tag
		}
		if ref != "" && rev != "" {
			return "git", fmt.Sprintf("git: %s @ %s (%s)", src.Name, ref, rev)
		}
		if rev != "" {
			return "git", fmt.Sprintf("git: %s (%s)", src.Name, rev)
		}
		return "git", fmt.Sprintf("git: %s", src.Name)
	}

	if src.Spec.OCI != nil {
		if rev != "" {
			return "oci", fmt.Sprintf("oci: %s (%s)", src.Name, rev)
		}
		return "oci", fmt.Sprintf("oci: %s", src.Name)
	}

	return "", src.Name
}

func deploymentDetailPath(namespace, name string) string {
	return fmt.Sprintf("/deployments/%s/%s", url.PathEscape(namespace), url.PathEscape(name))
}

func effectiveNamespace(override, fallback string) string {
	if override != "" {
		return override
	}
	return fallback
}

func countDistinctWaves(entries []kilnv1alpha1.InventoryEntry) int {
	if len(entries) == 0 {
		return 0
	}
	seen := make(map[int]struct{}, len(entries))
	for _, entry := range entries {
		seen[entry.Wave] = struct{}{}
	}
	return len(seen)
}

func waveLabel(wave int) string {
	switch {
	case wave < 0:
		return fmt.Sprintf("Wave %d · Pre-Sync", wave)
	case wave == 0:
		return "Wave 0 · Core"
	default:
		return fmt.Sprintf("Wave %d · Workloads", wave)
	}
}

func shortRevision(rev string) string {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return ""
	}
	if tag, digest, ok := strings.Cut(rev, "@"); ok {
		return tag + "@" + shortDigest(digest)
	}
	if strings.HasPrefix(rev, "sha256:") {
		return shortDigest(rev)
	}
	if len(rev) > 12 && isHexString(rev) {
		return rev[:7]
	}
	return rev
}

func shortDigest(digest string) string {
	if strings.HasPrefix(digest, "sha256:") && len(digest) > 19 {
		return digest[:15]
	}
	if len(digest) > 16 {
		return digest[:12]
	}
	return digest
}

func isHexString(s string) bool {
	for _, r := range s {
		isDigit := r >= '0' && r <= '9'
		isHexLower := r >= 'a' && r <= 'f'
		isHexUpper := r >= 'A' && r <= 'F'
		if !isDigit && !isHexLower && !isHexUpper {
			return false
		}
	}
	return len(s) > 0
}

func formatBytes(size int64) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%d KB", size/(1<<10))
	default:
		return fmt.Sprintf("%d B", size)
	}
}

func formatRelativeTime(t, now time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
