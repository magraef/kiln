package controller_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/source/oci"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestControllers_EndToEndReconcileOverridesDependsOnShortCircuitAndPrune(t *testing.T) {
	t.Parallel()

	// 1. Build a real local Git repo using pure-Go go-git containing a Kpt package with ApplyFeature + SOPS Secret.
	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating age identity: %v", err)
	}
	encSecret, err := sops.EncryptYAMLForAge([]byte(`apiVersion: v1
kind: Secret
metadata:
  name: app-secret
  namespace: demo
stringData:
  token: controller-secret-value
`), ageID.Recipient())
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}

	repoDir := t.TempDir()
	repo, err := gogit.PlainInitWithOptions(repoDir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{
			DefaultBranch: plumbing.NewBranchReferenceName("main"),
		},
	})
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}

	pkgRoot := filepath.Join(repoDir, "packages", "demo")
	writeFile(t, filepath.Join(pkgRoot, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
pipeline:
  mutators:
    - image: `+fnv1alpha1.ImageApplyFeature+`
      configPath: config/ingress.yaml
`)
	writeFile(t, filepath.Join(pkgRoot, "resources", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-config
  namespace: demo
data:
  mode: base
`)
	writeFile(t, filepath.Join(pkgRoot, "resources", "secret.enc.yaml"), string(encSecret))
	writeFile(t, filepath.Join(pkgRoot, "config", "ingress.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: demo-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: features/ingress.yaml
  enabled: false
  params:
    host: ""
`)
	writeFile(t, filepath.Join(pkgRoot, "features", "ingress.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  description: Optional demo ingress
  schema:
    openAPIV3Schema:
      type: object
      required:
        - host
      properties:
        host:
          type: string
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: demo-ing
          namespace: demo
        spec:
          rules:
            - host: ${params.host}
`)
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("wt.Add: %v", err)
	}
	sig := &object.Signature{Name: "Kiln Test", Email: "test@kiln.dev", When: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}
	if _, err := wt.Commit("initial demo package", &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
		t.Fatalf("wt.Commit: %v", err)
	}

	// 2. Setup controller-runtime fake client for CRDs + cacheless fake dynamic apply client.
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("kilnv1alpha1.AddToScheme: %v", err)
	}

	waitFalse := false
	pruneTrue := true

	ageSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sops-age", Namespace: "kiln-system"},
		Data:       map[string][]byte{"age.agekey": []byte(ageID.String())},
	}
	pkgSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-repo", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			Git: &kilnv1alpha1.GitSource{
				URL:        repoDir,
				Ref:        kilnv1alpha1.GitRef{Branch: "main"},
				SparsePath: "packages/demo",
			},
		},
	}
	parentDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "infra-base", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef: kilnv1alpha1.SourceReference{Name: "platform-repo"},
			Wait:      &waitFalse,
		},
	}
	appDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-app", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "platform-repo"},
			Path:            "./packages/demo",
			TargetNamespace: "demo",
			Interval:        metav1.Duration{Duration: 10 * time.Minute},
			Prune:           &pruneTrue,
			Wait:            &waitFalse,
			DependsOn:       []kilnv1alpha1.NamespacedNameRef{{Name: "infra-base"}},
			Decryption: &kilnv1alpha1.DecryptionSpec{
				Provider:  "sops",
				SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "sops-age"},
			},
			ConfigOverrides: []kilnv1alpha1.ConfigOverrideSpec{
				{
					Kind: "ApplyFeature",
					Name: "demo-ingress",
					Patch: runtime.RawExtension{
						Raw: []byte(`{"spec":{"enabled":true,"params":{"host":"demo.kiln.dev"}}}`),
					},
				},
			},
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(ageSecret, pkgSrc, parentDep, appDep).
		Build()

	artifacts, err := source.NewArtifactStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}

	applyClient, patchCount := newFakeApplyClient(t)
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

	srcRec := &controller.PackageSourceReconciler{
		Client:     ctrlClient,
		APIReader:  ctrlClient,
		Artifacts:  artifacts,
		GitWorkDir: t.TempDir(),
		Recorder:   record.NewFakeRecorder(32),
	}
	depRec := &controller.PackageDeploymentReconciler{
		Client:      ctrlClient,
		APIReader:   ctrlClient,
		ApplyClient: applyClient,
		Artifacts:   artifacts,
		Recorder:    record.NewFakeRecorder(32),
		Now:         func() time.Time { return now },
	}

	ctx := context.Background()

	// 3. Reconcile PackageSource -> fetches Git repo & caches artifact
	srcReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "platform-repo"}}
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("PackageSource Reconcile: %v", err)
	}
	var updatedSrc kilnv1alpha1.PackageSource
	if err := ctrlClient.Get(ctx, srcReq.NamespacedName, &updatedSrc); err != nil {
		t.Fatalf("Get PackageSource: %v", err)
	}
	if !apimeta.IsStatusConditionTrue(updatedSrc.Status.Conditions, kilnv1alpha1.ConditionReady) || updatedSrc.Status.Artifact == nil {
		t.Fatalf("expected PackageSource Ready with artifact, got %+v", updatedSrc.Status)
	}

	// 4. Reconcile demo-app while infra-base is NOT Ready -> blocked on dependsOn
	appReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "demo-app"}}
	res, err := depRec.Reconcile(ctx, appReq)
	if err != nil {
		t.Fatalf("PackageDeployment Reconcile (blocked): %v", err)
	}
	if res.RequeueAfter != 15*time.Second {
		t.Errorf("expected 15s requeue while waiting on dependency, got %v", res.RequeueAfter)
	}

	// Mark parent infra-base Ready=True
	var parent kilnv1alpha1.PackageDeployment
	_ = ctrlClient.Get(ctx, types.NamespacedName{Namespace: "kiln-system", Name: "infra-base"}, &parent)
	apimeta.SetStatusCondition(&parent.Status.Conditions, metav1.Condition{
		Type:   kilnv1alpha1.ConditionReady,
		Status: metav1.ConditionTrue,
		Reason: "ReconciliationSucceeded",
	})
	if err := ctrlClient.Status().Update(ctx, &parent); err != nil {
		t.Fatalf("updating parent status: %v", err)
	}

	// 5. Reconcile demo-app -> applies ConfigMap + decrypted Secret + overridden Ingress
	if _, err := depRec.Reconcile(ctx, appReq); err != nil {
		t.Fatalf("PackageDeployment Reconcile (apply): %v", err)
	}

	var deployed kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(ctx, appReq.NamespacedName, &deployed); err != nil {
		t.Fatalf("Get PackageDeployment: %v", err)
	}
	if !apimeta.IsStatusConditionTrue(deployed.Status.Conditions, kilnv1alpha1.ConditionReady) {
		t.Fatalf("expected demo-app Ready=True, got %+v", deployed.Status.Conditions)
	}
	if len(deployed.Status.Inventory) != 3 {
		t.Fatalf("expected 3 inventory entries (ConfigMap, Secret, Ingress), got %d: %+v", len(deployed.Status.Inventory), deployed.Status.Inventory)
	}

	// Verify SOPS Secret was decrypted in-memory and delivered to the cluster
	secObj, err := applyClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).
		Namespace("demo").Get(ctx, "app-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting applied Secret: %v", err)
	}
	if secObj.Object["stringData"].(map[string]any)["token"] != "controller-secret-value" {
		t.Errorf("unexpected secret value: %+v", secObj.Object["stringData"])
	}

	// Verify Ingress created via ConfigOverride with host=demo.kiln.dev
	ingObj, err := applyClient.Dynamic.Resource(schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}).
		Namespace("demo").Get(ctx, "demo-ing", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting applied Ingress: %v", err)
	}
	rules := ingObj.Object["spec"].(map[string]any)["rules"].([]any)
	if rules[0].(map[string]any)["host"] != "demo.kiln.dev" {
		t.Errorf("unexpected ingress host: %+v", rules)
	}

	// 6. Revision & Config Short-Circuit: within interval, zero additional SSA patch calls occur!
	patchesBefore := *patchCount
	now = now.Add(2 * time.Minute)
	res, err = depRec.Reconcile(ctx, appReq)
	if err != nil {
		t.Fatalf("short-circuit reconcile: %v", err)
	}
	if *patchCount != patchesBefore {
		t.Errorf("short-circuit violated: patch count grew from %d to %d", patchesBefore, *patchCount)
	}
	if res.RequeueAfter != 8*time.Minute {
		t.Errorf("expected remaining 8m requeue, got %v", res.RequeueAfter)
	}

	// 7. Drift re-reconciliation after interval elapses: re-applies resources
	now = now.Add(10 * time.Minute)
	if _, err := depRec.Reconcile(ctx, appReq); err != nil {
		t.Fatalf("drift reconcile: %v", err)
	}
	if *patchCount <= patchesBefore {
		t.Errorf("expected drift re-apply after interval elapsed, patchCount stayed %d", *patchCount)
	}

	// 8. Disable feature via configOverride removal -> prunes Ingress while keeping ConfigMap + Secret
	if err := ctrlClient.Get(ctx, appReq.NamespacedName, &deployed); err != nil {
		t.Fatalf("re-fetching PackageDeployment: %v", err)
	}
	deployed.Spec.ConfigOverrides = nil
	deployed.Generation++
	if err := ctrlClient.Update(ctx, &deployed); err != nil {
		t.Fatalf("updating PackageDeployment configOverrides: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, appReq); err != nil {
		t.Fatalf("reconcile after disabling feature: %v", err)
	}
	if _, err := applyClient.Dynamic.Resource(schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}).
		Namespace("demo").Get(ctx, "demo-ing", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected Ingress to be pruned when feature disabled, got err=%v", err)
	}

	// 9. Deletion finalizer prunes remaining resources and removes kiln.dev/finalizer
	if err := ctrlClient.Delete(ctx, &deployed); err != nil {
		t.Fatalf("deleting PackageDeployment: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, appReq); err != nil {
		t.Fatalf("reconcile delete: %v", err)
	}
	if _, err := applyClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace("demo").Get(ctx, "demo-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected ConfigMap pruned on PackageDeployment deletion, got err=%v", err)
	}
	if err := ctrlClient.Get(ctx, appReq.NamespacedName, &deployed); !apierrors.IsNotFound(err) {
		t.Errorf("expected PackageDeployment deleted after finalizer removal, got err=%v", err)
	}
}

