package inventory_test

import (
	"context"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/inventory"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestPrune_OwnershipVerificationAndReverseWaveOrder(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	ingGVR := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	nsGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "networking.k8s.io", Version: "v1"},
		{Group: "apiextensions.k8s.io", Version: "v1"},
	})
	mapper.AddSpecific(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, cmGVR, cmGVR, meta.RESTScopeNamespace)
	mapper.AddSpecific(schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}, ingGVR, ingGVR, meta.RESTScopeNamespace)
	mapper.AddSpecific(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, nsGVR, nsGVR, meta.RESTScopeRoot)
	mapper.AddSpecific(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}, crdGVR, crdGVR, meta.RESTScopeRoot)

	ownedIngress := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":      "owned-ing",
			"namespace": "argo",
			"annotations": map[string]any{
				kilnv1alpha1.AnnotationOwner: "argo/argo",
			},
		},
	}}
	foreignCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "shared-cm",
			"namespace": "argo",
			"annotations": map[string]any{
				kilnv1alpha1.AnnotationOwner: "other/pkg",
			},
		},
	}}
	protectedCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "keep-cm",
			"namespace": "argo",
			"annotations": map[string]any{
				kilnv1alpha1.AnnotationOwner: "argo/argo",
				kilnv1alpha1.AnnotationPrune: "disabled",
			},
		},
	}}

	dyn := dynamicfake.NewSimpleDynamicClient(scheme, ownedIngress, foreignCM, protectedCM)

	orphans := []inventory.Entry{
		{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition", Name: "workflows.argoproj.io", Wave: -10},
		{Version: "v1", Kind: "Namespace", Name: "argo", Wave: -8},
		{Version: "v1", Kind: "ConfigMap", Namespace: "argo", Name: "shared-cm"},
		{Version: "v1", Kind: "ConfigMap", Namespace: "argo", Name: "keep-cm"},
		{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress", Namespace: "argo", Name: "owned-ing", Wave: 5},
	}

	res, err := inventory.Prune(context.Background(), dyn, mapper, orphans, inventory.PruneOptions{
		Owner: "argo/argo",
	})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}

	if len(res.Pruned) != 1 || res.Pruned[0].Name != "owned-ing" {
		t.Fatalf("expected only owned-ing to be pruned, got %+v", res.Pruned)
	}
	if len(res.Skipped) != 4 {
		t.Fatalf("expected 4 skipped entries (CRD, Namespace, foreign owner, prune=disabled), got %+v", res.Skipped)
	}

	// Verify foreign and protected ConfigMaps still exist
	if _, err := dyn.Resource(cmGVR).Namespace("argo").Get(context.Background(), "shared-cm", metav1.GetOptions{}); err != nil {
		t.Errorf("foreign ConfigMap should not have been deleted: %v", err)
	}
	if _, err := dyn.Resource(cmGVR).Namespace("argo").Get(context.Background(), "keep-cm", metav1.GetOptions{}); err != nil {
		t.Errorf("prune=disabled ConfigMap should not have been deleted: %v", err)
	}
}
