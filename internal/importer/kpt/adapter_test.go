package kpt_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	kptimporter "github.com/magraef/kiln/internal/importer/kpt"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
)

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKptImportAndUpdate_PreservesUserCustomizationsAndDetectsTampering(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	upstreamDir := filepath.Join(tmp, "upstream")
	outDir := filepath.Join(tmp, "kilnd")

	// v1 upstream Kpt package
	writeTestFile(t, filepath.Join(upstreamDir, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: upstream-kilnd
pipeline:
  mutators:
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
`)
	writeTestFile(t, filepath.Join(upstreamDir, "resources", "deployment.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: kilnd
  namespace: kiln-system
spec:
  template:
    spec:
      containers:
        - name: kilnd
          image: ghcr.io/magraef/kilnd:v0.1.0 # kpt-set: ${image}
          args:
            - --concurrency=2 # kpt-set: --concurrency=${concurrency}
`)
	writeTestFile(t, filepath.Join(upstreamDir, "config", "params.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  image: ghcr.io/magraef/kilnd:v0.1.0
  concurrency: "2"
`)

	adapter := kptimporter.New()
	res, err := adapter.Import(context.Background(), kptimporter.Spec{
		Source:    upstreamDir,
		OutputDir: outDir,
	})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if res.PackageName != "kilnd" || res.ResourceCount != 1 {
		t.Fatalf("unexpected import result: %+v", res)
	}

	// User customizes config/params.yaml, adds extra/oidc.yaml, secrets/s.enc.yaml, and a custom Kptfile mutator.
	writeTestFile(t, filepath.Join(outDir, "config", "params.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  image: ghcr.io/my-org/kilnd:custom
  concurrency: "8"
`)
	writeTestFile(t, filepath.Join(outDir, "extra", "oidc.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: kilnd-oidc
  namespace: kiln-system
data:
  client: kilnd-oidc
`)
	writeTestFile(t, filepath.Join(outDir, "Kptfile"), `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: kilnd
pipeline:
  mutators:
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
    - name: custom-labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        env: homelab
`)

	// Upstream releases v2: updates resources/deployment.yaml and adds a new param `gomemlimit`.
	writeTestFile(t, filepath.Join(upstreamDir, "resources", "deployment.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: kilnd
  namespace: kiln-system
  labels:
    upstream-release: v2
spec:
  template:
    spec:
      containers:
        - name: kilnd
          image: ghcr.io/magraef/kilnd:v0.2.0 # kpt-set: ${image}
          args:
            - --concurrency=2 # kpt-set: --concurrency=${concurrency}
          env:
            - name: GOMEMLIMIT
              value: 48MiB # kpt-set: ${gomemlimit}
`)
	writeTestFile(t, filepath.Join(upstreamDir, "config", "params.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  image: ghcr.io/magraef/kilnd:v0.2.0
  concurrency: "2"
  gomemlimit: 48MiB
`)

	// Update must preserve user params, extra/, and custom Kptfile mutator, while applying v2 resources + new param.
	if _, err := adapter.Update(context.Background(), kptimporter.UpdateSpec{PackageDir: outDir}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Verify rendered package has v2 label, preserved user concurrency=8, added gomemlimit=48MiB, extra/oidc.yaml, and custom-labels mutator.
	pkg, err := pkgmodel.LoadPackage(outDir)
	if err != nil {
		t.Fatal(err)
	}
	runRes, err := pipeline.New().Run(context.Background(), pkg, pipeline.RunOptions{})
	if err != nil {
		t.Fatalf("pipeline.Run after update: %v", err)
	}
	rendered, _ := pkgmodel.FormatResources(pkgmodel.StripLocalConfig(runRes.Items))
	outStr := string(rendered)
	for _, want := range []string{
		"upstream-release: v2",
		"ghcr.io/my-org/kilnd:custom",
		"--concurrency=8",
		"48MiB",
		"env: homelab",
		"name: kilnd-oidc",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("expected rendered output to contain %q, got:\n%s", want, outStr)
		}
	}

	// Tampering with managed resources/deployment.yaml must fail Update unless --force is set.
	writeTestFile(t, filepath.Join(outDir, "resources", "deployment.yaml"), "# tampered\n")
	if _, err := adapter.Update(context.Background(), kptimporter.UpdateSpec{PackageDir: outDir}); err == nil || !strings.Contains(err.Error(), "modified since import") {
		t.Fatalf("expected tamper error, got: %v", err)
	}
	if _, err := adapter.Update(context.Background(), kptimporter.UpdateSpec{PackageDir: outDir, IsForce: true}); err != nil {
		t.Fatalf("Update --force should recover tampered file, got: %v", err)
	}
}