func newFakeApplyClient(t *testing.T) (*apply.Client, *int) {
	t.Helper()

	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	patchCount := 0

	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "apps", Version: "v1"},
		{Group: "networking.k8s.io", Version: "v1"},
	})
	add := func(g, v, k, res string, scope apimeta.RESTScope) {
		gvr := schema.GroupVersionResource{Group: g, Version: v, Resource: res}
		mapper.AddSpecific(schema.GroupVersionKind{Group: g, Version: v, Kind: k}, gvr, gvr, scope)
	}
	add("", "v1", "ConfigMap", "configmaps", apimeta.RESTScopeNamespace)
	add("", "v1", "Secret", "secrets", apimeta.RESTScopeNamespace)
	add("networking.k8s.io", "v1", "Ingress", "ingresses", apimeta.RESTScopeNamespace)

	dyn.PrependReactor("patch", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := action.(k8stesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		patchCount++
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(pa.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		tracker := dyn.Tracker()
		if _, err := tracker.Get(pa.GetResource(), pa.GetNamespace(), pa.GetName()); apierrors.IsNotFound(err) {
			if err := tracker.Create(pa.GetResource(), obj, pa.GetNamespace()); err != nil {
				return true, nil, err
			}
		} else {
			if err := tracker.Update(pa.GetResource(), obj, pa.GetNamespace()); err != nil {
				return true, nil, err
			}
		}
		return true, obj, nil
	})

	return apply.NewClient(dyn, mapper), &patchCount
}

