package ui

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/magraef/kiln/internal/ui/components"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultLogTailLines int64 = 200
	maxLogTailLines     int64 = 2000
	maxLogResponseBytes int64 = 256 * 1024
	maxPodsPerWorkload  int64 = 25
	maxEventPodLookups        = 8
)

// LogFetcher retrieves container logs for a specific Pod on demand.
type LogFetcher func(
	ctx context.Context,
	namespace, pod, container string,
	tailLines int64,
	previous bool,
) (string, error)

type logRequestParams struct {
	pod        string
	container  string
	tailLines  int64
	isPrevious bool
}

func supportsPodLogs(kind string) bool {
	switch kind {
	case "Pod", "Deployment", "StatefulSet", "DaemonSet", "Job", "ReplicaSet":
		return true
	default:
		return false
	}
}

func parseLogRequestParams(pod, container, rawTail, rawPrev string) logRequestParams {
	tail := defaultLogTailLines
	if parsed, err := strconv.ParseInt(strings.TrimSpace(rawTail), 10, 64); err == nil && parsed > 0 {
		tail = parsed
	}
	if tail > maxLogTailLines {
		tail = maxLogTailLines
	}

	isPrev := strings.EqualFold(strings.TrimSpace(rawPrev), "true") ||
		strings.EqualFold(strings.TrimSpace(rawPrev), "on") ||
		strings.TrimSpace(rawPrev) == "1"

	return logRequestParams{
		pod:        strings.TrimSpace(pod),
		container:  strings.TrimSpace(container),
		tailLines:  tail,
		isPrevious: isPrev,
	}
}

func (s *Server) discoverPodsForObject(
	ctx context.Context,
	live *unstructured.Unstructured,
) ([]components.PodSummary, error) {
	if live == nil || !supportsPodLogs(live.GetKind()) {
		return []components.PodSummary{}, nil
	}
	if s.kubeClient == nil {
		return []components.PodSummary{}, nil
	}

	ns := live.GetNamespace()
	if ns == "" {
		ns = "default"
	}

	if live.GetKind() == "Pod" {
		pod, err := s.kubeClient.CoreV1().Pods(ns).Get(ctx, live.GetName(), metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return []components.PodSummary{}, nil
			}
			return nil, fmt.Errorf("getting pod %s/%s: %w", ns, live.GetName(), err)
		}
		return []components.PodSummary{summarizePod(pod)}, nil
	}

	labelSelector, err := extractLabelSelector(live)
	if err != nil {
		return nil, err
	}
	if labelSelector == "" {
		return []components.PodSummary{}, nil
	}

	podList, err := s.kubeClient.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
		Limit:         maxPodsPerWorkload,
	})
	if err != nil {
		return nil, fmt.Errorf("listing pods for %s/%s: %w", live.GetKind(), live.GetName(), err)
	}

	summaries := make([]components.PodSummary, 0, len(podList.Items))
	for i := range podList.Items {
		summaries = append(summaries, summarizePod(&podList.Items[i]))
	}

	// Place failing/unhealthy pods first so crash loops are immediately visible.
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].IsHealthy != summaries[j].IsHealthy {
			return !summaries[i].IsHealthy
		}
		if summaries[i].Restarts != summaries[j].Restarts {
			return summaries[i].Restarts > summaries[j].Restarts
		}
		return summaries[i].Name < summaries[j].Name
	})
	return summaries, nil
}

func extractLabelSelector(obj *unstructured.Unstructured) (string, error) {
	rawSel, found, err := unstructured.NestedMap(obj.Object, "spec", "selector")
	if err != nil || !found || len(rawSel) == 0 {
		return "", nil
	}

	var ls metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rawSel, &ls); err != nil {
		return "", fmt.Errorf("parsing spec.selector for %s/%s: %w", obj.GetKind(), obj.GetName(), err)
	}
	sel, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return "", fmt.Errorf("building selector for %s/%s: %w", obj.GetKind(), obj.GetName(), err)
	}
	return sel.String(), nil
}

