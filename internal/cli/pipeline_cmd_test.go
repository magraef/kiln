package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/cli"
)

func TestCLI_VerificationGate1_ArgoFeatureRenderValidateAndToggle(t *testing.T) {
	t.Parallel()

	chartDir := buildArgoFixtureChart(t)
	pkgDir := filepath.Join(t.TempDir(), "argo")

	// 1. Import argo@1.0.0 via `kiln import helm`
	runCLI(t,
		"import", "helm",
		"--chart", chartDir,
		"--namespace", "argo",
		"--output", pkgDir,
	)

	// 2. Verify `kiln feature list` discovers `server-ingress`
	listOut := runCLI(t, "feature", "list", pkgDir)
	if !strings.Contains(listOut, "server-ingress") {
		t.Fatalf("expected server-ingress in feature list output, got:\n%s", listOut)
	}

	// 3. Enabling `server-ingress` without `host` MUST fail validation with OpenAPI required error
	_, err := tryCLI("feature", "enable", pkgDir, "server-ingress")
	if err == nil {
		t.Fatalf("expected enabling server-ingress without host to fail validation")
	}
	if !strings.Contains(err.Error(), "spec.params.host") {
		t.Errorf("expected error mentioning spec.params.host, got: %v", err)
	}

	// 4. Enabling `server-ingress` with `tls.enabled=true` and empty `tls.secretName` MUST fail with CEL message
	_, err = tryCLI(
		"feature", "enable", pkgDir, "server-ingress",
		"--param", "host=argo.example.com",
		"--param", "tls.enabled=true",
	)
	if err == nil {
		t.Fatalf("expected enabling server-ingress with tls.enabled=true and empty tls.secretName to fail CEL validation")
	}
	if !strings.Contains(err.Error(), "params.tls.secretName is required when params.tls.enabled is true") {
		t.Errorf("expected exact CEL validation message, got: %v", err)
	}

	// 5. Enable `server-ingress` with valid host + TLS secretName
	runCLI(t,
		"feature", "enable", pkgDir, "server-ingress",
		"--param", "host=argo.example.com",
		"--param", "tls.enabled=true",
		"--param", "tls.secretName=argo-tls",
	)

	// 6. Run `kiln validate` and assert zero errors
	valOut := runCLI(t, "validate", pkgDir)
	if !strings.Contains(valOut, "Validation passed") {
		t.Errorf("expected validation passed message, got:\n%s", valOut)
	}

	// 7. Run `kiln render` and verify valid Ingress YAML with zero unresolved `${params.*}` tokens
	renderEnabled1 := runCLI(t, "render", pkgDir)
	if strings.Contains(renderEnabled1, "${params.") {
		t.Fatalf("rendered output contains unresolved parameter placeholders:\n%s", renderEnabled1)
	}
	if !strings.Contains(renderEnabled1, "kind: Ingress") {
		t.Fatalf("expected rendered output to contain synthesized Ingress:\n%s", renderEnabled1)
	}
	if !strings.Contains(renderEnabled1, "host: argo.example.com") {
		t.Errorf("expected Ingress host argo.example.com in rendered output:\n%s", renderEnabled1)
	}
	if !strings.Contains(renderEnabled1, "secretName: argo-tls") {
		t.Errorf("expected Ingress TLS secretName argo-tls in rendered output:\n%s", renderEnabled1)
	}
	if strings.Contains(renderEnabled1, "kind: ApplyFeature") || strings.Contains(renderEnabled1, "kind: FeatureDefinition") {
		t.Errorf("expected local-config objects stripped from default render:\n%s", renderEnabled1)
	}

	// 8. Verify `--include-local-config` includes local-config objects when requested
	renderWithLocal := runCLI(t, "render", pkgDir, "--include-local-config")
	if !strings.Contains(renderWithLocal, "kind: ApplyFeature") || !strings.Contains(renderWithLocal, "kind: FeatureDefinition") {
		t.Errorf("expected local-config objects when --include-local-config is set")
	}

	// 9. Toggle `enabled: true -> false -> true` and assert byte-identical output
	runCLI(t, "feature", "disable", pkgDir, "server-ingress")
	renderDisabled := runCLI(t, "render", pkgDir)
	if strings.Contains(renderDisabled, "kind: Ingress") {
		t.Fatalf("expected Ingress removed when server-ingress is disabled:\n%s", renderDisabled)
	}

	runCLI(t, "feature", "enable", pkgDir, "server-ingress")
	renderEnabled2 := runCLI(t, "render", pkgDir)
	if renderEnabled1 != renderEnabled2 {
		t.Errorf("expected byte-identical render output across true -> false -> true\n--- first ---\n%s\n--- second ---\n%s", renderEnabled1, renderEnabled2)
	}
}

func buildArgoFixtureChart(t *testing.T) string {
	t.Helper()

	chartDir := filepath.Join(t.TempDir(), "argo")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: argo
version: 1.0.0
appVersion: "3.5.0"
description: Argo Workflows fixture chart
`,
		"values.yaml": `server:
  replicas: 1
  ingress:
    # -- Enable Ingress for Argo server
    enabled: false
    # -- Ingress hostname
    host: ""
    # -- Ingress TLS configuration
    tls:
      enabled: false
      secretName: ""
`,
		"templates/configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: argo-server-config
  namespace: {{ .Release.Namespace }}
data:
  config: |
    {{- if .Values.server.ingress.enabled }}
    externalUrl: https://{{ .Values.server.ingress.host }}
    {{- else }}
    externalUrl: http://localhost:2746
    {{- end }}
`,
		"templates/deployment.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
  namespace: {{ .Release.Namespace }}
spec:
  replicas: {{ .Values.server.replicas }}
  selector:
    matchLabels:
      app: argo-server
  template:
    metadata:
      labels:
        app: argo-server
      annotations:
        checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
    spec:
      containers:
        - name: argo-server
          image: quay.io/argoproj/argocli:v3.5.0
`,
		"templates/ingress.yaml": `{{- if .Values.server.ingress.enabled }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: argo-server
  namespace: {{ .Release.Namespace }}
spec:
  {{- if .Values.server.ingress.host }}
  rules:
    - host: {{ .Values.server.ingress.host }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: argo-server
                port:
                  number: 2746
  {{- end }}
  {{- if .Values.server.ingress.tls.enabled }}
  tls:
    - hosts:
        - {{ .Values.server.ingress.host }}
      secretName: {{ .Values.server.ingress.tls.secretName }}
  {{- end }}
{{- end }}
`,
	}

	for rel, content := range files {
		abs := filepath.Join(chartDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %q: %v", abs, err)
		}
	}
	return chartDir
}

func runCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := tryCLI(args...)
	if err != nil {
		t.Fatalf("kiln %v failed: %v\noutput:\n%s", args, err, out)
	}
	return out
}

func tryCLI(args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := cli.NewRootCommand(cli.WithOutput(&stdout, &stderr))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), err
}
