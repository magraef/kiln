//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/go-logr/logr"
	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/cli"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/source/oci"
	"github.com/testcontainers/testcontainers-go/modules/k3s"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const defaultK3sImage = "rancher/k3s:v1.31.4-k3s1"

type k3sEnv struct {
	kubeconfigPath string
	restConfig     *rest.Config
	applyClient    *apply.Client
}

func startK3sCluster(t *testing.T) *k3sEnv {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	img := strings.TrimSpace(os.Getenv("KILN_E2E_K3S_IMAGE"))
	if img == "" {
		img = defaultK3sImage
	}

	k3sContainer, err := k3s.Run(ctx, img)
	if err != nil {
		t.Fatalf("starting k3s testcontainer (%s): %v", img, err)
	}
	t.Cleanup(func() {
		termCtx, termCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer termCancel()
		if err := k3sContainer.Terminate(termCtx); err != nil {
			t.Logf("warning: terminating k3s container: %v", err)
		}
	})

	kubeconfigBytes, err := k3sContainer.GetKubeConfig(ctx)
	if err != nil {
		t.Fatalf("reading k3s kubeconfig: %v", err)
	}

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	if err := os.WriteFile(kubeconfigPath, kubeconfigBytes, 0o600); err != nil {
		t.Fatalf("writing kubeconfig: %v", err)
	}

	restCfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
	if err != nil {
		t.Fatalf("building rest.Config from k3s kubeconfig: %v", err)
	}

	applyClient, err := apply.NewClientFromConfig(restCfg)
	if err != nil {
		t.Fatalf("building apply.Client from k3s rest.Config: %v", err)
	}

	return &k3sEnv{
		kubeconfigPath: kubeconfigPath,
		restConfig:     restCfg,
		applyClient:    applyClient,
	}
}

// TestKubernetesIntegration validates Kiln's CLI apply engine, SOPS ephemeral decryption,
// CRD-first wave ordering, bootstrap, and live kilnd controllers against a real K3s cluster
// managed by Testcontainers.
func TestKubernetesIntegration(t *testing.T) {
	ctrl.SetLogger(logr.Discard())

	env := startK3sCluster(t)

	t.Run("CLIPushDiffApplyFeaturePruneAndDestroy", func(t *testing.T) {
		testCLIPushPathAgainstK3s(t, env)
	})

	t.Run("BootstrapAndKilndOCISemverReconcile", func(t *testing.T) {
		testBootstrapAndKilndOCIAgainstK3s(t, env)
	})

	t.Run("KilndPureGoGitSourceAndDependsOn", func(t *testing.T) {
		testKilndGitAndDependsOnAgainstK3s(t, env)
	})
}

