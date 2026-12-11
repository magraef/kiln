package kilnfn_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestKilnFnNeverLinksForbiddenHeavyDependencies(t *testing.T) {
	targets := []string{
		"github.com/magraef/kiln/cmd/kiln-fn/apply-feature",
		"github.com/magraef/kiln/cmd/kiln-fn/pod-checksum",
		"github.com/magraef/kiln/cmd/kiln-fn/validate-features",
	}
	forbiddenPrefixes := []string{
		"helm.sh/helm",
		"github.com/magraef/kiln/internal/importer",
		"sigs.k8s.io/kustomize/api",
		"k8s.io/client-go",
		"sigs.k8s.io/controller-runtime",
		"github.com/testcontainers/testcontainers-go",
	}

	for _, target := range targets {
		t.Run(filepath.Base(target), func(t *testing.T) {
			cmd := exec.Command("go", "list", "-deps", target)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("running go list -deps %s: %v\n%s", target, err, string(out))
			}

			for _, pkg := range strings.Split(string(out), "\n") {
				trimmed := strings.TrimSpace(pkg)
				for _, forbidden := range forbiddenPrefixes {
					if strings.HasPrefix(trimmed, forbidden) {
						t.Errorf("%s must stay minimal for FROM scratch images, but transitively imports %q", target, trimmed)
					}
				}
			}
		})
	}
}

func TestStandaloneBinariesParityWithInProcessPipeline(t *testing.T) {
	binDir := t.TempDir()
	applyBin := buildFnBinary(t, binDir, "apply-feature", "./apply-feature")
	checksumBin := buildFnBinary(t, binDir, "pod-checksum", "./pod-checksum")
	validateBin := buildFnBinary(t, binDir, "validate-features", "./validate-features")

	pkgFS := samplePackageFS(true, "grafana.homelab.local")

	// 1. Run in-process Kiln pipeline as reference output.
	pkg, err := pkgmodel.LoadPackageFromFS(pkgFS)
	if err != nil {
		t.Fatalf("loading sample package: %v", err)
	}
	inProcRes, err := pipeline.New().Run(context.Background(), pkg, pipeline.RunOptions{})
	if err != nil {
		t.Fatalf("in-process pipeline failed: %v", err)
	}
	inProcRendered := pkgmodel.StripLocalConfig(inProcRes.Items)

	// 2. Run standalone binaries in sequence just like `kpt fn render`.
	pkg2, err := pkgmodel.LoadPackageFromFS(pkgFS)
	if err != nil {
		t.Fatalf("reloading sample package: %v", err)
	}
	ingressCfg := findNodeByPath(t, pkg2.Resources, "config/ingress.yaml")

	// Step A: apply-feature
	rlBytes := encodeResourceList(t, pkg2.Resources, ingressCfg)
	stepAOut, stepAErr, err := runBinary(applyBin, rlBytes)
	if err != nil {
		t.Fatalf("apply-feature binary failed: %v\nstderr:\n%s\nstdout:\n%s", err, stepAErr, stepAOut)
	}
	stepAItems, stepAResults := decodeResourceList(t, stepAOut)
	if len(stepAResults) != 0 {
		t.Fatalf("expected zero results from apply-feature, got %v", stepAResults)
	}

	// Step B: pod-checksum
	stepBIn := encodeResourceList(t, stepAItems, nil)
	stepBOut, stepBErr, err := runBinary(checksumBin, stepBIn)
	if err != nil {
		t.Fatalf("pod-checksum binary failed: %v\nstderr:\n%s\nstdout:\n%s", err, stepBErr, stepBOut)
	}
	stepBItems, stepBResults := decodeResourceList(t, stepBOut)
	if len(stepBResults) != 0 {
		t.Fatalf("expected zero results from pod-checksum, got %v", stepBResults)
	}

	// Step C: validate-features
	stepCIn := encodeResourceList(t, stepBItems, nil)
	stepCOut, stepCErr, err := runBinary(validateBin, stepCIn)
	if err != nil {
		t.Fatalf("validate-features binary failed: %v\nstderr:\n%s\nstdout:\n%s", err, stepCErr, stepCOut)
	}
	stepCItems, stepCResults := decodeResourceList(t, stepCOut)
	if len(stepCResults) != 0 {
		t.Fatalf("expected zero results from validate-features, got %v", stepCResults)
	}

	// Verify exact rendered resource parity with in-process pipeline.
	standaloneRendered := pkgmodel.StripLocalConfig(stepCItems)
	if len(standaloneRendered) != len(inProcRendered) {
		t.Fatalf("resource count mismatch: standalone=%d in-process=%d", len(standaloneRendered), len(inProcRendered))
	}

	// Verify Ingress synthesized, ConfigMap mutated, and Deployment pod checksum recomputed.
	foundIngress := false
	foundChecksum := false
	for i := range inProcRendered {
		wantKind, wantName := inProcRendered[i].GetKind(), inProcRendered[i].GetName()
		gotKind, gotName := standaloneRendered[i].GetKind(), standaloneRendered[i].GetName()
		if wantKind != gotKind || wantName != gotName {
			t.Errorf("item[%d] mismatch: got %s/%s, want %s/%s", i, gotKind, gotName, wantKind, wantName)
		}
		if gotKind == "Ingress" && gotName == "grafana" {
			foundIngress = true
		}
		if gotKind == "Deployment" && gotName == "grafana" {
			gotStr, _ := standaloneRendered[i].String()
			wantStr, _ := inProcRendered[i].String()
			if !strings.Contains(gotStr, "checksum/grafana:") {
				t.Errorf("expected standalone pod-checksum to set checksum/grafana annotation, got:\n%s", gotStr)
			}
			if extractChecksumLine(gotStr) != extractChecksumLine(wantStr) {
				t.Errorf("checksum mismatch between standalone and in-process:\nstandalone: %s\nin-process: %s",
					extractChecksumLine(gotStr), extractChecksumLine(wantStr))
			}
			foundChecksum = true
		}
	}
	if !foundIngress {
		t.Errorf("expected synthesized Ingress grafana in standalone output")
	}
	if !foundChecksum {
		t.Errorf("expected Deployment grafana with checksum annotation in standalone output")
	}

	// 3. Verify reversibility: disable ingress feature and ensure Ingress is pruned and ConfigMap reverted.
	disabledFS := samplePackageFS(false, "")
	disabledPkg, err := pkgmodel.LoadPackageFromFS(disabledFS)
	if err != nil {
		t.Fatalf("loading disabled package: %v", err)
	}
	disabledCfg := findNodeByPath(t, disabledPkg.Resources, "config/ingress.yaml")
	// Feed the previously enabled items + updated disabled config.
	disableIn := encodeResourceList(t, stepCItems, disabledCfg)
	disableOut, disableErr, err := runBinary(applyBin, disableIn)
	if err != nil {
		t.Fatalf("disable apply-feature failed: %v\nstderr:\n%s", err, disableErr)
	}
	disableItems, _ := decodeResourceList(t, disableOut)
	for _, item := range pkgmodel.StripLocalConfig(disableItems) {
		if item.GetKind() == "Ingress" {
			t.Errorf("expected Ingress to be pruned when feature is disabled")
		}
		if item.GetKind() == "ConfigMap" && item.GetName() == "grafana" {
			s, _ := item.String()
			if !strings.Contains(s, "http://localhost:3000/") {
				t.Errorf("expected ConfigMap root URL reverted to defaultValue, got:\n%s", s)
			}
		}
	}
}