func TestControllers_OCISemverSourceReconcileAndUpgrade(t *testing.T) {
	t.Parallel()

	srv := newTestOCIRegistry(t)
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	repoURL := fmt.Sprintf("oci://%s/platform/demo", host)
	pushClient := oci.NewClient(oci.ClientOptions{
		PlainHTTP:  true,
		HTTPClient: srv.Client(),
	})

	pushVersion := func(tag, versionVal string) {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: demo\n")
		writeFile(t, filepath.Join(dir, "cm.yaml"), fmt.Sprintf(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: oci-cfg\n  namespace: demo\ndata:\n  release: %s\n",
			versionVal,
		))
		if _, err := pushClient.Push(context.Background(), dir, repoURL+":"+tag, oci.PushOptions{
			PackageName: "demo",
		}); err != nil {
			t.Fatalf("Push(%s): %v", tag, err)
		}
	}

	pushVersion("v1.0.0", "1.0.0")
	pushVersion("v1.2.0", "1.2.0")
	pushVersion("v2.0.0", "2.0.0")
	pushVersion("latest", "latest")

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = kilnv1alpha1.AddToScheme(scheme)

	waitFalse := false
	dockerCfg := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, base64.StdEncoding.EncodeToString([]byte("robot:secret")))
	regSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-creds", Namespace: "kiln-system"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(dockerCfg)},
	}
	ociSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-demo", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			OCI: &kilnv1alpha1.OCISource{
				URL:       repoURL,
				Insecure:  true,
				SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "oci-creds"},
				Ref:       kilnv1alpha1.OCIRef{Semver: "^1.0.0"},
			},
		},
	}
	ociDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-demo-app", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "oci-demo"},
			TargetNamespace: "demo",
			Wait:            &waitFalse,
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(regSecret, ociSrc, ociDep).
		Build()

	artifacts, err := source.NewArtifactStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}
	applyClient, _ := newFakeApplyClient(t)

	srcRec := &controller.PackageSourceReconciler{
		Client:    ctrlClient,
		APIReader: ctrlClient,
		Artifacts: artifacts,
		OCIClientFactory: func(opts oci.ClientOptions) *oci.Client {
			opts.HTTPClient = srv.Client()
			return oci.NewClient(opts)
		},
		Recorder: record.NewFakeRecorder(16),
	}
	depRec := &controller.PackageDeploymentReconciler{
		Client:      ctrlClient,
		APIReader:   ctrlClient,
		ApplyClient: applyClient,
		Artifacts:   artifacts,
		Recorder:    record.NewFakeRecorder(16),
	}

	ctx := context.Background()
	srcReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "oci-demo"}}
	depReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "oci-demo-app"}}

	// 1. Initial reconcile resolves v1.2.0 (highest matching ^1.0.0, skipping v2.0.0 and latest)
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("OCI PackageSource Reconcile #1: %v", err)
	}
	var gotSrc kilnv1alpha1.PackageSource
	_ = ctrlClient.Get(ctx, srcReq.NamespacedName, &gotSrc)
	if gotSrc.Status.Artifact == nil || !strings.HasPrefix(gotSrc.Status.Artifact.Revision, "v1.2.0@sha256:") {
		t.Fatalf("expected artifact revision starting with v1.2.0@sha256:, got %+v", gotSrc.Status.Artifact)
	}

	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("OCI PackageDeployment Reconcile #1: %v", err)
	}
	cm, err := applyClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace("demo").Get(ctx, "oci-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting applied ConfigMap: %v", err)
	}
	if cm.Object["data"].(map[string]any)["release"] != "1.2.0" {
		t.Fatalf("ConfigMap release = %v, want 1.2.0", cm.Object["data"])
	}

	// 2. Push v1.3.0 -> next source + deployment reconcile upgrades cleanly to 1.3.0
	pushVersion("v1.3.0", "1.3.0")
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("OCI PackageSource Reconcile #2: %v", err)
	}
	_ = ctrlClient.Get(ctx, srcReq.NamespacedName, &gotSrc)
	if !strings.HasPrefix(gotSrc.Status.Artifact.Revision, "v1.3.0@sha256:") {
		t.Fatalf("expected artifact revision upgraded to v1.3.0, got %+v", gotSrc.Status.Artifact)
	}

	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("OCI PackageDeployment Reconcile #2: %v", err)
	}
	cm, err = applyClient.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace("demo").Get(ctx, "oci-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting upgraded ConfigMap: %v", err)
	}
	if cm.Object["data"].(map[string]any)["release"] != "1.3.0" {
		t.Fatalf("upgraded ConfigMap release = %v, want 1.3.0", cm.Object["data"])
	}

	// 3. Patching kiln.dev/reconcile-requested-at forces re-apply even inside interval and records LastHandledReconcileAt.
	var currentDep kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(ctx, depReq.NamespacedName, &currentDep); err != nil {
		t.Fatalf("Get PackageDeployment: %v", err)
	}
	if currentDep.Annotations == nil {
		currentDep.Annotations = map[string]string{}
	}
	const manualStamp = "2026-12-11T22:30:00Z"
	currentDep.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] = manualStamp
	if err := ctrlClient.Update(ctx, &currentDep); err != nil {
		t.Fatalf("Update PackageDeployment annotation: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("forced PackageDeployment Reconcile: %v", err)
	}
	if err := ctrlClient.Get(ctx, depReq.NamespacedName, &currentDep); err != nil {
		t.Fatalf("Get PackageDeployment after forced reconcile: %v", err)
	}
	if currentDep.Status.LastHandledReconcileAt != manualStamp {
		t.Fatalf("LastHandledReconcileAt = %q, want %q", currentDep.Status.LastHandledReconcileAt, manualStamp)
	}
}

