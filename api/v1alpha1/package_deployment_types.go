package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SourceReference points a PackageDeployment to a PackageSource.
type SourceReference struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// NamespacedNameRef references another PackageDeployment for App-of-Apps ordering.
type NamespacedNameRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// ConfigOverrideSpec defines an in-memory patch targeting an ApplyFeature or local-config functionConfig.
type ConfigOverrideSpec struct {
	APIVersion string               `json:"apiVersion,omitempty"`
	Kind       string               `json:"kind"`
	Name       string               `json:"name"`
	Namespace  string               `json:"namespace,omitempty"`
	Patch      runtime.RawExtension `json:"patch"`
}

// DecryptionSpec configures ephemeral in-memory secret decryption during reconciliation.
type DecryptionSpec struct {
	Provider  string                `json:"provider"`
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
}

// InventoryEntry tracks a single cluster resource owned by a PackageDeployment.
type InventoryEntry struct {
	Group     string `json:"group,omitempty"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Wave      int    `json:"wave,omitempty"`
	SpecHash  string `json:"specHash,omitempty"`
}

// PackageDeploymentSpec defines the desired state of a reconciled Kpt package.
type PackageDeploymentSpec struct {
	SourceRef       SourceReference      `json:"sourceRef"`
	Path            string               `json:"path,omitempty"`
	TargetNamespace string               `json:"targetNamespace,omitempty"`
	Interval        metav1.Duration      `json:"interval,omitempty"`
	RetryInterval   *metav1.Duration     `json:"retryInterval,omitempty"`
	Timeout         *metav1.Duration     `json:"timeout,omitempty"`
	Suspend         bool                 `json:"suspend,omitempty"`
	Prune           *bool                `json:"prune,omitempty"`
	Force           bool                 `json:"force,omitempty"`
	Wait            *bool                `json:"wait,omitempty"`
	DependsOn       []NamespacedNameRef  `json:"dependsOn,omitempty"`
	ConfigOverrides []ConfigOverrideSpec `json:"configOverrides,omitempty"`
	Decryption      *DecryptionSpec      `json:"decryption,omitempty"`
}

// ShouldPrune returns whether orphaned resources should be pruned (defaults to true).
func (s *PackageDeploymentSpec) ShouldPrune() bool {
	if s.Prune == nil {
		return true
	}
	return *s.Prune
}

// ShouldWait returns whether reconciliation should wait for kstatus readiness (defaults to true).
func (s *PackageDeploymentSpec) ShouldWait() bool {
	if s.Wait == nil {
		return true
	}
	return *s.Wait
}

// EffectiveInterval returns the reconciliation interval or a 10-minute default.
func (s *PackageDeploymentSpec) EffectiveInterval() time.Duration {
	if s.Interval.Duration > 0 {
		return s.Interval.Duration
	}
	return 10 * time.Minute
}

// EffectiveRetryInterval returns the retry interval on error or a 30-second default.
func (s *PackageDeploymentSpec) EffectiveRetryInterval() time.Duration {
	if s.RetryInterval != nil && s.RetryInterval.Duration > 0 {
		return s.RetryInterval.Duration
	}
	return 30 * time.Second
}

// EffectiveTimeout returns the apply/health timeout or a 5-minute default.
func (s *PackageDeploymentSpec) EffectiveTimeout() time.Duration {
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		return s.Timeout.Duration
	}
	return 5 * time.Minute
}

// PackageDeploymentStatus records observed reconciliation state and owned resource inventory.
type PackageDeploymentStatus struct {
	ObservedGeneration     int64              `json:"observedGeneration,omitempty"`
	LastAttemptedRevision  string             `json:"lastAttemptedRevision,omitempty"`
	LastAppliedRevision    string             `json:"lastAppliedRevision,omitempty"`
	ConfigHash             string             `json:"configHash,omitempty"`
	LastAppliedKey         string             `json:"lastAppliedKey,omitempty"`
	LastReconcileTime      *metav1.Time       `json:"lastReconcileTime,omitempty"`
	LastHandledReconcileAt string             `json:"lastHandledReconcileAt,omitempty"`
	Inventory              []InventoryEntry   `json:"inventory,omitempty"`
	Conditions             []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// PackageDeployment reconciles a Kpt package from a PackageSource onto the target cluster.
type PackageDeployment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PackageDeploymentSpec   `json:"spec,omitempty"`
	Status PackageDeploymentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PackageDeploymentList contains a list of PackageDeployment objects.
type PackageDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PackageDeployment `json:"items"`
}

// DeepCopyInto copies the receiver into out.
func (in *ConfigOverrideSpec) DeepCopyInto(out *ConfigOverrideSpec) {
	*out = *in
	in.Patch.DeepCopyInto(&out.Patch)
}

// DeepCopy creates a deep copy of ConfigOverrideSpec.
func (in *ConfigOverrideSpec) DeepCopy() *ConfigOverrideSpec {
	if in == nil {
		return nil
	}
	out := new(ConfigOverrideSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *DecryptionSpec) DeepCopyInto(out *DecryptionSpec) {
	*out = *in
	if in.SecretRef != nil {
		out.SecretRef = in.SecretRef.DeepCopy()
	}
}

// DeepCopy creates a deep copy of DecryptionSpec.
func (in *DecryptionSpec) DeepCopy() *DecryptionSpec {
	if in == nil {
		return nil
	}
	out := new(DecryptionSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageDeploymentSpec) DeepCopyInto(out *PackageDeploymentSpec) {
	*out = *in
	if in.RetryInterval != nil {
		val := *in.RetryInterval
		out.RetryInterval = &val
	}
	if in.Timeout != nil {
		val := *in.Timeout
		out.Timeout = &val
	}
	if in.Prune != nil {
		val := *in.Prune
		out.Prune = &val
	}
	if in.Wait != nil {
		val := *in.Wait
		out.Wait = &val
	}
	if in.DependsOn != nil {
		out.DependsOn = make([]NamespacedNameRef, len(in.DependsOn))
		copy(out.DependsOn, in.DependsOn)
	}
	if in.ConfigOverrides != nil {
		out.ConfigOverrides = make([]ConfigOverrideSpec, len(in.ConfigOverrides))
		for i := range in.ConfigOverrides {
			in.ConfigOverrides[i].DeepCopyInto(&out.ConfigOverrides[i])
		}
	}
	if in.Decryption != nil {
		out.Decryption = in.Decryption.DeepCopy()
	}
}

// DeepCopy creates a deep copy of PackageDeploymentSpec.
func (in *PackageDeploymentSpec) DeepCopy() *PackageDeploymentSpec {
	if in == nil {
		return nil
	}
	out := new(PackageDeploymentSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageDeploymentStatus) DeepCopyInto(out *PackageDeploymentStatus) {
	*out = *in
	if in.LastReconcileTime != nil {
		t := *in.LastReconcileTime
		out.LastReconcileTime = &t
	}
	if in.Inventory != nil {
		out.Inventory = make([]InventoryEntry, len(in.Inventory))
		copy(out.Inventory, in.Inventory)
	}
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

// DeepCopy creates a deep copy of PackageDeploymentStatus.
func (in *PackageDeploymentStatus) DeepCopy() *PackageDeploymentStatus {
	if in == nil {
		return nil
	}
	out := new(PackageDeploymentStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (in *PackageDeployment) DeepCopyInto(out *PackageDeployment) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a deep copy of PackageDeployment.
func (in *PackageDeployment) DeepCopy() *PackageDeployment {
	if in == nil {
		return nil
	}
	out := new(PackageDeployment)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *PackageDeployment) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies the receiver into out.
func (in *PackageDeploymentList) DeepCopyInto(out *PackageDeploymentList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]PackageDeployment, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy creates a deep copy of PackageDeploymentList.
func (in *PackageDeploymentList) DeepCopy() *PackageDeploymentList {
	if in == nil {
		return nil
	}
	out := new(PackageDeploymentList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *PackageDeploymentList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
