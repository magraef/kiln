package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	deploykilnd "github.com/magraef/kiln/deploy/kilnd"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	"github.com/magraef/kiln/internal/pkgmodel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCLI_BootstrapDeploysKilndCRDsAndRootGitOpsResources(t *testing.T) {
	t.Parallel()

	// Verify embedded deploy/kilnd loads cleanly as a standard Kpt package.
	pkg, err := pkgmodel.LoadPackageFromFS(deploykilnd.FS)
	if err != nil {
		t.Fatalf("LoadPackageFromFS(deploy/kilnd): %v", err)
	}
	if pkg.Kptfile.Metadata.Name != "kilnd" {
		t.Errorf("embedded Kptfile name = %q, want kilnd", pkg.Kptfile.Metadata.Name)
	}

	fakeClient, appliedOrder := newBootstrapFakeClient(t)

	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(
		cli.WithOutput(&stdout, &stderr),
		cli.WithApplyClientFactory(func(_, _ string) (*apply.Client, error) {
			return fakeClient, nil
		}),
	)
	cmd.SetArgs([]string{
		"bootstrap",
		"--image", "ghcr.io/magraef/kilnd:v0.2.0",
		"--source-url", "oci://ghcr.io/org/platform",
		"--source-ref", "v1.0.0",
		"--root-path", "./clusters/prod",
		"--wait=false",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("kiln bootstrap failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	if !strings.Contains(stdout.String(), "bootstrapped kilnd in namespace kiln-system (11 resources applied)") {
		t.Fatalf("unexpected bootstrap output:\n%s", stdout.String())
	}

	// Verify CRDs were applied first (wave -10), Namespace before workloads, PackageSource/PackageDeployment after, and inventory ConfigMap last.
	if len(*appliedOrder) != 12 {
		t.Fatalf("expected 12 SSA patches (11 resources + inventory ConfigMap), got %d: %v", len(*appliedOrder), *appliedOrder)
	}
	if (*appliedOrder)[0] != "CustomResourceDefinition/functionsources.kiln.dev" ||
		(*appliedOrder)[1] != "CustomResourceDefinition/packagedeployments.kiln.dev" ||
		(*appliedOrder)[2] != "CustomResourceDefinition/packagesources.kiln.dev" {
		t.Errorf("expected CRDs applied first, got order: %v", *appliedOrder)
	}
	if (*appliedOrder)[3] != "Namespace/kiln-system" {
		t.Errorf("expected Namespace applied right after CRDs, got order: %v", *appliedOrder)
	}
	if (*appliedOrder)[9] != "PackageSource/platform" || (*appliedOrder)[10] != "PackageDeployment/root" {
		t.Errorf("expected PackageSource and PackageDeployment applied after workloads, got order: %v", *appliedOrder)
	}
	if (*appliedOrder)[11] != "ConfigMap/kiln-inventory-kilnd" {
		t.Errorf("expected inventory ConfigMap saved last, got order: %v", *appliedOrder)
	}

	// Verify image override took effect on Deployment
	dep, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace("kiln-system").Get(context.Background(), "kilnd", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting kilnd Deployment: %v", err)
	}
	containers := dep.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	if containers[0].(map[string]any)["image"] != "ghcr.io/magraef/kilnd:v0.2.0" {
		t.Errorf("kilnd image = %v, want ghcr.io/magraef/kilnd:v0.2.0", containers[0].(map[string]any)["image"])
	}

	// Verify seeded root PackageDeployment enables force SSA ownership handover from kiln-bootstrap.
	rootPD, err := fakeClient.Dynamic.Resource(schema.GroupVersionResource{
		Group:    kilnv1alpha1.GroupVersion.Group,
		Version:  kilnv1alpha1.GroupVersion.Version,
		Resource: "packagedeployments",
	}).Namespace("kiln-system").Get(context.Background(), "root", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting seeded root PackageDeployment: %v", err)
	}
	rootSpec, _ := rootPD.Object["spec"].(map[string]any)
	if force, _ := rootSpec["force"].(bool); !force {
		t.Errorf("seeded root PackageDeployment spec.force = %v, want true", rootSpec["force"])
	}
	if wait, ok := rootSpec["wait"].(bool); !ok || wait {
		t.Errorf("seeded root PackageDeployment spec.wait = %v, want false", rootSpec["wait"])
	}
}

func newBootstrapFakeClient(t *testing.T) (*apply.Client, *[]string) {
	t.Helper()

	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	var appliedOrder []string

	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "apps", Version: "v1"},
		{Group: "rbac.authorization.k8s.io", Version: "v1"},
		{Group: "apiextensions.k8s.io", Version: "v1"},
		kilnv1alpha1.GroupVersion,
	})
	add := func(g, v, k, res string, scope apimeta.RESTScope) {
		gvr := schema.GroupVersionResource{Group: g, Version: v, Resource: res}
		mapper.AddSpecific(schema.GroupVersionKind{Group: g, Version: v, Kind: k}, gvr, gvr, scope)
	}
	add("", "v1", "Namespace", "namespaces", apimeta.RESTScopeRoot)
	add("", "v1", "ServiceAccount", "serviceaccounts", apimeta.RESTScopeNamespace)
	add("", "v1", "Service", "services", apimeta.RESTScopeNamespace)
	add("", "v1", "ConfigMap", "configmaps", apimeta.RESTScopeNamespace)
	add("apps", "v1", "Deployment", "deployments", apimeta.RESTScopeNamespace)
	add("rbac.authorization.k8s.io", "v1", "ClusterRole", "clusterroles", apimeta.RESTScopeRoot)
	add("rbac.authorization.k8s.io", "v1", "ClusterRoleBinding", "clusterrolebindings", apimeta.RESTScopeRoot)
	add("apiextensions.k8s.io", "v1", "CustomResourceDefinition", "customresourcedefinitions", apimeta.RESTScopeRoot)
	add(kilnv1alpha1.GroupName, kilnv1alpha1.Version, "PackageSource", "packagesources", apimeta.RESTScopeNamespace)
	add(kilnv1alpha1.GroupName, kilnv1alpha1.Version, "PackageDeployment", "packagedeployments", apimeta.RESTScopeNamespace)

	dyn.PrependReactor("patch", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := action.(k8stesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(pa.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		// Mark CRDs Established immediately so CRD wave checks succeed if wait is enabled.
		if obj.GetKind() == "CustomResourceDefinition" {
			obj.Object["status"] = map[string]any{
				"conditions": []any{
					map[string]any{"type": "Established", "status": "True"},
				},
			}
		}
		appliedOrder = append(appliedOrder, obj.GetKind()+"/"+obj.GetName())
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

	return apply.NewClient(dyn, mapper), &appliedOrder
}
