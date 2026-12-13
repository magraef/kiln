package ui

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	uiMetricsOnce sync.Once

	// Dashboard: sum(rate(kiln_ui_http_requests_total[5m])) by (route, status_class)
	// Alert: sum(rate(kiln_ui_http_requests_total{status_class="5xx"}[5m])) / clamp_min(sum(rate(kiln_ui_http_requests_total[5m])), 1) > 0.05
	uiHTTPRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "kiln_ui_http_requests_total",
			Help: "Total number of HTTP requests served by the kilnd UI.",
		},
		[]string{"method", "route", "status_class"},
	)

	// Dashboard: histogram_quantile(0.95, sum(rate(kiln_ui_http_request_duration_seconds_bucket[5m])) by (le, route))
	uiHTTPRequestDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "kiln_ui_http_request_duration_seconds",
			Help:    "Duration of non-streaming kilnd UI HTTP requests in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "route"},
	)

	// Dashboard: kiln_ui_sse_subscribers
	uiSSESubscribers = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "kiln_ui_sse_subscribers",
			Help: "Current number of active SSE event subscribers connected to the kilnd UI.",
		},
	)

	// Dashboard: sum(rate(kiln_ui_sse_dropped_events_total[5m]))
	uiSSEDroppedEventsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "kiln_ui_sse_dropped_events_total",
			Help: "Total number of SSE events dropped due to full subscriber buffers.",
		},
	)
)

// RegisterMetrics registers UI HTTP and SSE Prometheus collectors on reg once.
func RegisterMetrics(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	uiMetricsOnce.Do(func() {
		reg.MustRegister(
			uiHTTPRequestsTotal,
			uiHTTPRequestDurationSeconds,
			uiSSESubscribers,
			uiSSEDroppedEventsTotal,
		)
	})
}
