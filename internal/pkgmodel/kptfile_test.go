package pkgmodel_test

import (
	"testing"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	"github.com/magraef/kiln/internal/pkgmodel"
)

func TestMergeManagedPipelinePreservesUserSteps(t *testing.T) {
	t.Parallel()

	initial := pkgmodel.MergeManagedPipeline(
		nil,
		"cert-manager",
		"Imported from cert-manager-1.19.1",
		[]pkgmodel.Function{
			{
				Name:       "feature-prometheus",
				Image:      fnv1alpha1.ImageApplyFeature,
				ConfigPath: "config/prometheus.yaml",
			},
		},
		true,
		fnv1alpha1.ImagePodChecksum,
		fnv1alpha1.ImageValidateFeatures,
	)

	// Add user mutator and validator
	initial.Pipeline.Mutators = append(initial.Pipeline.Mutators, pkgmodel.Function{
		Name:  "org-labels",
		Image: "ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0",
	})
	initial.Pipeline.Validators = append(initial.Pipeline.Validators, pkgmodel.Function{
		Name:  "kubeconform",
		Image: "ghcr.io/kptdev/krm-functions-catalog/kubeconform:v0.1.1",
	})

	updated := pkgmodel.MergeManagedPipeline(
		initial,
		"cert-manager",
		"Imported from cert-manager-1.20.0",
		[]pkgmodel.Function{
			{
				Name:       "feature-gateway-api",
				Image:      fnv1alpha1.ImageApplyFeature,
				ConfigPath: "config/gateway-api.yaml",
			},
			{
				Name:       "feature-prometheus",
				Image:      fnv1alpha1.ImageApplyFeature,
				ConfigPath: "config/prometheus.yaml",
			},
		},
		true,
		fnv1alpha1.ImagePodChecksum,
		fnv1alpha1.ImageValidateFeatures,
	)

	if len(updated.Pipeline.Mutators) != 4 {
		t.Fatalf("expected 4 mutators (2 features + 1 user + 1 pod-checksum), got %d", len(updated.Pipeline.Mutators))
	}
	if updated.Pipeline.Mutators[2].Name != "org-labels" {
		t.Errorf("expected user mutator `org-labels` before pod-checksum, got %q", updated.Pipeline.Mutators[2].Name)
	}
	if updated.Pipeline.Mutators[3].Image != fnv1alpha1.ImagePodChecksum {
		t.Errorf("expected pod-checksum mutator last, got %q", updated.Pipeline.Mutators[3].Image)
	}
	if len(updated.Pipeline.Validators) != 2 || updated.Pipeline.Validators[1].Name != "kubeconform" {
		t.Errorf("expected user validator preserved, got %+v", updated.Pipeline.Validators)
	}
}

func TestMergeManagedPipelineWithOptions_PreservesOrderAndUserFeatures(t *testing.T) {
	t.Parallel()

	existing := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		PackageName: "cert-manager",
		Description: "v1",
		ManagedMutators: []pkgmodel.Function{
			{
				Name:       "feature-crds",
				Image:      fnv1alpha1.ImageApplyFeature,
				ConfigPath: "config/crds.yaml",
			},
		},
		IncludeValidateFeatures: true,
		ValidateFeaturesImage:   fnv1alpha1.ImageValidateFeatures,
	})

	// User adds a pre-mutator before managed block and a user-authored feature-* mutator after it.
	existing.Pipeline.Mutators = []pkgmodel.Function{
		{
			Name:       "propagate-cluster-params",
			Image:      "ghcr.io/kptdev/krm-functions-catalog/apply-replacements:v0.1.1",
			ConfigPath: "extra/replacements.yaml",
		},
		existing.Pipeline.Mutators[0],
		{
			Name:       "feature-custom-issuer",
			Image:      fnv1alpha1.ImageApplyFeature,
			ConfigPath: "config/custom-issuer.yaml",
		},
	}

	updated := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		Existing:    existing,
		PackageName: "cert-manager",
		Description: "v2",
		ManagedMutators: []pkgmodel.Function{
			{
				Name:       "feature-crds",
				Image:      fnv1alpha1.ImageApplyFeature,
				ConfigPath: "config/crds.yaml",
			},
			{
				Name:       "apply-params",
				Image:      "ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0",
				ConfigPath: "config/params.yaml",
			},
		},
		PreviousManagedMutators: []string{"feature-crds"},
		IncludeValidateFeatures: true,
		ValidateFeaturesImage:   fnv1alpha1.ImageValidateFeatures,
	})

	wantOrder := []string{
		"propagate-cluster-params",
		"feature-crds",
		"apply-params",
		"feature-custom-issuer",
	}
	if len(updated.Pipeline.Mutators) != len(wantOrder) {
		t.Fatalf("expected %d mutators, got %+v", len(wantOrder), updated.Pipeline.Mutators)
	}
	for i, want := range wantOrder {
		if updated.Pipeline.Mutators[i].Name != want {
			t.Errorf("mutator[%d]: want %q, got %q", i, want, updated.Pipeline.Mutators[i].Name)
		}
	}
}

func TestMergeManagedPipelineWithOptions_DeduplicatesApplyParamsWithoutPreviousLock(t *testing.T) {
	t.Parallel()

	managed := []pkgmodel.Function{
		{
			Name:       "feature-crds",
			Image:      fnv1alpha1.ImageApplyFeature,
			ConfigPath: "config/crds.yaml",
		},
		{
			Name:       "apply-params",
			Image:      "ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0",
			ConfigPath: "config/params.yaml",
		},
	}

	existing := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		PackageName:     "cert-manager",
		Description:     "v1",
		ManagedMutators: managed,
	})
	existing.Pipeline.Mutators = append(existing.Pipeline.Mutators, pkgmodel.Function{
		Name:       "custom-params",
		Image:      "ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0",
		ConfigPath: "config/custom-params.yaml",
	})

	// Simulate fresh re-import over an existing package directory (PreviousManagedMutators is empty).
	updated := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		Existing:        existing,
		PackageName:     "cert-manager",
		Description:     "v1",
		ManagedMutators: managed,
	})

	wantOrder := []string{"feature-crds", "apply-params", "custom-params"}
	if len(updated.Pipeline.Mutators) != len(wantOrder) {
		t.Fatalf("expected %d mutators, got %+v", len(wantOrder), updated.Pipeline.Mutators)
	}
	for i, want := range wantOrder {
		if updated.Pipeline.Mutators[i].Name != want {
			t.Errorf("mutator[%d]: want %q, got %q", i, want, updated.Pipeline.Mutators[i].Name)
		}
	}
}