func testCLIPushPathAgainstK3s(t *testing.T, env *k3sEnv) {
	ctx := context.Background()
	ns := "kiln-e2e-ci"

	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating age identity: %v", err)
	}
	decrypter, err := sops.NewAgeDecrypter(ageID)
	if err != nil {
		t.Fatalf("NewAgeDecrypter: %v", err)
	}

	const secretPlaintext = "k3s-real-cluster-secret-42"
	encSecret, err := sops.EncryptYAMLForAge([]byte(fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: app-creds
  namespace: %s
type: Opaque
stringData:
  password: %s
`, ns, secretPlaintext)), ageID.Recipient())
	if err != nil {
		t.Fatalf("EncryptYAMLForAge: %v", err)
	}

	pkgDir := t.TempDir()
	writeFile(t, filepath.Join(pkgDir, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: k3s-demo
pipeline:
  mutators:
    - image: `+fnv1alpha1.ImageApplyFeature+`
      configPath: config/ingress.yaml
  validators:
    - image: `+fnv1alpha1.ImageValidateFeatures+`
`)
	writeFile(t, filepath.Join(pkgDir, "resources", "crd-widget.yaml"), `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.demo.kiln.dev
spec:
  group: demo.kiln.dev
  names:
    kind: Widget
    listKind: WidgetList
    plural: widgets
    singular: widget
  scope: Namespaced
  versions:
    - name: v1alpha1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          properties:
            spec:
              type: object
              properties:
                color:
                  type: string
`)
	writeFile(t, filepath.Join(pkgDir, "resources", "namespace.yaml"), fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
`, ns))
	writeFile(t, filepath.Join(pkgDir, "resources", "widget.yaml"), fmt.Sprintf(`apiVersion: demo.kiln.dev/v1alpha1
kind: Widget
metadata:
  name: alpha
  namespace: %s
spec:
  color: cobalt
`, ns))
	writeFile(t, filepath.Join(pkgDir, "resources", "configmap.yaml"), fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-cfg
  namespace: %s
data:
  stage: e2e
`, ns))
	writeFile(t, filepath.Join(pkgDir, "resources", "secret.enc.yaml"), string(encSecret))
	writeFile(t, filepath.Join(pkgDir, "config", "ingress.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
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
	writeFile(t, filepath.Join(pkgDir, "features", "ingress.yaml"), fmt.Sprintf(`apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: demo-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  description: Optional Ingress for K3s E2E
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
          namespace: %s
        spec:
          rules:
            - host: ${params.host}
              http:
                paths:
                  - path: /
                    pathType: Prefix
                    backend:
                      service:
                        name: demo-svc
                        port:
                          number: 80
`, ns))

	runCLI := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := cli.NewRootCommand(
			cli.WithOutput(&stdout, &stderr),
			cli.WithDecrypterFactory(func() (secrets.Decrypter, error) {
				return decrypter, nil
			}),
		)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. Pre-apply diff against real K3s: returns exit code 2, handles uninstalled CRD/Namespace, and redacts Secret
	diffOut, err := runCLI("diff", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns, "--exit-code")
	var exitErr *cli.ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("expected ExitCodeError(2) before initial apply, got err=%v\nout:\n%s", err, diffOut)
	}
	if strings.Contains(diffOut, secretPlaintext) {
		t.Fatalf("SECURITY VIOLATION: kiln diff leaked plaintext secret:\n%s", diffOut)
	}
	if !strings.Contains(diffOut, "<redacted:sha256:") {
		t.Errorf("expected redacted Secret hash in diff:\n%s", diffOut)
	}

	// 2. Apply full multi-wave package (CRD + Namespace + CustomResource Widget + ConfigMap + decrypted Secret)
	applyOut, err := runCLI("apply", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns, "--prune", "--wait", "--timeout", "2m")
	if err != nil {
		t.Fatalf("kiln apply failed: %v\nout:\n%s", err, applyOut)
	}

	// Verify CustomResource Widget was created in the same apply right after its CRD became Established
	widgetGVR := schema.GroupVersionResource{Group: "demo.kiln.dev", Version: "v1alpha1", Resource: "widgets"}
	widgetObj, err := env.applyClient.Dynamic.Resource(widgetGVR).Namespace(ns).Get(ctx, "alpha", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting CustomResource Widget/alpha from K3s: %v", err)
	}
	if widgetObj.Object["spec"].(map[string]any)["color"] != "cobalt" {
		t.Errorf("unexpected Widget spec: %+v", widgetObj.Object["spec"])
	}

	// Verify SOPS Secret was decrypted in memory and stored as real Kubernetes Secret (base64 in data)
	secGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	secObj, err := env.applyClient.Dynamic.Resource(secGVR).Namespace(ns).Get(ctx, "app-creds", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting Secret/app-creds from K3s: %v", err)
	}
	rawPwd, _ := secObj.Object["data"].(map[string]any)["password"].(string)
	decodedPwd, err := base64.StdEncoding.DecodeString(rawPwd)
	if err != nil || string(decodedPwd) != secretPlaintext {
		t.Errorf("Secret password = %q (err=%v), want %q", string(decodedPwd), err, secretPlaintext)
	}

	// 3. Re-diff against real K3s MUST report exit code 0 (zero drift)
	cleanDiff, err := runCLI("diff", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns, "--exit-code")
	if err != nil {
		t.Fatalf("expected clean diff exit code 0 against real K3s, got err=%v\nout:\n%s", err, cleanDiff)
	}

	// 4. Enable Ingress feature -> apply -> verify Ingress exists on K3s
	if out, err := runCLI("feature", "enable", pkgDir, "demo-ingress", "--param", "host=demo.k3s.local"); err != nil {
		t.Fatalf("kiln feature enable failed: %v\nout:\n%s", err, out)
	}
	if out, err := runCLI("apply", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns, "--prune", "--wait", "--timeout", "2m"); err != nil {
		t.Fatalf("kiln apply after feature enable failed: %v\nout:\n%s", err, out)
	}

	ingGVR := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	if _, err := env.applyClient.Dynamic.Resource(ingGVR).Namespace(ns).Get(ctx, "demo-ing", metav1.GetOptions{}); err != nil {
		t.Fatalf("expected Ingress/demo-ing to exist on K3s: %v", err)
	}

	// 5. Disable Ingress feature -> apply --prune -> verify Ingress pruned while Widget + ConfigMap remain
	if out, err := runCLI("feature", "disable", pkgDir, "demo-ingress"); err != nil {
		t.Fatalf("kiln feature disable failed: %v\nout:\n%s", err, out)
	}
	if out, err := runCLI("apply", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns, "--prune", "--wait", "--timeout", "2m"); err != nil {
		t.Fatalf("kiln apply after feature disable failed: %v\nout:\n%s", err, out)
	}
	if _, err := env.applyClient.Dynamic.Resource(ingGVR).Namespace(ns).Get(ctx, "demo-ing", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected Ingress/demo-ing pruned from K3s, got err=%v", err)
	}
	if _, err := env.applyClient.Dynamic.Resource(widgetGVR).Namespace(ns).Get(ctx, "alpha", metav1.GetOptions{}); err != nil {
		t.Errorf("expected baseline Widget/alpha preserved on K3s: %v", err)
	}

	// 6. Destroy package -> verify owned workloads pruned while Namespace and CRD remain protected
	if out, err := runCLI("destroy", pkgDir, "--kubeconfig", env.kubeconfigPath, "--namespace", ns); err != nil {
		t.Fatalf("kiln destroy failed: %v\nout:\n%s", err, out)
	}
	if _, err := env.applyClient.Dynamic.Resource(widgetGVR).Namespace(ns).Get(ctx, "alpha", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected Widget/alpha deleted by kiln destroy, got err=%v", err)
	}
	nsGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	if _, err := env.applyClient.Dynamic.Resource(nsGVR).Get(ctx, ns, metav1.GetOptions{}); err != nil {
		t.Errorf("expected Namespace %s protected by default during destroy: %v", ns, err)
	}
}

