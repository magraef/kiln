package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/cli"
)

func TestCLI_ImportInspectHelmAndUpdate(t *testing.T) {
	t.Parallel()

	chartDir := filepath.Join(t.TempDir(), "sample-chart")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: sample-app
version: 0.2.0
appVersion: "1.0.0"
description: Sample web service
`,
		"values.yaml": `replicaCount: 2
metrics:
  # -- Expose Prometheus ServiceMonitor
  enabled: false
  port: 9090
`,
		"templates/deployment.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: sample-app
  namespace: {{ .Release.Namespace }}
spec:
  replicas: {{ .Values.replicaCount }}
  selector:
    matchLabels:
      app: sample-app
  template:
    metadata:
      labels:
        app: sample-app
    spec:
      containers:
        - name: app
          image: example/sample-app:1.0.0
`,
		"templates/metrics-service.yaml": `{{- if .Values.metrics.enabled }}
apiVersion: v1
kind: Service
metadata:
  name: sample-app-metrics
  namespace: {{ .Release.Namespace }}
spec:
  ports:
    - name: metrics
      port: {{ .Values.metrics.port }}
{{- end }}
`,
	}

	for rel, content := range files {
		abs := filepath.Join(chartDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// 1. Run `kiln import inspect helm`
	var inspectOut, inspectErr bytes.Buffer
	inspectCmd := cli.NewRootCommand(cli.WithOutput(&inspectOut, &inspectErr))
	inspectCmd.SetArgs([]string{
		"import", "inspect", "helm",
		"--chart", chartDir,
		"--output", "json",
	})
	if err := inspectCmd.Execute(); err != nil {
		t.Fatalf("inspect command failed: %v\nstderr: %s", err, inspectErr.String())
	}
	if !strings.Contains(inspectOut.String(), `"name": "metrics"`) {
		t.Errorf("expected candidate feature `metrics` in inspect json output, got:\n%s", inspectOut.String())
	}

	// 2. Run `kiln import helm` WITHOUT `--extract-feature` and verify automatic feature extraction
	pkgOutDir := filepath.Join(t.TempDir(), "sample-app")
	var impOut, impErr bytes.Buffer
	impCmd := cli.NewRootCommand(cli.WithOutput(&impOut, &impErr))
	impCmd.SetArgs([]string{
		"import", "helm",
		"--chart", chartDir,
		"--namespace", "apps",
		"--set", "replicaCount=3",
		"--output", pkgOutDir,
	})
	if err := impCmd.Execute(); err != nil {
		t.Fatalf("import helm command failed: %v\nstderr: %s", err, impErr.String())
	}
	if !strings.Contains(impOut.String(), `Imported Kpt package "sample-app"`) {
		t.Errorf("unexpected CLI output:\n%s", impOut.String())
	}
	if !strings.Contains(impOut.String(), "1 features") || !strings.Contains(impOut.String(), "Features: metrics") {
		t.Errorf("expected automatic extraction of `metrics` feature in CLI output, got:\n%s", impOut.String())
	}

	// 3. Run `kiln import update`
	var updOut, updErr bytes.Buffer
	updCmd := cli.NewRootCommand(cli.WithOutput(&updOut, &updErr))
	updCmd.SetArgs([]string{
		"import", "update", pkgOutDir, "--dry-run",
	})
	if err := updCmd.Execute(); err != nil {
		t.Fatalf("import update command failed: %v\nstderr: %s", err, updErr.String())
	}
	if !strings.Contains(updOut.String(), "Dry-run validated update") {
		t.Errorf("unexpected update output:\n%s", updOut.String())
	}
}

func TestCLI_ImportKustomizeAndUpdate(t *testing.T) {
	t.Parallel()

	srcDir := filepath.Join(t.TempDir(), "kustomize-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "kustomization.yaml"), []byte(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - cm.yaml
`), 0o644); err != nil {
		t.Fatalf("write kustomization.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "cm.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: app-cfg
data:
  stage: v1
`), 0o644); err != nil {
		t.Fatalf("write cm.yaml: %v", err)
	}

	pkgOutDir := filepath.Join(t.TempDir(), "kustomize-pkg")
	var impOut, impErr bytes.Buffer
	impCmd := cli.NewRootCommand(cli.WithOutput(&impOut, &impErr))
	impCmd.SetArgs([]string{
		"import", "kustomize", srcDir,
		"--namespace", "apps",
		"--output", pkgOutDir,
	})
	if err := impCmd.Execute(); err != nil {
		t.Fatalf("import kustomize failed: %v\nstderr: %s", err, impErr.String())
	}
	if !strings.Contains(impOut.String(), `Imported Kpt package "kustomize-pkg"`) || !strings.Contains(impOut.String(), "kustomize:") {
		t.Errorf("unexpected kustomize import output:\n%s", impOut.String())
	}

	// Modify upstream source and run unified `kiln import update`.
	if err := os.WriteFile(filepath.Join(srcDir, "cm.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: app-cfg
data:
  stage: v2
`), 0o644); err != nil {
		t.Fatalf("update cm.yaml: %v", err)
	}

	var updOut, updErr bytes.Buffer
	updCmd := cli.NewRootCommand(cli.WithOutput(&updOut, &updErr))
	updCmd.SetArgs([]string{"import", "update", pkgOutDir})
	if err := updCmd.Execute(); err != nil {
		t.Fatalf("import update (kustomize) failed: %v\nstderr: %s", err, updErr.String())
	}
	if !strings.Contains(updOut.String(), `Updated Kpt package "kustomize-pkg"`) {
		t.Errorf("unexpected update output:\n%s", updOut.String())
	}

	// Render updated package with `kiln render`.
	var renOut, renErr bytes.Buffer
	renCmd := cli.NewRootCommand(cli.WithOutput(&renOut, &renErr))
	renCmd.SetArgs([]string{"render", pkgOutDir})
	if err := renCmd.Execute(); err != nil {
		t.Fatalf("render failed: %v\nstderr: %s", err, renErr.String())
	}
	if !strings.Contains(renOut.String(), "stage: v2") || !strings.Contains(renOut.String(), "namespace: apps") {
		t.Errorf("expected rendered ConfigMap with stage=v2 and namespace=apps, got:\n%s", renOut.String())
	}
}

func TestCLI_ImportYAMLAndUpdate(t *testing.T) {
	t.Parallel()

	manifestFile := filepath.Join(t.TempDir(), "manifests.yaml")
	if err := os.WriteFile(manifestFile, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: plain-cfg
data:
  mode: initial
---
apiVersion: v1
kind: Service
metadata:
  name: plain-svc
spec:
  ports:
    - port: 80
`), 0o644); err != nil {
		t.Fatalf("write manifests.yaml: %v", err)
	}

	pkgOutDir := filepath.Join(t.TempDir(), "yaml-pkg")
	var impOut, impErr bytes.Buffer
	impCmd := cli.NewRootCommand(cli.WithOutput(&impOut, &impErr))
	impCmd.SetArgs([]string{
		"import", "yaml", manifestFile,
		"--namespace", "workloads",
		"--output", pkgOutDir,
	})
	if err := impCmd.Execute(); err != nil {
		t.Fatalf("import yaml failed: %v\nstderr: %s", err, impErr.String())
	}
	if !strings.Contains(impOut.String(), `Imported Kpt package "yaml-pkg"`) || !strings.Contains(impOut.String(), "yaml:") {
		t.Errorf("unexpected yaml import output:\n%s", impOut.String())
	}

	// Update upstream YAML and run unified `kiln import update`.
	if err := os.WriteFile(manifestFile, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: plain-cfg
data:
  mode: updated
`), 0o644); err != nil {
		t.Fatalf("update manifests.yaml: %v", err)
	}

	var updOut, updErr bytes.Buffer
	updCmd := cli.NewRootCommand(cli.WithOutput(&updOut, &updErr))
	updCmd.SetArgs([]string{"import", "update", pkgOutDir})
	if err := updCmd.Execute(); err != nil {
		t.Fatalf("import update (yaml) failed: %v\nstderr: %s", err, updErr.String())
	}

	var renOut, renErr bytes.Buffer
	renCmd := cli.NewRootCommand(cli.WithOutput(&renOut, &renErr))
	renCmd.SetArgs([]string{"render", pkgOutDir})
	if err := renCmd.Execute(); err != nil {
		t.Fatalf("render failed: %v\nstderr: %s", err, renErr.String())
	}
	if !strings.Contains(renOut.String(), "mode: updated") {
		t.Errorf("expected mode: updated in rendered output, got:\n%s", renOut.String())
	}
	if strings.Contains(renOut.String(), "plain-svc") {
		t.Errorf("expected removed plain-svc pruned on update, got:\n%s", renOut.String())
	}
}
