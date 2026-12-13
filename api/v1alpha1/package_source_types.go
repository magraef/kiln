package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// LocalObjectReference references an object (such as a Secret) in the same namespace
// or, when Namespace is set, in the controller's global secret namespace (e.g. kiln-system).
type LocalObjectReference struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// GitRef selects a Git branch, tag, or commit SHA.
type GitRef struct {
	Branch string `json:"branch,omitempty"`
	Tag    string `json:"tag,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// GitSource configures fetching a Kpt package repository over Git.
type GitSource struct {
	URL        string                `json:"url"`
	Ref        GitRef                `json:"ref,omitempty"`
	SecretRef  *LocalObjectReference `json:"secretRef,omitempty"`
	SparsePath string                `json:"sparsePath,omitempty"`
}

// OCIRef selects an OCI tag, immutable digest, or semver selector.
type OCIRef struct {
	Tag    string `json:"tag,omitempty"`
	Digest string `json:"digest,omitempty"`
	Semver string `json:"semver,omitempty"`
}

// OCISource configures fetching a Kpt package artifact from an OCI registry.
type OCISource struct {
	URL       string                `json:"url"`
	Ref       OCIRef                `json:"ref,omitempty"`
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
	Insecure  bool                  `json:"insecure,omitempty"`
}

// PackageSourceSpec defines the upstream repository or OCI artifact polled by kilnd.
type PackageSourceSpec struct {
	Interval metav1.Duration `json:"interval,omitempty"`
	Suspend  bool            `json:"suspend,omitempty"`
	Git      *GitSource      `json:"git,omitempty"`
	OCI      *OCISource      `json:"oci,omitempty"`
}

// EffectiveInterval returns the configured poll interval or a sensible 5-minute default.
func (s *PackageSourceSpec) EffectiveInterval() time.Duration {
	if s.Interval.Duration > 0 {
		return s.Interval.Duration
	}
	return 5 * time.Minute
}

// Artifact records metadata for the latest fetched package archive.
type Artifact struct {
	Revision       string      `json:"revision"`
	Digest         string      `json:"digest"`
	Message        string      `json:"message,omitempty"`
	Author         string      `json:"author,omitempty"`
	LastUpdateTime metav1.Time `json:"lastUpdateTime"`
	Size           int64       `json:"size"`
}

// PackageSourceStatus records observed state for a PackageSource.
type PackageSourceStatus struct {
	ObservedGeneration     int64              `json:"observedGeneration,omitempty"`
	LastHandledReconcileAt string             `json:"lastHandledReconcileAt,omitempty"`
	Artifact               *Artifact          `json:"artifact,omitempty"`
	Conditions             []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// PackageSource represents an OCI or Git source of Kpt packages reconciled by kilnd.
type PackageSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PackageSourceSpec   `json:"spec,omitempty"`
	Status PackageSourceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PackageSourceList contains a list of PackageSource objects.
type PackageSourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PackageSource `json:"items"`
}

// DeepCopyInto copies the receiver into out.
func (in *LocalObjectReference) DeepCopyInto(out *LocalObjectReference) {
	*out = *in
}

// DeepCopy creates a deep copy of LocalObjectReference.
func (in *LocalObjectReference) DeepCopy() *LocalObjectReference {
	if in == nil {
		return nil
	}
	out := new(LocalObjectReference)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *GitSource) DeepCopyInto(out *GitSource) {
	*out = *in
	if in.SecretRef != nil {
		out.SecretRef = in.SecretRef.DeepCopy()
	}
}

// DeepCopy creates a deep copy of GitSource.
func (in *GitSource) DeepCopy() *GitSource {
	if in == nil {
		return nil
	}
	out := new(GitSource)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *OCISource) DeepCopyInto(out *OCISource) {
	*out = *in
	if in.SecretRef != nil {
		out.SecretRef = in.SecretRef.DeepCopy()
	}
}

// DeepCopy creates a deep copy of OCISource.
func (in *OCISource) DeepCopy() *OCISource {
	if in == nil {
		return nil
	}
	out := new(OCISource)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageSourceSpec) DeepCopyInto(out *PackageSourceSpec) {
	*out = *in
	if in.Git != nil {
		out.Git = in.Git.DeepCopy()
	}
	if in.OCI != nil {
		out.OCI = in.OCI.DeepCopy()
	}
}

// DeepCopy creates a deep copy of PackageSourceSpec.
func (in *PackageSourceSpec) DeepCopy() *PackageSourceSpec {
	if in == nil {
		return nil
	}
	out := new(PackageSourceSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *Artifact) DeepCopyInto(out *Artifact) {
	*out = *in
	in.LastUpdateTime.DeepCopyInto(&out.LastUpdateTime)
}

// DeepCopy creates a deep copy of Artifact.
func (in *Artifact) DeepCopy() *Artifact {
	if in == nil {
		return nil
	}
	out := new(Artifact)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageSourceStatus) DeepCopyInto(out *PackageSourceStatus) {
	*out = *in
	if in.Artifact != nil {
		out.Artifact = in.Artifact.DeepCopy()
	}
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

// DeepCopy creates a deep copy of PackageSourceStatus.
func (in *PackageSourceStatus) DeepCopy() *PackageSourceStatus {
	if in == nil {
		return nil
	}
	out := new(PackageSourceStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageSource) DeepCopyInto(out *PackageSource) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a deep copy of PackageSource.
func (in *PackageSource) DeepCopy() *PackageSource {
	if in == nil {
		return nil
	}
	out := new(PackageSource)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *PackageSource) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies the receiver into out.
func (in *PackageSourceList) DeepCopyInto(out *PackageSourceList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]PackageSource, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy creates a deep copy of PackageSourceList.
func (in *PackageSourceList) DeepCopy() *PackageSourceList {
	if in == nil {
		return nil
	}
	out := new(PackageSourceList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *PackageSourceList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
