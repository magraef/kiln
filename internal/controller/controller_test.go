package controller_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/magraef/kiln/internal/source"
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

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	// 1. Build a real local Git repo containing a Kpt package with an ApplyFeature + SOPS-encrypted Secret.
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
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "config", "user.email", "test@kiln.dev")
	runGit(t, repoDir, "config", "user.name", "Kiln Test")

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
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "initial demo package")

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

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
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