func TestController_RolloutHistoryAndPinnedRollback(t *testing.T) {
	srv := newTestOCIRegistry(t)
	defer srv.Close()

	registryHost := strings.TrimPrefix(srv.URL, "http://")
	repoURL := "oci://" + registryHost + "/acme/rollback-app"
	pushClient := oci.NewClient(oci.ClientOptions{PlainHTTP: true, HTTPClient: srv.Client()})

	pushVersion := func(tag, val, desc string) {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: rollback-app\n")
		writeFile(t, filepath.Join(dir, "cm.yaml"), fmt.Sprintf(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app-cfg\n  namespace: demo\ndata:\n  release: %q\n", val,
		))
		if _, err := pushClient.Push(context.Background(), dir, repoURL+":"+tag, oci.PushOptions{
			PackageName: "rollback-app",
			Annotations: map[string]string{
				"org.opencontainers.image.description": desc,
				"org.opencontainers.image.authors":     "release-bot",
			},
		}); err != nil {
			t.Fatalf("push %s: %v", tag, err)
		}
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = kilnv1alpha1.AddToScheme(scheme)

	waitFalse := false
	ociSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-src", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageSourceSpec{
			OCI: &kilnv1alpha1.OCISource{
				URL:      repoURL,
				Insecure: true,
				Ref:      kilnv1alpha1.OCIRef{Semver: "^1.0.0"},
			},
		},
	}
	ociDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-app", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "rb-src"},
			TargetNamespace: "demo",
			Wait:            &waitFalse,
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(ociSrc, ociDep).
		Build()

	artifacts, err := source.NewArtifactStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}
	applyClient, _ := newFakeApplyClient(t)

	ociFactory := func(opts oci.ClientOptions) *oci.Client {
		opts.HTTPClient = srv.Client()
		return oci.NewClient(opts)
	}
	srcRec := &controller.PackageSourceReconciler{
		Client:           ctrlClient,
		APIReader:        ctrlClient,
		Artifacts:        artifacts,
		OCIClientFactory: ociFactory,
		Recorder:         record.NewFakeRecorder(32),
	}
	depRec := &controller.PackageDeploymentReconciler{
		Client:           ctrlClient,
		APIReader:        ctrlClient,
		ApplyClient:      applyClient,
		Artifacts:        artifacts,
		OCIClientFactory: ociFactory,
		Recorder:         record.NewFakeRecorder(32),
	}

	ctx := context.Background()
	srcReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "rb-src"}}
	depReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "rb-app"}}

	// 1. Roll out 4 releases -> status.history must retain the last 3 successful revisions with descriptions.
	for _, rel := range []struct{ tag, val, desc string }{
		{"v1.0.0", "1.0.0", "initial release"},
		{"v1.1.0", "1.1.0", "add metrics endpoint"},
		{"v1.2.0", "1.2.0", "optimize query cache"},
		{"v1.3.0", "1.3.0", "new checkout flow"},
	} {
		pushVersion(rel.tag, rel.val, rel.desc)
		if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
			t.Fatalf("src reconcile %s: %v", rel.tag, err)
		}
		if _, err := depRec.Reconcile(ctx, depReq); err != nil {
			t.Fatalf("dep reconcile %s: %v", rel.tag, err)
		}
	}

	var gotDep kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(ctx, depReq.NamespacedName, &gotDep); err != nil {
		t.Fatalf("Get PackageDeployment: %v", err)
	}
	if len(gotDep.Status.History) != 3 {
		t.Fatalf("len(status.history) = %d, want 3 (history=%+v)", len(gotDep.Status.History), gotDep.Status.History)
	}
	if !strings.HasPrefix(gotDep.Status.History[0].Revision, "v1.3.0@") ||
		!strings.HasPrefix(gotDep.Status.History[1].Revision, "v1.2.0@") ||
		!strings.HasPrefix(gotDep.Status.History[2].Revision, "v1.1.0@") {
		t.Fatalf("unexpected history order: %+v", gotDep.Status.History)
	}
	if gotDep.Status.History[2].Message != "add metrics endpoint" || gotDep.Status.History[2].Author != "release-bot" {
		t.Fatalf("history metadata not preserved: %+v", gotDep.Status.History[2])
	}

	// 2. Simulate controller restart (brand-new empty ArtifactStore) and rollback to v1.1.0 via pinnedRevision.
	freshArtifacts, err := source.NewArtifactStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore fresh: %v", err)
	}
	srcRec.Artifacts = freshArtifacts
	depRec.Artifacts = freshArtifacts

	target := gotDep.Status.History[2] // v1.1.0
	gotDep.Spec.PinnedRevision = &kilnv1alpha1.PinnedRevisionSpec{
		Revision: target.Revision,
		Digest:   target.Digest,
	}
	gotDep.Generation++
	if err := ctrlClient.Update(ctx, &gotDep); err != nil {
		t.Fatalf("Update pinnedRevision: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("dep reconcile pinned rollback: %v", err)
	}

	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cm, err := applyClient.Dynamic.Resource(cmGVR).Namespace("demo").Get(ctx, "app-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get rolled-back ConfigMap: %v", err)
	}
	if cm.Object["data"].(map[string]any)["release"] != "1.1.0" {
		t.Fatalf("rolled-back ConfigMap release = %v, want 1.1.0", cm.Object["data"])
	}

	// 3. Push v1.4.0 to upstream source -> pinned deployment must stay on 1.1.0!
	pushVersion("v1.4.0", "1.4.0", "hotfix release")
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("src reconcile v1.4.0: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("dep reconcile while pinned: %v", err)
	}
	cm, _ = applyClient.Dynamic.Resource(cmGVR).Namespace("demo").Get(ctx, "app-cfg", metav1.GetOptions{})
	if cm.Object["data"].(map[string]any)["release"] != "1.1.0" {
		t.Fatalf("pinned deployment drifted to %v, want 1.1.0", cm.Object["data"])
	}

	// 4. Resume latest -> clears pinnedRevision and immediately reconciles v1.4.0.
	if err := ctrlClient.Get(ctx, depReq.NamespacedName, &gotDep); err != nil {
		t.Fatalf("Get before resume: %v", err)
	}
	gotDep.Spec.PinnedRevision = nil
	gotDep.Generation++
	if err := ctrlClient.Update(ctx, &gotDep); err != nil {
		t.Fatalf("Update clear pinnedRevision: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, depReq); err != nil {
		t.Fatalf("dep reconcile after resume: %v", err)
	}
	cm, _ = applyClient.Dynamic.Resource(cmGVR).Namespace("demo").Get(ctx, "app-cfg", metav1.GetOptions{})
	if cm.Object["data"].(map[string]any)["release"] != "1.4.0" {
		t.Fatalf("resumed ConfigMap release = %v, want 1.4.0", cm.Object["data"])
	}
}

