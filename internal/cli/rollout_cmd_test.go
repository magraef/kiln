package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newFakeRolloutApplyClient(t *testing.T, objs ...*kilnv1alpha1.PackageDeployment) (*apply.Client, *dynamicfake.FakeDynamicClient) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	rawObjs := make([]runtime.Object, 0, len(objs))
	for _, pd := range objs {
		pdCopy := pd.DeepCopy()
		pdCopy.APIVersion = kilnv1alpha1.GroupVersion.String()
		pdCopy.Kind = kilnv1alpha1.KindPackageDeployment
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pdCopy)
		if err != nil {
			t.Fatalf("ToUnstructured: %v", err)
		}
		rawObjs = append(rawObjs, &unstructured.Unstructured{Object: m})
	}

	dyn := dynamicfake.NewSimpleDynamicClient(scheme, rawObjs...)
	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{kilnv1alpha1.GroupVersion})
	mapper.AddSpecific(
		kilnv1alpha1.GroupVersion.WithKind(kilnv1alpha1.KindPackageDeployment),
		kilnv1alpha1.GroupVersion.WithResource("packagedeployments"),
		kilnv1alpha1.GroupVersion.WithResource("packagedeployments"),
		apimeta.RESTScopeNamespace,
	)
	return apply.NewClient(dyn, mapper), dyn
}

func TestCLI_RolloutHistoryUndoAndResume(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	pd := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-frontend", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef: kilnv1alpha1.SourceReference{Name: "platform-git"},
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAppliedRevision:   "main@9f3a1c2d4e8b7a6c",
			LastAttemptedRevision: "main@9f3a1c2d4e8b7a6c",
			History: []kilnv1alpha1.RolloutHistoryEntry{
				{
					Revision:   "main@9f3a1c2d4e8b7a6c",
					Digest:     "sha256:9f3a1c2d4e8b7a6c",
					Message:    "feat: redesign checkout header",
					Author:     "alice",
					DeployedAt: metav1.NewTime(now.Add(-5 * time.Minute)),
				},
				{
					Revision:   "main@4d2e8a1b7c9f0e11",
					Digest:     "sha256:4d2e8a1b7c9f0e11",
					Message:    "fix: retry payment webhook",
					Author:     "bob",
					DeployedAt: metav1.NewTime(now.Add(-2 * time.Hour)),
				},
				{
					Revision:   "main@1a0b2c3d4e5f6789",
					Digest:     "sha256:1a0b2c3d4e5f6789",
					Message:    "chore: bump base image",
					Author:     "carol",
					DeployedAt: metav1.NewTime(now.Add(-24 * time.Hour)),
				},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ReconciliationSucceeded",
					Message:            "ready",
					LastTransitionTime: metav1.NewTime(now),
				},
			},
		},
	}

	applyClient, dyn := newFakeRolloutApplyClient(t, pd)
	factory := func(_, _ string) (*apply.Client, error) { return applyClient, nil }
	pdGVR := kilnv1alpha1.GroupVersion.WithResource("packagedeployments")

	// 1. kiln rollout history
	var out, errOut bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithApplyClientFactory(factory), cli.WithOutput(&out, &errOut))
	cmd.SetArgs([]string{"rollout", "history", "web-frontend", "-n", "prod"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rollout history failed: %v (stderr=%s)", err, errOut.String())
	}
	histOut := out.String()
	for _, want := range []string{"web-frontend", "9f3a1c2d4e8b", "feat: redesign checkout header", "fix: retry payment webhook", "active"} {
		if !strings.Contains(histOut, want) {
			t.Errorf("rollout history output missing %q:\n%s", want, histOut)
		}
	}

	// 2. kiln rollout undo (default picks previous successful entry #2: 4d2e8a1b7c9f0e11)
	out.Reset()
	errOut.Reset()
	cmd = cli.NewRootCommand(cli.WithApplyClientFactory(factory), cli.WithOutput(&out, &errOut))
	cmd.SetArgs([]string{"rollout", "undo", "web-frontend", "-n", "prod"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rollout undo failed: %v (stderr=%s)", err, errOut.String())
	}

	u, err := dyn.Resource(pdGVR).Namespace("prod").Get(context.Background(), "web-frontend", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get after undo: %v", err)
	}
	var updated kilnv1alpha1.PackageDeployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &updated); err != nil {
		t.Fatalf("FromUnstructured: %v", err)
	}
	if updated.Spec.PinnedRevision == nil || updated.Spec.PinnedRevision.Revision != "main@4d2e8a1b7c9f0e11" {
		t.Fatalf("pinnedRevision = %+v, want main@4d2e8a1b7c9f0e11", updated.Spec.PinnedRevision)
	}
	if updated.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] == "" {
		t.Errorf("expected reconcile annotation to be set by rollout undo")
	}

	// 3. kiln rollout undo --to 1a0b2c3 (SHA prefix match selects #3)
	out.Reset()
	errOut.Reset()
	cmd = cli.NewRootCommand(cli.WithApplyClientFactory(factory), cli.WithOutput(&out, &errOut))
	cmd.SetArgs([]string{"rollout", "undo", "web-frontend", "-n", "prod", "--to", "1a0b2c3"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rollout undo --to failed: %v (stderr=%s)", err, errOut.String())
	}
	u, _ = dyn.Resource(pdGVR).Namespace("prod").Get(context.Background(), "web-frontend", metav1.GetOptions{})
	updated = kilnv1alpha1.PackageDeployment{}
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &updated)
	if updated.Spec.PinnedRevision == nil || updated.Spec.PinnedRevision.Revision != "main@1a0b2c3d4e5f6789" {
		t.Fatalf("pinnedRevision after --to = %+v, want main@1a0b2c3d4e5f6789", updated.Spec.PinnedRevision)
	}

	// 4. kiln rollout resume clears pinnedRevision
	out.Reset()
	errOut.Reset()
	cmd = cli.NewRootCommand(cli.WithApplyClientFactory(factory), cli.WithOutput(&out, &errOut))
	cmd.SetArgs([]string{"rollout", "resume", "web-frontend", "-n", "prod"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rollout resume failed: %v (stderr=%s)", err, errOut.String())
	}
	u, _ = dyn.Resource(pdGVR).Namespace("prod").Get(context.Background(), "web-frontend", metav1.GetOptions{})
	updated = kilnv1alpha1.PackageDeployment{}
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &updated)
	if updated.Spec.PinnedRevision != nil {
		t.Fatalf("expected pinnedRevision to be cleared after resume, got %+v", updated.Spec.PinnedRevision)
	}
}

