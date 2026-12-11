package catalog_test

import (
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/krmfn/catalog"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestApplyReplacements_BasicAndDelimiters(t *testing.T) {
	t.Parallel()

	params, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  name: custom-cm
  replicas: "3"
  secretName: acme-dns-token
  leaderElectionNamespace: cert-manager-ops
`)
	deploy, _ := yaml.Parse(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager
  namespace: cert-manager
  annotations:
    cert-manager.io/inject-ca-from: cert-manager/cert-manager-webhook-ca
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: cert-manager-controller
          args:
            - --v=2
            - --leader-election-namespace=kube-system
`)
	issuer, _ := yaml.Parse(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-prod
spec:
  acme:
    solvers:
      - dns01:
          cloudflare:
            apiTokenSecretRef:
              name: placeholder-secret
              key: api-token
`)
	featureCfg, _ := yaml.Parse(`apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: crds
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  enabled: true
  params:
    keep: true
`)

	replCfg, _ := yaml.Parse(`apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: propagate-params
replacements:
  - source:
      kind: ConfigMap
      name: package-params
      fieldPath: data.name
    targets:
      - select:
          kind: Deployment
        fieldPaths:
          - metadata.name
      - select:
          kind: Deployment
        fieldPaths:
          - metadata.annotations["cert-manager.io/inject-ca-from"]
        options:
          delimiter: "/"
          index: 1
  - source:
      kind: ConfigMap
      name: package-params
      fieldPath: data.replicas
    targets:
      - select:
          kind: Deployment
        fieldPaths:
          - spec.replicas
  - source:
      kind: ConfigMap
      name: package-params
      fieldPath: data.leaderElectionNamespace
    targets:
      - select:
          kind: Deployment
        fieldPaths:
          - spec.template.spec.containers.[name=cert-manager-controller].args.[--leader-election-namespace=.*]
        options:
          delimiter: "="
          index: 1
  - source:
      kind: ConfigMap
      name: package-params
      fieldPath: data.secretName
    targets:
      - select:
          group: cert-manager.io
          kind: ClusterIssuer
        fieldPaths:
          - spec.acme.solvers.0.dns01.cloudflare.apiTokenSecretRef.name
  - source:
      kind: ConfigMap
      name: package-params
      fieldPath: data.name
    targets:
      - select:
          kind: ApplyFeature
          name: crds
        fieldPaths:
          - spec.params.label
        options:
          create: true
`)

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{params, deploy, issuer, featureCfg},
		FunctionConfig: replCfg,
	}
	if err := catalog.NewApplyReplacements().Process(rl); err != nil {
		t.Fatalf("apply-replacements failed: %v", err)
	}
	for _, res := range rl.Results {
		if res.Severity == framework.Error {
			t.Fatalf("unexpected error result: %s", res.Message)
		}
	}

	if got := deploy.GetName(); got != "custom-cm" {
		t.Errorf("expected deployment name custom-cm, got %q", got)
	}
	if got := deploy.GetAnnotations()["cert-manager.io/inject-ca-from"]; got != "cert-manager/custom-cm" {
		t.Errorf("expected annotation cert-manager/custom-cm, got %q", got)
	}

	repNode, err := deploy.Pipe(yaml.Lookup("spec", "replicas"))
	if err != nil || repNode == nil {
		t.Fatalf("lookup spec.replicas: %v", err)
	}
	if repNode.YNode().Value != "3" || repNode.YNode().Tag != "!!int" {
		t.Errorf("expected integer replicas=3, got value=%q tag=%q", repNode.YNode().Value, repNode.YNode().Tag)
	}

	argsNode, err := deploy.Pipe(yaml.Lookup("spec", "template", "spec", "containers", "[name=cert-manager-controller]", "args"))
	if err != nil || argsNode == nil {
		t.Fatalf("lookup args: %v", err)
	}
	elems, _ := argsNode.Elements()
	if len(elems) != 2 || yaml.GetValue(elems[1]) != "--leader-election-namespace=cert-manager-ops" {
		t.Errorf("unexpected args: %v", argsNode.MustString())
	}

	secretRef, err := issuer.Pipe(yaml.Lookup("spec", "acme", "solvers", "0", "dns01", "cloudflare", "apiTokenSecretRef", "name"))
	if err != nil || yaml.GetValue(secretRef) != "acme-dns-token" {
		t.Errorf("expected acme-dns-token, got %v (err=%v)", secretRef, err)
	}

	labelNode, err := featureCfg.Pipe(yaml.Lookup("spec", "params", "label"))
	if err != nil || yaml.GetValue(labelNode) != "custom-cm" {
		t.Errorf("expected created ApplyFeature spec.params.label=custom-cm, got %v (err=%v)", labelNode, err)
	}
}

func TestApplyReplacements_RejectAndLocalConfigSafety(t *testing.T) {
	t.Parallel()

	src, _ := yaml.Parse(`apiVersion: v1
kind: Secret
metadata:
  name: my-real-secret
`)
	cm1, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: target-a
data:
  ref: old
`)
	cm2, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: target-b
data:
  ref: old
`)
	localCfg, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: local-only
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  ref: keep-me
`)
	replCfg, _ := yaml.Parse(`apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: test-reject
replacements:
  - source:
      kind: Secret
      name: my-real-secret
      fieldPath: metadata.name
    targets:
      - select: {}
        reject:
          - kind: ConfigMap
            name: target-b
        fieldPaths:
          - data.ref
`)

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{src, cm1, cm2, localCfg},
		FunctionConfig: replCfg,
	}
	if err := catalog.NewApplyReplacements().Process(rl); err != nil {
		t.Fatalf("process failed: %v", err)
	}

	if got := yaml.GetValue(mustLookup(t, cm1, "data", "ref")); got != "my-real-secret" {
		t.Errorf("expected target-a data.ref=my-real-secret, got %q", got)
	}
	if got := yaml.GetValue(mustLookup(t, cm2, "data", "ref")); got != "old" {
		t.Errorf("expected rejected target-b data.ref=old, got %q", got)
	}
	if got := yaml.GetValue(mustLookup(t, localCfg, "data", "ref")); got != "keep-me" {
		t.Errorf("expected unscoped select to skip local-config, got %q", got)
	}
}

func TestApplyReplacements_MissingSourceReportsError(t *testing.T) {
	t.Parallel()

	replCfg, _ := yaml.Parse(`apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: missing-src
replacements:
  - source:
      kind: ConfigMap
      name: does-not-exist
      fieldPath: data.foo
    targets:
      - select:
          kind: Deployment
        fieldPaths:
          - metadata.name
`)
	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{},
		FunctionConfig: replCfg,
	}
	if err := catalog.NewApplyReplacements().Process(rl); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rl.Results) != 1 || rl.Results[0].Severity != framework.Error {
		t.Fatalf("expected 1 error result, got %+v", rl.Results)
	}
	if !strings.Contains(rl.Results[0].Message, "matched no resources") {
		t.Errorf("unexpected message: %s", rl.Results[0].Message)
	}
}

func mustLookup(t *testing.T, node *yaml.RNode, path ...string) *yaml.RNode {
	t.Helper()
	got, err := node.Pipe(yaml.Lookup(path...))
	if err != nil || got == nil {
		t.Fatalf("lookup %v failed: %v", path, err)
	}
	return got
}