func testBootstrapAndKilndOCIAgainstK3s(t *testing.T, env *k3sEnv) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Run `kiln bootstrap` to install real Kiln CRDs, kiln-system Namespace, RBAC, and kilnd Deployment onto K3s
	var stdout, stderr bytes.Buffer
	bootCmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	bootCmd.SetArgs([]string{
		"bootstrap",
		"--kubeconfig", env.kubeconfigPath,
		"--namespace", "kiln-system",
		"--wait=false",
	})
	if err := bootCmd.Execute(); err != nil {
		t.Fatalf("kiln bootstrap against K3s failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	// Ensure CRDs are Established before starting manager
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	waitUntil(t, 45*time.Second, "Kiln CRDs established", func() bool {
		for _, name := range []string{"packagesources.kiln.dev", "packagedeployments.kiln.dev"} {
			crd, err := env.applyClient.Dynamic.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false
			}
			if !hasEstablishedCondition(crd.Object) {
				return false
			}
		}
		return true
	})
	env.applyClient.ResetRESTMapper()

	// 2. Start in-process OCI registry and push v1.0.0, v1.2.0, v2.0.0 packages containing an ApplyFeature + SOPS Secret
	regSrv := newE2EOCIRegistry(t)
	defer regSrv.Close()

	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generating age identity: %v", err)
	}

	targetNS := "kiln-e2e-oci"
	host := strings.TrimPrefix(regSrv.URL, "http://")
	repoURL := fmt.Sprintf("oci://%s/platform/web", host)
	pushClient := oci.NewClient(oci.ClientOptions{
		PlainHTTP:  true,
		HTTPClient: regSrv.Client(),
	})

	pushPkg := func(tag, releaseVal string) {
		t.Helper()
		encSec, err := sops.EncryptYAMLForAge([]byte(fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: web-secret
  namespace: %s
stringData:
  apiKey: secret-for-%s
`, targetNS, releaseVal)), ageID.Recipient())
		if err != nil {
			t.Fatalf("EncryptYAMLForAge: %v", err)
		}

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: web
pipeline:
  mutators:
    - image: `+fnv1alpha1.ImageApplyFeature+`
      configPath: config/ingress.yaml
`)
		writeFile(t, filepath.Join(dir, "resources", "ns.yaml"), fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", targetNS))
		writeFile(t, filepath.Join(dir, "resources", "cm.yaml"), fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web-cfg\n  namespace: %s\ndata:\n  release: %q\n", targetNS, releaseVal))
		writeFile(t, filepath.Join(dir, "resources", "secret.enc.yaml"), string(encSec))
		writeFile(t, filepath.Join(dir, "config", "ingress.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: web-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: features/ingress.yaml
  enabled: false
  params:
    host: ""
`)
		writeFile(t, filepath.Join(dir, "features", "ingress.yaml"), fmt.Sprintf(`apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: web-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      required: [host]
      properties:
        host:
          type: string
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: web-ing
          namespace: %s
        spec:
          rules:
            - host: ${params.host}
              http:
                paths:
                  - path: /
                    pathType: Prefix
                    backend:
                      service:
                        name: web
                        port:
                          number: 80
`, targetNS))
		if _, err := pushClient.Push(ctx, dir, repoURL+":"+tag, oci.PushOptions{PackageName: "web"}); err != nil {
			t.Fatalf("pushing OCI package %s: %v", tag, err)
		}
	}

	pushPkg("v1.0.0", "1.0.0")
	pushPkg("v1.2.0", "1.2.0")
	pushPkg("v2.0.0", "2.0.0")

	// 3. Start real kilnd controller manager connected to K3s (CRD-only cache, cacheless workload access)
	mgr, k8sClient := startKilndManager(t, ctx, env, regSrv.Client())

	// Create SOPS age key Secret, OCI PackageSource (semver ^1.0.0), and PackageDeployment with configOverrides
	ageSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sops-age-oci", Namespace: "kiln-system"},
		Data:       map[string][]byte{"age.agekey": []byte(ageID.String())},
	}
	if err := k8sClient.Create(ctx, ageSecret); err != nil {
		t.Fatalf("creating sops age Secret: %v", err)
	}

	pkgSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-web-src", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 2 * time.Second},
			OCI: &kilnv1alpha1.OCISource{
				URL:      repoURL,
				Insecure: true,
				Ref:      kilnv1alpha1.OCIRef{Semver: "^1.0.0"},
			},
		},
	}
	if err := k8sClient.Create(ctx, pkgSrc); err != nil {
		t.Fatalf("creating PackageSource: %v", err)
	}

	pruneTrue := true
	waitTrue := true
	pkgDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-web-dep", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "oci-web-src"},
			TargetNamespace: targetNS,
			Interval:        metav1.Duration{Duration: 3 * time.Second},
			Prune:           &pruneTrue,
			Wait:            &waitTrue,
			Decryption: &kilnv1alpha1.DecryptionSpec{
				Provider:  "sops",
				SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "sops-age-oci"},
			},
			ConfigOverrides: []kilnv1alpha1.ConfigOverrideSpec{
				{
					Kind:  "ApplyFeature",
					Name:  "web-ingress",
					Patch: runtime.RawExtension{Raw: []byte(`{"spec":{"enabled":true,"params":{"host":"web.k3s.local"}}}`)},
				},
			},
		},
	}
	if err := k8sClient.Create(ctx, pkgDep); err != nil {
		t.Fatalf("creating PackageDeployment: %v", err)
	}

	// Wait for PackageDeployment Ready=True at v1.2.0 on real K3s
	depKey := types.NamespacedName{Namespace: "kiln-system", Name: "oci-web-dep"}
	waitUntil(t, 60*time.Second, "OCI PackageDeployment Ready at v1.2.0", func() bool {
		var cur kilnv1alpha1.PackageDeployment
		if err := mgr.GetAPIReader().Get(ctx, depKey, &cur); err != nil {
			return false
		}
		return apimeta.IsStatusConditionTrue(cur.Status.Conditions, kilnv1alpha1.ConditionReady) &&
			strings.HasPrefix(cur.Status.LastAppliedRevision, "v1.2.0@sha256:")
	})

	// Verify ConfigMap, decrypted Secret, and overridden Ingress exist on real K3s
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cmObj, err := env.applyClient.Dynamic.Resource(cmGVR).Namespace(targetNS).Get(ctx, "web-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting reconciled ConfigMap: %v", err)
	}
	if cmObj.Object["data"].(map[string]any)["release"] != "1.2.0" {
		t.Errorf("ConfigMap release = %v, want 1.2.0", cmObj.Object["data"])
	}

	secGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	secObj, err := env.applyClient.Dynamic.Resource(secGVR).Namespace(targetNS).Get(ctx, "web-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting reconciled Secret: %v", err)
	}
	decodedKey, _ := base64.StdEncoding.DecodeString(secObj.Object["data"].(map[string]any)["apiKey"].(string))
	if string(decodedKey) != "secret-for-1.2.0" {
		t.Errorf("Secret apiKey = %q, want secret-for-1.2.0", string(decodedKey))
	}

	ingGVR := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
	if _, err := env.applyClient.Dynamic.Resource(ingGVR).Namespace(targetNS).Get(ctx, "web-ing", metav1.GetOptions{}); err != nil {
		t.Fatalf("getting overridden Ingress: %v", err)
	}

	// 4. Push v1.3.0 -> controller automatically detects semver bump and upgrades K3s resources
	pushPkg("v1.3.0", "1.3.0")
	waitUntil(t, 45*time.Second, "OCI PackageDeployment upgraded to v1.3.0", func() bool {
		var cur kilnv1alpha1.PackageDeployment
		if err := mgr.GetAPIReader().Get(ctx, depKey, &cur); err != nil {
			return false
		}
		return strings.HasPrefix(cur.Status.LastAppliedRevision, "v1.3.0@sha256:")
	})

	cmObj, err = env.applyClient.Dynamic.Resource(cmGVR).Namespace(targetNS).Get(ctx, "web-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting upgraded ConfigMap: %v", err)
	}
	if cmObj.Object["data"].(map[string]any)["release"] != "1.3.0" {
		t.Errorf("upgraded ConfigMap release = %v, want 1.3.0", cmObj.Object["data"])
	}

	// 5. Delete PackageDeployment -> finalizer prunes managed resources and removes CR cleanly
	var toDelete kilnv1alpha1.PackageDeployment
	if err := mgr.GetAPIReader().Get(ctx, depKey, &toDelete); err != nil {
		t.Fatalf("getting PackageDeployment before delete: %v", err)
	}
	if err := k8sClient.Delete(ctx, &toDelete); err != nil {
		t.Fatalf("deleting PackageDeployment: %v", err)
	}
	waitUntil(t, 45*time.Second, "PackageDeployment deleted after finalizer prune", func() bool {
		var cur kilnv1alpha1.PackageDeployment
		err := mgr.GetAPIReader().Get(ctx, depKey, &cur)
		return apierrors.IsNotFound(err)
	})
	if _, err := env.applyClient.Dynamic.Resource(cmGVR).Namespace(targetNS).Get(ctx, "web-cfg", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected ConfigMap/web-cfg pruned by finalizer, got err=%v", err)
	}
	if _, err := env.applyClient.Dynamic.Resource(ingGVR).Namespace(targetNS).Get(ctx, "web-ing", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected Ingress/web-ing pruned by finalizer, got err=%v", err)
	}
}

func testKilndGitAndDependsOnAgainstK3s(t *testing.T, env *k3sEnv) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create pure-Go Git repository containing parent & child Kpt packages
	repoDir := t.TempDir()
	repo, err := gogit.PlainInitWithOptions(repoDir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{
			DefaultBranch: plumbing.NewBranchReferenceName("main"),
		},
	})
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}

	targetNS := "kiln-e2e-git"
	writeFile(t, filepath.Join(repoDir, "packages", "base", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: base\n")
	writeFile(t, filepath.Join(repoDir, "packages", "base", "ns.yaml"), fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", targetNS))
	writeFile(t, filepath.Join(repoDir, "packages", "base", "cm.yaml"), fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: base-cm\n  namespace: %s\ndata:\n  layer: base\n", targetNS))

	writeFile(t, filepath.Join(repoDir, "packages", "app", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: app\n")
	writeFile(t, filepath.Join(repoDir, "packages", "app", "cm.yaml"), fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app-cm\n  namespace: %s\ndata:\n  layer: app\n", targetNS))

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("wt.Add: %v", err)
	}
	sig := &object.Signature{Name: "Kiln E2E", Email: "e2e@kiln.dev", When: time.Now().UTC()}
	if _, err := wt.Commit("seed packages", &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
		t.Fatalf("wt.Commit: %v", err)
	}

	mgr, k8sClient := startKilndManager(t, ctx, env, nil)

	gitSrc := &kilnv1alpha1.PackageSource{
		ObjectMeta: metav1.ObjectMeta{Name: "git-monorepo", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.PackageSourceSpec{
			Interval: metav1.Duration{Duration: 5 * time.Second},
			Git: &kilnv1alpha1.GitSource{
				URL:        repoDir,
				Ref:        kilnv1alpha1.GitRef{Branch: "main"},
				SparsePath: "packages",
			},
		},
	}
	if err := k8sClient.Create(ctx, gitSrc); err != nil {
		t.Fatalf("creating Git PackageSource: %v", err)
	}

	waitTrue := true
	parentDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "git-base", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "git-monorepo"},
			Path:            "./packages/base",
			TargetNamespace: targetNS,
			Interval:        metav1.Duration{Duration: 5 * time.Second},
			Wait:            &waitTrue,
		},
	}
	childDep := &kilnv1alpha1.PackageDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "git-app", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.PackageDeploymentSpec{
			SourceRef:       kilnv1alpha1.SourceReference{Name: "git-monorepo"},
			Path:            "./packages/app",
			TargetNamespace: targetNS,
			Interval:        metav1.Duration{Duration: 5 * time.Second},
			Wait:            &waitTrue,
			DependsOn:       []kilnv1alpha1.NamespacedNameRef{{Name: "git-base"}},
		},
	}
	if err := k8sClient.Create(ctx, childDep); err != nil {
		t.Fatalf("creating child PackageDeployment: %v", err)
	}
	if err := k8sClient.Create(ctx, parentDep); err != nil {
		t.Fatalf("creating parent PackageDeployment: %v", err)
	}

	childKey := types.NamespacedName{Namespace: "kiln-system", Name: "git-app"}
	waitUntil(t, 60*time.Second, "Git child PackageDeployment Ready after parent", func() bool {
		var cur kilnv1alpha1.PackageDeployment
		if err := mgr.GetAPIReader().Get(ctx, childKey, &cur); err != nil {
			return false
		}
		return apimeta.IsStatusConditionTrue(cur.Status.Conditions, kilnv1alpha1.ConditionReady)
	})

	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	for _, name := range []string{"base-cm", "app-cm"} {
		if _, err := env.applyClient.Dynamic.Resource(cmGVR).Namespace(targetNS).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("expected ConfigMap/%s in %s: %v", name, targetNS, err)
		}
	}
}

func startKilndManager(
	t *testing.T,
	ctx context.Context,
	env *k3sEnv,
	ociHTTPClient *http.Client,
) (ctrl.Manager, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("kilnv1alpha1.AddToScheme: %v", err)
	}

	skipNameValidation := true
	mgr, err := ctrl.NewManager(env.restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{
			SkipNameValidation: &skipNameValidation,
		},
		Cache: cache.Options{
			DefaultTransform:            cache.TransformStripManagedFields(),
			ReaderFailOnMissingInformer: true,
			DefaultNamespaces:           map[string]cache.Config{"kiln-system": {}},
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	if err != nil {
		t.Fatalf("ctrl.NewManager: %v", err)
	}

	artifacts, err := source.NewArtifactStore(filepath.Join(t.TempDir(), "artifacts"), 0)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}

	srcRec := &controller.PackageSourceReconciler{
		Client:     mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		Artifacts:  artifacts,
		GitWorkDir: filepath.Join(t.TempDir(), "git"),
		Recorder:   mgr.GetEventRecorderFor("kilnd-e2e-source"),
	}
	if ociHTTPClient != nil {
		srcRec.OCIClientFactory = func(opts oci.ClientOptions) *oci.Client {
			opts.HTTPClient = ociHTTPClient
			return oci.NewClient(opts)
		}
	}
	if err := srcRec.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager(PackageSource): %v", err)
	}

	depRec := &controller.PackageDeploymentReconciler{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		ApplyClient: env.applyClient,
		Artifacts:   artifacts,
		Runner:      pipeline.New(),
		Recorder:    mgr.GetEventRecorderFor("kilnd-e2e-deployment"),
	}
	if err := depRec.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager(PackageDeployment): %v", err)
	}

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		if err := mgr.Start(mgrCtx); err != nil && !errors.Is(err, context.Canceled) {
			t.Logf("kilnd manager exited: %v", err)
		}
	}()
	t.Cleanup(func() {
		mgrCancel()
		<-mgrDone
	})

	if !mgr.GetCache().WaitForCacheSync(mgrCtx) {
		t.Fatalf("waiting for controller cache sync")
	}
	return mgr, mgr.GetClient()
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func hasEstablishedCondition(obj map[string]any) bool {
	status, _ := obj["status"].(map[string]any)
	conds, _ := status["conditions"].([]any)
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] == "Established" && c["status"] == "True" {
			return true
		}
	}
	return false
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func newE2EOCIRegistry(t *testing.T) *httptest.Server {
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
