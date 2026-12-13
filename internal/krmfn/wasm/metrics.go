package wasm

import (
	"sync"
	"time"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	metricsOnce sync.Once

	// Dashboard: sum(rate(kiln_wasm_executions_total[5m])) by (image, outcome)
	// Alert: sum(rate(kiln_wasm_executions_total{outcome!="ok"}[5m])) / clamp_min(sum(rate(kiln_wasm_executions_total[5m])), 1) > 0.1
	wasmExecutionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kiln_wasm_executions_total",
		Help: "Total number of WASM KRM function executions by normalized image and outcome.",
	}, []string{"image", "outcome"})

	// Dashboard: histogram_quantile(0.95, sum(rate(kiln_wasm_execution_duration_seconds_bucket[5m])) by (le, image))
	wasmExecutionDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kiln_wasm_execution_duration_seconds",
		Help:    "Duration of WASM KRM function invocations in seconds.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15},
	}, []string{"image"})

	// Dashboard: sum(rate(kiln_wasm_cache_requests_total[5m])) by (tier, result)
	wasmCacheRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kiln_wasm_cache_requests_total",
		Help: "Total number of WASM compilation/blob cache lookups by tier and result.",
	}, []string{"tier", "result"})
)

// RegisterMetrics registers WASM Prometheus collectors on reg once.
func RegisterMetrics(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	metricsOnce.Do(func() {
		reg.MustRegister(wasmExecutionsTotal, wasmExecutionDuration, wasmCacheRequestsTotal)
	})
}

func observePolicyDenied() {
	wasmExecutionsTotal.WithLabelValues("denied", "policy_denied").Inc()
}

func observeExecution(image, outcome string, d time.Duration) {
	base := registry.NormalizeImageBase(image)
	if base == "" {
		base = "unknown"
	}
	wasmExecutionsTotal.WithLabelValues(base, outcome).Inc()
	wasmExecutionDuration.WithLabelValues(base).Observe(d.Seconds())
}

func observeCache(tier, result string) {
	wasmCacheRequestsTotal.WithLabelValues(tier, result).Inc()
}
