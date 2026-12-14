package ui_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/ui"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type testUIDeps struct {
	ctrlClient  client.Client
	applyClient *apply.Client
	kubeClient  kubernetes.Interface
	logFetcher  ui.LogFetcher
	now         time.Time
}

func newTestUIDeps(t *testing.T) testUIDeps {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme corev1: %v", err)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme kiln: %v", err)
	}

	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	reconcileTime := metav1.NewTime(now.Add(-3 * time.Minute))
	gitReconcileTime := metav1.NewTime(now.Add(-90 * time.Second))

	ociSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-oci", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageSourceSpec{
			OCI: &kilnv1alpha1.OCISource{
				URL: "oci://ghcr.io/acme/packages",
				Ref: kilnv1alpha1.OCIRef{Semver: "^1.8.0"},
			},
		},
		Status: kilnv1alpha1.PackageSourceStatus{
			Artifact: &kilnv1alpha1.Artifact{
				Revision:       "v1.8.2@sha256:8f2a1234567890abcdef",
				Digest:         "sha256:8f2a1234567890abcdef",
				LastUpdateTime: reconcileTime,
				Size:           90112,
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ArtifactReady",
					Message:            "artifact ready",
					LastTransitionTime: reconcileTime,
				},
			},
		},
	}

	gitSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-git", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 2 * time.Minute},
			Git: &kilnv1alpha1.GitSource{
				URL:        "https://github.com/acme/platform-apps.git",
				Ref:        kilnv1alpha1.GitRef{Branch: "main"},
				SparsePath: "apps/",
			},
		},
		Status: kilnv1alpha1.PackageSourceStatus{
			Artifact: &kilnv1alpha1.Artifact{
				Revision:       "main@9f3a1c2d4e8b7a6c",
				Digest:         "sha256:9f3a1c2d4e8b7a6c11223344",
				Message:        "feat: redesign checkout header",
				Author:         "Alice Meyer",
				LastUpdateTime: gitReconcileTime,
				Size:           45056,
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ArtifactReady",
					Message:            "fetched commit 9f3a1c2 from branch main",
					LastTransitionTime: gitReconcileTime,
				},
			},
		},
	}

	readyDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "payments-api", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "platform-oci"},
			Path:            "./apps/payments",
			TargetNamespace: "prod",
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAppliedRevision: "v1.8.2@sha256:8f2a1234567890abcdef",
			LastReconcileTime:   &reconcileTime,
			History: []kilnv1alpha1.RolloutHistoryEntry{
				{
					Revision:   "v1.8.2@sha256:8f2a1234567890abcdef",
					Digest:     "sha256:8f2a1234567890abcdef",
					Message:    "fix: idempotency key validation on webhooks",
					Author:     "release-bot",
					DeployedAt: reconcileTime,
				},
				{
					Revision:   "v1.8.1@sha256:5e4d3c2b1a0987654321",
					Digest:     "sha256:5e4d3c2b1a0987654321",
					Message:    "perf: increase pg connection pool to 32",
					Author:     "release-bot",
					DeployedAt: metav1.NewTime(now.Add(-4 * time.Hour)),
				},
				{
					Revision:   "v1.8.0@sha256:11223344556677889900",
					Digest:     "sha256:11223344556677889900",
					Message:    "feat: add SEPA instant payout support",
					Author:     "release-bot",
					DeployedAt: metav1.NewTime(now.Add(-26 * time.Hour)),
				},
			},
			Inventory: []kilnv1alpha1.InventoryEntry{
				{Group: "", Version: "v1", Kind: "ConfigMap", Namespace: "prod", Name: "payments-cfg", Wave: 0},
				{Group: "", Version: "v1", Kind: "Secret", Namespace: "prod", Name: "payments-db", Wave: 0},
				{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "prod", Name: "payments-api", Wave: 1},
				{Group: "", Version: "v1", Kind: "Service", Namespace: "prod", Name: "payments-api", Wave: 1},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ReconciliationSucceeded",
					Message:            "applied 4 resource(s)",
					LastTransitionTime: reconcileTime,
				},
			},
		},
	}

	gitReadyDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-frontend", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "platform-git"},
			Path:            "./apps/web-frontend",
			TargetNamespace: "prod",
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAppliedRevision: "main@9f3a1c2d4e8b7a6c",
			LastReconcileTime:   &gitReconcileTime,
			History: []kilnv1alpha1.RolloutHistoryEntry{
				{
					Revision:   "main@9f3a1c2d4e8b7a6c",
					Digest:     "sha256:9f3a1c2d4e8b7a6c11223344",
					Message:    "feat: redesign checkout header",
					Author:     "Alice Meyer",
					DeployedAt: gitReconcileTime,
				},
				{
					Revision:   "main@4d2e8a1b7c9f0e11",
					Digest:     "sha256:4d2e8a1b7c9f0e1155667788",
					Message:    "fix: preserve locale cookie on redirect",
					Author:     "Bob Schulz",
					DeployedAt: metav1.NewTime(now.Add(-3 * time.Hour)),
				},
				{
					Revision:   "main@1a0b2c3d4e5f6789",
					Digest:     "sha256:1a0b2c3d4e5f678999aabbcc",
					Message:    "chore: upgrade nginx base image to 1.27",
					Author:     "Carol Novak",
					DeployedAt: metav1.NewTime(now.Add(-20 * time.Hour)),
				},
			},
			Inventory: []kilnv1alpha1.InventoryEntry{
				{Group: "", Version: "v1", Kind: "ConfigMap", Namespace: "prod", Name: "web-frontend-cfg", Wave: 0},
				{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "prod", Name: "web-frontend", Wave: 1},
				{Group: "", Version: "v1", Kind: "Service", Namespace: "prod", Name: "web-frontend", Wave: 1},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ReconciliationSucceeded",
					Message:            "applied 3 resource(s) from Git",
					LastTransitionTime: gitReconcileTime,
				},
			},
		},
	}

	failedDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics-worker", Namespace: "staging"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "platform-git", Namespace: "prod"},
			Path:            "./apps/analytics-worker",
			TargetNamespace: "staging",
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAttemptedRevision: "main@9f3a1c2d4e8b7a6c",
			LastAppliedRevision:   "main@7c8d9e0f1a2b3c4d",
			LastReconcileTime:     &gitReconcileTime,
			History: []kilnv1alpha1.RolloutHistoryEntry{
				{
					Revision:   "main@7c8d9e0f1a2b3c4d",
					Digest:     "sha256:7c8d9e0f1a2b3c4d11223344",
					Message:    "fix: clickhouse connection pool backoff",
					Author:     "Dana Weber",
					DeployedAt: metav1.NewTime(now.Add(-2 * time.Hour)),
				},
				{
					Revision:   "main@3e4f5a6b7c8d9e01",
					Digest:     "sha256:3e4f5a6b7c8d9e0155667788",
					Message:    "feat: batch ingestion metrics",
					Author:     "Alice Meyer",
					DeployedAt: metav1.NewTime(now.Add(-9 * time.Hour)),
				},
			},
			Inventory: []kilnv1alpha1.InventoryEntry{
				{Group: "", Version: "v1", Kind: "ConfigMap", Namespace: "staging", Name: "analytics-cfg", Wave: 0},
				{Group: "", Version: "v1", Kind: "Secret", Namespace: "staging", Name: "analytics-db", Wave: 0},
				{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "staging", Name: "analytics-worker", Wave: 1},
				{Group: "", Version: "v1", Kind: "Service", Namespace: "staging", Name: "analytics-metrics", Wave: 1},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionFalse,
					Reason:             "ApplyFailed",
					Message:            "health timeout Deployment/analytics-worker (CrashLoopBackOff)",
					LastTransitionTime: gitReconcileTime,
				},
			},
		},
	}

	outOfSyncDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "billing-service", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "platform-git"},
			Path:            "./apps/billing",
			TargetNamespace: "prod",
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAppliedRevision: "main@4d2e8a1b7c9f0e11",
			LastReconcileTime:   &reconcileTime,
			Inventory: []kilnv1alpha1.InventoryEntry{
				{Group: "", Version: "v1", Kind: "ConfigMap", Namespace: "prod", Name: "payments-cfg", Wave: 0},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ReconciliationSucceeded",
					Message:            "applied 1 resource(s)",
					LastTransitionTime: reconcileTime,
				},
			},
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(ociSrc, gitSrc, readyDep, gitReadyDep, outOfSyncDep, failedDep).
		Build()

	liveObjects := []runtime.Object{
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "payments-cfg", "namespace": "prod"},
				"data":       map[string]any{"LOG_LEVEL": "info", "HTTP_PORT": "8080"},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": "payments-db", "namespace": "prod"},
				"data":       map[string]any{"password": "c3VwZXItc2VjcmV0LXBhc3N3b3Jk"},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": "cluster-admin-token", "namespace": "kube-system"},
				"data":       map[string]any{"token": "dG9wLXNlY3JldA=="},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "payments-api", "namespace": "prod", "generation": int64(2)},
				"spec": map[string]any{
					"replicas": int64(3),
					"selector": map[string]any{
						"matchLabels": map[string]any{"app": "payments-api"},
					},
				},
				"status": map[string]any{
					"observedGeneration": int64(2),
					"updatedReplicas":    int64(3),
					"readyReplicas":      int64(3),
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Service",
				"metadata":   map[string]any{"name": "payments-api", "namespace": "prod"},
				"spec": map[string]any{
					"type":     "ClusterIP",
					"selector": map[string]any{"app": "payments-api"},
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "web-frontend-cfg", "namespace": "prod"},
				"data":       map[string]any{"API_BASE_URL": "https://api.prod.internal"},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "web-frontend", "namespace": "prod", "generation": int64(4)},
				"spec": map[string]any{
					"replicas": int64(2),
					"selector": map[string]any{
						"matchLabels": map[string]any{"app": "web-frontend"},
					},
				},
				"status": map[string]any{
					"observedGeneration": int64(4),
					"updatedReplicas":    int64(2),
					"readyReplicas":      int64(2),
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Service",
				"metadata":   map[string]any{"name": "web-frontend", "namespace": "prod"},
				"spec": map[string]any{
					"type":     "ClusterIP",
					"selector": map[string]any{"app": "web-frontend"},
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "analytics-cfg", "namespace": "staging"},
				"data":       map[string]any{"BATCH_SIZE": "500", "CLICKHOUSE_HOST": "clickhouse.staging.svc"},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": "analytics-db", "namespace": "staging"},
				"data":       map[string]any{"dsn": "cG9zdGdyZXM6Ly9hbmFseXRpY3M6c2VjcmV0QGRiOjU0MzI="},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "analytics-worker", "namespace": "staging", "generation": int64(3)},
				"spec": map[string]any{
					"replicas": int64(2),
					"selector": map[string]any{
						"matchLabels": map[string]any{"app": "analytics-worker"},
					},
				},
				"status": map[string]any{
					"observedGeneration":  int64(3),
					"replicas":            int64(2),
					"updatedReplicas":     int64(2),
					"readyReplicas":       int64(1),
					"unavailableReplicas": int64(1),
					"conditions": []any{
						map[string]any{
							"type":    "Progressing",
							"status":  "False",
							"reason":  "ProgressDeadlineExceeded",
							"message": `ReplicaSet "analytics-worker-6d9f4c" has timed out progressing.`,
						},
						map[string]any{
							"type":    "Available",
							"status":  "False",
							"reason":  "MinimumReplicasUnavailable",
							"message": "Deployment does not have minimum availability.",
						},
					},
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Service",
				"metadata":   map[string]any{"name": "analytics-metrics", "namespace": "staging"},
				"spec": map[string]any{
					"type":     "ClusterIP",
					"selector": map[string]any{"app": "analytics-worker"},
				},
			},
		},
	}

	dynScheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(dynScheme, liveObjects...)
	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "apps", Version: "v1"},
	})
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
		apimeta.RESTScopeNamespace,
	)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"},
		apimeta.RESTScopeNamespace,
	)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"},
		apimeta.RESTScopeNamespace,
	)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
		schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		apimeta.RESTScopeNamespace,
	)

	kubeClient := k8sfake.NewClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-api-5c8b7f-a1b2",
				Namespace: "prod",
				Labels:    map[string]string{"app": "payments-api"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "api"},
					{Name: "envoy-sidecar"},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "api", Ready: true, RestartCount: 0},
					{Name: "envoy-sidecar", Ready: true, RestartCount: 0},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-api-5c8b7f-c3d4",
				Namespace: "prod",
				Labels:    map[string]string{"app": "payments-api"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "api"},
					{Name: "envoy-sidecar"},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "api", Ready: true, RestartCount: 0},
					{Name: "envoy-sidecar", Ready: true, RestartCount: 0},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "web-frontend-7b9d4e-x1y2",
				Namespace: "prod",
				Labels:    map[string]string{"app": "web-frontend"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "nginx"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "nginx", Ready: true, RestartCount: 0},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-worker-6d9f4c-k2p8",
				Namespace: "staging",
				Labels:    map[string]string{"app": "analytics-worker"},
			},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "db-migrate"}},
				Containers:     []corev1.Container{{Name: "worker"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name:  "db-migrate",
						Ready: true,
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
						},
					},
				},
				ContainerStatuses: []corev1.ContainerStatus{
					{
						Name:         "worker",
						Ready:        false,
						RestartCount: 5,
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{
								Reason:  "CrashLoopBackOff",
								Message: "back-off 2m40s restarting failed container=worker",
							},
						},
					},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-worker-6d9f4c-m9q1",
				Namespace: "staging",
				Labels:    map[string]string{"app": "analytics-worker"},
			},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "db-migrate"}},
				Containers:     []corev1.Container{{Name: "worker"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "worker", Ready: true, RestartCount: 0},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "coredns-abc123",
				Namespace: "kube-system",
				Labels:    map[string]string{"k8s-app": "kube-dns"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "coredns"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-pd-reconciled",
				Namespace: "prod",
				UID:       types.UID("ev-1"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      kilnv1alpha1.KindPackageDeployment,
				Name:      "payments-api",
				Namespace: "prod",
			},
			Type:          corev1.EventTypeNormal,
			Reason:        "Reconciled",
			Message:       "applied 4 resource(s) at revision v1.8.2",
			Count:         1,
			LastTimestamp: reconcileTime,
			Source:        corev1.EventSource{Component: "kilnd"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-dep-scale",
				Namespace: "prod",
				UID:       types.UID("ev-2"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Deployment",
				Name:      "payments-api",
				Namespace: "prod",
			},
			Type:          corev1.EventTypeNormal,
			Reason:        "ScalingReplicaSet",
			Message:       "Scaled up replica set payments-api-5c8b7f to 3",
			Count:         1,
			LastTimestamp: reconcileTime,
			Source:        corev1.EventSource{Component: "deployment-controller"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-pd-failed",
				Namespace: "staging",
				UID:       types.UID("ev-3"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      kilnv1alpha1.KindPackageDeployment,
				Name:      "analytics-worker",
				Namespace: "staging",
			},
			Type:          corev1.EventTypeWarning,
			Reason:        "HealthTimeout",
			Message:       "Deployment/analytics-worker failed health check: ProgressDeadlineExceeded",
			Count:         2,
			LastTimestamp: gitReconcileTime,
			Source:        corev1.EventSource{Component: "kilnd"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-dep-scale",
				Namespace: "staging",
				UID:       types.UID("ev-4"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Deployment",
				Name:      "analytics-worker",
				Namespace: "staging",
			},
			Type:          corev1.EventTypeNormal,
			Reason:        "ScalingReplicaSet",
			Message:       "Scaled up replica set analytics-worker-6d9f4c to 2",
			Count:         1,
			LastTimestamp: metav1.NewTime(now.Add(-4 * time.Minute)),
			Source:        corev1.EventSource{Component: "deployment-controller"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-pod-backoff",
				Namespace: "staging",
				UID:       types.UID("ev-5"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Pod",
				Name:      "analytics-worker-6d9f4c-k2p8",
				Namespace: "staging",
			},
			Type:          corev1.EventTypeWarning,
			Reason:        "BackOff",
			Message:       "Back-off restarting failed container worker in pod analytics-worker-6d9f4c-k2p8_staging",
			Count:         6,
			LastTimestamp: metav1.NewTime(now.Add(-20 * time.Second)),
			Source:        corev1.EventSource{Component: "kubelet"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-pod-pulled",
				Namespace: "staging",
				UID:       types.UID("ev-6"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Pod",
				Name:      "analytics-worker-6d9f4c-k2p8",
				Namespace: "staging",
			},
			Type:          corev1.EventTypeNormal,
			Reason:        "Pulled",
			Message:       `Successfully pulled image "ghcr.io/acme/analytics-worker:9f3a1c2" in 1.4s`,
			Count:         1,
			LastTimestamp: metav1.NewTime(now.Add(-3 * time.Minute)),
			Source:        corev1.EventSource{Component: "kubelet"},
		},
		&corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kube-system-unrelated",
				Namespace: "kube-system",
				UID:       types.UID("ev-7"),
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Pod",
				Name:      "coredns-abc123",
				Namespace: "kube-system",
			},
			Type:          corev1.EventTypeNormal,
			Reason:        "Started",
			Message:       "Started container coredns",
			Count:         1,
			LastTimestamp: reconcileTime,
			Source:        corev1.EventSource{Component: "kubelet"},
		},
	)

	logFetcher := func(_ context.Context, namespace, pod, container string, _ int64, previous bool) (string, error) {
		switch {
		case namespace == "staging" && pod == "analytics-worker-6d9f4c-k2p8" && container == "db-migrate":
			return strings.Join([]string{
				"2026-12-11T21:56:11.012Z INFO  db-migrate: connecting to clickhouse.staging.svc:9000",
				"2026-12-11T21:56:11.482Z INFO  db-migrate: schema version 42 already applied",
				"2026-12-11T21:56:11.484Z INFO  db-migrate: migration complete, exiting 0",
			}, "\n"), nil
		case namespace == "staging" && pod == "analytics-worker-6d9f4c-k2p8" && previous:
			return strings.Join([]string{
				"2026-12-11T21:58:02.104Z INFO  worker: starting analytics-worker commit=9f3a1c2 batch_size=500",
				"2026-12-11T21:58:02.215Z INFO  worker: dialing clickhouse.staging.svc:9000",
				"2026-12-11T21:58:07.216Z ERROR worker: dial tcp 10.96.44.18:9000: i/o timeout (attempt 3/3)",
				"2026-12-11T21:58:07.217Z FATAL worker: unable to initialize ingestion sink; exiting with code 1",
			}, "\n"), nil
		case namespace == "staging" && pod == "analytics-worker-6d9f4c-k2p8":
			return strings.Join([]string{
				"2026-12-11T21:59:31.008Z INFO  worker: starting analytics-worker commit=9f3a1c2 batch_size=500",
				"2026-12-11T21:59:31.119Z WARN  worker: retrying connection to clickhouse.staging.svc:9000",
				"2026-12-11T21:59:36.120Z ERROR worker: dial tcp 10.96.44.18:9000: connection refused",
				"2026-12-11T21:59:36.121Z FATAL worker: crash loop threshold reached; exiting with code 1",
			}, "\n"), nil
		case namespace == "prod" && strings.HasPrefix(pod, "payments-api-") && container == "envoy-sidecar":
			return strings.Join([]string{
				"2026-12-11T21:58:12.001Z [info][main] envoy ready listening on 0.0.0.0:15001",
				"2026-12-11T21:59:40.442Z [info][http] GET /healthz 200 1ms upstream=127.0.0.1:8080",
			}, "\n"), nil
		case namespace == "prod" && strings.HasPrefix(pod, "payments-api-"):
			return strings.Join([]string{
				"2026-12-11T21:57:04.112Z INFO  payments-api: listening on :8080 revision=v1.8.2",
				"2026-12-11T21:58:51.903Z INFO  payments-api: processed webhook id=evt_9281a latency_ms=14",
				"2026-12-11T21:59:40.441Z INFO  payments-api: GET /healthz status=200",
			}, "\n"), nil
		case namespace == "prod" && strings.HasPrefix(pod, "web-frontend-"):
			return strings.Join([]string{
				"2026-12-11T21:58:30.002Z INFO  nginx: serving static bundle from Git commit 9f3a1c2",
				"2026-12-11T21:59:51.114Z INFO  nginx: GET / 200 2ms",
			}, "\n"), nil
		default:
			return fmt.Sprintf("2026-12-11T21:59:59Z INFO  %s/%s: container running", pod, container), nil
		}
	}

	return testUIDeps{
		ctrlClient:  ctrlClient,
		applyClient: apply.NewClient(dyn, mapper),
		kubeClient:  kubeClient,
		logFetcher:  logFetcher,
		now:         now,
	}
}

func newTestUIServer(t *testing.T, isReadOnly bool) (*ui.Server, client.Client) {
	t.Helper()
	deps := newTestUIDeps(t)

	srv, err := ui.New(ui.Options{
		BindAddress: "127.0.0.1:0",
		Version:     "v0.4.0-test",
		IsReadOnly:  isReadOnly,
		Client:      deps.ctrlClient,
		APIReader:   deps.ctrlClient,
		ApplyClient: deps.applyClient,
		KubeClient:  deps.kubeClient,
		LogFetcher:  deps.logFetcher,
		Now:         func() time.Time { return deps.now },
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	return srv, deps.ctrlClient
}

func TestUI_OverviewAndFiltering(t *testing.T) {
	t.Parallel()
	srv, _ := newTestUIServer(t, false)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"payments-api", "web-frontend", "analytics-worker", "platform-git", "SSE Live", "kiln-theme", "v0.4.0-test"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}

	if strings.Contains(body, "kiln-summary-grid") {
		t.Errorf("GET / should not render removed summary strip")
	}

	// Filter by status=Failed — partial must return only the cards list so the search input keeps focus
	req = httptest.NewRequest(http.MethodGet, "/partials/deployments?status=Failed", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/deployments?status=Failed status = %d, want 200", rec.Code)
	}
	filtered := rec.Body.String()
	if strings.Contains(filtered, "deployments-filter-form") {
		t.Errorf("deployments partial must not include filter form (breaks search input focus)")
	}
	if !strings.Contains(filtered, "analytics-worker") {
		t.Errorf("expected analytics-worker in Failed filter")
	}
	if strings.Contains(filtered, "payments-api") {
		t.Errorf("did not expect Ready deployment payments-api in Failed filter")
	}

	// Verify both OCI and Git sources appear on /sources
	req = httptest.NewRequest(http.MethodGet, "/sources", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources status = %d, want 200", rec.Code)
	}
	sourcesBody := rec.Body.String()
	for _, want := range []string{"platform-oci", "platform-git", "https://github.com/acme/platform-apps.git", "branch: main"} {
		if !strings.Contains(sourcesBody, want) {
			t.Errorf("GET /sources missing %q", want)
		}
	}
}

func TestUI_DetailWaveBoardAndSecretRedaction(t *testing.T) {
	t.Parallel()
	srv, _ := newTestUIServer(t, false)

	req := httptest.NewRequest(http.MethodGet, "/deployments/prod/payments-api", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Wave 0", "Wave 1", "payments-cfg", "payments-db", "Current"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}

	// Inspect owned Secret -> data MUST be redacted!
	req = httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/prod/payments-api/resource?version=v1&kind=Secret&namespace=prod&name=payments-db",
		nil,
	)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("inspect Secret status = %d, want 200", rec.Code)
	}
	secretHTML := rec.Body.String()
	if strings.Contains(secretHTML, "c3VwZXItc2VjcmV0LXBhc3N3b3Jk") {
		t.Fatalf("plaintext secret leaked in UI inspector output!")
	}
	if !strings.Contains(secretHTML, "redacted:sha256:") {
		t.Errorf("expected redacted sha256 marker in Secret inspector output:\n%s", secretHTML)
	}

	// Inspect unowned Secret -> MUST return 404
	req = httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/prod/payments-api/resource?version=v1&kind=Secret&namespace=kube-system&name=cluster-admin-token",
		nil,
	)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("inspecting unowned Secret returned %d, want 404", rec.Code)
	}
}

