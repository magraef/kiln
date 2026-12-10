// Package health evaluates Kubernetes resource readiness on demand without cluster-wide informers.
package health

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// Status represents the kstatus-compatible readiness state of a Kubernetes resource.
type Status int

const (
	// StatusUnknown indicates an uninitialized or unrecognized status.
	StatusUnknown Status = iota
	// StatusCurrent indicates the resource is reconciled and healthy.
	StatusCurrent
	// StatusInProgress indicates the resource is still rolling out or converging.
	StatusInProgress
	// StatusFailed indicates the resource entered a terminal failure state.
	StatusFailed
	// StatusTerminating indicates the resource has a non-zero deletionTimestamp.
	StatusTerminating
)

// String returns the canonical human-readable status name.
func (s Status) String() string {
	switch s {
	case StatusCurrent:
		return "Current"
	case StatusInProgress:
		return "InProgress"
	case StatusFailed:
		return "Failed"
	case StatusTerminating:
		return "Terminating"
	default:
		return "Unknown"
	}
}

// Result holds the evaluated health status and human-readable message for an object.
type Result struct {
	Status  Status
	Message string
}

// Evaluate computes the kstatus-compatible health of a single unstructured Kubernetes object.
func Evaluate(obj *unstructured.Unstructured) Result {
	if obj == nil {
		return Result{Status: StatusUnknown, Message: "nil object"}
	}

	if obj.GetDeletionTimestamp() != nil && !obj.GetDeletionTimestamp().IsZero() {
		return Result{Status: StatusTerminating, Message: "resource is terminating"}
	}

	switch obj.GetKind() {
	case "CustomResourceDefinition":
		return evaluateCRD(obj)
	case "Deployment":
		return evaluateDeployment(obj)
	case "StatefulSet":
		return evaluateStatefulSet(obj)
	case "DaemonSet":
		return evaluateDaemonSet(obj)
	case "Job":
		return evaluateJob(obj)
	case "Pod":
		return evaluatePod(obj)
	case "Service":
		return evaluateService(obj)
	case "PersistentVolumeClaim":
		return evaluatePVC(obj)
	default:
		return evaluateGeneric(obj)
	}
}

// Wait polls only the specified Kubernetes objects on demand with bounded exponential backoff
// until every object reaches StatusCurrent, any enters StatusFailed, or timeout expires.
func Wait(
	ctx context.Context,
	client dynamic.Interface,
	mapper meta.RESTMapper,
	objs []*unstructured.Unstructured,
	timeout time.Duration,
) error {
	if len(objs) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	interval := 200 * time.Millisecond
	const maxInterval = 2 * time.Second

	for {
		var pending []string
		for _, desired := range objs {
			gvk := desired.GroupVersionKind()
			mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			if err != nil {
				return fmt.Errorf("health: rest mapping for %s/%s: %w", gvk.Kind, desired.GetName(), err)
			}

			var ri dynamic.ResourceInterface
			if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
				ns := desired.GetNamespace()
				if ns == "" {
					ns = "default"
				}
				ri = client.Resource(mapping.Resource).Namespace(ns)
			} else {
				ri = client.Resource(mapping.Resource)
			}

			live, err := ri.Get(waitCtx, desired.GetName(), metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) {
					pending = append(pending, fmt.Sprintf("%s/%s (not found)", gvk.Kind, desired.GetName()))
					continue
				}
				return fmt.Errorf("health: getting %s/%s: %w", gvk.Kind, desired.GetName(), err)
			}

			res := Evaluate(live)
			switch res.Status {
			case StatusCurrent:
				continue
			case StatusFailed:
				return fmt.Errorf("health: %s/%s failed: %s", gvk.Kind, desired.GetName(), res.Message)
			default:
				pending = append(pending, fmt.Sprintf("%s/%s (%s: %s)", gvk.Kind, desired.GetName(), res.Status, res.Message))
			}
		}

		if len(pending) == 0 {
			return nil
		}

		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("health: timed out waiting for resources: %s: %w", strings.Join(pending, ", "), waitCtx.Err())
		case <-timer.C:
		}

		interval *= 2
		if interval > maxInterval {
			interval = maxInterval
		}
	}
}

func evaluateCRD(obj *unstructured.Unstructured) Result {
	conds := extractConditions(obj)
	for _, c := range conds {
		if c.condType == "Established" {
			if c.status == "True" {
				return Result{Status: StatusCurrent, Message: "crd established"}
			}
			return Result{Status: StatusInProgress, Message: fmt.Sprintf("crd not yet established: %s", c.message)}
		}
	}
	return Result{Status: StatusInProgress, Message: "waiting for crd Established condition"}
}

