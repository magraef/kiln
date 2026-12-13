package wasm

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	metricsOnce sync.Once

	wasmExecutionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kiln_wasm_executions_total",
		Help: "Total number of WASM KRM function executions by image and outcome.",
	}, []string{"image", "outcome"})

	wasmExecutionDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kiln_wasm_execution_duration_seconds",
		Help:    "Duration of WASM KRM function invocations in seconds.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15},
	}, []string{"image"})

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

func observeExecution(image, outcome string, d time.Duration) {
	wasmExecutionsTotal.WithLabelValues(image, outcome).Inc()
	wasmExecutionDuration.WithLabelValues(image).Observe(d.Seconds())
}

func observeCache(tier, result string) {
	wasmCacheRequestsTotal.WithLabelValues(tier, result).Inc()
}
