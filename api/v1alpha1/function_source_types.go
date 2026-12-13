package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FunctionSourceSpec authorizes and configures an OCI registry source for custom WASI KRM functions.
type FunctionSourceSpec struct {
	// Registry is a glob pattern matching allowed Kptfile function image URIs (e.g. "ghcr.io/acme/kiln-fn/*").
	Registry string `json:"registry"`
	// RequireDigest enforces immutable @sha256:<digest> pinning (defaults to true).
	RequireDigest *bool `json:"requireDigest,omitempty"`
	// Insecure allows plain HTTP connections for self-hosted dev/homelab registries.
	Insecure bool `json:"insecure,omitempty"`
	// SecretPolicy controls Secret handling across the WASM boundary: redact (default), deny, or allow.
	SecretPolicy string `json:"secretPolicy,omitempty"`
	// SecretRef references a Kubernetes Secret (dockerconfigjson or username/password/token) in the same namespace.
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
	// Suspend disables matching against this FunctionSource without deleting it.
	Suspend bool `json:"suspend,omitempty"`
}

// ShouldRequireDigest returns whether @sha256 pinning is enforced (defaults to true).
func (s *FunctionSourceSpec) ShouldRequireDigest() bool {
	if s.RequireDigest == nil {
		return true
	}
	return *s.RequireDigest
}

// +kubebuilder:object:root=true

// FunctionSource declares an authorized OCI registry and pull credentials for custom WASI KRM functions.
type FunctionSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec FunctionSourceSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// FunctionSourceList contains a list of FunctionSource objects.
type FunctionSourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FunctionSource `json:"items"`
}

// DeepCopyInto copies the receiver into out.
func (in *FunctionSourceSpec) DeepCopyInto(out *FunctionSourceSpec) {
	*out = *in
	if in.RequireDigest != nil {
		v := *in.RequireDigest
		out.RequireDigest = &v
	}
	if in.SecretRef != nil {
		out.SecretRef = in.SecretRef.DeepCopy()
	}
}

// DeepCopy creates a deep copy of FunctionSourceSpec.
func (in *FunctionSourceSpec) DeepCopy() *FunctionSourceSpec {
	if in == nil {
		return nil
	}
	out := new(FunctionSourceSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *FunctionSource) DeepCopyInto(out *FunctionSource) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
}

// DeepCopy creates a deep copy of FunctionSource.
func (in *FunctionSource) DeepCopy() *FunctionSource {
	if in == nil {
		return nil
	}
	out := new(FunctionSource)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *FunctionSource) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies the receiver into out.
func (in *FunctionSourceList) DeepCopyInto(out *FunctionSourceList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]FunctionSource, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy creates a deep copy of FunctionSourceList.
func (in *FunctionSourceList) DeepCopy() *FunctionSourceList {
	if in == nil {
		return nil
	}
	out := new(FunctionSourceList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *FunctionSourceList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
