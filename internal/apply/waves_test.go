package apply_test

import (
	"testing"

	"github.com/magraef/kiln/internal/apply"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestGroupIntoWaves_PackageDefinedCRDefaultsToWave10(t *testing.T) {
	t.Parallel()

	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": "clusterissuers.cert-manager.io"},
		"spec":       map[string]any{"group": "cert-manager.io"},
	}}
	ns := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": "cert-manager"},
	}}
	deploy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "cert-manager-webhook", "namespace": "cert-manager"},
	}}
	postHookJob := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":        "cert-manager-startupapicheck",
			"namespace":   "cert-manager",
			"annotations": map[string]any{"kiln.dev/apply-wave": "5"},
		},
	}}
	issuer := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "ClusterIssuer",
		"metadata":   map[string]any{"name": "letsencrypt-prod"},
	}}
	explicitWaveIssuer := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "ClusterIssuer",
		"metadata": map[string]any{
			"name":        "custom-wave-issuer",
			"annotations": map[string]any{"kiln.dev/apply-wave": "20"},
		},
	}}

	waves := apply.GroupIntoWaves([]*unstructured.Unstructured{
		issuer,
		explicitWaveIssuer,
		postHookJob,
		deploy,
		ns,
		crd,
	})

	wantWaves := []struct {
		num  int
		name string
	}{
		{-10, "clusterissuers.cert-manager.io"},
		{-8, "cert-manager"},
		{0, "cert-manager-webhook"},
		{5, "cert-manager-startupapicheck"},
		{10, "letsencrypt-prod"},
		{20, "custom-wave-issuer"},
	}

	if len(waves) != len(wantWaves) {
		t.Fatalf("expected %d waves, got %d: %+v", len(wantWaves), len(waves), waves)
	}
	for i, want := range wantWaves {
		if waves[i].Number != want.num {
			t.Errorf("wave[%d]: want number %d, got %d", i, want.num, waves[i].Number)
		}
		if len(waves[i].Objects) != 1 || waves[i].Objects[0].GetName() != want.name {
			t.Errorf("wave[%d]: want object %q, got %+v", i, want.name, waves[i].Objects)
		}
	}
}