func TestCLI_RolloutUndoAfterFailedAttemptTargetsLastGood(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	pd := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics-worker", Namespace: "staging"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef: kilnv1alpha1.SourceReference{Name: "platform-git", Namespace: "prod"},
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAttemptedRevision: "main@deadbeef00001111",
			LastAppliedRevision:   "main@7c8d9e0f1a2b3c4d",
			History: []kilnv1alpha1.RolloutHistoryEntry{
				{
					Revision:   "main@7c8d9e0f1a2b3c4d",
					Digest:     "sha256:7c8d9e0f1a2b3c4d",
					Message:    "fix: clickhouse connection pool",
					Author:     "dana",
					DeployedAt: metav1.NewTime(now.Add(-1 * time.Hour)),
				},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionFalse,
					Reason:             "ApplyFailed",
					Message:            "CrashLoopBackOff",
					LastTransitionTime: metav1.NewTime(now),
				},
			},
		},
	}

	applyClient, dyn := newFakeRolloutApplyClient(t, pd)
	factory := func(_, _ string) (*apply.Client, error) { return applyClient, nil }
	pdGVR := kilnv1alpha1.GroupVersion.WithResource("packagedeployments")

	var out, errOut bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithApplyClientFactory(factory), cli.WithOutput(&out, &errOut))
	cmd.SetArgs([]string{"rollout", "undo", "analytics-worker", "-n", "staging"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rollout undo on failed deployment failed: %v", err)
	}

	u, _ := dyn.Resource(pdGVR).Namespace("staging").Get(context.Background(), "analytics-worker", metav1.GetOptions{})
	var updated kilnv1alpha1.PackageDeployment
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &updated)
	if updated.Spec.PinnedRevision == nil || updated.Spec.PinnedRevision.Revision != "main@7c8d9e0f1a2b3c4d" {
		t.Fatalf("pinnedRevision = %+v, want last known-good main@7c8d9e0f1a2b3c4d", updated.Spec.PinnedRevision)
	}
}
