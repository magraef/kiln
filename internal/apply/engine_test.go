package apply_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/inventory"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestEngine_WaveOrderingReplaceImmutableAndSecretRedaction(t *testing.T) {
	t.Parallel()

	dyn, mapper, patchOrder := newSSAFakeClient(t)
	client := apply.NewClient(dyn, mapper)
	engine := apply.NewEngine(client)
	store := inventory.NewConfigMapStore(dyn, "argo", "argo", "argo/argo")

	nodes := []*yaml.RNode{
		mustParseRNode(t, `apiVersion: batch/v1
kind: Job
metadata:
  name: argo-post-sync
  namespace: argo
  annotations:
    kiln.dev/apply-wave: "5"
spec:
  template:
    spec:
      containers:
        - name: hook
          image: busybox:1.36
`),
		mustParseRNode(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
  namespace: argo
spec:
  replicas: 1
`),
		mustParseRNode(t, `apiVersion: v1
kind: Secret
metadata:
  name: argo-creds
  namespace: argo
stringData:
  password: super-secret-plaintext-value
`),
		mustParseRNode(t, `apiVersion: batch/v1
kind: Job
metadata:
  name: argo-migrate
  namespace: argo
  annotations:
    kiln.dev/apply-wave: "-5"
    kiln.dev/replace-immutable: "true"
spec:
  template:
    spec:
      containers:
        - name: migrate
          image: busybox:1.36
          command: ["echo", "v1"]
`),
		mustParseRNode(t, `apiVersion: v1
kind: Namespace
metadata:
  name: argo
`),
		mustParseRNode(t, `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: workflows.argoproj.io
spec:
  group: argoproj.io
`),
		mustParseRNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ignored-local
  annotations:
    config.kubernetes.io/local-config: "true"
`),
	}

	// 1. Verify Diff redacts Secret plaintext completely
	diffReport, err := engine.Diff(context.Background(), nodes, apply.Options{
		Owner:          "argo/argo",
		Force:          true,
		Prune:          true,
		InventoryStore: store,
	})
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	if !diffReport.HasChanges() || len(diffReport.Created) != 6 {
		t.Fatalf("expected 6 created resources (excluding local-config), got %+v", diffReport)
	}
	for _, entry := range diffReport.Created {
		if strings.Contains(entry.UnifiedDiff, "super-secret-plaintext-value") {
			t.Fatalf("plaintext secret leaked in diff output:\n%s", entry.UnifiedDiff)
		}
		if entry.Kind == "Secret" && !strings.Contains(entry.UnifiedDiff, "<redacted:sha256:") {
			t.Errorf("expected Secret diff to contain redacted sha256 marker, got:\n%s", entry.UnifiedDiff)
		}
	}

	// Reset recorded patch order before real Apply
	*patchOrder = nil

	// 2. Execute Apply and verify deterministic wave ordering:
	//    Wave -10 (CRD) -> Wave -8 (Namespace) -> Wave -5 (Job migrate) -> Wave 0 (Deployment, Secret) -> Wave 5 (Job post-sync)
	res, err := engine.Apply(context.Background(), nodes, apply.Options{
		Owner:          "argo/argo",
		Force:          true,
		Prune:          true,
		InventoryStore: store,
	})
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if len(res.Applied) != 6 {
		t.Fatalf("expected 6 applied resources, got %d", len(res.Applied))
	}

	expectedOrder := []string{
		"CustomResourceDefinition/workflows.argoproj.io",
		"Namespace/argo",
		"Job/argo-migrate",
		"Secret/argo-creds",
		"Deployment/argo-server",
		"Job/argo-post-sync",
	}
	for i, want := range expectedOrder {
		got := res.Applied[i].Kind + "/" + res.Applied[i].Name
		if got != want {
			t.Errorf("apply index %d: expected %q, got %q", i, want, got)
		}
	}

	// 3. Mutate the immutable migrate Job and verify replace-immutable deletes & recreates it
	nodes[3] = mustParseRNode(t, `apiVersion: batch/v1
kind: Job
metadata:
  name: argo-migrate
  namespace: argo
  annotations:
    kiln.dev/apply-wave: "-5"
    kiln.dev/replace-immutable: "true"
spec:
  template:
    spec:
      containers:
        - name: migrate
          image: busybox:1.36
          command: ["echo", "v2"]
`)
	res2, err := engine.Apply(context.Background(), nodes, apply.Options{
		Owner:          "argo/argo",
		Force:          true,
		Prune:          true,
		InventoryStore: store,
	})
	if err != nil {
		t.Fatalf("Apply #2 failed: %v", err)
	}
	foundReplaced := false
	for _, a := range res2.Applied {
		if a.Name == "argo-migrate" && a.Replaced {
			foundReplaced = true
		}
	}
	if !foundReplaced {
		t.Errorf("expected argo-migrate Job to be deleted and replaced when immutable spec changed")
	}

	// 4. Remove post-sync Job from desired set and verify it is pruned cleanly
	trimmedNodes := append([]*yaml.RNode{}, nodes[1:]...)
	res3, err := engine.Apply(context.Background(), trimmedNodes, apply.Options{
		Owner:          "argo/argo",
		Force:          true,
		Prune:          true,
		InventoryStore: store,
	})
	if err != nil {
		t.Fatalf("Apply #3 failed: %v", err)
	}
	if len(res3.Pruned) != 1 || res3.Pruned[0].Name != "argo-post-sync" {
		t.Fatalf("expected argo-post-sync pruned, got %+v", res3.Pruned)
	}

	// Verify ownership annotations were stamped on applied resources
	jobGVR := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	liveJob, err := dyn.Resource(jobGVR).Namespace("argo").Get(context.Background(), "argo-migrate", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting live migrate job: %v", err)
	}
	if liveJob.GetAnnotations()[kilnv1alpha1.AnnotationOwner] != "argo/argo" {
		t.Errorf("expected owner annotation argo/argo, got %+v", liveJob.GetAnnotations())
	}
}

