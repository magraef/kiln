package validate_test

import (
	"testing"

	"github.com/magraef/kiln/internal/krmfn/validate"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestValidateProcessorDetectsUnresolvedPlaceholders(t *testing.T) {
	node, err := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: demo
data:
  host: ${params.hostname}
`)
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}

	rl := &framework.ResourceList{Items: []*yaml.RNode{node}}
	if err := validate.New().Process(rl); err != nil {
		t.Fatalf("Process returned unexpected error: %v", err)
	}

	hasErr := false
	for _, r := range rl.Results {
		if r.Severity == framework.Error {
			hasErr = true
			break
		}
	}
	if !hasErr {
		t.Fatalf("expected unresolved placeholder error in rl.Results, got %+v", rl.Results)
	}
}

func TestValidateProcessorPassesCleanResources(t *testing.T) {
	node, err := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: clean
data:
  host: example.com
`)
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}

	rl := &framework.ResourceList{Items: []*yaml.RNode{node}}
	if err := validate.New().Process(rl); err != nil {
		t.Fatalf("Process returned unexpected error: %v", err)
	}
	for _, r := range rl.Results {
		if r.Severity == framework.Error {
			t.Fatalf("unexpected validation error: %+v", r)
		}
	}
}
