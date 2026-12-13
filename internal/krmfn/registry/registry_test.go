package registry_test

import (
	"context"
	"errors"
	"testing"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
)

func TestNormalizeImageBase(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "with tag", input: "ghcr.io/kiln/apply-feature:v1.2.3", expected: "ghcr.io/kiln/apply-feature"},
		{name: "with digest", input: "ghcr.io/kiln/apply-feature@sha256:abcdef", expected: "ghcr.io/kiln/apply-feature"},
		{name: "registry with port and tag", input: "localhost:5000/fn/test:v1", expected: "localhost:5000/fn/test"},
		{name: "registry with port no tag", input: "localhost:5000/fn/test", expected: "localhost:5000/fn/test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := registry.NormalizeImageBase(tc.input); got != tc.expected {
				t.Fatalf("NormalizeImageBase(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestChainResolverAndContextCancellation(t *testing.T) {
	regA := registry.New()
	regB := registry.New()

	called := false
	regB.Register("ghcr.io/acme/custom", framework.ResourceListProcessorFunc(func(_ *framework.ResourceList) error {
		called = true
		return nil
	}))

	chain := registry.NewChainResolver(regA, regB)
	proc, err := chain.ResolveContext(context.Background(), "ghcr.io/acme/custom:v0.1.0")
	if err != nil {
		t.Fatalf("ResolveContext: %v", err)
	}
	if err := proc.ProcessContext(context.Background(), &framework.ResourceList{}); err != nil {
		t.Fatalf("ProcessContext: %v", err)
	}
	if !called {
		t.Fatalf("expected custom processor to be invoked")
	}

	if _, err := chain.ResolveContext(context.Background(), "ghcr.io/acme/missing:v1"); !errors.Is(err, registry.ErrUnknownFunction) {
		t.Fatalf("expected ErrUnknownFunction, got %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := proc.ProcessContext(cancelCtx, &framework.ResourceList{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
