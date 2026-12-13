package apply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/secrets"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// DiffAction classifies the change state of a resource during live SSA dry-run diff.
type DiffAction int

const (
	// DiffActionUnknown is the uninitialized zero value.
	DiffActionUnknown DiffAction = iota
	// DiffActionCreate indicates the resource does not yet exist in the cluster.
	DiffActionCreate
	// DiffActionUpdate indicates the resource exists and differs from the dry-run result.
	DiffActionUpdate
	// DiffActionUnchanged indicates the resource matches the cluster state.
	DiffActionUnchanged
	// DiffActionPrune indicates the resource is tracked in inventory and will be pruned.
	DiffActionPrune
)

// String returns the canonical string label for a DiffAction.
func (a DiffAction) String() string {
	switch a {
	case DiffActionCreate:
		return "CREATE"
	case DiffActionUpdate:
		return "UPDATE"
	case DiffActionUnchanged:
		return "UNCHANGED"
	case DiffActionPrune:
		return "PRUNE"
	default:
		return "UNKNOWN"
	}
}

// DiffEntry describes the diff result for a single KRM object.
type DiffEntry struct {
	Group       string     `json:"group,omitempty"`
	Version     string     `json:"version"`
	Kind        string     `json:"kind"`
	Namespace   string     `json:"namespace,omitempty"`
	Name        string     `json:"name"`
	Action      DiffAction `json:"action"`
	UnifiedDiff string     `json:"unifiedDiff,omitempty"`
}

// DiffReport aggregates all resource changes discovered by a live dry-run diff.
type DiffReport struct {
	Created   []DiffEntry `json:"created,omitempty"`
	Updated   []DiffEntry `json:"updated,omitempty"`
	Unchanged []DiffEntry `json:"unchanged,omitempty"`
	Pruned    []DiffEntry `json:"pruned,omitempty"`
}

// HasChanges reports whether any resources would be created, updated, or pruned.
func (r *DiffReport) HasChanges() bool {
	if r == nil {
		return false
	}
	return len(r.Created) > 0 || len(r.Updated) > 0 || len(r.Pruned) > 0
}

// Diff performs live Server-Side Apply dry-run checks against the cluster, redacts Secret data,
// and computes unified YAML diffs and projected orphan prunes.
func (e *Engine) Diff(ctx context.Context, nodes []*yaml.RNode, opts Options) (*DiffReport, error) {
	if e == nil || e.client == nil {
		return nil, fmt.Errorf("apply: nil engine client")
	}

	effectiveNodes := nodes
	if secrets.HasEncryptedNodes(nodes) {
		decrypted, cleanup, err := secrets.DecryptNodes(ctx, opts.Decrypter, nodes)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		effectiveNodes = decrypted
	}

	objs, err := NodesToUnstructured(effectiveNodes)
	if err != nil {
		return nil, err
	}

	for _, obj := range objs {
		stampOwnership(obj, opts.Owner)
	}

	waves := GroupIntoWaves(objs)
	report := &DiffReport{
		Created:   []DiffEntry{},
		Updated:   []DiffEntry{},
		Unchanged: []DiffEntry{},
		Pruned:    []DiffEntry{},
	}

	desiredEntries := make([]inventory.Entry, 0, len(objs))
	fieldManager := effectiveFieldManager(opts)

	for _, wave := range waves {
		for _, obj := range wave.Objects {
			if err := ctx.Err(); err != nil {
				return report, err
			}

			entry, invEntry, err := e.diffSingle(ctx, obj, opts, fieldManager)
			if err != nil {
				return report, err
			}
			desiredEntries = append(desiredEntries, invEntry)

			switch entry.Action {
			case DiffActionCreate:
				report.Created = append(report.Created, entry)
			case DiffActionUpdate:
				report.Updated = append(report.Updated, entry)
			case DiffActionUnchanged:
				report.Unchanged = append(report.Unchanged, entry)
			}
		}
	}

	if opts.Prune && opts.InventoryStore != nil {
		prev, err := opts.InventoryStore.Load(ctx)
		if err != nil {
			return report, fmt.Errorf("loading previous inventory for diff: %w", err)
		}
		orphans := inventory.ComputeOrphans(prev, desiredEntries)
		for _, orphan := range orphans {
			if orphan.Kind == "CustomResourceDefinition" && !opts.PruneCRDs {
				continue
			}
			if orphan.Kind == "Namespace" && !opts.PruneNamespaces {
				continue
			}
			report.Pruned = append(report.Pruned, DiffEntry{
				Group:     orphan.Group,
				Version:   orphan.Version,
				Kind:      orphan.Kind,
				Namespace: orphan.Namespace,
				Name:      orphan.Name,
				Action:    DiffActionPrune,
			})
		}
	}

	return report, nil
}

