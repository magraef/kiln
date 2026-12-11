package ui_test

import (
	"bufio"
	"context"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newTestUIDeps(t *testing.T) (client.Client, *apply.Client, time.Time) {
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

	src := &kilnv1alpha1.PackageSource{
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
			Inventory: []kilnv1alpha1.InventoryEntry{
				{Group: "", Version: "v1", Kind: "ConfigMap", Namespace: "prod", Name: "payments-cfg", Wave: 0},
				{Group: "", Version: "v1", Kind: "Secret", Namespace: "prod", Name: "payments-db", Wave: 0},
				{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "prod", Name: "payments-api", Wave: 1},
			},
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "ReconciliationSucceeded",
					Message:            "applied 3 resource(s)",
					LastTransitionTime: reconcileTime,
				},
			},
		},
	}

	failedDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics-worker", Namespace: "staging"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef: kilnv1alpha1.SourceReference{Name: "platform-oci", Namespace: "prod"},
		},
		Status: kilnv1alpha1.PackageDeploymentStatus{
			Conditions: []metav1.Condition{
				{
					Type:               kilnv1alpha1.ConditionReady,
					Status:             metav1.ConditionFalse,
					Reason:             "ApplyFailed",
					Message:            "health timeout Deployment/worker",
					LastTransitionTime: reconcileTime,
				},
			},
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(src, readyDep, failedDep).
		Build()

	liveCM := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": "payments-cfg", "namespace": "prod"},
			"data":       map[string]any{"LOG_LEVEL": "info"},
		},
	}
	liveSecret := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": "payments-db", "namespace": "prod"},
			"data":       map[string]any{"password": "c3VwZXItc2VjcmV0LXBhc3N3b3Jk"},
		},
	}
	unownedSecret := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": "cluster-admin-token", "namespace": "kube-system"},
			"data":       map[string]any{"token": "dG9wLXNlY3JldA=="},
		},
	}
	liveDep := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "payments-api", "namespace": "prod", "generation": int64(2)},
			"spec":       map[string]any{"replicas": int64(3)},
			"status": map[string]any{
				"observedGeneration": int64(2),
				"updatedReplicas":    int64(3),
				"readyReplicas":      int64(3),
			},
		},
	}

	dynScheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(dynScheme, liveCM, liveSecret, unownedSecret, liveDep)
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
		schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
		schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		apimeta.RESTScopeNamespace,
	)

	return ctrlClient, apply.NewClient(dyn, mapper), now
}

func newTestUIServer(t *testing.T, isReadOnly bool) (*ui.Server, client.Client) {
	t.Helper()
	ctrlClient, applyClient, now := newTestUIDeps(t)

	srv, err := ui.New(ui.Options{
		BindAddress: "127.0.0.1:0",
		Version:     "v0.4.0-test",
		IsReadOnly:  isReadOnly,
		Client:      ctrlClient,
		APIReader:   ctrlClient,
		ApplyClient: applyClient,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	return srv, ctrlClient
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
	for _, want := range []string{"payments-api", "analytics-worker", "SSE Live", "kiln-theme", "v0.4.0-test"} {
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