func TestUI_ResourceInspectorEventsAndLogs(t *testing.T) {
	t.Parallel()
	srv, _ := newTestUIServer(t, false)

	// 1. Events tab on failing Git-backed Deployment shows both Deployment & crashing Pod events + Pod summary
	req := httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/staging/analytics-worker/resource?group=apps&version=v1&kind=Deployment&namespace=staging&name=analytics-worker&tab=events",
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resource events tab status = %d, want 200", rec.Code)
	}
	eventsHTML := rec.Body.String()
	for _, want := range []string{
		"analytics-worker-6d9f4c-k2p8",
		"CrashLoopBackOff",
		"BackOff",
		"ScalingReplicaSet",
		"Pod/analytics-worker-6d9f4c-k2p8",
		"Deployment/analytics-worker",
	} {
		if !strings.Contains(eventsHTML, want) {
			t.Errorf("resource events tab missing %q", want)
		}
	}
	if strings.Contains(eventsHTML, "coredns-abc123") {
		t.Errorf("resource events tab leaked unrelated kube-system Pod event")
	}

	// 2. Logs tab automatically selects the unhealthy crashing pod first
	req = httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/staging/analytics-worker/resource?group=apps&version=v1&kind=Deployment&namespace=staging&name=analytics-worker&tab=logs",
		nil,
	)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resource logs tab status = %d, want 200", rec.Code)
	}
	logsHTML := rec.Body.String()
	for _, want := range []string{
		"analytics-worker-6d9f4c-k2p8",
		"db-migrate",
		"worker",
		"connection refused",
	} {
		if !strings.Contains(logsHTML, want) {
			t.Errorf("resource logs tab missing %q", want)
		}
	}

	// 3. Dedicated logs partial supports previous=true and container switching
	req = httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/staging/analytics-worker/resource/logs?group=apps&version=v1&kind=Deployment&namespace=staging&name=analytics-worker&pod=analytics-worker-6d9f4c-k2p8&container=worker&previous=true",
		nil,
	)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("previous logs partial status = %d, want 200", rec.Code)
	}
	prevHTML := rec.Body.String()
	if !strings.Contains(prevHTML, "unable to initialize ingestion sink") {
		t.Errorf("expected previous crash logs, got:\n%s", prevHTML)
	}

	// 4. Requesting logs for an unowned pod is rejected cleanly
	req = httptest.NewRequest(
		http.MethodGet,
		"/partials/deployments/staging/analytics-worker/resource/logs?group=apps&version=v1&kind=Deployment&namespace=staging&name=analytics-worker&pod=coredns-abc123",
		nil,
	)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unowned pod log request status = %d, want 200 with error banner", rec.Code)
	}
	unownedHTML := rec.Body.String()
	if !strings.Contains(unownedHTML, "does not belong to Deployment/analytics-worker") {
		t.Errorf("expected ownership rejection message, got:\n%s", unownedHTML)
	}
	if strings.Contains(unownedHTML, "container running") {
		t.Errorf("leaked logs for unowned pod!")
	}
}

