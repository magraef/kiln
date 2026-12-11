package health_test

import (
	"testing"
	"time"

	"github.com/magraef/kiln/internal/health"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestEvaluateResources(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Now())

	cases := []struct {
		name     string
		obj      *unstructured.Unstructured
		expected health.Status
	}{
		{
			name: "terminating resource",
			obj: func() *unstructured.Unstructured {
				u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "cm"}}}
				u.SetDeletionTimestamp(&now)
				return u
			}(),
			expected: health.StatusTerminating,
		},
		{
			name: "crd established",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				"metadata":   map[string]any{"name": "widgets.example.com"},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{"type": "Established", "status": "True"},
					},
				},
			}},
			expected: health.StatusCurrent,
		},
		{
			name: "crd pending",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				"metadata":   map[string]any{"name": "widgets.example.com"},
			}},
			expected: health.StatusInProgress,
		},
		{
			name: "deployment current",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "web", "generation": int64(2)},
				"spec":       map[string]any{"replicas": int64(2)},
				"status": map[string]any{
					"observedGeneration":  int64(2),
					"updatedReplicas":     int64(2),
					"readyReplicas":       int64(2),
					"unavailableReplicas": int64(0),
					"conditions": []any{
						map[string]any{"type": "Available", "status": "True"},
					},
				},
			}},
			expected: health.StatusCurrent,
		},
		{
			name: "deployment deadline exceeded",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "web", "generation": int64(2)},
				"spec":       map[string]any{"replicas": int64(2)},
				"status": map[string]any{
					"observedGeneration": int64(2),
					"conditions": []any{
						map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded", "message": "timed out"},
					},
				},
			}},
			expected: health.StatusFailed,
		},
		{
			name: "job complete",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "batch/v1",
				"kind":       "Job",
				"metadata":   map[string]any{"name": "migrate"},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{"type": "Complete", "status": "True"},
					},
				},
			}},
			expected: health.StatusCurrent,
		},
		{
			name: "job failed",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "batch/v1",
				"kind":       "Job",
				"metadata":   map[string]any{"name": "migrate"},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{"type": "Failed", "status": "True", "message": "backoff limit exceeded"},
					},
				},
			}},
			expected: health.StatusFailed,
		},
		{
			name: "configmap generic current",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "app-cfg"},
			}},
			expected: health.StatusCurrent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := health.Evaluate(tc.obj)
			if got.Status != tc.expected {
				t.Errorf("expected %s, got %s (%s)", tc.expected, got.Status, got.Message)
			}
		})
	}
}
