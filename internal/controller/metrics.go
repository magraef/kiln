// Package controller implements the lightweight cacheless GitOps reconcilers for kilnd.
package controller

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	metricsOnce sync.Once

	// Dashboard: histogram_quantile(0.95, sum(rate(kiln_reconcile_duration_seconds_bucket[5m])) by (le, controller, result))
	// Alert: sum(rate(kiln_reconcile_duration_seconds_count{result="error"}[5m])) by (controller) / clamp_min(sum(rate(kiln_reconcile_duration_seconds_count[5m])) by (controller), 1) > 0.1
	reconcileDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "kiln_reconcile_duration_seconds",
			Help:    "Duration of Kiln controller reconciliations in seconds.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		},
		[]string{"controller", "result"},
	)

	// Dashboard: sum(kiln_package_ready) / count(kiln_package_ready)
	// Alert: kiln_package_ready == 0 for 10m
	packageReadyGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kiln_package_ready",
			Help: "Readiness status of a PackageDeployment (1 = Ready, 0 = NotReady).",
		},
		[]string{"namespace", "name"},
	)

	// Dashboard: sum(kiln_source_ready) / count(kiln_source_ready)
	// Alert: kiln_source_ready == 0 for 10m
	sourceReadyGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kiln_source_ready",
			Help: "Readiness status of a PackageSource (1 = Ready, 0 = NotReady).",
		},
		[]string{"namespace", "name"},
	)

	// Dashboard: sum(kiln_resources_managed) by (namespace)
	resourcesManagedGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kiln_resources_managed",
			Help: "Number of Kubernetes resources currently tracked in a PackageDeployment inventory.",
		},
		[]string{"namespace", "name"},
	)
)

// RegisterMetrics registers controller Prometheus collectors on reg once.
func RegisterMetrics(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	metricsOnce.Do(func() {
		reg.MustRegister(
			reconcileDurationSeconds,
			packageReadyGauge,
			sourceReadyGauge,
			resourcesManagedGauge,
		)
	})
}