func TestUI_ActionsAndCSRFAndReadOnly(t *testing.T) {
	t.Parallel()
	srv, ctrlClient := newTestUIServer(t, false)

	// 1. Missing HX-Request header rejected (CSRF guard)
	req := httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/payments-api/sync", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without HX-Request status = %d, want 403", rec.Code)
	}

	// 2. Cross-site Sec-Fetch-Site rejected
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/payments-api/sync", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST status = %d, want 403", rec.Code)
	}

	// 3. Valid Sync Source + App patches both CRDs
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/payments-api/sync?withSource=true", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid sync POST status = %d, want 200", rec.Code)
	}

	var pd kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "payments-api"}, &pd); err != nil {
		t.Fatalf("Get PackageDeployment: %v", err)
	}
	if pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] == "" {
		t.Errorf("expected %s annotation to be set on PackageDeployment", kilnv1alpha1.ReconcileRequestedAtAnnotation)
	}

	var src kilnv1alpha1.PackageSource
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "platform-oci"}, &src); err != nil {
		t.Fatalf("Get PackageSource: %v", err)
	}
	if src.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] == "" {
		t.Errorf("expected %s annotation to be set on PackageSource", kilnv1alpha1.ReconcileRequestedAtAnnotation)
	}

	// 4. Suspend toggle works
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/payments-api/suspend", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("suspend POST status = %d, want 200", rec.Code)
	}
	_ = ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "payments-api"}, &pd)
	if !pd.Spec.Suspend {
		t.Errorf("expected PackageDeployment.Spec.Suspend to be toggled true")
	}

	// 5. Read-only mode blocks mutations
	roSrv, _ := newTestUIServer(t, true)
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/payments-api/sync", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only POST status = %d, want 403", rec.Code)
	}
}