func TestStandaloneBinariesExitNonZeroAndEmitStructuredResultsOnValidationFailure(t *testing.T) {
	binDir := t.TempDir()
	applyBin := buildFnBinary(t, binDir, "apply-feature", "./apply-feature")
	validateBin := buildFnBinary(t, binDir, "validate-features", "./validate-features")

	t.Run("apply-feature missing required param", func(t *testing.T) {
		// Enabled ingress without required `host` parameter.
		pkgFS := samplePackageFS(true, "")
		pkg, err := pkgmodel.LoadPackageFromFS(pkgFS)
		if err != nil {
			t.Fatalf("loading package: %v", err)
		}
		ingressCfg := findNodeByPath(t, pkg.Resources, "config/ingress.yaml")
		in := encodeResourceList(t, pkg.Resources, ingressCfg)

		stdout, _, err := runBinary(applyBin, in)
		if err == nil {
			t.Fatalf("expected non-zero exit code when required param is missing, stdout:\n%s", stdout)
		}
		_, results := decodeResourceList(t, stdout)
		if len(results) == 0 {
			t.Fatalf("expected structured ResourceList.results on stdout, got empty; raw stdout:\n%s", stdout)
		}
		if results.ExitCode() == 0 {
			t.Errorf("expected at least one error-severity result, got: %v", results)
		}
	})

	t.Run("validate-features unresolved placeholder", func(t *testing.T) {
		raw := `apiVersion: config.kubernetes.io/v1
kind: ResourceList
items:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: broken
      annotations:
        config.kubernetes.io/path: resources/cm.yaml
    data:
      url: "https://${params.host}/"
`
		stdout, _, err := runBinary(validateBin, []byte(raw))
		if err == nil {
			t.Fatalf("expected non-zero exit code for unresolved placeholder, stdout:\n%s", stdout)
		}
		_, results := decodeResourceList(t, stdout)
		if len(results) == 0 {
			t.Fatalf("expected structured ResourceList.results on stdout, raw stdout:\n%s", stdout)
		}
		if !strings.Contains(results[0].Message, "${params.host}") {
			t.Errorf("expected unresolved placeholder diagnostic, got %q", results[0].Message)
		}
	})
}

