// Package controller implements the lightweight cacheless GitOps reconcilers for kilnd.
package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	reconcileDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "kiln_reconcile_duration_seconds",
			Help:    "Duration of Kiln controller reconciliations in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"controller", "result"},
	)

	packageReadyGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kiln_package_ready",
			Help: "Readiness status of a PackageDeployment (1 = Ready, 0 = NotReady).",
		},
		[]string{"namespace", "name"},
	)

	resourcesManagedGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kiln_resources_managed",
			Help: "Number of Kubernetes resources currently tracked in a PackageDeployment inventory.",
		},
		[]string{"namespace", "name"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		reconcileDurationSeconds,
		packageReadyGauge,
		resourcesManagedGauge,
	)
}
