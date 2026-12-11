// Package registry maps Kptfile KRM function OCI image URIs to compiled-in
// in-process Go ResourceListProcessors.
package registry

import (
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