func newSSAFakeClient(t *testing.T) (*dynamicfake.FakeDynamicClient, *meta.DefaultRESTMapper, *[]string) {
	t.Helper()

	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "apps", Version: "v1"},
		{Group: "batch", Version: "v1"},
		{Group: "networking.k8s.io", Version: "v1"},
		{Group: "apiextensions.k8s.io", Version: "v1"},
	})
	add := func(g, v, k, res string, scope meta.RESTScope) {
		gvr := schema.GroupVersionResource{Group: g, Version: v, Resource: res}
		mapper.AddSpecific(schema.GroupVersionKind{Group: g, Version: v, Kind: k}, gvr, gvr, scope)
	}
	add("", "v1", "Namespace", "namespaces", meta.RESTScopeRoot)
	add("", "v1", "ConfigMap", "configmaps", meta.RESTScopeNamespace)
	add("", "v1", "Secret", "secrets", meta.RESTScopeNamespace)
	add("", "v1", "Service", "services", meta.RESTScopeNamespace)
	add("apps", "v1", "Deployment", "deployments", meta.RESTScopeNamespace)
	add("batch", "v1", "Job", "jobs", meta.RESTScopeNamespace)
	add("networking.k8s.io", "v1", "Ingress", "ingresses", meta.RESTScopeNamespace)
	add("apiextensions.k8s.io", "v1", "CustomResourceDefinition", "customresourcedefinitions", meta.RESTScopeRoot)

	var order []string
	dyn.PrependReactor("patch", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := action.(k8stesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}

		var objMap map[string]any
		if err := json.Unmarshal(pa.GetPatch(), &objMap); err != nil {
			return true, nil, err
		}
		obj := &unstructured.Unstructured{Object: objMap}

		// Simulate kube-apiserver establishing CRDs automatically on apply.
		if obj.GetKind() == "CustomResourceDefinition" {
			_ = unstructured.SetNestedSlice(obj.Object, []any{
				map[string]any{"type": "Established", "status": "True"},
			}, "status", "conditions")
		}

		isDryRun := false
		if patchImpl, okImpl := action.(k8stesting.PatchActionImpl); okImpl {
			for _, dr := range patchImpl.PatchOptions.DryRun {
				if dr == metav1.DryRunAll {
					isDryRun = true
				}
			}
		}
		if isDryRun {
			return true, obj, nil
		}

		order = append(order, obj.GetKind()+"/"+obj.GetName())
		gvr := pa.GetResource()
		ns := pa.GetNamespace()
		if _, getErr := dyn.Tracker().Get(gvr, ns, pa.GetName()); apierrors.IsNotFound(getErr) {
			if err := dyn.Tracker().Add(obj); err != nil {
				return true, nil, err
			}
		} else {
			if err := dyn.Tracker().Update(gvr, obj, ns); err != nil {
				return true, nil, err
			}
		}
		return true, obj, nil
	})

	return dyn, mapper, &order
}

func mustParseRNode(t *testing.T, raw string) *yaml.RNode {
	t.Helper()
	n, err := yaml.Parse(raw)
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}
	return n
}