func TestUI_RolloutHistoryRollbackAndResume(t *testing.T) {
	t.Parallel()
	srv, ctrlClient := newTestUIServer(t, false)

	// 1. History tab renders stored successful rollouts and commit messages
	req := httptest.NewRequest(http.MethodGet, "/deployments/prod/web-frontend?tab=history", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET history tab status = %d, want 200", rec.Code)
	}
	histHTML := rec.Body.String()
	for _, want := range []string{
		"Successful Rollout History (3)",
		"feat: redesign checkout header",
		"fix: preserve locale cookie on redirect",
		"Alice Meyer",
		"Rollback",
	} {
		if !strings.Contains(histHTML, want) {
			t.Errorf("history tab missing %q", want)
		}
	}

	// 2. Reject rollback to unknown revision not present in status.history
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/web-frontend/rollback?revision=main@0000000000000000", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback unknown revision status = %d, want 400", rec.Code)
	}

	// 3. Valid rollback pins PackageDeployment and renders Pinned banner on detail page
	req = httptest.NewRequest(
		http.MethodPost,
		"/actions/deployments/prod/web-frontend/rollback?revision=main@4d2e8a1b7c9f0e11&digest=sha256:4d2e8a1b7c9f0e1155667788",
		nil,
	)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback POST status = %d, want 200", rec.Code)
	}

	var pd kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "web-frontend"}, &pd); err != nil {
		t.Fatalf("Get PackageDeployment after rollback: %v", err)
	}
	if pd.Spec.PinnedRevision == nil || pd.Spec.PinnedRevision.Revision != "main@4d2e8a1b7c9f0e11" {
		t.Fatalf("Spec.PinnedRevision = %+v, want main@4d2e8a1b7c9f0e11", pd.Spec.PinnedRevision)
	}

	// Detail header and overview card must show Pinned badge + Resume Latest button
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/web-frontend?tab=history", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	pinnedHTML := rec.Body.String()
	for _, want := range []string{"kiln-pinned-banner", "Resume Latest", "Pinned"} {
		if !strings.Contains(pinnedHTML, want) {
			t.Errorf("pinned detail page missing %q", want)
		}
	}

	// 4. Resume Latest clears Spec.PinnedRevision
	req = httptest.NewRequest(http.MethodPost, "/actions/deployments/prod/web-frontend/resume-latest", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume-latest POST status = %d, want 200", rec.Code)
	}

	pd = kilnv1alpha1.PackageDeployment{}
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "web-frontend"}, &pd); err != nil {
		t.Fatalf("Get PackageDeployment after resume: %v", err)
	}
	if pd.Spec.PinnedRevision != nil {
		t.Fatalf("expected Spec.PinnedRevision to be nil after resume-latest, got %+v", pd.Spec.PinnedRevision)
	}
}