func summarizePod(pod *corev1.Pod) components.PodSummary {
	var restarts int32
	readyCount := 0
	totalContainers := len(pod.Spec.Containers)
	stateReason := string(pod.Status.Phase)
	failingInit := ""
	failingMain := ""

	for _, cs := range pod.Status.InitContainerStatuses {
		restarts += cs.RestartCount
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			stateReason = cs.State.Waiting.Reason
			if failingInit == "" {
				failingInit = cs.Name
			}
		} else if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			if cs.State.Terminated.Reason != "" {
				stateReason = cs.State.Terminated.Reason
			} else {
				stateReason = fmt.Sprintf("ExitCode:%d", cs.State.Terminated.ExitCode)
			}
			if failingInit == "" {
				failingInit = cs.Name
			}
		}
	}

	for _, cs := range pod.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.Ready {
			readyCount++
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			stateReason = cs.State.Waiting.Reason
			if failingMain == "" {
				failingMain = cs.Name
			}
		} else if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			if cs.State.Terminated.Reason != "" {
				stateReason = cs.State.Terminated.Reason
			} else {
				stateReason = fmt.Sprintf("ExitCode:%d", cs.State.Terminated.ExitCode)
			}
			if failingMain == "" {
				failingMain = cs.Name
			}
		}
	}

	// Default container order: failing init container (if any), then failing main
	// container, then remaining regular containers, then init containers.
	containers := make([]string, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	appendUnique := func(name string) {
		if name == "" || slices.Contains(containers, name) {
			return
		}
		containers = append(containers, name)
	}
	appendUnique(failingInit)
	appendUnique(failingMain)
	for _, c := range pod.Spec.Containers {
		appendUnique(c.Name)
	}
	for _, c := range pod.Spec.InitContainers {
		appendUnique(c.Name)
	}

	isHealthy := pod.Status.Phase == corev1.PodSucceeded ||
		(pod.Status.Phase == corev1.PodRunning && readyCount == totalContainers && totalContainers > 0)

	stateLabel := stateReason
	if stateLabel == "" {
		stateLabel = "Unknown"
	}
	if restarts > 0 {
		stateLabel = fmt.Sprintf("%s · %d restarts", stateLabel, restarts)
	}

	return components.PodSummary{
		Name:       pod.Name,
		Phase:      string(pod.Status.Phase),
		StateLabel: stateLabel,
		Ready:      fmt.Sprintf("%d/%d", readyCount, totalContainers),
		Restarts:   restarts,
		IsHealthy:  isHealthy,
		Containers: containers,
	}
}

func (s *Server) fetchResourceLogs(
	ctx context.Context,
	live *unstructured.Unstructured,
	logsURL string,
	params logRequestParams,
) components.ResourceLogsData {
	if live == nil || !supportsPodLogs(live.GetKind()) {
		return components.ResourceLogsData{
			LogsURL:    logsURL,
			Pods:       []components.PodSummary{},
			Containers: []string{},
			TailLines:  params.tailLines,
			IsPrevious: params.isPrevious,
			Error:      "logs are only available for Pod and workload resources",
		}
	}

	pods, err := s.discoverPodsForObject(ctx, live)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui failed discovering pods for object",
			"kind", live.GetKind(),
			"namespace", live.GetNamespace(),
			"name", live.GetName(),
			"error", err,
		)
		return components.ResourceLogsData{
			LogsURL:    logsURL,
			Pods:       []components.PodSummary{},
			Containers: []string{},
			TailLines:  params.tailLines,
			IsPrevious: params.isPrevious,
			Error:      "failed to discover pods for resource; check controller logs",
		}
	}

	return s.buildResourceLogsData(ctx, live, pods, logsURL, params)
}

func (s *Server) buildResourceLogsData(
	ctx context.Context,
	live *unstructured.Unstructured,
	pods []components.PodSummary,
	logsURL string,
	params logRequestParams,
) components.ResourceLogsData {
	out := components.ResourceLogsData{
		LogsURL:    logsURL,
		Pods:       pods,
		Containers: []string{},
		TailLines:  params.tailLines,
		IsPrevious: params.isPrevious,
	}

	if live == nil || !supportsPodLogs(live.GetKind()) {
		out.Error = "logs are only available for Pod and workload resources"
		return out
	}
	if len(pods) == 0 {
		out.Error = fmt.Sprintf("no Pods currently found for %s/%s", live.GetKind(), live.GetName())
		return out
	}

	selectedPod := pods[0]
	if params.pod != "" {
		found := false
		for _, p := range pods {
			if p.Name == params.pod {
				selectedPod = p
				found = true
				break
			}
		}
		if !found {
			out.Error = fmt.Sprintf("pod %q does not belong to %s/%s", params.pod, live.GetKind(), live.GetName())
			return out
		}
	}

	out.SelectedPod = selectedPod.Name
	out.Containers = selectedPod.Containers

	selectedContainer := params.container
	if selectedContainer == "" && len(selectedPod.Containers) > 0 {
		selectedContainer = selectedPod.Containers[0]
	} else if selectedContainer != "" && len(selectedPod.Containers) > 0 && !slices.Contains(selectedPod.Containers, selectedContainer) {
		selectedContainer = selectedPod.Containers[0]
	}
	out.SelectedContainer = selectedContainer

	ns := live.GetNamespace()
	if ns == "" {
		ns = "default"
	}

	text, err := s.readPodLogs(ctx, ns, selectedPod.Name, selectedContainer, params.tailLines, params.isPrevious)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui failed reading pod logs",
			"namespace", ns,
			"pod", selectedPod.Name,
			"container", selectedContainer,
			"error", err,
		)
		out.Error = "failed to fetch pod logs; check controller logs"
		return out
	}
	out.Logs = text
	return out
}

