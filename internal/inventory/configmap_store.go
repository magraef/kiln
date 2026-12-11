package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var (
	_ Store   = (*ConfigMapStore)(nil)
	_ Deleter = (*ConfigMapStore)(nil)

	configMapGVR = schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "configmaps",
	}
)

const inventoryDataKey = "entries.json"

// ConfigMapStore persists compact CLI/CI package inventories in a ConfigMap (`kiln-inventory-<name>`).
type ConfigMapStore struct {
	client    dynamic.Interface
	namespace string
	name      string
	owner     string
}

// NewConfigMapStore creates a ConfigMap-backed inventory Store in the given namespace.
func NewConfigMapStore(client dynamic.Interface, namespace, pkgName, owner string) *ConfigMapStore {
	if namespace == "" {
		namespace = "default"
	}
	cmName := "kiln-inventory-" + sanitizeInventoryName(pkgName)
	return &ConfigMapStore{
		client:    client,
		namespace: namespace,
		name:      cmName,
		owner:     owner,
	}
}

// ConfigMapName returns the backing ConfigMap's metadata.name.
func (s *ConfigMapStore) ConfigMapName() string {
	return s.name
}

// Load reads inventory entries from the ConfigMap, returning an empty slice if it does not exist yet.
func (s *ConfigMapStore) Load(ctx context.Context) ([]Entry, error) {
	obj, err := s.client.Resource(configMapGVR).Namespace(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []Entry{}, nil
		}
		return nil, fmt.Errorf("loading inventory configmap %s/%s: %w", s.namespace, s.name, err)
	}

	raw, found, err := unstructured.NestedString(obj.Object, "data", inventoryDataKey)
	if err != nil {
		return nil, fmt.Errorf("reading inventory data from %s/%s: %w", s.namespace, s.name, err)
	}
	if !found || raw == "" {
		return []Entry{}, nil
	}

	var entries []Entry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("decoding inventory configmap %s/%s: %w", s.namespace, s.name, err)
	}
	return entries, nil
}

// Save writes the sorted inventory entries to the backing ConfigMap using Server-Side Apply
// (falling back to Create/Update when the client does not support SSA).
func (s *ConfigMapStore) Save(ctx context.Context, entries []Entry) error {
	sorted := append([]Entry{}, entries...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].IdentityKey() < sorted[j].IdentityKey()
	})

	payload, err := json.Marshal(sorted)
	if err != nil {
		return fmt.Errorf("marshaling inventory entries: %w", err)
	}

	cm := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      s.name,
				"namespace": s.namespace,
				"labels": map[string]any{
					kilnv1alpha1.LabelManagedBy: "kiln",
					kilnv1alpha1.LabelInventory: "true",
				},
				"annotations": map[string]any{
					kilnv1alpha1.AnnotationOwner: s.owner,
				},
			},
			"data": map[string]any{
				inventoryDataKey: string(payload),
			},
		},
	}

	body, err := json.Marshal(cm.Object)
	if err != nil {
		return fmt.Errorf("encoding inventory configmap: %w", err)
	}

	force := true
	_, err = s.client.Resource(configMapGVR).Namespace(s.namespace).Patch(
		ctx,
		s.name,
		types.ApplyPatchType,
		body,
		metav1.PatchOptions{
			FieldManager: "kiln.dev/inventory",
			Force:        &force,
		},
	)
	if err == nil {
		return nil
	}

	// Fallback for dynamic/fake clients or environments where SSA patch on ConfigMap is unsupported.
	if _, getErr := s.client.Resource(configMapGVR).Namespace(s.namespace).Get(ctx, s.name, metav1.GetOptions{}); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			if _, createErr := s.client.Resource(configMapGVR).Namespace(s.namespace).Create(ctx, cm, metav1.CreateOptions{}); createErr != nil {
				return fmt.Errorf("creating inventory configmap %s/%s: %w", s.namespace, s.name, createErr)
			}
			return nil
		}
		return fmt.Errorf("saving inventory configmap %s/%s: %w", s.namespace, s.name, err)
	}
	if _, updErr := s.client.Resource(configMapGVR).Namespace(s.namespace).Update(ctx, cm, metav1.UpdateOptions{}); updErr != nil {
		return fmt.Errorf("updating inventory configmap %s/%s: %w", s.namespace, s.name, updErr)
	}
	return nil
}

// Delete removes the backing inventory ConfigMap if it exists.
func (s *ConfigMapStore) Delete(ctx context.Context) error {
	err := s.client.Resource(configMapGVR).Namespace(s.namespace).Delete(ctx, s.name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting inventory configmap %s/%s: %w", s.namespace, s.name, err)
	}
	return nil
}

func sanitizeInventoryName(raw string) string {
	out := make([]byte, 0, len(raw))
	for i := range len(raw) {
		ch := raw[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-':
			out = append(out, ch)
		case ch >= 'A' && ch <= 'Z':
			out = append(out, ch+'a'-'A')
		default:
			out = append(out, '-')
		}
	}
	if len(out) == 0 {
		return "package"
	}
	return string(out)
}