func TestUI_SSEStreamAndStaticAssets(t *testing.T) {
	t.Parallel()
	srv, _ := newTestUIServer(t, false)

	// Static assets served from embed.FS
	for _, asset := range []string{"/static/pico.min.css", "/static/kiln.css", "/static/htmx.min.js", "/static/sse.js"} {
		req := httptest.NewRequest(http.MethodGet, asset, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("GET %s failed: status=%d len=%d", asset, rec.Code, rec.Body.Len())
		}
	}

	// Rendered pages link kiln.css with a content-hash query string, and versioned requests get immutable caching.
	pageReq := httptest.NewRequest(http.MethodGet, "/", nil)
	pageRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pageRec, pageReq)
	if !strings.Contains(pageRec.Body.String(), "/static/kiln.css?v=") {
		t.Errorf("expected rendered page to reference cache-busted /static/kiln.css?v=...")
	}
	verReq := httptest.NewRequest(http.MethodGet, "/static/kiln.css?v=test", nil)
	verRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(verRec, verReq)
	if got := verRec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("versioned static asset Cache-Control = %q, want immutable", got)
	}

	// DevStaticDir disables browser caching so live CSS edits reload immediately.
	devDeps := newTestUIDeps(t)
	devSrv, err := ui.New(ui.Options{
		Client:       devDeps.ctrlClient,
		APIReader:    devDeps.ctrlClient,
		DevStaticDir: "static",
	})
	if err != nil {
		t.Fatalf("ui.New(DevStaticDir): %v", err)
	}
	devCSSReq := httptest.NewRequest(http.MethodGet, "/static/kiln.css", nil)
	devCSSRec := httptest.NewRecorder()
	devSrv.Handler().ServeHTTP(devCSSRec, devCSSReq)
	if got := devCSSRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("DevStaticDir Cache-Control = %q, want no-store", got)
	}

	// Live SSE delivery
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	// Read initial ": connected" comment.
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading sse handshake: %v", err)
	}
	if !strings.HasPrefix(line, ": connected") {
		t.Fatalf("unexpected sse handshake: %q", line)
	}
	_, _ = reader.ReadString('\n')

	srv.Broker().Publish(ui.Event{Name: "deployments-changed", Data: "test"})

	eventLine, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		t.Fatalf("reading sse event: %v", err)
	}
	if strings.TrimSpace(eventLine) != "event: deployments-changed" {
		t.Fatalf("got SSE line %q, want %q", eventLine, "event: deployments-changed")
	}
}

