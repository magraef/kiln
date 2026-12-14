package helm_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer/helm"
	"github.com/magraef/kiln/internal/pkgmodel"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"sigs.k8s.io/yaml"
)

func TestImportHelmFromHTTPRepo_GeneratesKptPackageAndFeatureFunctions(t *testing.T) {
	t.Parallel()

	tgzV1, shaV1 := buildGrafanaFixtureArchive(t, "1.0.0", false)
	srv := newChartRepoServer(t, map[string][]byte{
		"grafana-1.0.0.tgz": tgzV1,
	}, fmt.Sprintf(`apiVersion: v1
entries:
  grafana:
    - name: grafana
      version: 1.0.0
      appVersion: "11.2.0"
      digest: %s
      urls:
        - charts/grafana-1.0.0.tgz
`, shaV1))

	adapter := helm.New(
		helm.WithFetcher(helm.NewFetcher(helm.WithHTTPClient(srv.Client()))),
	)

	outDir := filepath.Join(t.TempDir(), "grafana")
	res, err := adapter.Import(context.Background(), helm.Spec{
		Source: helm.ChartSource{
			Repo:    srv.URL,
			Chart:   "grafana",
			Version: "1.0.0",
		},
		OutputDir:       outDir,
		Namespace:       "monitoring",
		CreateNamespace: true,
		KubeVersion:     "v1.32.0",
		Features: map[string]helm.FeatureInput{
			"ingress": {
				Name: "ingress",
				EnableValues: map[string]any{
					"ingress.enabled": true,
				},
			},
			"persistence": {
				Name: "persistence",
				EnableValues: map[string]any{
					"persistence.enabled": true,
				},
			},
			"servicemonitor": {
				Name:        "servicemonitor",
				APIVersions: []string{"monitoring.coreos.com/v1/ServiceMonitor"},
				EnableValues: map[string]any{
					"serviceMonitor.enabled": true,
				},
			},
			"alerting": {
				Name: "alerting",
				EnableValues: map[string]any{
					"alerting.enabled": true,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Import returned unexpected error: %v", err)
	}

	if !res.HasChecksumMutator {
		t.Errorf("expected HasChecksumMutator=true from sha256sum pod annotation")
	}

	// 1. Verify Kptfile structure and pipeline
	kf, err := pkgmodel.LoadKptfile(filepath.Join(outDir, "Kptfile"))
	if err != nil {
		t.Fatalf("loading generated Kptfile: %v", err)
	}
	if kf.APIVersion != pkgmodel.KptfileAPIVersion || kf.Kind != pkgmodel.KptfileKind {
		t.Errorf("unexpected Kptfile GVK: %s/%s", kf.APIVersion, kf.Kind)
	}
	if kf.Pipeline == nil || len(kf.Pipeline.Mutators) != 5 {
		t.Fatalf("expected 5 mutators (4 features + pod-checksum), got %+v", kf.Pipeline)
	}
	lastMut := kf.Pipeline.Mutators[len(kf.Pipeline.Mutators)-1]
	if lastMut.Image != fnv1alpha1.ImagePodChecksum {
		t.Errorf("expected final mutator to be %q, got %q", fnv1alpha1.ImagePodChecksum, lastMut.Image)
	}

	// 2. Verify ImportLock has local-config: "true" and passes integrity check
	lock, err := helm.LoadImportLock(outDir)
	if err != nil {
		t.Fatalf("loading import-lock.yaml: %v", err)
	}
	if lock.Metadata.Annotations[kilnv1alpha1.AnnotationLocalConfig] != "true" {
		t.Errorf("expected import-lock.yaml to carry local-config=true annotation")
	}
	if err := helm.VerifyManagedTree(outDir, lock); err != nil {
		t.Errorf("VerifyManagedTree failed right after import: %v", err)
	}

	// 3. Verify CRD extraction, Namespace synthesis, Hook mapping & Test dropping
	mustExist(t, filepath.Join(outDir, "resources", "crds", "grafanadashboards.integreatly.org.yaml"))
	mustExist(t, filepath.Join(outDir, "resources", "namespace-monitoring.yaml"))
	mustNotExist(t, filepath.Join(outDir, "resources", "pod-grafana-test.yaml"))
	mustNotExist(t, filepath.Join(outDir, "resources", "job-grafana-cleanup.yaml"))

	// Default-enabled `alerting` resource should be moved out of static resources/ into feature-alerting!
	mustNotExist(t, filepath.Join(outDir, "resources", "configmap-grafana-alerting.yaml"))

	migrateBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "job-grafana-migrate.yaml"))
	if err != nil {
		t.Fatalf("reading translated pre-install hook job: %v", err)
	}
	migrateText := string(migrateBytes)
	if !strings.Contains(migrateText, `kiln.dev/apply-wave: "-5"`) {
		t.Errorf("expected apply-wave -5 on pre-install job, got:\n%s", migrateText)
	}
	if !strings.Contains(migrateText, `kiln.dev/replace-immutable: "true"`) {
		t.Errorf("expected replace-immutable=true on before-hook-creation job, got:\n%s", migrateText)
	}
	if strings.Contains(migrateText, "helm.sh/hook") || strings.Contains(migrateText, "managed-by: Helm") {
		t.Errorf("expected helm hook & managed-by metadata stripped, got:\n%s", migrateText)
	}

	// 4. Verify generated `feature-ingress.yaml` blueprint (required host, CEL rule, template, URL interpolation)
	ingressDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-ingress.yaml"))
	if ingressDef.Metadata.Annotations[kilnv1alpha1.AnnotationLocalConfig] != "true" {
		t.Errorf("expected local-config=true on FeatureDefinition")
	}
	if !sliceContains(ingressDef.Spec.Schema.OpenAPIV3Schema.Required, "host") {
		t.Errorf("expected `host` to be discovered as required from Helm `required` guard, got %v",
			ingressDef.Spec.Schema.OpenAPIV3Schema.Required)
	}
	if len(ingressDef.Spec.Schema.OpenAPIV3Schema.XKubernetesValidations) == 0 {
		t.Errorf("expected CEL validation rule for conditional tls.secretName")
	}
	if len(ingressDef.Spec.Resources) != 1 {
		t.Fatalf("expected 1 synthesized Ingress template, got %d", len(ingressDef.Spec.Resources))
	}
	rawIngressDefBytes, _ := yaml.Marshal(ingressDef)
	rawIngressStr := string(rawIngressDefBytes)
	if !strings.Contains(rawIngressStr, "${params.host}") {
		t.Errorf("expected parameterized ${params.host} in FeatureDefinition, got:\n%s", rawIngressStr)
	}
	if !strings.Contains(rawIngressStr, "https://${params.host}/login") {
		t.Errorf("expected ConfigMap URL substring interpolation `https://${params.host}/login`, got:\n%s", rawIngressStr)
	}
	if !strings.Contains(rawIngressStr, "params.tls.enabled") {
		t.Errorf("expected conditional patch gated by `params.tls.enabled`, got:\n%s", rawIngressStr)
	}

	// 5. Verify generated `feature-persistence.yaml` keyed volume swap (`volumes[name=storage]`)
	persistDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-persistence.yaml"))
	rawPersistBytes, _ := yaml.Marshal(persistDef)
	rawPersistStr := string(rawPersistBytes)
	if !strings.Contains(rawPersistStr, "${params.size}") {
		t.Errorf("expected ${params.size} in PVC template, got:\n%s", rawPersistStr)
	}
	if !strings.Contains(rawPersistStr, "spec.template.spec.volumes[name=storage]") {
		t.Errorf("expected keyed slice mutation `spec.template.spec.volumes[name=storage]`, got:\n%s", rawPersistStr)
	}

	// 6. Verify ServiceMonitor extracted via APIVersions capability
	smDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-servicemonitor.yaml"))
	if len(smDef.Spec.Resources) != 1 {
		t.Errorf("expected ServiceMonitor resource template in feature-servicemonitor, got %d", len(smDef.Spec.Resources))
	}

	// 7. Verify default-enabled `alerting` ApplyFeature defaults to enabled: true
	alertCfg := readApplyFeature(t, filepath.Join(outDir, "config", "alerting.yaml"))
	if !alertCfg.Spec.Enabled {
		t.Errorf("expected config/alerting.yaml to default to enabled=true")
	}
}

func TestUpdate_PreservesUserCustomizationsAndDetectsTampering(t *testing.T) {
	t.Parallel()

	tgzV1, shaV1 := buildGrafanaFixtureArchive(t, "1.0.0", false)
	tgzV2, shaV2 := buildGrafanaFixtureArchive(t, "1.1.0", true) // v1.1.0 adds required `ingress.tenantId`

	srv := newChartRepoServer(t, map[string][]byte{
		"grafana-1.0.0.tgz": tgzV1,
		"grafana-1.1.0.tgz": tgzV2,
	}, fmt.Sprintf(`apiVersion: v1
entries:
  grafana:
    - name: grafana
      version: 1.1.0
      digest: %s
      urls:
        - charts/grafana-1.1.0.tgz
    - name: grafana
      version: 1.0.0
      digest: %s
      urls:
        - charts/grafana-1.0.0.tgz
`, shaV2, shaV1))

	adapter := helm.New(
		helm.WithFetcher(helm.NewFetcher(helm.WithHTTPClient(srv.Client()))),
	)

	pkgDir := filepath.Join(t.TempDir(), "grafana")
	_, err := adapter.Import(context.Background(), helm.Spec{
		Source: helm.ChartSource{
			Repo:    srv.URL,
			Chart:   "grafana",
			Version: "1.0.0",
		},
		OutputDir: pkgDir,
		Namespace: "monitoring",
		Features: map[string]helm.FeatureInput{
			"ingress": {
				Name:         "ingress",
				EnableValues: map[string]any{"ingress.enabled": true},
				Params: map[string]helm.ParamInput{
					"tenantId": {HelmPath: "ingress.tenantId", Type: "string"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("initial import failed: %v", err)
	}

	// Simulate user customizing `config/ingress.yaml` and adding a custom mutator to `Kptfile`.
	userIngressCfg := `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-ingress.yaml
  enabled: true
  params:
    host: grafana.homelab.lan
    className: cilium
`
	cfgPath := filepath.Join(pkgDir, "config", "ingress.yaml")
	if err := os.WriteFile(cfgPath, []byte(userIngressCfg), 0o644); err != nil {
		t.Fatalf("writing user config: %v", err)
	}

	kfPath := filepath.Join(pkgDir, "Kptfile")
	kf, err := pkgmodel.LoadKptfile(kfPath)
	if err != nil {
		t.Fatalf("loading Kptfile: %v", err)
	}
	kf.Pipeline.Mutators = append(kf.Pipeline.Mutators, pkgmodel.Function{
		Name:  "custom-labels",
		Image: "ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0",
		ConfigMap: map[string]string{
			"env": "homelab",
		},
	})
	kfRaw, _ := pkgmodel.MarshalKptfile(kf)
	if err := os.WriteFile(kfPath, kfRaw, 0o644); err != nil {
		t.Fatalf("saving custom Kptfile: %v", err)
	}

	// Tamper with `resources/deployment-grafana.yaml` and verify Update refuses without --force!
	depPath := filepath.Join(pkgDir, "resources", "deployment-grafana.yaml")
	origDep, err := os.ReadFile(depPath)
	if err != nil {
		t.Fatalf("reading deployment: %v", err)
	}
	if err := os.WriteFile(depPath, append(origDep, []byte("\n# manual edit\n")...), 0o644); err != nil {
		t.Fatalf("tampering deployment: %v", err)
	}

	_, err = adapter.Update(context.Background(), helm.UpdateSpec{
		PackageDir: pkgDir,
		Version:    "1.1.0",
	})
	if !errors.Is(err, helm.ErrManagedTreeModified) {
		t.Fatalf("expected ErrManagedTreeModified, got: %v", err)
	}

	// Restore clean base file, run dry-run first, then real update to 1.1.0.
	if err := os.WriteFile(depPath, origDep, 0o644); err != nil {
		t.Fatalf("restoring deployment: %v", err)
	}

	dryRes, err := adapter.Update(context.Background(), helm.UpdateSpec{
		PackageDir: pkgDir,
		Version:    "1.1.0",
		IsDryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run update failed: %v", err)
	}
	if !dryRes.IsDryRun || dryRes.ChartVersion != "1.1.0" {
		t.Errorf("unexpected dry-run result: %+v", dryRes)
	}
	lockAfterDry, _ := helm.LoadImportLock(pkgDir)
	if lockAfterDry.Upstream.Version != "1.0.0" {
		t.Errorf("dry-run must not mutate import-lock.yaml on disk, got version %q", lockAfterDry.Upstream.Version)
	}

	upRes, err := adapter.Update(context.Background(), helm.UpdateSpec{
		PackageDir: pkgDir,
		Version:    "1.1.0",
	})
	if err != nil {
		t.Fatalf("Update to 1.1.0 failed: %v", err)
	}

	// Verify user's `config/ingress.yaml` was NOT overwritten
	savedCfg := readApplyFeature(t, cfgPath)
	if savedCfg.Spec.Params["host"] != "grafana.homelab.lan" {
		t.Errorf("expected user host preserved in config/ingress.yaml, got %v", savedCfg.Spec.Params["host"])
	}

	// Verify user's `custom-labels` mutator in Kptfile was preserved
	updatedKF, err := pkgmodel.LoadKptfile(kfPath)
	if err != nil {
		t.Fatalf("loading updated Kptfile: %v", err)
	}
	foundCustom := false
	for _, m := range updatedKF.Pipeline.Mutators {
		if m.Name == "custom-labels" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Errorf("expected user custom-labels mutator preserved in Kptfile, got %+v", updatedKF.Pipeline.Mutators)
	}

	// Verify warning surfaced because v1.1.0 made `tenantId` required while user's enabled config lacks it
	foundMissingParamWarn := false
	for _, d := range upRes.Diagnostics {
		if strings.Contains(d.Message, "tenantId") {
			foundMissingParamWarn = true
		}
	}
	if !foundMissingParamWarn {
		t.Errorf("expected warning diagnostic about newly required `tenantId` parameter, got %+v", upRes.Diagnostics)
	}
}

func TestInspectAndNonDeterminismPolicies(t *testing.T) {
	t.Parallel()

	chartDir := writeNonDetChartDir(t)
	adapter := helm.New()

	report, err := adapter.Inspect(context.Background(), helm.InspectSpec{
		Source: helm.ChartSource{Chart: chartDir},
	})
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if len(report.LookupTemplates) == 0 {
		t.Errorf("expected lookup template hazard detected")
	}
	if len(report.NonDeterministic) == 0 {
		t.Errorf("expected randAlphaNum non-deterministic template detected")
	}

	_, err = adapter.Import(context.Background(), helm.Spec{
		Source:       helm.ChartSource{Chart: chartDir},
		OutputDir:    filepath.Join(t.TempDir(), "strict-pkg"),
		NonDetPolicy: helm.NonDetPolicyError,
	})
	if !errors.Is(err, helm.ErrNonDeterministicChart) {
		t.Fatalf("expected ErrNonDeterministicChart under NonDetPolicyError, got %v", err)
	}
}

func TestImportHelm_AutoExtractsNestedAndCapabilityGatedFeatures(t *testing.T) {
	t.Parallel()

	chartDir := writeArgoLikeFixtureDir(t)
	outDir := filepath.Join(t.TempDir(), "argo-workflows")
	adapter := helm.New()

	res, err := adapter.Import(context.Background(), helm.Spec{
		Source:              helm.ChartSource{Chart: chartDir},
		OutputDir:           outDir,
		Namespace:           "argo",
		CreateNamespace:     true,
		AutoExtractFeatures: true,
	})
	if err != nil {
		t.Fatalf("AutoExtractFeatures Import failed: %v", err)
	}

	expectedFeatures := []string{
		"controller-serviceMonitor",
		"minio",
		"server",
		"server-clusterWorkflowTemplates",
		"server-ingress",
	}
	for _, want := range expectedFeatures {
		if !sliceContains(res.FeatureNames, want) {
			t.Errorf("expected auto-extracted feature %q in %v", want, res.FeatureNames)
		}
	}
	if sliceContains(res.FeatureNames, "inertToggle") {
		t.Errorf("expected zero-diff `inertToggle` to be omitted, got %v", res.FeatureNames)
	}

	// Verify `.Capabilities.APIVersions.Has` was automatically detected for controller-serviceMonitor!
	smDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-controller-serviceMonitor.yaml"))
	if len(smDef.Spec.Resources) != 1 {
		t.Errorf("expected 1 ServiceMonitor template in controller-serviceMonitor, got %d", len(smDef.Spec.Resources))
	}

	// Verify mode-gated nested `server-ingress` (`if eq controller "generic"`) preserved its Ingress AND `${params.host}`!
	ingDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server-ingress.yaml"))
	if len(ingDef.Spec.Resources) != 1 {
		t.Fatalf("expected 1 Ingress template in server-ingress, got %d", len(ingDef.Spec.Resources))
	}
	rawIngBytes, _ := yaml.Marshal(ingDef)
	if !strings.Contains(string(rawIngBytes), "${params.host}") {
		t.Errorf("expected ${params.host} parameterized in server-ingress, got:\n%s", string(rawIngBytes))
	}

	// Verify `server-clusterWorkflowTemplates` claimed the cluster-template ClusterRole exclusively
	// without `server` duplicating it.
	cwtDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server-clusterWorkflowTemplates.yaml"))
	if len(cwtDef.Spec.Resources) != 1 {
		t.Errorf("expected 1 ClusterRole in server-clusterWorkflowTemplates, got %d", len(cwtDef.Spec.Resources))
	}
	srvDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server.yaml"))
	if len(srvDef.Spec.Resources) != 1 {
		t.Errorf("expected 1 exclusive Deployment in server (no duplicate ClusterRole), got %d", len(srvDef.Spec.Resources))
	}
}

func TestImportHelm_DiscoversCommentedTemplateAndSubchartParams(t *testing.T) {
	t.Parallel()

	chartDir := writeCommentedAndSubchartFixtureDir(t)
	outDir := filepath.Join(t.TempDir(), "argo-complete")
	adapter := helm.New()

	res, err := adapter.Import(context.Background(), helm.Spec{
		Source:              helm.ChartSource{Chart: chartDir},
		OutputDir:           outDir,
		AutoExtractFeatures: true,
	})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	for _, want := range []string{
		"controller-instanceID",
		"minio",
		"server",
		"server-ingress",
		"server-pdb",
		"workflow-rbac",
	} {
		if !sliceContains(res.FeatureNames, want) {
			t.Fatalf("expected feature %q in %v", want, res.FeatureNames)
		}
	}

	// 1. Verify `server-ingress` discovers commented-out `hosts` + `tls` slice, promotes `host` to required,
	// and synthesizes CEL validation for `tls.secretName`.
	ingDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server-ingress.yaml"))
	ingProps := ingDef.Spec.Schema.OpenAPIV3Schema.Properties
	if _, hasHost := ingProps["host"]; !hasHost {
		t.Fatalf("expected `host` property in server-ingress schema, got %+v", ingProps)
	}
	if !sliceContains(ingDef.Spec.Schema.OpenAPIV3Schema.Required, "host") {
		t.Errorf("expected `host` marked required when default Ingress rules would be empty, got %v",
			ingDef.Spec.Schema.OpenAPIV3Schema.Required)
	}
	tlsProp, hasTLS := ingProps["tls"]
	if !hasTLS || tlsProp.Properties["enabled"].Type != "boolean" || tlsProp.Properties["secretName"].Type != "string" {
		t.Errorf("expected nested tls.enabled and tls.secretName properties, got %+v", tlsProp)
	}
	if len(ingDef.Spec.Schema.OpenAPIV3Schema.XKubernetesValidations) == 0 {
		t.Errorf("expected CEL rule requiring tls.secretName when tls.enabled is true")
	}
	if strings.Contains(ingDef.Spec.Description, "#") {
		t.Errorf("expected stripped comment description without `#` markers, got %q", ingDef.Spec.Description)
	}
	rawIng, _ := yaml.Marshal(ingDef)
	if !strings.Contains(string(rawIng), "host: ${params.host}") || !strings.Contains(string(rawIng), "secretName: ${params.tls.secretName}") {
		t.Errorf("expected parameterized Ingress rules & TLS patch, got:\n%s", string(rawIng))
	}

	// 2. Verify `server-pdb` discovers commented-out `minAvailable` and mutually exclusive `maxUnavailable`.
	pdbDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server-pdb.yaml"))
	pdbProps := pdbDef.Spec.Schema.OpenAPIV3Schema.Properties
	if pdbProps["minAvailable"].Type != "integer" || pdbProps["maxUnavailable"].Type != "integer" {
		t.Errorf("expected integer minAvailable and maxUnavailable in server-pdb schema, got %+v", pdbProps)
	}
	rawPDB, _ := yaml.Marshal(pdbDef)
	if !strings.Contains(string(rawPDB), "${params.minAvailable}") || !strings.Contains(string(rawPDB), "params.maxUnavailable != 0") {
		t.Errorf("expected inline minAvailable and conditional maxUnavailable patch, got:\n%s", string(rawPDB))
	}

	// 3. Verify `controller-instanceID` discovers commented-out `explicitID` and `useReleaseName`.
	instDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-controller-instanceID.yaml"))
	instProps := instDef.Spec.Schema.OpenAPIV3Schema.Properties
	if instProps["explicitID"].Type != "string" || instProps["useReleaseName"].Type != "boolean" {
		t.Errorf("expected explicitID (string) and useReleaseName (boolean), got %+v", instProps)
	}

	// 4. Verify `server` handles resource-renaming `name` alongside numeric `replicas` / `servicePort`,
	// empty-default fallback `image.tag`, and boolean `secure` without sentinel leaks or redundant patches.
	srvDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-server.yaml"))
	rawSrv, _ := yaml.Marshal(srvDef)
	srvStr := string(rawSrv)
	for _, expected := range []string{
		"replicas: ${params.replicas}",
		"port: ${params.servicePort}",
		`when: params.image.tag != ""`,
		"when: params.secure",
		"image: argoproj/argocli:v2.12.5",
	} {
		if !strings.Contains(srvStr, expected) {
			t.Errorf("expected %q in feature-server.yaml, got:\n%s", expected, srvStr)
		}
	}
	if strings.Contains(srvStr, "318") || strings.Contains(srvStr, "kiln-a-") || strings.Contains(srvStr, "namespace: null") {
		t.Errorf("expected zero sentinel leaks and stripped null subject namespaces in feature-server.yaml, got:\n%s", srvStr)
	}

	// 5. Verify `minio` subchart coalesces subchart defaults (`persistence.size`), preserves `Deployment`
	// guarded by `eq .Values.mode "standalone"`, and emits zero `randAlphaNum` Secret patches.
	minioDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-minio.yaml"))
	rawMinio, _ := yaml.Marshal(minioDef)
	minioStr := string(rawMinio)
	if !strings.Contains(minioStr, "kind: Deployment") || !strings.Contains(minioStr, "storage: ${params.persistence.size}") {
		t.Errorf("expected Deployment and parameterized PVC storage in feature-minio.yaml, got:\n%s", minioStr)
	}
	if strings.Contains(minioStr, "path: data.accesskey") || strings.Contains(minioStr, "kiln-a-") {
		t.Errorf("expected zero non-deterministic Secret patches or sentinel leaks in feature-minio.yaml, got:\n%s", minioStr)
	}
}

func writeCommentedAndSubchartFixtureDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "argo-complete-chart")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: argo
version: 1.0.0
appVersion: "v2.12.5"
dependencies:
  - name: minio
    version: 8.0.9
    condition: minio.install
`,
		"values.yaml": `images:
  tag: v2.12.5

controller:
  instanceID:
    # -- Configures the controller to filter workflow submissions
    enabled: false
    # useReleaseName: true
    # explicitID: unique-instance-identifier

workflow:
  rbac:
    create: false

server:
  enabled: true
  name: server
  replicas: 1
  servicePort: 2746
  secure: false
  image:
    tag: ""
  pdb:
    enabled: false
    # minAvailable: 1
    # maxUnavailable: 1
  ## Ingress configuration.
  ## ref: https://kubernetes.io/docs/user-guide/ingress/
  ingress:
    enabled: false
    # hosts:
    #   - argo.domain.com
    # tls:
    #   - secretName: argo-tls
    #     hosts:
    #       - argo.domain.com

minio:
  install: false
  defaultBucket:
    enabled: true
    name: argo-artifacts
`,
		"templates/controller-cm.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-workflow-controller-configmap
data:
  config: |
    {{- if .Values.controller.instanceID.enabled }}
    {{- if .Values.controller.instanceID.useReleaseName }}
    instanceID: {{ .Release.Name }}
    {{- else }}
    instanceID: {{ .Values.controller.instanceID.explicitID }}
    {{- end }}
    {{- end }}
    executor: docker
`,
		"templates/workflow-rbac.yaml": `{{- if .Values.workflow.rbac.create }}
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{ .Release.Name }}-workflow
rules: []
{{- end }}
`,
		"templates/server.yaml": `{{- if .Values.server.enabled }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-{{ .Values.server.name }}
spec:
  replicas: {{ .Values.server.replicas }}
  selector:
    matchLabels:
      app: {{ .Release.Name }}-{{ .Values.server.name }}
  template:
    metadata:
      labels:
        app: {{ .Release.Name }}-{{ .Values.server.name }}
    spec:
      containers:
        - name: argo-server
          image: argoproj/argocli:{{ default .Values.images.tag .Values.server.image.tag }}
          args:
            - server
            {{- if .Values.server.secure }}
            - --secure
            {{- end }}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}-{{ .Values.server.name }}
spec:
  ports:
    - port: {{ .Values.server.servicePort }}
      targetPort: 2746
  selector:
    app: {{ .Release.Name }}-{{ .Values.server.name }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ .Release.Name }}-{{ .Values.server.name }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: {{ .Release.Name }}-{{ .Values.server.name }}
subjects:
  - kind: ServiceAccount
    name: argo-server
    namespace: {{ .Release.Namespace }}
{{- end }}
---
{{- if .Values.server.pdb.enabled }}
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ .Release.Name }}-server
spec:
  {{- if .Values.server.pdb.minAvailable }}
  minAvailable: {{ .Values.server.pdb.minAvailable }}
  {{- end }}
  {{- if .Values.server.pdb.maxUnavailable }}
  maxUnavailable: {{ .Values.server.pdb.maxUnavailable }}
  {{- end }}
{{- end }}
---
{{- if .Values.server.ingress.enabled }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: {{ .Release.Name }}-server
spec:
  rules:
    {{- range $host := .Values.server.ingress.hosts }}
    - host: {{ $host }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: {{ $.Release.Name }}-server
                port:
                  number: 2746
    {{- end }}
  {{- if .Values.server.ingress.tls }}
  tls:
{{ toYaml .Values.server.ingress.tls | indent 4 }}
  {{- end }}
{{- end }}
`,
		"charts/minio/Chart.yaml": `apiVersion: v2
name: minio
version: 8.0.9
`,
		"charts/minio/values.yaml": `mode: standalone
accessKey: ""
secretKey: ""
image:
  repository: minio/minio
  tag: RELEASE.2020-12-03T05-49-24Z
persistence:
  enabled: true
  size: 10Gi
defaultBucket:
  enabled: false
  name: bucket
`,
		"charts/minio/templates/minio.yaml": `{{- if eq .Values.mode "standalone" }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-minio
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: minio
          image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"
{{- end }}
---
{{- if and .Values.persistence.enabled (eq .Values.mode "standalone") }}
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: {{ .Release.Name }}-minio
spec:
  resources:
    requests:
      storage: {{ .Values.persistence.size }}
{{- end }}
---
apiVersion: v1
kind: Secret
metadata:
  name: {{ .Release.Name }}-minio
type: Opaque
data:
  accesskey: {{ .Values.accessKey | default (randAlphaNum 20) | b64enc | quote }}
  secretkey: {{ .Values.secretKey | default (randAlphaNum 40) | b64enc | quote }}
`,
	}

	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func writeArgoLikeFixtureDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "argo-fixture")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: argo
version: 1.0.0
appVersion: "v3.5.0"
`,
		"values.yaml": `controller:
  serviceMonitor:
    enabled: false
    interval: 30s
server:
  enabled: true
  replicas: 1
  authMode: server
  nodeSelector:
    kubernetes.io/os: linux
  ingress:
    enabled: false
    controller: generic
    hosts:
      - argo.example.local
  clusterWorkflowTemplates:
    enabled: true
minio:
  install: false
  replicas: 1
inertToggle:
  enabled: false
`,
		"templates/controller.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: workflow-controller
  namespace: {{ .Release.Namespace }}
spec:
  replicas: 1
`,
		"templates/servicemonitor.yaml": `{{- if and .Values.controller.serviceMonitor.enabled (.Capabilities.APIVersions.Has "monitoring.coreos.com/v1") }}
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: workflow-controller
  namespace: {{ .Release.Namespace }}
spec:
  endpoints:
    - interval: {{ .Values.controller.serviceMonitor.interval }}
{{- end }}
`,
		"templates/server.yaml": `{{- if .Values.server.enabled }}
{{- if not (or (eq .Values.server.authMode "server") (eq .Values.server.authMode "sso")) }}
{{- fail "server.authMode must be server or sso" }}
{{- end }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
  namespace: {{ .Release.Namespace }}
spec:
  replicas: {{ .Values.server.replicas }}
{{- end }}
---
{{- if and .Values.server.enabled .Values.server.clusterWorkflowTemplates.enabled }}
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: argo-server-cluster-template
rules: []
{{- end }}
---
{{- if and .Values.server.enabled .Values.server.ingress.enabled (eq .Values.server.ingress.controller "generic") }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: argo-server
  namespace: {{ .Release.Namespace }}
spec:
  rules:
    - host: {{ index .Values.server.ingress.hosts 0 }}
{{- end }}
`,
		"templates/minio.yaml": `{{- if .Values.minio.install }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-minio
  namespace: {{ .Release.Namespace }}
spec:
  replicas: {{ .Values.minio.replicas }}
{{- end }}
`,
	}
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func buildGrafanaFixtureArchive(t *testing.T, version string, requireTenantID bool) ([]byte, string) {
	t.Helper()

	tenantGuard := `{{ .Values.ingress.tenantId | quote }}`
	if requireTenantID {
		tenantGuard = `{{ required "ingress.tenantId is required in 1.1.0" .Values.ingress.tenantId | quote }}`
	}

	srcDir := filepath.Join(t.TempDir(), "grafana-src-"+version)
	files := map[string]string{
		"Chart.yaml": fmt.Sprintf(`apiVersion: v2
name: grafana
version: %s
appVersion: "11.2.0"
description: Grafana observability dashboard
`, version),
		"values.yaml": `# -- Number of replicas
replicas: 1

ingress:
  # -- Enable ingress resource
  enabled: false
  # -- IngressClass name
  className: nginx
  # -- Primary external hostname
  host: ""
  tenantId: ""
  tls:
    enabled: false
    secretName: ""

persistence:
  # -- Enable PVC persistence
  enabled: false
  size: 10Gi
  storageClassName: ""
  accessModes:
    - ReadWriteOnce

serviceMonitor:
  enabled: false

alerting:
  enabled: true
`,
		"crds/dashboard-crd.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: grafanadashboards.integreatly.org
  labels:
    app.kubernetes.io/managed-by: Helm
spec:
  group: integreatly.org
  scope: Namespaced
  names:
    plural: grafanadashboards
    singular: grafanadashboard
    kind: GrafanaDashboard
  versions:
    - name: v1beta1
      served: true
      storage: true
`,
		"templates/configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana
  namespace: {{ .Release.Namespace }}
  labels:
    app.kubernetes.io/name: grafana
    app.kubernetes.io/managed-by: Helm
    helm.sh/chart: grafana-{{ .Chart.Version }}
data:
  GF_SERVER_ROOT_URL: {{ if .Values.ingress.enabled }}{{ printf "https://%s/login" (required "ingress.host is required" .Values.ingress.host) | quote }}{{ else }}"http://localhost:3000/login"{{ end }}
`,
		"templates/alerting-configmap.yaml": `{{- if .Values.alerting.enabled }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana-alerting
  namespace: {{ .Release.Namespace }}
data:
  rules.yaml: "groups: []"
{{- end }}
`,
		"templates/deployment.yaml": fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: grafana
  namespace: {{ .Release.Namespace }}
  labels:
    app.kubernetes.io/name: grafana
    app.kubernetes.io/managed-by: Helm
    helm.sh/chart: grafana-{{ .Chart.Version }}
spec:
  replicas: {{ .Values.replicas }}
  revisionHistoryLimit: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: grafana
  template:
    metadata:
      labels:
        app.kubernetes.io/name: grafana
        app.kubernetes.io/managed-by: Helm
      annotations:
        checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
    spec:
      containers:
        - name: grafana
          image: grafana/grafana:%s
          volumeMounts:
            - name: storage
              mountPath: /var/lib/grafana
      volumes:
        - name: storage
          {{- if .Values.persistence.enabled }}
          persistentVolumeClaim:
            claimName: grafana
          {{- else }}
          emptyDir: {}
          {{- end }}
`, version),
		"templates/ingress.yaml": fmt.Sprintf(`{{- if .Values.ingress.enabled }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: grafana
  namespace: {{ .Release.Namespace }}
  annotations:
    kiln.example.com/tenant: %s
spec:
  ingressClassName: {{ .Values.ingress.className }}
  {{- if .Values.ingress.tls.enabled }}
  tls:
    - hosts:
        - {{ .Values.ingress.host }}
      secretName: {{ .Values.ingress.tls.secretName }}
  {{- end }}
  rules:
    - host: {{ required "ingress.host is required" .Values.ingress.host }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: grafana
                port:
                  number: 80
{{- end }}
`, tenantGuard),
		"templates/pvc.yaml": `{{- if .Values.persistence.enabled }}
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: grafana
  namespace: {{ .Release.Namespace }}
spec:
  accessModes:
    {{- range .Values.persistence.accessModes }}
    - {{ . }}
    {{- end }}
  {{- if .Values.persistence.storageClassName }}
  storageClassName: {{ .Values.persistence.storageClassName }}
  {{- end }}
  resources:
    requests:
      storage: {{ .Values.persistence.size }}
{{- end }}
`,
		"templates/servicemonitor.yaml": `{{- if and .Values.serviceMonitor.enabled (.Capabilities.APIVersions.Has "monitoring.coreos.com/v1/ServiceMonitor") }}
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: grafana
  namespace: {{ .Release.Namespace }}
spec:
  endpoints:
    - port: http
{{- end }}
`,
		"templates/hooks.yaml": `apiVersion: batch/v1
kind: Job
metadata:
  name: grafana-migrate
  namespace: {{ .Release.Namespace }}
  annotations:
    helm.sh/hook: pre-install,pre-upgrade
    helm.sh/hook-delete-policy: before-hook-creation
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: migrate
          image: busybox:1.36
---
apiVersion: v1
kind: Pod
metadata:
  name: grafana-test
  namespace: {{ .Release.Namespace }}
  annotations:
    helm.sh/hook: test
spec:
  containers:
    - name: test
      image: busybox:1.36
---
apiVersion: batch/v1
kind: Job
metadata:
  name: grafana-cleanup
  namespace: {{ .Release.Namespace }}
  annotations:
    helm.sh/hook: pre-delete
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: cleanup
          image: busybox:1.36
`,
	}

	for rel, body := range files {
		abs := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatalf("write %q: %v", abs, err)
		}
	}

	chrt, err := loadDirHelper(srcDir)
	if err != nil {
		t.Fatalf("loading fixture dir: %v", err)
	}
	outArchiveDir := t.TempDir()
	tgzPath, err := chartutil.Save(chrt, outArchiveDir)
	if err != nil {
		t.Fatalf("packaging fixture chart: %v", err)
	}
	rawBytes, err := os.ReadFile(tgzPath)
	if err != nil {
		t.Fatalf("reading packaged tgz: %v", err)
	}
	sum := sha256.Sum256(rawBytes)
	return rawBytes, hex.EncodeToString(sum[:])
}

func loadDirHelper(dir string) (*chart.Chart, error) {
	loaded, err := helm.NewFetcher().Fetch(context.Background(), helm.ChartSource{Chart: dir})
	if err != nil {
		return nil, err
	}
	return loaded.Chart, nil
}

func writeNonDetChartDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "nondet-chart")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: nondet
version: 0.1.0
`,
		"values.yaml": `enabled: true
`,
		"templates/secret.yaml": `{{- $existing := lookup "v1" "Secret" .Release.Namespace "dynamic-secret" }}
apiVersion: v1
kind: Secret
metadata:
  name: dynamic-secret
stringData:
  password: {{ if $existing }}{{ index $existing.data "password" }}{{ else }}{{ randAlphaNum 16 }}{{ end }}
`,
	}
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func newChartRepoServer(t *testing.T, archives map[string][]byte, indexYAML string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/index.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-yaml")
		_, _ = bytes.NewReader([]byte(indexYAML)).WriteTo(w)
	})
	for name, payload := range archives {
		archiveCopy := payload
		mux.HandleFunc("/charts/"+name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archiveCopy)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func readFeatureDefinition(t *testing.T, path string) fnv1alpha1.FeatureDefinition {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading FeatureDefinition %q: %v", path, err)
	}
	var def fnv1alpha1.FeatureDefinition
	if err := yaml.Unmarshal(raw, &def); err != nil {
		t.Fatalf("unmarshaling FeatureDefinition %q: %v", path, err)
	}
	return def
}

func readApplyFeature(t *testing.T, path string) fnv1alpha1.ApplyFeature {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading ApplyFeature %q: %v", path, err)
	}
	var cfg fnv1alpha1.ApplyFeature
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshaling ApplyFeature %q: %v", path, err)
	}
	return cfg
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected file %q to exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected file %q to not exist, stat err=%v", path, err)
	}
}

func TestImportHelm_TemplateAssistedStandaloneBoolAndScalarToggles(t *testing.T) {
	t.Parallel()

	chartDir := filepath.Join(t.TempDir(), "controller-chart")
	files := map[string]string{
		"Chart.yaml": `apiVersion: v2
name: myctrl
version: 1.0.0
`,
		"values.yaml": `enableOwnerRef: false
dnsNameservers: ""
replicaCount: 1
`,
		"templates/deployment.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
spec:
  replicas: {{ .Values.replicaCount }}
  template:
    spec:
      containers:
        - name: controller
          image: example.com/ctrl:v1
          args:
            - --v=2
            {{- if .Values.enableOwnerRef }}
            - --enable-owner-ref=true
            {{- end }}
            {{- if .Values.dnsNameservers }}
            - --dns-nameservers={{ .Values.dnsNameservers }}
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

	outDir := filepath.Join(t.TempDir(), "pkg")
	res, err := helm.New().Import(context.Background(), helm.Spec{
		Source: helm.ChartSource{
			Chart: chartDir,
		},
		ReleaseName:         "myctrl",
		Namespace:           "myctrl",
		OutputDir:           outDir,
		AutoExtractFeatures: true,
		AutoExtractParams:   true,
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if !sliceContains(res.FeatureNames, "enableOwnerRef") {
		t.Errorf("expected standalone bool feature enableOwnerRef, got %v", res.FeatureNames)
	}
	if !sliceContains(res.FeatureNames, "dnsNameservers") {
		t.Errorf("expected optional scalar feature dnsNameservers, got %v", res.FeatureNames)
	}

	dnsDef := readFeatureDefinition(t, filepath.Join(outDir, "functions", "feature-dnsNameservers.yaml"))
	if _, ok := dnsDef.Spec.Schema.OpenAPIV3Schema.Properties["value"]; !ok {
		t.Errorf("expected dnsNameservers schema to contain 'value' param, got %+v", dnsDef.Spec.Schema.OpenAPIV3Schema.Properties)
	}
}

func sliceContains(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}
