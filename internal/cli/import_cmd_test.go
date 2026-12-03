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