func (e *Engine) diffSingle(
	ctx context.Context,
	obj *unstructured.Unstructured,
	opts Options,
	fieldManager string,
) (DiffEntry, inventory.Entry, error) {
	prepared := obj.DeepCopy()
	gvk := prepared.GroupVersionKind()

	ri, _, err := e.resourceInterfaceFor(prepared, opts.DefaultNamespace)
	if err != nil {
		// If a CRD is introduced in the same package and not yet installed in the cluster,
		// treat custom resources of that CRD as creations rather than failing the PR diff.
		if meta.IsNoMatchError(err) {
			desiredText, normErr := renderDiffYAML(prepared)
			if normErr != nil {
				return DiffEntry{}, inventory.Entry{}, normErr
			}
			invEntry, invErr := inventory.EntryFromUnstructured(prepared)
			if invErr != nil {
				return DiffEntry{}, inventory.Entry{}, fmt.Errorf("building inventory entry for %s/%s: %w", prepared.GetKind(), prepared.GetName(), invErr)
			}
			return DiffEntry{
				Group:       gvk.Group,
				Version:     gvk.Version,
				Kind:        gvk.Kind,
				Namespace:   prepared.GetNamespace(),
				Name:        prepared.GetName(),
				Action:      DiffActionCreate,
				UnifiedDiff: buildUnifiedDiff("", desiredText, diffHeader(prepared)),
			}, invEntry, nil
		}
		return DiffEntry{}, inventory.Entry{}, err
	}

	invEntry, err := inventory.EntryFromUnstructured(prepared)
	if err != nil {
		return DiffEntry{}, inventory.Entry{}, err
	}

	live, getErr := ri.Get(ctx, prepared.GetName(), metav1.GetOptions{})
	exists := true
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			exists = false
		} else {
			return DiffEntry{}, inventory.Entry{}, fmt.Errorf("fetching live %s/%s: %w", gvk.Kind, objectDisplayName(prepared), getErr)
		}
	}

	body, err := json.Marshal(prepared.Object)
	if err != nil {
		return DiffEntry{}, inventory.Entry{}, fmt.Errorf("marshaling %s/%s for dry-run: %w", gvk.Kind, prepared.GetName(), err)
	}
	defer zeroBytes(body)

	force := opts.Force
	dryRunObj, patchErr := ri.Patch(
		ctx,
		prepared.GetName(),
		types.ApplyPatchType,
		body,
		metav1.PatchOptions{
			FieldManager: fieldManager,
			Force:        &force,
			DryRun:       []string{metav1.DryRunAll},
		},
	)
	if patchErr != nil {
		// If the target namespace itself does not exist yet on first deploy, fall back to comparing against desired.
		if !exists && apierrors.IsNotFound(patchErr) {
			dryRunObj = prepared
		} else {
			return DiffEntry{}, inventory.Entry{}, fmt.Errorf("dry-run ssa %s/%s: %w", gvk.Kind, objectDisplayName(prepared), patchErr)
		}
	}

	desiredYAML, err := renderDiffYAML(dryRunObj)
	if err != nil {
		return DiffEntry{}, inventory.Entry{}, err
	}

	if !exists {
		return DiffEntry{
			Group:       gvk.Group,
			Version:     gvk.Version,
			Kind:        gvk.Kind,
			Namespace:   prepared.GetNamespace(),
			Name:        prepared.GetName(),
			Action:      DiffActionCreate,
			UnifiedDiff: buildUnifiedDiff("", desiredYAML, diffHeader(prepared)),
		}, invEntry, nil
	}

	liveYAML, err := renderDiffYAML(live)
	if err != nil {
		return DiffEntry{}, inventory.Entry{}, err
	}

	if liveYAML == desiredYAML {
		return DiffEntry{
			Group:     gvk.Group,
			Version:   gvk.Version,
			Kind:      gvk.Kind,
			Namespace: prepared.GetNamespace(),
			Name:      prepared.GetName(),
			Action:    DiffActionUnchanged,
		}, invEntry, nil
	}

	return DiffEntry{
		Group:       gvk.Group,
		Version:     gvk.Version,
		Kind:        gvk.Kind,
		Namespace:   prepared.GetNamespace(),
		Name:        prepared.GetName(),
		Action:      DiffActionUpdate,
		UnifiedDiff: buildUnifiedDiff(liveYAML, desiredYAML, diffHeader(prepared)),
	}, invEntry, nil
}