func buildFnBinary(t *testing.T, dir, name, relPkg string) string {
	t.Helper()
	outPath := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", outPath, relPkg)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("building %s: %v\n%s", relPkg, err, string(out))
	}
	return outPath
}

func runBinary(binPath string, stdin []byte) (stdout []byte, stderr []byte, err error) {
	cmd := exec.Command(binPath)
	cmd.Stdin = bytes.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

func encodeResourceList(t *testing.T, items []*yaml.RNode, fnCfg *yaml.RNode) []byte {
	t.Helper()
	var buf bytes.Buffer
	rw := &kio.ByteReadWriter{
		Writer:                &buf,
		FunctionConfig:        fnCfg,
		WrappingKind:          kio.ResourceListKind,
		WrappingAPIVersion:    kio.ResourceListAPIVersion,
		KeepReaderAnnotations: true,
	}
	if err := rw.Write(items); err != nil {
		t.Fatalf("encoding ResourceList: %v", err)
	}
	return buf.Bytes()
}

func decodeResourceList(t *testing.T, data []byte) ([]*yaml.RNode, framework.Results) {
	t.Helper()
	rw := &kio.ByteReadWriter{
		Reader:                bytes.NewReader(data),
		KeepReaderAnnotations: true,
	}
	items, err := rw.Read()
	if err != nil {
		t.Fatalf("decoding ResourceList: %v\nraw:\n%s", err, string(data))
	}
	results := framework.Results{}
	if rw.Results != nil {
		raw, err := rw.Results.String()
		if err != nil {
			t.Fatalf("stringifying ResourceList.results: %v", err)
		}
		if err := yaml.Unmarshal([]byte(raw), &results); err != nil {
			t.Fatalf("unmarshaling ResourceList.results: %v\nraw:\n%s", err, raw)
		}
	}
	return items, results
}

func findNodeByPath(t *testing.T, items []*yaml.RNode, relPath string) *yaml.RNode {
	t.Helper()
	for _, n := range items {
		if pkgmodel.PathAnnotation(n) == relPath {
			return n.Copy()
		}
	}
	t.Fatalf("node at path %q not found", relPath)
	return nil
}

func extractChecksumLine(manifest string) string {
	for _, line := range strings.Split(manifest, "\n") {
		if strings.Contains(line, "checksum/grafana:") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func samplePackageFS(ingressEnabled bool, host string) fstest.MapFS {
	enabledStr := "false"
	if ingressEnabled {
		enabledStr = "true"
	}
	paramsBlock := ""
	if host != "" {
		paramsBlock = "  params:\n    host: " + host + "\n"
	}

	return fstest.MapFS{
		"Kptfile": &fstest.MapFile{
			Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: grafana
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
    - name: recompute-pod-checksums
      image: ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
`),
		},
		"config/ingress.yaml": &fstest.MapFile{
			Data: []byte("apiVersion: fn.kiln.dev/v1alpha1\nkind: ApplyFeature\nmetadata:\n  name: ingress\n  annotations:\n    config.kubernetes.io/local-config: \"true\"\nspec:\n  definitionRef: functions/feature-ingress.yaml\n  enabled: " + enabledStr + "\n" + paramsBlock),
		},
		"functions/feature-ingress.yaml": &fstest.MapFile{
			Data: []byte(`apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ingress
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
          name: grafana
          namespace: monitoring
        spec:
          rules:
            - host: ${params.host}
  mutations:
    - target:
        kind: ConfigMap
        name: grafana
      op: set
      path: data.GF_SERVER_ROOT_URL
      value: "https://${params.host}/"
      defaultValue: "http://localhost:3000/"
`),
		},
		"resources/configmap-grafana.yaml": &fstest.MapFile{
			Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana
  namespace: monitoring
data:
  GF_SERVER_ROOT_URL: "http://localhost:3000/"
`),
		},
		"resources/deployment-grafana.yaml": &fstest.MapFile{
			Data: []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: grafana
  namespace: monitoring
  annotations:
    kiln.dev/checksum-targets: grafana
spec:
  template:
    metadata:
      labels:
        app: grafana
    spec:
      containers:
        - name: grafana
          image: grafana/grafana:11.0.0
`),
		},
	}
}