func TestUI_GitSourcePullCommitInfoAndSyncStatuses(t *testing.T) {
	t.Parallel()
	srv, ctrlClient := newTestUIServer(t, false)

	// 1. Overview page uses "Synced" (not "Ready") and exposes "Out of Sync" filter & badge
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	overview := rec.Body.String()
	for _, want := range []string{
		`value="Synced"`,
		`value="Out of Sync"`,
		"billing-service",
		"kiln-badge-outofsync",
		"Out of Sync",
	} {
		if !strings.Contains(overview, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(overview, `value="Ready"`) {
		t.Errorf("GET / status filter should rename Ready to Synced")
	}

	// 2. Filtering by status=Synced returns synced deployments only
	req = httptest.NewRequest(http.MethodGet, "/partials/deployments?status=Synced", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/deployments?status=Synced status = %d, want 200", rec.Code)
	}
	syncedHTML := rec.Body.String()
	for _, want := range []string{"payments-api", "web-frontend"} {
		if !strings.Contains(syncedHTML, want) {
			t.Errorf("Synced filter missing %q", want)
		}
	}
	for _, unwanted := range []string{"billing-service", "analytics-worker"} {
		if strings.Contains(syncedHTML, unwanted) {
			t.Errorf("Synced filter should not include %q", unwanted)
		}
	}

	// 3. Filtering by status=Out+of+Sync returns drifted deployments
	req = httptest.NewRequest(http.MethodGet, "/partials/deployments?status=Out+of+Sync", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/deployments?status=Out+of+Sync status = %d, want 200", rec.Code)
	}
	outOfSyncHTML := rec.Body.String()
	if !strings.Contains(outOfSyncHTML, "billing-service") {
		t.Errorf("Out of Sync filter missing billing-service")
	}
	if strings.Contains(outOfSyncHTML, "web-frontend") {
		t.Errorf("Out of Sync filter should not include synced web-frontend")
	}

	// 4. Git deployment detail page: no "Sync Source + App", has Source Pull button + Git commit ID & message + Synced badge
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/web-frontend", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET git detail status = %d, want 200", rec.Code)
	}
	gitDetail := rec.Body.String()
	if strings.Contains(gitDetail, "Sync Source + App") {
		t.Errorf("git detail page should not render removed Sync Source + App button")
	}
	for _, want := range []string{
		"kiln-detail-source-card",
		"kiln-detail-source-action",
		"kiln-detail-commit-bar",
		"kiln-detail-meta-grid",
		"/actions/sources/prod/platform-git/sync",
		"<span>Pull</span>",
		"9f3a1c2",
		"9f3a1c2d4e8b7a6c",
		"feat: redesign checkout header",
		"Alice Meyer",
		"branch: main",
		"Synced",
	} {
		if !strings.Contains(gitDetail, want) {
			t.Errorf("git detail page missing %q", want)
		}
	}

	// 5. Mutable OCI deployment detail page (semver): no "Sync Source + App", shows Refresh button, Synced badge
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/payments-api", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET oci detail status = %d, want 200", rec.Code)
	}
	ociDetail := rec.Body.String()
	if strings.Contains(ociDetail, "Sync Source + App") {
		t.Errorf("oci detail page should not render removed Sync Source + App button")
	}
	if strings.Contains(ociDetail, "kiln-detail-commit-bar") {
		t.Errorf("oci detail page should not render Git commit bar")
	}
	for _, want := range []string{
		"kiln-detail-source-card",
		"kiln-detail-source-action",
		"kiln-detail-meta-grid",
		"/actions/sources/prod/platform-oci/sync",
		"<span>Refresh</span>",
		"Synced",
	} {
		if !strings.Contains(ociDetail, want) {
			t.Errorf("mutable oci detail page missing %q", want)
		}
	}

	// 5b. Immutable digest-pinned OCI source hides Refresh button on detail page
	pinnedOCISrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-oci-digest", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageSourceSpec{
			OCI: &kilnv1alpha1.OCISource{
				URL: "oci://ghcr.io/acme/packages",
				Ref: kilnv1alpha1.OCIRef{Digest: "sha256:8f2a1234567890abcdef"},
			},
		},
		Status: kilnv1alpha1.PackageSourceStatus{
			Artifact: &kilnv1alpha1.Artifact{
				Revision: "sha256:8f2a1234567890abcdef",
				Digest:   "sha256:8f2a1234567890abcdef",
			},
		},
	}
	pinnedOCIDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ledger-digest", Namespace: "prod"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef: kilnv1alpha1.SourceReference{Name: "platform-oci-digest"},
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			LastAppliedRevision: "sha256:8f2a1234567890abcdef",
			Conditions: []metav1.Condition{
				{Type: kilnv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded"},
			},
		},
	}
	if err := ctrlClient.Create(context.Background(), pinnedOCISrc); err != nil {
		t.Fatalf("Create pinnedOCISrc: %v", err)
	}
	if err := ctrlClient.Create(context.Background(), pinnedOCIDep); err != nil {
		t.Fatalf("Create pinnedOCIDep: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/ledger-digest", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET digest-pinned oci detail status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "/actions/sources/prod/platform-oci-digest/sync") {
		t.Errorf("immutable digest-pinned oci detail page should not render Refresh button")
	}

	// 6. Out of Sync detail page renders Out of Sync banner with drift message
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/billing-service", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET out-of-sync detail status = %d, want 200", rec.Code)
	}
	driftedDetail := rec.Body.String()
	for _, want := range []string{
		"kiln-outofsync-banner",
		"applied main@4d2e8a1 is behind source main@9f3a1c2",
		"Out of Sync",
	} {
		if !strings.Contains(driftedDetail, want) {
			t.Errorf("drifted detail page missing %q", want)
		}
	}

	// 7. Clicking Pull on Git source patches reconcile annotation and returns Git pull toast
	req = httptest.NewRequest(http.MethodPost, "/actions/sources/prod/platform-git/sync", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST git source pull status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Pull triggered for Git source prod/platform-git") {
		t.Errorf("unexpected pull toast body: %s", rec.Body.String())
	}
	var gitSrc kilnv1alpha1.PackageSource
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "prod", Name: "platform-git"}, &gitSrc); err != nil {
		t.Fatalf("Get PackageSource platform-git: %v", err)
	}
	if gitSrc.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] == "" {
		t.Errorf("expected reconcile annotation on platform-git after Pull")
	}

	// 8. Sources page displays Synced status, Git commit info, and Pull/Refresh labels
	req = httptest.NewRequest(http.MethodGet, "/sources", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources status = %d, want 200", rec.Code)
	}
	sourcesHTML := rec.Body.String()
	for _, want := range []string{"Synced", "feat: redesign checkout header", "9f3a1c2", "<span>Pull</span>", "<span>Refresh</span>"} {
		if !strings.Contains(sourcesHTML, want) {
			t.Errorf("GET /sources missing %q", want)
		}
	}

	// 9. Read-only mode hides Pull button on Git deployment detail page
	roSrv, _ := newTestUIServer(t, true)
	req = httptest.NewRequest(http.MethodGet, "/deployments/prod/web-frontend", nil)
	rec = httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET read-only git detail status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "/actions/sources/prod/platform-git/sync") {
		t.Errorf("read-only mode should hide Git Pull button on detail page")
	}
}