// RenderSafeYAML normalizes server-managed fields and redacts Secret payloads before producing YAML.
func RenderSafeYAML(obj *unstructured.Unstructured) (string, error) {
	if obj == nil {
		return "", nil
	}
	cp := obj.DeepCopy()
	stripServerNoise(cp)
	if cp.GetKind() == "Secret" {
		if err := redactSecretData(cp); err != nil {
			return "", fmt.Errorf("redacting secret data: %w", err)
		}
	}
	raw, err := sigsyaml.Marshal(cp.Object)
	if err != nil {
		return "", fmt.Errorf("marshaling object to yaml: %w", err)
	}
	return string(raw), nil
}

// renderDiffYAML normalizes server-managed fields and redacts Secret payloads before producing YAML.
func renderDiffYAML(obj *unstructured.Unstructured) (string, error) {
	return RenderSafeYAML(obj)
}

func stripServerNoise(obj *unstructured.Unstructured) {
	unstructured.RemoveNestedField(obj.Object, "status")
	unstructured.RemoveNestedField(obj.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(obj.Object, "metadata", "uid")
	unstructured.RemoveNestedField(obj.Object, "metadata", "generation")
	unstructured.RemoveNestedField(obj.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(obj.Object, "metadata", "selfLink")
}

// redactSecretData replaces all Secret data/stringData values with deterministic SHA-256 hash markers
// so plaintext secret values never appear in diff output or CI logs.
func redactSecretData(obj *unstructured.Unstructured) error {
	for _, field := range []string{"data", "stringData"} {
		rawMap, found, err := unstructured.NestedMap(obj.Object, field)
		if err != nil {
			return fmt.Errorf("reading secret %s: %w", field, err)
		}
		if !found || len(rawMap) == 0 {
			continue
		}
		redacted := make(map[string]any, len(rawMap))
		keys := make([]string, 0, len(rawMap))
		for k := range rawMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := fmt.Sprint(rawMap[k])
			sum := sha256.Sum256([]byte(val))
			redacted[k] = "<redacted:sha256:" + hex.EncodeToString(sum[:6]) + ">"
		}
		if err := unstructured.SetNestedMap(obj.Object, redacted, field); err != nil {
			return fmt.Errorf("writing redacted secret %s: %w", field, err)
		}
	}
	return nil
}

func diffHeader(obj *unstructured.Unstructured) string {
	if obj.GetNamespace() != "" {
		return fmt.Sprintf("%s/%s/%s", obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
	return fmt.Sprintf("%s/%s", obj.GetKind(), obj.GetName())
}

// buildUnifiedDiff renders a minimal line-level unified diff between oldText and newText.
func buildUnifiedDiff(oldText, newText, label string) string {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- live/%s\n+++ desired/%s\n", label, label)

	// Compute LCS table for compact, readable diffs.
	m, n := len(oldLines), len(newLines)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	i, j := 0, 0
	for i < m && j < n {
		if oldLines[i] == newLines[j] {
			sb.WriteString(" " + oldLines[i] + "\n")
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			sb.WriteString("-" + oldLines[i] + "\n")
			i++
		} else {
			sb.WriteString("+" + newLines[j] + "\n")
			j++
		}
	}
	for i < m {
		sb.WriteString("-" + oldLines[i] + "\n")
		i++
	}
	for j < n {
		sb.WriteString("+" + newLines[j] + "\n")
		j++
	}
	return sb.String()
}

func splitLines(s string) []string {
	trimmed := strings.TrimSuffix(s, "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}
