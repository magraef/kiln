// Package registry maps Kptfile KRM function OCI image URIs to compiled-in
// in-process Go ResourceListProcessors.
package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"

	fnv1alpha1 "github.com/magraef/kiln/api/fn/v1alpha1"
	"github.com/magraef/kiln/internal/krmfn/applyfeature"
	"github.com/magraef/kiln/internal/krmfn/catalog"
	"github.com/magraef/kiln/internal/krmfn/checksum"
	"github.com/magraef/kiln/internal/krmfn/validate"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
)

// ErrUnknownFunction is returned when a Kptfile references an OCI function image
// that has no registered in-process processor.
var ErrUnknownFunction = errors.New("registry: unknown krm function image")

// ContextProcessor processes a KRM ResourceList with cancellation and deadline support.
type ContextProcessor interface {
	ProcessContext(ctx context.Context, rl *framework.ResourceList) error
}

// ContextProcessorFunc adapts a function to ContextProcessor.
type ContextProcessorFunc func(ctx context.Context, rl *framework.ResourceList) error

// ProcessContext implements ContextProcessor.
func (f ContextProcessorFunc) ProcessContext(ctx context.Context, rl *framework.ResourceList) error {
	return f(ctx, rl)
}

var (
	_ ContextProcessor = ContextProcessorFunc(nil)
	_ Resolver         = (*ChainResolver)(nil)
	_ Resolver         = (*Registry)(nil)
)

// AdaptProcessor wraps a synchronous framework.ResourceListProcessor as a ContextProcessorFunc.
func AdaptProcessor(p framework.ResourceListProcessor) ContextProcessorFunc {
	return ContextProcessorFunc(func(ctx context.Context, rl *framework.ResourceList) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return p.Process(rl)
	})
}

// Resolver resolves a Kptfile function image URI to a context-aware processor.
type Resolver interface {
	ResolveContext(ctx context.Context, image string) (ContextProcessor, error)
}

// ChainResolver tries each Resolver in order, falling through only when a resolver
// returns an error wrapping ErrUnknownFunction.
type ChainResolver struct {
	resolvers []Resolver
}

// NewChainResolver constructs a Resolver that checks resolvers sequentially.
func NewChainResolver(resolvers ...Resolver) *ChainResolver {
	filtered := make([]Resolver, 0, len(resolvers))
	for _, r := range resolvers {
		if r != nil {
			filtered = append(filtered, r)
		}
	}
	return &ChainResolver{resolvers: filtered}
}

// ResolveContext implements Resolver.
func (c *ChainResolver) ResolveContext(ctx context.Context, image string) (ContextProcessor, error) {
	var lastErr error
	for _, r := range c.resolvers {
		proc, err := r.ResolveContext(ctx, image)
		if err == nil {
			return proc, nil
		}
		if !errors.Is(err, ErrUnknownFunction) {
			return nil, err
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w %q", ErrUnknownFunction, image)
}

// Registry maps normalized OCI image base URIs (without tag or digest) to in-process processors.
type Registry struct {
	processors map[string]framework.ResourceListProcessor
}

// New returns an empty Registry.
func New() *Registry {
	return &Registry{
		processors: map[string]framework.ResourceListProcessor{},
	}
}

// Default returns a Registry pre-populated with all built-in Kiln and Kpt catalog functions.
func Default() *Registry {
	r := New()
	r.Register(fnv1alpha1.ImageApplyFeature, applyfeature.New())
	r.Register(fnv1alpha1.ImagePodChecksum, checksum.New())
	r.Register(fnv1alpha1.ImageValidateFeatures, validate.New())

	for _, prefix := range []string{
		"ghcr.io/kptdev/krm-functions-catalog",
		"gcr.io/kpt-fn",
	} {
		r.Register(prefix+"/set-namespace", catalog.NewSetNamespace())
		r.Register(prefix+"/set-labels", catalog.NewSetLabels())
		r.Register(prefix+"/set-annotations", catalog.NewSetAnnotations())
		r.Register(prefix+"/search-replace", catalog.NewSearchReplace())
		r.Register(prefix+"/apply-replacements", catalog.NewApplyReplacements())
		r.Register(prefix+"/apply-setters", catalog.NewApplySetters())
	}
	return r
}

// Register binds an image URI (tag/digest automatically stripped) to a processor.
func (r *Registry) Register(image string, proc framework.ResourceListProcessor) {
	if r.processors == nil {
		r.processors = map[string]framework.ResourceListProcessor{}
	}
	r.processors[NormalizeImageBase(image)] = proc
}

// Resolve returns the compiled-in processor for the given Kptfile image URI,
// or an error wrapping ErrUnknownFunction if no processor is registered.
func (r *Registry) Resolve(image string) (framework.ResourceListProcessor, error) {
	base := NormalizeImageBase(image)
	proc, ok := r.processors[base]
	if !ok {
		return nil, fmt.Errorf(
			"%w %q: not compiled into in-process registry (supported: kiln-fn/* and kpt catalog set-namespace/set-labels/set-annotations/search-replace/apply-replacements/apply-setters)",
			ErrUnknownFunction,
			image,
		)
	}
	return proc, nil
}

// ResolveContext implements Resolver by wrapping the compiled-in processor with context awareness.
func (r *Registry) ResolveContext(ctx context.Context, image string) (ContextProcessor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	proc, err := r.Resolve(image)
	if err != nil {
		return nil, err
	}
	return AdaptProcessor(proc), nil
}

// NormalizeImageBase strips any `@digest` and `:tag` suffix from an OCI image URI.
func NormalizeImageBase(image string) string {
	s := strings.TrimSpace(image)
	if atIdx := strings.IndexByte(s, '@'); atIdx >= 0 {
		s = s[:atIdx]
	}
	lastSlash := strings.LastIndexByte(s, '/')
	if colonIdx := strings.LastIndexByte(s, ':'); colonIdx > lastSlash {
		s = s[:colonIdx]
	}
	return s
}
