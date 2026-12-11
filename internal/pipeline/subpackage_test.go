package pipeline_test

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type stubDecrypter struct {
	plain string
}

func (s stubDecrypter) DecryptYAML(_ context.Context, _ []byte) ([]byte, error) {
	return []byte(s.plain), nil
}

func TestRunner_SubpackageDepthFirstAndTreeOverrides(t *testing.T) {
	t.Parallel()

	memFS := fstest.MapFS{
		"Kptfile": &fstest.MapFile{Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: cert-manager-wrapper
pipeline:
  mutators:
    - name: propagate-issuer-secret
      image: ghcr.io/kptdev/krm-functions-catalog/apply-replacements:v0.1.1
      configPath: extra/replacements.yaml
    - name: org-labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        managed-by: platform-team
`)},
		"extra/issuer.yaml": &fstest.MapFile{Data: []byte(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-prod
spec:
  acme:
    email: ops@example.com
    solvers:
      - dns01:
          cloudflare:
            apiTokenSecretRef:
              name: placeholder
              key: api-token
`)},
		"extra/secret.yaml": &fstest.MapFile{Data: []byte(`apiVersion: v1
kind: Secret
metadata:
  name: cloudflare-prod-token
  namespace: cert-manager
stringData:
  api-token: super-secret
`)},
		"extra/replacements.yaml": &fstest.MapFile{Data: []byte(`apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: propagate-issuer-secret
  annotations:
    config.kubernetes.io/local-config: "true"
replacements:
  - source:
      kind: Secret
      name: cloudflare-prod-token
      fieldPath: metadata.name
    targets:
      - select:
          group: cert-manager.io
          kind: ClusterIssuer
        fieldPaths:
          - spec.acme.solvers.0.dns01.cloudflare.apiTokenSecretRef.name
`)},
		"upstream/Kptfile": &fstest.MapFile{Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: cert-manager
pipeline:
  mutators:
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
`)},
		"upstream/config/params.yaml": &fstest.MapFile{Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  name: cert-manager
  replicas: "1"
`)},
		"upstream/resources/deployment.yaml": &fstest.MapFile{Data: []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager # kpt-set: ${name}
  namespace: cert-manager
spec:
  replicas: 1 # kpt-set: ${replicas}
`)},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(memFS)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}
	if len(pkg.Subpackages) != 1 || pkg.Subpackages[0].Subpath != "upstream" {
		t.Fatalf("expected 1 subpackage 'upstream', got %+v", pkg.Subpackages)
	}

	runner := pipeline.New()
	res, err := runner.Run(context.Background(), pkg, pipeline.RunOptions{
		Overrides: []pkgmodel.ConfigOverride{
			{
				Kind: "ConfigMap",
				Name: "package-params",
				Patch: map[string]any{
					"data": map[string]any{
						"name":     "cm-prod",
						"replicas": "3",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}

	live := pkgmodel.StripLocalConfig(res.Items)
	var foundDeploy, foundIssuer bool
	for _, item := range live {
		if item.GetLabels()["managed-by"] != "platform-team" {
			t.Errorf("expected parent set-labels applied to %s/%s", item.GetKind(), item.GetName())
		}
		switch item.GetKind() {
		case "Deployment":
			foundDeploy = true
			if item.GetName() != "cm-prod" {
				t.Errorf("expected subpackage Deployment renamed to cm-prod, got %q", item.GetName())
			}
			repNode, _ := item.Pipe(yaml.Lookup("spec", "replicas"))
			if repNode == nil || repNode.YNode().Value != "3" || repNode.YNode().Tag != "!!int" {
				t.Errorf("expected replicas=3 (int), got %v", repNode)
			}
		case "ClusterIssuer":
			foundIssuer = true
			refNode, _ := item.Pipe(yaml.Lookup("spec", "acme", "solvers", "0", "dns01", "cloudflare", "apiTokenSecretRef", "name"))
			if refNode == nil || yaml.GetValue(refNode) != "cloudflare-prod-token" {
				t.Errorf("expected ClusterIssuer secretRef updated by parent replacement, got %v", refNode)
			}
		}
	}
	if !foundDeploy || !foundIssuer {
		t.Fatalf("expected both Deployment=%v and ClusterIssuer=%v in rendered output", foundDeploy, foundIssuer)
	}
}

func TestRunner_PrePipelineEphemeralSOPSDecryptionForLocalConfig(t *testing.T) {
	t.Parallel()

	memFS := fstest.MapFS{
		"Kptfile": &fstest.MapFile{Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: secret-params-pkg
pipeline:
  mutators:
    - name: apply-secret-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: secrets/params.enc.yaml
`)},
		"secrets/params.enc.yaml": &fstest.MapFile{Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: secret-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  acmeEmail: ENC[AES256_GCM,data:ciphertext]
sops:
  version: 3.9.0
`)},
		"resources/issuer.yaml": &fstest.MapFile{Data: []byte(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt
spec:
  acme:
    email: placeholder@example.com # kpt-set: ${acmeEmail}
`)},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(memFS)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}

	runner := pipeline.New()

	// Without decrypter, ciphertext stays encrypted (safe for default `kiln render`).
	noDecRes, err := runner.Run(context.Background(), pkg, pipeline.RunOptions{})
	if err != nil {
		t.Fatalf("Run without decrypter failed: %v", err)
	}
	liveNoDec := pkgmodel.StripLocalConfig(noDecRes.Items)
	emailNoDec, _ := liveNoDec[0].Pipe(yaml.Lookup("spec", "acme", "email"))
	if !strings.HasPrefix(yaml.GetValue(emailNoDec), "ENC[") {
		t.Errorf("expected ciphertext without decrypter, got %q", yaml.GetValue(emailNoDec))
	}

	// With decrypter supplied, local-config is decrypted ephemerally before mutators run.
	dec := stubDecrypter{
		plain: `apiVersion: v1
kind: ConfigMap
metadata:
  name: secret-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  acmeEmail: security@acme.example
`,
	}
	withDecRes, err := runner.Run(context.Background(), pkg, pipeline.RunOptions{Decrypter: dec})
	if err != nil {
		t.Fatalf("Run with decrypter failed: %v", err)
	}
	liveWithDec := pkgmodel.StripLocalConfig(withDecRes.Items)
	emailWithDec, _ := liveWithDec[0].Pipe(yaml.Lookup("spec", "acme", "email"))
	if got := yaml.GetValue(emailWithDec); got != "security@acme.example" {
		t.Errorf("expected decrypted email security@acme.example, got %q", got)
	}
}