func TestUI_SourcesPageIncludesFunctionSourcesAndSuspendAction(t *testing.T) {
	srv, ctrlClient := newTestUIServer(t, false)

	reqDigest := true
	fnSrc := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acme-fns",
			Namespace: "kiln-system",
		},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:      "ghcr.io/acme/kiln-fn/*",
			RequireDigest: &reqDigest,
			SecretPolicy:  "deny",
			SecretRef:     &kilnv1alpha1.LocalObjectReference{Name: "ghcr-creds"},
		},
	}
	if err := ctrlClient.Create(context.Background(), fnSrc); err != nil {
		t.Fatalf("Create FunctionSource: %v", err)
	}

	// 1. Default /sources lists both PackageSource and FunctionSource with distinct kind badges.
	req := httptest.NewRequest(http.MethodGet, "/sources", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources status = %d, want 200", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{
		"Package",
		"Function",
		"WASM",
		"acme-fns",
		"ghcr.io/acme/kiln-fn/*",
		"digest pinned",
		"secrets: deny",
		"ghcr-creds",
		"global",
		"Active",
		"/actions/function-sources/kiln-system/acme-fns/suspend",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /sources missing %q", want)
		}
	}

	// 2. Filtering kind=function returns only FunctionSource cards.
	req = httptest.NewRequest(http.MethodGet, "/partials/sources?kind=function", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/sources?kind=function status = %d, want 200", rec.Code)
	}
	fnOnly := rec.Body.String()
	if !strings.Contains(fnOnly, "acme-fns") {
		t.Errorf("kind=function missing acme-fns")
	}
	if strings.Contains(fnOnly, "platform-oci") {
		t.Errorf("kind=function should exclude PackageSource platform-oci")
	}

	// 3. POST /actions/function-sources/{ns}/{name}/suspend toggles spec.suspend.
	req = httptest.NewRequest(http.MethodPost, "/actions/function-sources/kiln-system/acme-fns/suspend", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST suspend FunctionSource status = %d, want 200", rec.Code)
	}
	var updated kilnv1alpha1.FunctionSource
	if err := ctrlClient.Get(context.Background(), types.NamespacedName{Namespace: "kiln-system", Name: "acme-fns"}, &updated); err != nil {
		t.Fatalf("Get FunctionSource: %v", err)
	}
	if !updated.Spec.Suspend {
		t.Fatalf("expected FunctionSource spec.suspend to be toggled to true")
	}
}
