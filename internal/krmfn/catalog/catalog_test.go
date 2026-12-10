package catalog_test

import (
	"testing"

	"github.com/magraef/kiln/internal/krmfn/catalog"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestCatalogMutators(t *testing.T) {
	t.Parallel()

	ns, _ := yaml.Parse(`apiVersion: v1
kind: Namespace
metadata:
  name: old-ns
`)
	deploy, _ := yaml.Parse(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: old-ns
spec:
  template:
    spec:
      containers:
        - name: web
          image: ghcr.io/org/web:v1.0.0
`)
	cr, _ := yaml.Parse(`apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: web-reader
`)
	localCfg, _ := yaml.Parse(`apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
`)

	items := []*yaml.RNode{ns, deploy, cr, localCfg}

	// 1. set-namespace
	nsCfg, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: set-ns
data:
  namespace: prod
`)
	rl := &framework.ResourceList{Items: items, FunctionConfig: nsCfg}
	if err := catalog.NewSetNamespace().Process(rl); err != nil {
		t.Fatalf("set-namespace: %v", err)
	}
	if ns.GetName() != "prod" {
		t.Errorf("expected Namespace renamed to prod, got %q", ns.GetName())
	}
	if deploy.GetNamespace() != "prod" {
		t.Errorf("expected Deployment namespace prod, got %q", deploy.GetNamespace())
	}
	if cr.GetNamespace() != "" {
		t.Errorf("expected ClusterRole to remain cluster-scoped, got %q", cr.GetNamespace())
	}
	if localCfg.GetNamespace() != "" {
		t.Errorf("expected local-config to remain untouched, got %q", localCfg.GetNamespace())
	}

	// 2. set-labels
	lblCfg, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: set-lbl
data:
  app.kubernetes.io/part-of: platform
`)
	rl.FunctionConfig = lblCfg
	if err := catalog.NewSetLabels().Process(rl); err != nil {
		t.Fatalf("set-labels: %v", err)
	}
	if deploy.GetLabels()["app.kubernetes.io/part-of"] != "platform" {
		t.Errorf("expected label set on Deployment, got %+v", deploy.GetLabels())
	}

	// 3. set-annotations
	annoCfg, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: set-anno
data:
  owner: team-platform
`)
	rl.FunctionConfig = annoCfg
	if err := catalog.NewSetAnnotations().Process(rl); err != nil {
		t.Fatalf("set-annotations: %v", err)
	}
	if deploy.GetAnnotations()["owner"] != "team-platform" {
		t.Errorf("expected annotation set on Deployment, got %+v", deploy.GetAnnotations())
	}

	// 4. search-replace
	srCfg, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: sr
data:
  by-path: spec.template.spec.containers.image
  by-value-regex: "v1\\.0\\.0$"
  put-value: "v2.0.0"
`)
	rl.FunctionConfig = srCfg
	if err := catalog.NewSearchReplace().Process(rl); err != nil {
		t.Fatalf("search-replace: %v", err)
	}
	imgNode, err := deploy.Pipe(yaml.Lookup("spec", "template", "spec", "containers", "[name=web]", "image"))
	if err != nil || yaml.GetValue(imgNode) != "ghcr.io/org/web:v2.0.0" {
		t.Errorf("expected replaced image v2.0.0, got %v (err=%v)", imgNode, err)
	}
}
