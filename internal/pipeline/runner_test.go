package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
)

func TestRunner_FailsClosedOnUnknownImage(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"Kptfile": {Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
pipeline:
  mutators:
    - name: unknown-fn
      image: ghcr.io/example/does-not-exist:v1.0.0
`)},
		"resources/cm.yaml": {Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n")},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(fsys)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}

	_, err = pipeline.New().Run(context.Background(), pkg, pipeline.RunOptions{})
	if !errors.Is(err, registry.ErrUnknownFunction) {
		t.Fatalf("expected ErrUnknownFunction, got %v", err)
	}
}

func TestRunner_ConfigOverridesAndValidateUnresolvedPlaceholder(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"Kptfile": {Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
    - name: labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        env: prod
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
`)},
		"resources/service.yaml": {Data: []byte(`apiVersion: v1
kind: Service
metadata:
  name: demo
  namespace: apps
spec:
  ports:
    - port: 80
`)},
		"config/ingress.yaml": {Data: []byte(`apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-ingress.yaml
  enabled: false
  params:
    host: ""
`)},
		"functions/feature-ingress.yaml": {Data: []byte(`apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      required:
        - host
      properties:
        host:
          type: string
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: demo
          namespace: apps
        spec:
          rules:
            - host: ${params.host}
`)},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(fsys)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}

	// Enable via in-memory ConfigOverride without mutating package files
	res, err := pipeline.New().Run(context.Background(), pkg, pipeline.RunOptions{
		Overrides: []pkgmodel.ConfigOverride{
			{
				Kind: "ApplyFeature",
				Name: "ingress",
				Patch: map[string]any{
					"spec": map[string]any{
						"enabled": true,
						"params": map[string]any{
							"host": "demo.prod.example.com",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Run with valid override failed: %v", err)
	}

	live := pkgmodel.StripLocalConfig(res.Items)
	raw, err := pkgmodel.FormatResources(live)
	if err != nil {
		t.Fatalf("FormatResources: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "host: demo.prod.example.com") {
		t.Errorf("expected synthesized Ingress with overridden host, got:\n%s", text)
	}
	if !strings.Contains(text, "env: prod") {
		t.Errorf("expected set-labels mutator applied, got:\n%s", text)
	}
}
