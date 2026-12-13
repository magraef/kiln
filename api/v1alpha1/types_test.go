package v1alpha1_test

import (
	"testing"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPackageDeploymentDeepCopyAndDefaults(t *testing.T) {
	prune := false
	orig := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "prod",
		},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			Path:  "./pkg",
			Prune: &prune,
			DependsOn: []kilnv1alpha1.NamespacedNameRef{
				{Name: "crds", Namespace: "prod"},
			},
		},
	}

	if orig.Spec.ShouldPrune() {
		t.Fatalf("expected ShouldPrune() == false when explicitly false")
	}
	if !orig.Spec.ShouldWait() {
		t.Fatalf("expected ShouldWait() == true by default")
	}
	if orig.Spec.EffectiveInterval() <= 0 || orig.Spec.EffectiveRetryInterval() <= 0 || orig.Spec.EffectiveTimeout() <= 0 {
		t.Fatalf("expected positive default durations")
	}
	if orig.Spec.EffectiveRevisionHistoryLimit() <= 0 {
		t.Fatalf("expected positive default revision history limit")
	}

	cp := orig.DeepCopy()
	cp.Spec.DependsOn[0].Name = "mutated"
	*cp.Spec.Prune = true
	if orig.Spec.DependsOn[0].Name != "crds" || *orig.Spec.Prune != false {
		t.Fatalf("DeepCopy aliased slice/pointer fields on PackageDeployment")
	}
}

func TestPackageSourceAndFunctionSourceDefaults(t *testing.T) {
	src := &kilnv1alpha1.PackageSource{
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 2 * time.Minute},
		},
	}
	if src.Spec.EffectiveInterval() != 2*time.Minute {
		t.Fatalf("got %s, want 2m", src.Spec.EffectiveInterval())
	}

	reqDigest := true
	fnSrc := &kilnv1alpha1.FunctionSource{
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:      "ghcr.io/org/fn/*",
			RequireDigest: &reqDigest,
			SecretRef:     &kilnv1alpha1.LocalObjectReference{Name: "reg-creds"},
		},
	}
	if !fnSrc.Spec.ShouldRequireDigest() {
		t.Fatalf("expected FunctionSource ShouldRequireDigest() == true")
	}
	cp := fnSrc.DeepCopy()
	*cp.Spec.RequireDigest = false
	cp.Spec.SecretRef.Name = "changed"
	if !*fnSrc.Spec.RequireDigest || fnSrc.Spec.SecretRef.Name != "reg-creds" {
		t.Fatalf("DeepCopy aliased pointer fields on FunctionSource")
	}
}
