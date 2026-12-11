package helm_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer/helm"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestImportHelm_BaseParamsCRDsAsFeatureAndUpdateSafety(t *testing.T) {
	t.Parallel()

	chartV1 := createParamChartFixture(t, "1.0.0", false)
	chartV2 := createParamChartFixture(t, "2.0.0", true)

	outDir := filepath.Join(t.TempDir(), "my-app")
	adapter := helm.New()

	res, err := adapter.Import(context.Background(), helm.Spec{
		Source: helm.ChartSource{
			Chart: chartV1,
		},
		OutputDir:          outDir,
		Namespace:          "app-ns",
		CreateNamespace:    true,
		CRDsAsFeature:      true,
		ExtractReleaseName: true,
		Params: map[string]helm.ParamInput{
			"replicas": {HelmPath: "replicaCount"},
			"leaderNS": {HelmPath: "leaderElection.namespace"},
		},
	})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if res.ResourceCount == 0 {
		t.Fatalf("expected non-zero base resources")
	}

	// 1. Static crds/ should be extracted into feature-crds instead of resources/crds/.
	mustNotExist(t, filepath.Join(outDir, "resources", "crds", "widgets.example.io.yaml"))
	mustExist(t, filepath.Join(outDir, "functions", "feature-crds.yaml"))
	mustExist(t, filepath.Join(outDir, "config", "crds.yaml"))
	mustExist(t, filepath.Join(outDir, "config", "params.yaml"))

	// Verify helm.sh/resource-policy: keep was translated to kiln.dev/prune: disabled in CRD definition.
	crdDefBytes, err := os.ReadFile(filepath.Join(outDir, "functions", "feature-crds.yaml"))
	if err != nil {
		t.Fatalf("reading feature-crds.yaml: %v", err)
	}
	if !strings.Contains(string(crdDefBytes), "kiln.dev/prune: disabled") {
		t.Errorf("expected helm.sh/resource-policy: keep mapped to kiln.dev/prune: disabled, got:\n%s", string(crdDefBytes))
	}

	// 2. Verify # kpt-set: comments exist in rendered Deployment.
	deployBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "deployment-my-app.yaml"))
	if err != nil {
		t.Fatalf("reading base deployment: %v", err)
	}
	deployStr := string(deployBytes)
	for _, wantComment := range []string{
		"# kpt-set: ${name}",
		"# kpt-set: ${replicas}",
		"# kpt-set: --leader-election-namespace=${leaderNS}",
	} {
		if !strings.Contains(deployStr, wantComment) {
			t.Errorf("expected %q in base deployment, got:\n%s", wantComment, deployStr)
		}
	}

	// 3. Verify ImportLock records ManagedFiles and ManagedMutators.
	lock, err := helm.LoadImportLock(outDir)
	if err != nil {
		t.Fatalf("loading lock: %v", err)
	}
	if len(lock.Integrity.ManagedFiles) == 0 || len(lock.Integrity.ManagedMutators) == 0 {
		t.Errorf("expected ManagedFiles and ManagedMutators recorded in lock, got %+v", lock.Integrity)
	}

	// 4. Render package with overrides for Cluster A (CRDs enabled, custom name & replicas) vs Cluster B (CRDs disabled).
	pkg, err := pkgmodel.LoadPackage(outDir)
	if err != nil {
		t.Fatalf("loading package: %v", err)
	}
	runner := pipeline.New()

	outA, err := runner.Run(context.Background(), pkg, pipeline.RunOptions{
		Overrides: []pkgmodel.ConfigOverride{
			{
				Kind: "ConfigMap",
				Name: "package-params",
				Patch: map[string]any{
					"data": map[string]any{
						"name":     "cluster-a-app",
						"replicas": "4",
						"leaderNS": "ops-a",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("render Cluster A failed: %v", err)
	}

	var foundDeployA, foundCRDA bool
	for _, item := range outA.Items {
		if pkgmodel.IsLocalConfig(item) {
			continue
		}
		if item.GetKind() == "CustomResourceDefinition" {
			foundCRDA = true
		}
		if item.GetKind() == "Deployment" {
			foundDeployA = true
			if item.GetName() != "cluster-a-app" {
				t.Errorf("expected Cluster A deployment renamed to cluster-a-app, got %q", item.GetName())
			}
			repNode, _ := item.Pipe(yaml.Lookup("spec", "replicas"))
			if repNode == nil || repNode.YNode().Value != "4" || repNode.YNode().Tag != "!!int" {
				t.Errorf("expected int replicas=4, got %v", repNode)
			}
		}
	}
	if !foundDeployA || !foundCRDA {
		t.Fatalf("Cluster A expected Deployment=%v CRD=%v", foundDeployA, foundCRDA)
	}

	outB, err := runner.Run(context.Background(), pkg, pipeline.RunOptions{
		Overrides: []pkgmodel.ConfigOverride{
			{
				Kind: "ApplyFeature",
				Name: "crds",
				Patch: map[string]any{
					"spec": map[string]any{"enabled": false},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("render Cluster B failed: %v", err)
	}
	for _, item := range outB.Items {
		if !pkgmodel.IsLocalConfig(item) && item.GetKind() == "CustomResourceDefinition" {
			t.Errorf("Cluster B expected CRDs disabled, found %s", item.GetName())
		}
	}

	// 5. Add user extra resource, customize config/params.yaml, add a user-authored feature-* mutator
	//    in Kptfile, and update to chartV2 -> verify ALL user customizations survive!
	extraDir := filepath.Join(outDir, "extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatalf("mkdir extra: %v", err)
	}
	extraFile := filepath.Join(extraDir, "custom-cm.yaml")
	if err := os.WriteFile(extraFile, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: user-extra
  namespace: app-ns
data:
  owner: team-platform
`), 0o644); err != nil {
		t.Fatalf("writing extra file: %v", err)
	}

	// Customize config/params.yaml with user value.
	customParams := `apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  leaderNS: custom-ops
  name: my-custom-app
  replicas: "5"
`
	if err := os.WriteFile(filepath.Join(outDir, "config", "params.yaml"), []byte(customParams), 0o644); err != nil {
		t.Fatalf("writing custom params: %v", err)
	}

	// Add a user-authored mutator with `feature-` prefix to prove lockfile ManagedMutators protects it!
	kf, err := pkgmodel.LoadKptfile(filepath.Join(outDir, "Kptfile"))
	if err != nil {
		t.Fatalf("load Kptfile: %v", err)
	}
	kf.Pipeline.Mutators = append(kf.Pipeline.Mutators, pkgmodel.Function{
		Name:       "feature-user-labels",
		Image:      "ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0",
		ConfigPath: "config/user-labels.yaml",
	})
	if err := os.WriteFile(filepath.Join(outDir, "config", "user-labels.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: user-labels
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  team: platform
`), 0o644); err != nil {
		t.Fatalf("writing user-labels.yaml: %v", err)
	}
	kfBytes, _ := pkgmodel.MarshalKptfile(kf)
	if err := os.WriteFile(filepath.Join(outDir, "Kptfile"), kfBytes, 0o644); err != nil {
		t.Fatalf("writing Kptfile: %v", err)
	}

	// Point lockfile to chartV2 directory and run Update.
	lock.Upstream.Chart = chartV2
	lock.RenderOptions.ParamSpecs["newParam"] = kilnv1alpha1.ParamSpec{
		HelmPath: "extraSetting",
		Type:     "string",
	}
	lockBytes, _ := helm.MarshalImportLock(lock)
	if err := os.WriteFile(filepath.Join(outDir, helm.LockFileName), lockBytes, 0o644); err != nil {
		t.Fatalf("updating lock for v2 test: %v", err)
	}

	if _, err := adapter.Update(context.Background(), helm.UpdateSpec{
		PackageDir: outDir,
		Version:    "2.0.0",
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Verify extra resource preserved.
	mustExist(t, extraFile)

	// Verify user-authored feature-user-labels mutator preserved in Kptfile.
	kfAfter, err := pkgmodel.LoadKptfile(filepath.Join(outDir, "Kptfile"))
	if err != nil {
		t.Fatalf("loading updated Kptfile: %v", err)
	}
	foundUserMutator := false
	for _, m := range kfAfter.Pipeline.Mutators {
		if m.Name == "feature-user-labels" {
			foundUserMutator = true
		}
	}
	if !foundUserMutator {
		t.Errorf("expected user-authored feature-user-labels mutator preserved, got %+v", kfAfter.Pipeline.Mutators)
	}

	// Verify config/params.yaml preserved user's replicas: "5" AND additively merged newParam: "v2-default"!
	paramsAfterBytes, err := os.ReadFile(filepath.Join(outDir, "config", "params.yaml"))
	if err != nil {
		t.Fatalf("reading merged params.yaml: %v", err)
	}
	paramsAfterStr := string(paramsAfterBytes)
	if !strings.Contains(paramsAfterStr, `replicas: "5"`) || !strings.Contains(paramsAfterStr, "my-custom-app") {
		t.Errorf("expected user values preserved in config/params.yaml, got:\n%s", paramsAfterStr)
	}
	if !strings.Contains(paramsAfterStr, "newParam: v2-default") {
		t.Errorf("expected newParam additively merged into config/params.yaml, got:\n%s", paramsAfterStr)
	}

	// Sanity check FeatureDefinition annotation reference exists for fnv1alpha1 import.
	if fnv1alpha1.ImageApplyFeature == "" {
		t.Fatal("unexpected empty ImageApplyFeature")
	}
}

func createParamChartFixture(t *testing.T, version string, includeV2Setting bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "param-chart-"+version)
	mustWriteFile(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: my-app\nversion: "+version+"\n")

	values := `replicaCount: 1
leaderElection:
  namespace: kube-system
`
	if includeV2Setting {
		values += "extraSetting: v2-default\n"
	}
	mustWriteFile(t, filepath.Join(dir, "values.yaml"), values)

	mustWriteFile(t, filepath.Join(dir, "crds", "widgets.yaml"), `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.io
  annotations:
    helm.sh/resource-policy: keep
spec:
  group: example.io
  names:
    kind: Widget
    plural: widgets
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
`)

	extraArg := ""
	if includeV2Setting {
		extraArg = "\n            - --extra={{ .Values.extraSetting }}"
	}
	mustWriteFile(t, filepath.Join(dir, "templates", "deployment.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels:
    app.kubernetes.io/instance: {{ .Release.Name }}
spec:
  replicas: {{ .Values.replicaCount }}
  selector:
    matchLabels:
      app: {{ .Release.Name }}
  template:
    metadata:
      labels:
        app: {{ .Release.Name }}
    spec:
      containers:
        - name: app
          image: ghcr.io/example/app:`+version+`
          args:
            - --leader-election-namespace={{ .Values.leaderElection.namespace }}`+extraArg+`
`)
	return dir
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}
