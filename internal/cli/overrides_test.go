package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLI_RenderAndValidateWithOverrides(t *testing.T) {
	t.Parallel()

	pkgDir := filepath.Join(t.TempDir(), "cert-manager-demo")
	writeFile(t, filepath.Join(pkgDir, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: cert-manager
pipeline:
  mutators:
    - name: feature-crds
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/crds.yaml
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
`)
	writeFile(t, filepath.Join(pkgDir, "functions", "feature-crds.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: crds
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  description: Install CRDs
  schema:
    openAPIV3Schema:
      type: object
      properties:
        keep:
          type: boolean
          default: true
  resources:
    - template:
        apiVersion: apiextensions.k8s.io/v1
        kind: CustomResourceDefinition
        metadata:
          name: certificates.cert-manager.io
          annotations:
            kiln.dev/feature: crds
        spec:
          group: cert-manager.io
`)
	writeFile(t, filepath.Join(pkgDir, "config", "crds.yaml"), `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: crds
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-crds.yaml
  enabled: false
  params:
    keep: true
`)
	writeFile(t, filepath.Join(pkgDir, "config", "params.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  name: cert-manager
  replicas: "1"
`)
	writeFile(t, filepath.Join(pkgDir, "resources", "deployment.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager # kpt-set: ${name}
  namespace: cert-manager
spec:
  replicas: 1 # kpt-set: ${replicas}
`)

	// 1. Test --set-feature and --set-param directly on `kiln render`.
	outA := runCLI(t, "render", pkgDir,
		"--set-feature", "crds.enabled=true",
		"--set-param", "name=cm-cluster-a",
		"--set-param", "replicas=3",
	)
	if !strings.Contains(outA, "kind: CustomResourceDefinition") {
		t.Errorf("Cluster A expected CRD rendered, got:\n%s", outA)
	}
	if !strings.Contains(outA, "name: cm-cluster-a") || !strings.Contains(outA, "replicas: 3") {
		t.Errorf("Cluster A expected overridden name & replicas, got:\n%s", outA)
	}

	// 2. Test --override-file accepting a full PackageDeployment manifest!
	pdFile := filepath.Join(t.TempDir(), "cluster-b-pd.yaml")
	writeFile(t, pdFile, `apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: cert-manager
  namespace: kiln-system
spec:
  sourceRef:
    name: platform-repo
  path: packages/cert-manager
  configOverrides:
    - kind: ApplyFeature
      name: crds
      patch:
        spec:
          enabled: false
    - kind: ConfigMap
      name: package-params
      patch:
        data:
          name: cm-cluster-b
          replicas: "2"
`)

	outB := runCLI(t, "render", pkgDir, "--override-file", pdFile)
	if strings.Contains(outB, "kind: CustomResourceDefinition") {
		t.Errorf("Cluster B expected CRDs disabled, got:\n%s", outB)
	}
	if !strings.Contains(outB, "name: cm-cluster-b") || !strings.Contains(outB, "replicas: 2") {
		t.Errorf("Cluster B expected overridden name & replicas from PackageDeployment file, got:\n%s", outB)
	}

	// 3. Test `kiln validate` with --override-file passes cleanly.
	valOut := runCLI(t, "validate", pkgDir, "--override-file", pdFile)
	if !strings.Contains(valOut, "Validation passed") {
		t.Errorf("expected Validation passed, got:\n%s", valOut)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}
