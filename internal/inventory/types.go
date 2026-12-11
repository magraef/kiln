// Package inventory tracks applied KRM resources and performs ownership-verified pruning.
package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Entry is a compact record of a single cluster resource managed by Kiln.
type Entry struct {
	Group     string `json:"group,omitempty"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	SpecHash  string `json:"specHash"`
	Wave      int    `json:"wave,omitempty"`
}

// IdentityKey returns the canonical group/kind/namespace/name identity key.
func (e Entry) IdentityKey() string {
	return fmt.Sprintf("%s/%s/%s/%s", e.Group, e.Kind, e.Namespace, e.Name)
}

// GroupVersionKind returns the schema.GroupVersionKind for this inventory entry.
func (e Entry) GroupVersionKind() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   e.Group,
		Version: e.Version,
		Kind:    e.Kind,
	}
}

// Store persists and loads compact inventory entries for a deployed package.
type Store interface {
	Load(ctx context.Context) ([]Entry, error)
	Save(ctx context.Context, entries []Entry) error
}

// Deleter is an optional extension implemented by stores that create cluster objects (such as ConfigMapStore).
type Deleter interface {
	Delete(ctx context.Context) error
}

// EntryFromUnstructured builds an inventory Entry and deterministic SpecHash from a desired manifest.
func EntryFromUnstructured(obj *unstructured.Unstructured) (Entry, error) {
	if obj == nil {
		return Entry{}, fmt.Errorf("inventory: nil unstructured object")
	}

	gvk := obj.GroupVersionKind()
	hash, err := ComputeSpecHash(obj)
	if err != nil {
		return Entry{}, err
	}

	return Entry{
		Group:     gvk.Group,
		Version:   gvk.Version,
		Kind:      gvk.Kind,
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
		SpecHash:  hash,
		Wave:      WaveForObject(obj),
	}, nil
}

// ComputeSpecHash returns a deterministic 16-character SHA-256 hex digest of a normalized desired manifest.
func ComputeSpecHash(obj *unstructured.Unstructured) (string, error) {
	cp := obj.DeepCopy()
	unstructured.RemoveNestedField(cp.Object, "status")
	unstructured.RemoveNestedField(cp.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(cp.Object, "metadata", "uid")
	unstructured.RemoveNestedField(cp.Object, "metadata", "generation")
	unstructured.RemoveNestedField(cp.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(cp.Object, "metadata", "managedFields")

	if annos := cp.GetAnnotations(); len(annos) > 0 {
		delete(annos, kilnv1alpha1.AnnotationSpecHash)
		cp.SetAnnotations(annos)
	}

	raw, err := json.Marshal(cp.Object)
	if err != nil {
		return "", fmt.Errorf("inventory: marshaling object for spec hash: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

// DefaultWaveForPackageCR is the default apply wave for Custom Resources whose API group
// is defined by a CustomResourceDefinition included in the same package (runs after wave 0
// controllers/webhooks and wave 5 post-install hooks).
const DefaultWaveForPackageCR = 10

// WaveForObject returns the effective apply wave integer for a Kubernetes object.
func WaveForObject(obj *unstructured.Unstructured) int {
	return WaveForObjectWithCRDGroups(obj, nil)
}

// WaveForObjectWithCRDGroups returns the effective apply wave integer for a Kubernetes object,
// defaulting Custom Resources whose API group is declared in crdGroups to wave 10 unless an
// explicit `kiln.dev/apply-wave` annotation is present.
func WaveForObjectWithCRDGroups(obj *unstructured.Unstructured, crdGroups map[string]bool) int {
	if obj == nil {
		return 0
	}
	if raw := strings.TrimSpace(obj.GetAnnotations()[kilnv1alpha1.AnnotationApplyWave]); raw != "" {
		if w, err := strconv.Atoi(raw); err == nil {
			return w
		}
	}
	if obj.GetKind() != "CustomResourceDefinition" && len(crdGroups) > 0 {
		if group := obj.GroupVersionKind().Group; group != "" && crdGroups[group] {
			return DefaultWaveForPackageCR
		}
	}
	return DefaultWaveForKind(obj.GetKind())
}

// DefaultWaveForKind returns the structural default apply wave for a Kubernetes Kind.
func DefaultWaveForKind(kind string) int {
	switch kind {
	case "CustomResourceDefinition":
		return -10
	case "Namespace":
		return -8
	default:
		return 0
	}
}

// ComputeOrphans returns entries present in previous that are absent from current,
// sorted in deterministic reverse wave order (highest wave pruned first).
func ComputeOrphans(previous, current []Entry) []Entry {
	currentSet := make(map[string]bool, len(current))
	for _, e := range current {
		currentSet[e.IdentityKey()] = true
	}

	orphans := []Entry{}
	for _, prev := range previous {
		if !currentSet[prev.IdentityKey()] {
			orphans = append(orphans, prev)
		}
	}

	SortReverseWave(orphans)
	return orphans
}

// SortReverseWave orders inventory entries in reverse wave order for safe deletion
// (post-hooks and workloads before RBAC/ConfigMaps, Namespaces, and CRDs).
func SortReverseWave(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool {
		wi := effectiveEntryWave(entries[i])
		wj := effectiveEntryWave(entries[j])
		if wi != wj {
			return wi > wj
		}
		if entries[i].Group != entries[j].Group {
			return entries[i].Group < entries[j].Group
		}
		if entries[i].Kind != entries[j].Kind {
			return entries[i].Kind < entries[j].Kind
		}
		if entries[i].Namespace != entries[j].Namespace {
			return entries[i].Namespace < entries[j].Namespace
		}
		return entries[i].Name < entries[j].Name
	})
}

func effectiveEntryWave(e Entry) int {
	if e.Wave != 0 {
		return e.Wave
	}
	return DefaultWaveForKind(e.Kind)
}
