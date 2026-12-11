package catalog_test

import (
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/krmfn/catalog"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestApplySetters_TypedInterpolationAndIdempotency(t *testing.T) {
	t.Parallel()

	deploy, _ := yaml.Parse(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager # kpt-set: ${name}
  namespace: cert-manager # kpt-set: ${namespace}
  annotations:
    cert-manager.io/inject-ca-from: cert-manager/cert-manager-webhook-ca # kpt-set: ${namespace}/${name}-webhook-ca
spec:
  replicas: 1 # kpt-set: ${replicas}
  paused: false # kpt-set: ${paused}
  template:
    spec:
      containers:
        - name: controller
          args:
            - --leader-election-namespace=kube-system # kpt-set: --leader-election-namespace=${leaderElectionNamespace}
            - --keep-me=unchanged # kpt-set: --keep-me=${undefinedParam}
`)
	localCfg, _ := yaml.Parse(`apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: cert-manager-crds
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  name: cert-manager # kpt-set: ${name}
`)

	settersA, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
data:
  name: cm-cluster-a
  namespace: security-a
  replicas: "3"
  paused: "true"
  leaderElectionNamespace: security-ops
`)

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{deploy, localCfg},
		FunctionConfig: settersA,
	}
	if err := catalog.NewApplySetters().Process(rl); err != nil {
		t.Fatalf("apply-setters A failed: %v", err)
	}

	if got := deploy.GetName(); got != "cm-cluster-a" {
		t.Errorf("expected name cm-cluster-a, got %q", got)
	}
	if got := deploy.GetNamespace(); got != "security-a" {
		t.Errorf("expected namespace security-a, got %q", got)
	}
	if got := deploy.GetAnnotations()["cert-manager.io/inject-ca-from"]; got != "security-a/cm-cluster-a-webhook-ca" {
		t.Errorf("unexpected inject-ca-from: %q", got)
	}

	repNode := mustLookup(t, deploy, "spec", "replicas")
	if repNode.YNode().Value != "3" || repNode.YNode().Tag != "!!int" {
		t.Errorf("expected integer replicas=3, got value=%q tag=%q", repNode.YNode().Value, repNode.YNode().Tag)
	}
	pausedNode := mustLookup(t, deploy, "spec", "paused")
	if pausedNode.YNode().Value != "true" || pausedNode.YNode().Tag != "!!bool" {
		t.Errorf("expected bool paused=true, got value=%q tag=%q", pausedNode.YNode().Value, pausedNode.YNode().Tag)
	}

	argsNode := mustLookup(t, deploy, "spec", "template", "spec", "containers", "0", "args")
	elems, _ := argsNode.Elements()
	if yaml.GetValue(elems[0]) != "--leader-election-namespace=security-ops" {
		t.Errorf("unexpected arg[0]: %q", yaml.GetValue(elems[0]))
	}
	if yaml.GetValue(elems[1]) != "--keep-me=unchanged" {
		t.Errorf("expected undefined setter arg[1] unchanged, got %q", yaml.GetValue(elems[1]))
	}

	if got := yaml.GetValue(mustLookup(t, localCfg, "spec", "name")); got != "cert-manager" {
		t.Errorf("expected local-config to remain untouched, got %q", got)
	}

	// Verify # kpt-set: comments were preserved and re-running with Cluster B setters works idempotently.
	rendered := deploy.MustString()
	if !strings.Contains(rendered, "# kpt-set: ${name}") {
		t.Fatalf("expected # kpt-set: comment preserved, got:\n%s", rendered)
	}

	settersB, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
data:
  name: cm-cluster-b
  namespace: security-b
  replicas: "1"
  paused: "false"
  leaderElectionNamespace: kube-system
`)
	rl.FunctionConfig = settersB
	if err := catalog.NewApplySetters().Process(rl); err != nil {
		t.Fatalf("apply-setters B failed: %v", err)
	}
	if got := deploy.GetName(); got != "cm-cluster-b" {
		t.Errorf("expected name cm-cluster-b on second pass, got %q", got)
	}
	if got := deploy.GetAnnotations()["cert-manager.io/inject-ca-from"]; got != "security-b/cm-cluster-b-webhook-ca" {
		t.Errorf("expected updated annotation on second pass, got %q", got)
	}
}
