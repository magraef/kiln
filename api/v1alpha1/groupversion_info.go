package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// GroupName is the Kubernetes API group for Kiln CRDs.
	GroupName = "kiln.dev"
	// Version is the API version for Kiln CRDs.
	Version = "v1alpha1"

	// KindPackageDeployment is the Kubernetes Kind for PackageDeployment resources.
	KindPackageDeployment = "PackageDeployment"

	// FinalizerName protects PackageDeployments during deletion until owned resources are pruned.
	FinalizerName = "kiln.dev/finalizer"

	// ReconcileRequestedAtAnnotation triggers an immediate reconciliation when patched with a new timestamp.
	ReconcileRequestedAtAnnotation = "kiln.dev/reconcile-requested-at"

	// ConditionReady reports whether a PackageSource or PackageDeployment has successfully reconciled.
	ConditionReady = "Ready"
	// ConditionStalled reports whether reconciliation is blocked on a persistent error or dependency.
	ConditionStalled = "Stalled"
	// ConditionReconciling reports whether reconciliation is actively in progress.
	ConditionReconciling = "Reconciling"
)

var (
	// GroupVersion is the group version used to register Kiln CRD objects.
	GroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

	// SchemeBuilder registers Kiln v1alpha1 types with a runtime.Scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds all Kiln v1alpha1 CRD types to the given runtime.Scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&PackageSource{},
		&PackageSourceList{},
		&PackageDeployment{},
		&PackageDeploymentList{},
		&FunctionSource{},
		&FunctionSourceList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
