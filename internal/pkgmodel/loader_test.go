package pkgmodel_test

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
)

func TestLoadPackageFromFS_LoadsKptfileAndResources(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"Kptfile": {Data: []byte(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
`)},
		"resources/cm.yaml": {Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: app-cfg
data:
  key: val
---
apiVersion: v1
kind: Service
metadata:
  name: app-svc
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
		".git/config": {Data: []byte("ignored")},
		"README.md":   {Data: []byte("# ignored")},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(fsys)
	if err != nil {
		t.Fatalf("LoadPackageFromFS failed: %v", err)
	}
	if pkg.Kptfile.Metadata.Name != "demo" {
		t.Fatalf("expected package name demo, got %q", pkg.Kptfile.Metadata.Name)
	}
	if len(pkg.Resources) != 3 {
		t.Fatalf("expected 3 KRM resources, got %d", len(pkg.Resources))
	}

	// Verify deterministic path/index annotations
	if got := pkgmodel.PathAnnotation(pkg.Resources[0]); got != "config/ingress.yaml" {
		t.Errorf("expected first resource path config/ingress.yaml, got %q", got)
	}
	if got := pkg.Resources[1].GetAnnotations()[kioutil.IndexAnnotation]; got != "0" {
		t.Errorf("expected first doc index 0, got %q", got)
	}
	if got := pkg.Resources[2].GetAnnotations()[kioutil.IndexAnnotation]; got != "1" {
		t.Errorf("expected second doc index 1, got %q", got)
	}

	// Strip local-config
	live := pkgmodel.StripLocalConfig(pkg.Resources)
	if len(live) != 2 {
		t.Fatalf("expected 2 non-local-config resources, got %d", len(live))
	}
}

func TestLoadPackageFromFS_MissingKptfile(t *testing.T) {
	t.Parallel()

	_, err := pkgmodel.LoadPackageFromFS(fstest.MapFS{})
	if !errors.Is(err, pkgmodel.ErrMissingKptfile) {
		t.Fatalf("expected ErrMissingKptfile, got %v", err)
	}
}

func TestApplyConfigOverrides(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"Kptfile": {Data: []byte("apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: demo\n")},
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
    tls:
      enabled: false
`)},
	}

	pkg, err := pkgmodel.LoadPackageFromFS(fsys)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}

	err = pkgmodel.ApplyConfigOverrides(pkg.Resources, []pkgmodel.ConfigOverride{
		{
			Kind: "ApplyFeature",
			Name: "ingress",
			Patch: map[string]any{
				"spec": map[string]any{
					"enabled": true,
					"params": map[string]any{
						"host": "demo.example.com",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ApplyConfigOverrides failed: %v", err)
	}

	if got := pkgmodel.PathAnnotation(pkg.Resources[0]); got != "config/ingress.yaml" {
		t.Errorf("expected path annotation preserved after override, got %q", got)
	}

	m, err := pkgmodel.NodeToMap(pkg.Resources[0])
	if err != nil {
		t.Fatalf("NodeToMap: %v", err)
	}
	spec := m["spec"].(map[string]any)
	if spec["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", spec["enabled"])
	}
	params := spec["params"].(map[string]any)
	if params["host"] != "demo.example.com" {
		t.Errorf("expected host=demo.example.com, got %v", params["host"])
	}
	tls := params["tls"].(map[string]any)
	if tls["enabled"] != false {
		t.Errorf("expected untouched nested tls.enabled=false preserved, got %v", tls["enabled"])
	}

	// Non-matching override returns ErrOverrideNotMatched
	err = pkgmodel.ApplyConfigOverrides(pkg.Resources, []pkgmodel.ConfigOverride{
		{Kind: "ApplyFeature", Name: "missing", Patch: map[string]any{"spec": map[string]any{"enabled": true}}},
	})
	if !errors.Is(err, pkgmodel.ErrOverrideNotMatched) {
		t.Errorf("expected ErrOverrideNotMatched, got %v", err)
	}

	// FormatResources strips internal reader annotations
	out, err := pkgmodel.FormatResources(pkg.Resources)
	if err != nil {
		t.Fatalf("FormatResources: %v", err)
	}
	if strings.Contains(string(out), kioutil.PathAnnotation) || strings.Contains(string(out), kioutil.IndexAnnotation) {
		t.Errorf("expected FormatResources to strip internal kpt annotations, got:\n%s", string(out))
	}
}