func (s *Server) readPodLogs(
	ctx context.Context,
	namespace, pod, container string,
	tailLines int64,
	previous bool,
) (string, error) {
	if s.logFetcher != nil {
		return s.logFetcher(ctx, namespace, pod, container, tailLines, previous)
	}
	if s.kubeClient == nil {
		return "", fmt.Errorf("kubernetes client is not configured for log streaming")
	}

	limitBytes := maxLogResponseBytes
	opts := &corev1.PodLogOptions{
		Container:  container,
		TailLines:  &tailLines,
		Previous:   previous,
		Timestamps: true,
		LimitBytes: &limitBytes,
	}

	stream, err := s.kubeClient.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("fetching logs for %s/%s: %w", pod, container, err)
	}
	defer func() { _ = stream.Close() }()

	raw, err := io.ReadAll(io.LimitReader(stream, maxLogResponseBytes))
	if err != nil {
		return "", fmt.Errorf("reading log stream: %w", err)
	}
	return string(raw), nil
}

func (s *Server) fetchResourceAndPodEvents(
	ctx context.Context,
	live *unstructured.Unstructured,
	pods []components.PodSummary,
) []components.EventRow {
	if live == nil {
		return []components.EventRow{}
	}

	ns := live.GetNamespace()
	collected := make([]corev1.Event, 0, 16)
	seenUIDs := make(map[string]struct{}, 16)

	appendEvents := func(items []corev1.Event) {
		for i := range items {
			uid := string(items[i].UID)
			if uid == "" {
				uid = items[i].Namespace + "/" + items[i].Name + "/" + items[i].Reason + "/" + items[i].Message
			}
			if _, exists := seenUIDs[uid]; exists {
				continue
			}
			seenUIDs[uid] = struct{}{}
			collected = append(collected, items[i])
		}
	}

	appendEvents(s.listEventsForObject(ctx, ns, live.GetKind(), live.GetName()))

	// For workloads, also surface ReplicaSet / Pod events so CrashLoopBackOff,
	// FailedScheduling, and ImagePullBackOff show up right inside the drawer.
	for _, pod := range pods[:min(len(pods), maxEventPodLookups)] {
		if pod.Name == live.GetName() && live.GetKind() == "Pod" {
			continue
		}
		appendEvents(s.listEventsForObject(ctx, ns, "Pod", pod.Name))
	}

	now := s.now()
	sort.Slice(collected, func(i, j int) bool {
		return eventTimestamp(&collected[i]).After(eventTimestamp(&collected[j]))
	})

	rows := make([]components.EventRow, 0, len(collected))
	for i := range collected {
		ev := &collected[i]
		count := ev.Count
		if count <= 0 {
			count = 1
		}
		objLabel := ev.InvolvedObject.Kind + "/" + ev.InvolvedObject.Name
		rows = append(rows, components.EventRow{
			Object:    objLabel,
			Type:      ev.Type,
			Reason:    ev.Reason,
			Message:   ev.Message,
			Count:     count,
			LastSeen:  formatRelativeTime(eventTimestamp(ev), now),
			Component: ev.Source.Component,
		})
	}
	return rows
}

func (s *Server) listEventsForObject(
	ctx context.Context,
	namespace, kind, name string,
) []corev1.Event {
	if s.kubeClient != nil {
		selector := fields.Set{
			"involvedObject.name": name,
			"involvedObject.kind": kind,
		}.AsSelector().String()
		list, err := s.kubeClient.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
			FieldSelector: selector,
			Limit:         50,
		})
		if err == nil {
			matched := filterEventsForObject(list.Items, kind, name)
			if len(matched) > 0 || s.apiReader == nil {
				return matched
			}
		}
	}

	if s.apiReader == nil {
		return nil
	}

	var list corev1.EventList
	selector := fields.Set{
		"involvedObject.name": name,
		"involvedObject.kind": kind,
	}.AsSelector()
	opts := []client.ListOption{
		client.MatchingFieldsSelector{Selector: selector},
	}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := s.apiReader.List(ctx, &list, opts...); err != nil {
		// Fake controller-runtime clients without field indexers fall back to namespace list + filter.
		var fallback corev1.EventList
		var nsOpts []client.ListOption
		if namespace != "" {
			nsOpts = append(nsOpts, client.InNamespace(namespace))
		}
		if fbErr := s.apiReader.List(ctx, &fallback, nsOpts...); fbErr != nil {
			return nil
		}
		return filterEventsForObject(fallback.Items, kind, name)
	}
	return filterEventsForObject(list.Items, kind, name)
}

func filterEventsForObject(items []corev1.Event, kind, name string) []corev1.Event {
	matched := make([]corev1.Event, 0, len(items))
	for i := range items {
		ev := items[i]
		if ev.InvolvedObject.Name == name && ev.InvolvedObject.Kind == kind {
			matched = append(matched, ev)
		}
	}
	return matched
}