func TestPackageDeployment_MonorepoSubpathChangeDetection(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	repo, err := gogit.PlainInitWithOptions(repoDir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{
			DefaultBranch: plumbing.NewBranchReferenceName("main"),
		},
	})
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}

	writeFile(t, filepath.Join(repoDir, "packages", "pkg-a", "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: pkg-a
`)
	writeFile(t, filepath.Join(repoDir, "packages", "pkg-a", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: pkg-a-cm
  namespace: demo
data:
  version: v1
`)
	writeFile(t, filepath.Join(repoDir, "packages", "pkg-b", "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: pkg-b
`)
	writeFile(t, filepath.Join(repoDir, "packages", "pkg-b", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: pkg-b-cm
  namespace: demo
data:
  version: v1
`)

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("wt.Add: %v", err)
	}
	sig1 := &object.Signature{Name: "Kiln Test", Email: "test@kiln.dev", When: time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)}
	rev1Hash, err := wt.Commit("initial monorepo", &gogit.CommitOptions{Author: sig1, Committer: sig1})
	if err != nil {
		t.Fatalf("commit rev1: %v", err)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("kilnv1alpha1.AddToScheme: %v", err)
	}

	waitFalse := false
	pkgSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "monorepo", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			Git: &kilnv1alpha1.GitSource{
				URL: repoDir,
				Ref: kilnv1alpha1.GitRef{Branch: "main"},
			},
		},
	}
	depA := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "pkg-a", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "monorepo"},
			Path:            "./packages/pkg-a",
			TargetNamespace: "demo",
			Interval:        metav1.Duration{Duration: 10 * time.Minute},
			Wait:            &waitFalse,
		},
	}
	depB := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "pkg-b", Namespace: "kiln-system", Generation: 1},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "monorepo"},
			Path:            "./packages/pkg-b",
			TargetNamespace: "demo",
			Interval:        metav1.Duration{Duration: 10 * time.Minute},
			Wait:            &waitFalse,
		},
	}

	ctrlClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kilnv1alpha1.PackageSource{}, &kilnv1alpha1.PackageDeployment{}).
		WithObjects(pkgSrc, depA, depB).
		Build()

	artifacts, err := source.NewArtifactStore(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}
	applyClient, patchCount := newFakeApplyClient(t)
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

	srcRec := &controller.PackageSourceReconciler{
		Client:     ctrlClient,
		APIReader:  ctrlClient,
		Artifacts:  artifacts,
		GitWorkDir: t.TempDir(),
		Recorder:   record.NewFakeRecorder(32),
	}
	depRec := &controller.PackageDeploymentReconciler{
		Client:      ctrlClient,
		APIReader:   ctrlClient,
		ApplyClient: applyClient,
		Artifacts:   artifacts,
		Recorder:    record.NewFakeRecorder(32),
		Now:         func() time.Time { return now },
	}

	ctx := context.Background()
	srcReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "monorepo"}}
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "pkg-a"}}
	reqB := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kiln-system", Name: "pkg-b"}}

	// Initial reconcile applies both pkg-a and pkg-b at rev1.
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("src reconcile rev1: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, reqA); err != nil {
		t.Fatalf("depA reconcile rev1: %v", err)
	}
	if _, err := depRec.Reconcile(ctx, reqB); err != nil {
		t.Fatalf("depB reconcile rev1: %v", err)
	}
	if *patchCount == 0 {
		t.Fatalf("expected SSA patches on initial apply")
	}

	// Commit a change ONLY to packages/pkg-a.
	writeFile(t, filepath.Join(repoDir, "packages", "pkg-a", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: pkg-a-cm
  namespace: demo
data:
  version: v2
`)
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("wt.Add rev2: %v", err)
	}
	sig2 := &object.Signature{Name: "Kiln Test", Email: "test@kiln.dev", When: time.Date(2026, 12, 15, 8, 1, 0, 0, time.UTC)}
	rev2Hash, err := wt.Commit("update pkg-a only", &gogit.CommitOptions{Author: sig2, Committer: sig2})
	if err != nil {
		t.Fatalf("commit rev2: %v", err)
	}
	if rev1Hash == rev2Hash {
		t.Fatalf("expected distinct commit hashes")
	}

	now = now.Add(1 * time.Minute)
	if _, err := srcRec.Reconcile(ctx, srcReq); err != nil {
		t.Fatalf("src reconcile rev2: %v", err)
	}

	// Reconcile unchanged pkg-b: must skip render/apply (0 new SSA patches),
	// fast-forward LastAppliedRevision to rev2, and keep History at 1 entry.
	patchesBeforeB := *patchCount
	if _, err := depRec.Reconcile(ctx, reqB); err != nil {
		t.Fatalf("depB reconcile rev2: %v", err)
	}
	if *patchCount != patchesBeforeB {
		t.Fatalf("expected 0 SSA patches for unchanged pkg-b, got %d new patches", *patchCount-patchesBeforeB)
	}
	var gotB kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(ctx, reqB.NamespacedName, &gotB); err != nil {
		t.Fatalf("Get pkg-b: %v", err)
	}
	if gotB.Status.LastAppliedRevision != rev2Hash.String() {
		t.Errorf("pkg-b LastAppliedRevision = %q, want %q", gotB.Status.LastAppliedRevision, rev2Hash.String())
	}
	if gotB.Status.LastAttemptedRevision != rev2Hash.String() {
		t.Errorf("pkg-b LastAttemptedRevision = %q, want %q", gotB.Status.LastAttemptedRevision, rev2Hash.String())
	}
	if len(gotB.Status.History) != 1 {
		t.Errorf("pkg-b History len = %d, want 1 (no history spam for skipped subpath)", len(gotB.Status.History))
	}
	if !apimeta.IsStatusConditionTrue(gotB.Status.Conditions, kilnv1alpha1.ConditionReady) {
		t.Errorf("expected pkg-b Ready=True after subpath skip")
	}

	// Reconcile changed pkg-a: must re-apply and append to History.
	patchesBeforeA := *patchCount
	if _, err := depRec.Reconcile(ctx, reqA); err != nil {
		t.Fatalf("depA reconcile rev2: %v", err)
	}
	if *patchCount <= patchesBeforeA {
		t.Fatalf("expected SSA patch for modified pkg-a, patchCount stayed %d", *patchCount)
	}
	cmGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	cmA, err := applyClient.Dynamic.Resource(cmGVR).Namespace("demo").Get(ctx, "pkg-a-cm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pkg-a-cm: %v", err)
	}
	if cmA.Object["data"].(map[string]any)["version"] != "v2" {
		t.Fatalf("pkg-a-cm data = %v, want version=v2", cmA.Object["data"])
	}
	var gotA kilnv1alpha1.PackageDeployment
	if err := ctrlClient.Get(ctx, reqA.NamespacedName, &gotA); err != nil {
		t.Fatalf("Get pkg-a: %v", err)
	}
	if gotA.Status.LastAppliedRevision != rev2Hash.String() {
		t.Errorf("pkg-a LastAppliedRevision = %q, want %q", gotA.Status.LastAppliedRevision, rev2Hash.String())
	}
	if len(gotA.Status.History) != 2 {
		t.Errorf("pkg-a History len = %d, want 2", len(gotA.Status.History))
	}

	// Once the reconcile interval elapses, pkg-b still performs periodic drift sync.
	now = now.Add(11 * time.Minute)
	patchesBeforeDrift := *patchCount
	if _, err := depRec.Reconcile(ctx, reqB); err != nil {
		t.Fatalf("depB periodic drift reconcile: %v", err)
	}
	if *patchCount <= patchesBeforeDrift {
		t.Fatalf("expected periodic drift SSA apply for pkg-b after interval elapsed")
	}
}

func newTestOCIRegistry(t *testing.T) *httptest.Server {
	t.Helper()

	type storedManifest struct {
		mediaType string
		data      []byte
		digest    string
	}
	var (
		mu        sync.Mutex
		blobs     = make(map[string][]byte)
		uploads   = make(map[string][]byte)
		manifests = make(map[string]storedManifest)
		repoTags  = make(map[string]map[string]bool)
		uploadSeq int
	)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/v2/" || p == "/v2" {
			w.WriteHeader(http.StatusOK)
			return
		}
		trimmed := strings.TrimPrefix(p, "/v2/")

		if strings.HasSuffix(trimmed, "/tags/list") && r.Method == http.MethodGet {
			repo := strings.TrimSuffix(trimmed, "/tags/list")
			mu.Lock()
			var tags []string
			for tag := range repoTags[repo] {
				tags = append(tags, tag)
			}
			mu.Unlock()
			sort.Strings(tags)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
			return
		}
		if strings.HasSuffix(trimmed, "/blobs/uploads/") && r.Method == http.MethodPost {
			mu.Lock()
			uploadSeq++
			id := fmt.Sprintf("u-%d", uploadSeq)
			uploads[id] = nil
			mu.Unlock()
			w.Header().Set("Location", r.URL.Path+id)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if idx := strings.Index(trimmed, "/blobs/uploads/"); idx > 0 {
			id := trimmed[idx+len("/blobs/uploads/"):]
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads[id] = append(uploads[id], body...)
			if r.Method == http.MethodPut {
				dgst := r.URL.Query().Get("digest")
				blobs[dgst] = uploads[id]
				delete(uploads, id)
				mu.Unlock()
				w.Header().Set("Docker-Content-Digest", dgst)
				w.WriteHeader(http.StatusCreated)
				return
			}
			mu.Unlock()
			w.Header().Set("Location", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if idx := strings.Index(trimmed, "/blobs/"); idx > 0 {
			dgst := trimmed[idx+len("/blobs/"):]
			mu.Lock()
			data, ok := blobs[dgst]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Docker-Content-Digest", dgst)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
			return
		}
		if idx := strings.Index(trimmed, "/manifests/"); idx > 0 {
			repo := trimmed[:idx]
			ref := trimmed[idx+len("/manifests/"):]
			switch r.Method {
			case http.MethodPut:
				body, _ := io.ReadAll(r.Body)
				sum := sha256.Sum256(body)
				dgst := "sha256:" + hex.EncodeToString(sum[:])
				ct := r.Header.Get("Content-Type")
				if ct == "" {
					ct = "application/vnd.oci.image.manifest.v1+json"
				}
				entry := storedManifest{mediaType: ct, data: body, digest: dgst}
				mu.Lock()
				manifests[repo+":"+ref] = entry
				manifests[repo+":"+dgst] = entry
				if !strings.HasPrefix(ref, "sha256:") {
					if repoTags[repo] == nil {
						repoTags[repo] = make(map[string]bool)
					}
					repoTags[repo][ref] = true
				}
				mu.Unlock()
				w.Header().Set("Docker-Content-Digest", dgst)
				w.WriteHeader(http.StatusCreated)
				return
			case http.MethodHead, http.MethodGet:
				mu.Lock()
				entry, ok := manifests[repo+":"+ref]
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", entry.mediaType)
				w.Header().Set("Docker-Content-Digest", entry.digest)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(entry.data)))
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write(entry.data)
				}
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}