func evaluateDeployment(obj *unstructured.Unstructured) Result {
	gen := obj.GetGeneration()
	obsGen, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if gen > 0 && obsGen < gen {
		return Result{Status: StatusInProgress, Message: "waiting for deployment controller to observe generation"}
	}

	conds := extractConditions(obj)
	for _, c := range conds {
		if c.condType == "Progressing" && c.status == "False" && c.reason == "ProgressDeadlineExceeded" {
			return Result{Status: StatusFailed, Message: c.message}
		}
	}

	desiredReplicas, hasReplicas, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if !hasReplicas {
		desiredReplicas = 1
	}
	updatedReplicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "updatedReplicas")
	readyReplicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
	unavailableReplicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "unavailableReplicas")

	if updatedReplicas < desiredReplicas {
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("updated replicas %d/%d", updatedReplicas, desiredReplicas)}
	}
	if readyReplicas < desiredReplicas || unavailableReplicas > 0 {
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("ready replicas %d/%d", readyReplicas, desiredReplicas)}
	}

	for _, c := range conds {
		if c.condType == "Available" && c.status == "False" {
			return Result{Status: StatusInProgress, Message: c.message}
		}
	}
	return Result{Status: StatusCurrent, Message: "deployment available"}
}

func evaluateStatefulSet(obj *unstructured.Unstructured) Result {
	gen := obj.GetGeneration()
	obsGen, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if gen > 0 && obsGen < gen {
		return Result{Status: StatusInProgress, Message: "waiting for statefulset controller to observe generation"}
	}

	desiredReplicas, hasReplicas, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if !hasReplicas {
		desiredReplicas = 1
	}
	readyReplicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
	updatedReplicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "updatedReplicas")
	if readyReplicas < desiredReplicas || updatedReplicas < desiredReplicas {
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("ready %d/%d updated %d/%d", readyReplicas, desiredReplicas, updatedReplicas, desiredReplicas)}
	}
	return Result{Status: StatusCurrent, Message: "statefulset ready"}
}

func evaluateDaemonSet(obj *unstructured.Unstructured) Result {
	gen := obj.GetGeneration()
	obsGen, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if gen > 0 && obsGen < gen {
		return Result{Status: StatusInProgress, Message: "waiting for daemonset controller to observe generation"}
	}

	desired, _, _ := unstructured.NestedInt64(obj.Object, "status", "desiredNumberScheduled")
	updated, _, _ := unstructured.NestedInt64(obj.Object, "status", "updatedNumberScheduled")
	ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "numberReady")
	unavailable, _, _ := unstructured.NestedInt64(obj.Object, "status", "numberUnavailable")
	if unavailable > 0 || updated < desired || ready < desired {
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("ready %d/%d unavailable %d", ready, desired, unavailable)}
	}
	return Result{Status: StatusCurrent, Message: "daemonset ready"}
}

func evaluateJob(obj *unstructured.Unstructured) Result {
	for _, c := range extractConditions(obj) {
		if c.condType == "Complete" && c.status == "True" {
			return Result{Status: StatusCurrent, Message: "job completed"}
		}
		if c.condType == "Failed" && c.status == "True" {
			return Result{Status: StatusFailed, Message: c.message}
		}
	}
	return Result{Status: StatusInProgress, Message: "job running"}
}

func evaluatePod(obj *unstructured.Unstructured) Result {
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	switch phase {
	case "Succeeded":
		return Result{Status: StatusCurrent, Message: "pod succeeded"}
	case "Failed":
		return Result{Status: StatusFailed, Message: "pod failed"}
	case "Running":
		for _, c := range extractConditions(obj) {
			if c.condType == "Ready" && c.status == "True" {
				return Result{Status: StatusCurrent, Message: "pod ready"}
			}
		}
		return Result{Status: StatusInProgress, Message: "pod running, waiting for Ready condition"}
	default:
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("pod phase %q", phase)}
	}
}

func evaluateService(obj *unstructured.Unstructured) Result {
	svcType, _, _ := unstructured.NestedString(obj.Object, "spec", "type")
	if svcType == "LoadBalancer" {
		ing, _, _ := unstructured.NestedSlice(obj.Object, "status", "loadBalancer", "ingress")
		if len(ing) == 0 {
			return Result{Status: StatusInProgress, Message: "waiting for load balancer ingress assignment"}
		}
	}
	return Result{Status: StatusCurrent, Message: "service ready"}
}

func evaluatePVC(obj *unstructured.Unstructured) Result {
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	switch phase {
	case "Bound":
		return Result{Status: StatusCurrent, Message: "pvc bound"}
	case "Lost":
		return Result{Status: StatusFailed, Message: "pvc lost"}
	default:
		return Result{Status: StatusInProgress, Message: fmt.Sprintf("pvc phase %q", phase)}
	}
}

func evaluateGeneric(obj *unstructured.Unstructured) Result {
	conds := extractConditions(obj)
	if len(conds) == 0 {
		return Result{Status: StatusCurrent, Message: "resource exists"}
	}
	for _, c := range conds {
		if c.condType == "Ready" || c.condType == "Synced" || c.condType == "Available" {
			if c.status == "True" {
				return Result{Status: StatusCurrent, Message: c.message}
			}
			return Result{Status: StatusInProgress, Message: c.message}
		}
	}
	return Result{Status: StatusCurrent, Message: "resource ready"}
}

type condition struct {
	condType string
	status   string
	reason   string
	message  string
}

func extractConditions(obj *unstructured.Unstructured) []condition {
	rawConds, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return nil
	}
	out := make([]condition, 0, len(rawConds))
	for _, item := range rawConds {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, condition{
			condType: fmt.Sprint(m["type"]),
			status:   fmt.Sprint(m["status"]),
			reason:   fmt.Sprint(m["reason"]),
			message:  fmt.Sprint(m["message"]),
		})
	}
	return out
}
