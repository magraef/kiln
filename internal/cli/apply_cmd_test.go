package cli_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCLI_VerificationGate2_DiffApplyFeaturePruneAndDestroy(t *testing.T) {
	t.Parallel()

	chartDir := buildArgoFixtureChart(t)
	pkgDir := filepath.Join(t.TempDir(), "argo")

	// Import chart & enable server-ingress
	runCLI(t, "import", "helm", "--chart", chartDir, "--namespace", "argo", "--output", pkgDir)
	runCLI(t,
		"feature", "enable", pkgDir, "server-ingress",
		"--param", "host=argo.example.com",
		"--param", "tls.enabled=true",
		"--param", "tls.secretName=argo-tls",
	)

	fakeClient := newFakeApplyClient(t)
	factory := func(_, _ string) (*apply.Client, error) {
		return fakeClient, nil
	}

	runWithCluster := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCommand(
			cli.WithOutput(&stdout, &stderr),
			cli.WithApplyClientFactory(factory),
		)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. `kiln diff --exit-code` returns ExitCodeError(2) before initial apply
	diffOut, err := runWithCluster("diff", pkgDir, "--namespace", "argo", "--exit-code")
	var exitErr *cli.ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("expected ExitCodeError(2) for pending diff, got err=%v\nout:\n%s", err, diffOut)
	}
	if !strings.Contains(diffOut, "[CREATE] Ingress/argo/argo-server") {
		t.Errorf("expected Ingress creation in diff output, got:\n%s", diffOut)
	}

	// 2. `kiln apply --wait=false` applies Namespace + ConfigMap + Deployment + Ingress and records inventory
	applyOut, err := runWithCluster("apply", pkgDir, "--namespace", "argo", "--wait=false")
	if err != nil {
		t.Fatalf("kiln apply failed: %v\nout:\n%s", err, applyOut)
	}
	if !strings.Contains(applyOut, "4 resources, 0 pruned") {
		t.Errorf("expected 4 applied resources, got:\n%s", applyOut)
	}

	// 3. `kiln diff --exit-code` now returns 0 (no drift!)
	cleanDiff, err := runWithCluster("diff", pkgDir, "--namespace", "argo", "--exit-code")
	if err != nil {
		t.Fatalf("expected clean diff exit code 0 after apply, got err=%v\nout:\n%s", err, cleanDiff)
	}
	if !strings.Contains(cleanDiff, "0 created, 0 updated, 4 unchanged, 0 pruned") {
		t.Errorf("unexpected clean diff summary:\n%s", cleanDiff)
	}

	// 4. Disable `server-ingress` -> `kiln apply --prune` prunes the Ingress while keeping baseline resources intact!
	runCLI(t, "feature", "disable", pkgDir, "server-ingress")
	applyOut2, err := runWithCluster("apply", pkgDir, "--namespace", "argo", "--prune", "--wait=false")
	if err != nil {
		t.Fatalf("kiln apply after feature disable failed: %v\nout:\n%s", err, applyOut2)
	}
	if !strings.Contains(applyOut2, "1 pruned") || !strings.Contains(applyOut2, "networking.k8s.io/Ingress/argo/argo-server") {
		t.Errorf("expected Ingress pruned on disable, got:\n%s", applyOut2)
	}

	// 5. `kiln destroy` prunes remaining owned workloads (leaving Namespace protected by default)
	destroyOut, err := runWithCluster("destroy", pkgDir, "--namespace", "argo")
	if err != nil {
		t.Fatalf("kiln destroy failed: %v\nout:\n%s", err, destroyOut)
	}
	if !strings.Contains(destroyOut, "2 pruned, 1 skipped") {
		t.Errorf("expected 2 workloads pruned and 1 Namespace skipped, got:\n%s", destroyOut)
	}
}

func newFakeApplyClient(t *testing.T) *apply.Client {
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

		isDryRun := false
		if impl, okImpl := action.(k8stesting.PatchActionImpl); okImpl {
			for _, dr := range impl.PatchOptions.DryRun {
				if dr == metav1.DryRunAll {
					isDryRun = true
				}
			}
		}
		if isDryRun {
			return true, obj, nil
		}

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

	return apply.NewClient(dyn, mapper)
}
