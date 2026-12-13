package ui

import (
	"context"
	"fmt"
	"net/url"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/health"
	"github.com/magraef/kiln/internal/ui/components"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const maxLiveFetchWorkers = 5

func (s *Server) fetchLiveWaveColumns(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
) []components.WaveColumn {
	entries := pd.Status.Inventory
	if len(entries) == 0 {
		return []components.WaveColumn{}
	}

	results := make([]components.ResourceCardData, len(entries))
	sem := make(chan struct{}, maxLiveFetchWorkers)
	var wg sync.WaitGroup

	for i, entry := range entries {
		wg.Add(1)
		go func(idx int, inv kilnv1alpha1.InventoryEntry) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					if s.logger != nil {
						s.logger.ErrorContext(ctx, "panic evaluating inventory health",
							"kind", inv.Kind,
							"namespace", inv.Namespace,
							"name", inv.Name,
							"panic", r,
							"stack", string(debug.Stack()),
						)
					}
					results[idx] = buildResourceCard(pd, inv, "Unknown", "internal evaluation error")
				}
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = buildResourceCard(pd, inv, "Unknown", "request cancelled")
				return
			}

			healthStatus, msg := s.evaluateInventoryHealth(ctx, inv)
			results[idx] = buildResourceCard(pd, inv, healthStatus, msg)
		}(i, entry)
	}
	wg.Wait()

	byWave := make(map[int][]components.ResourceCardData)
	for _, card := range results {
		byWave[card.Wave] = append(byWave[card.Wave], card)
	}

	waveKeys := make([]int, 0, len(byWave))
	for w := range byWave {
		waveKeys = append(waveKeys, w)
	}
	sort.Ints(waveKeys)

	cols := make([]components.WaveColumn, 0, len(waveKeys))
	for _, w := range waveKeys {
		items := byWave[w]
		sort.Slice(items, func(i, j int) bool {
			if items[i].Kind != items[j].Kind {
				return items[i].Kind < items[j].Kind
			}
			return items[i].Name < items[j].Name
		})
		cols = append(cols, components.WaveColumn{
			Wave:      w,
			Label:     waveLabel(w),
			Resources: items,
		})
	}
	return cols
}

func buildResourceCard(
	pd *kilnv1alpha1.PackageDeployment,
	inv kilnv1alpha1.InventoryEntry,
	healthStatus, msg string,
) components.ResourceCardData {
	q := url.Values{}
	q.Set("group", inv.Group)
	q.Set("version", inv.Version)
	q.Set("kind", inv.Kind)
	q.Set("namespace", inv.Namespace)
	q.Set("name", inv.Name)

	inspectURL := fmt.Sprintf(
		"/partials/deployments/%s/%s/resource?%s",
		url.PathEscape(pd.Namespace),
		url.PathEscape(pd.Name),
		q.Encode(),
	)

	return components.ResourceCardData{
		Group:         inv.Group,
		Version:       inv.Version,
		Kind:          inv.Kind,
		Namespace:     inv.Namespace,
		Name:          inv.Name,
		Wave:          inv.Wave,
		Health:        healthStatus,
		HealthMessage: msg,
		IsSecret:      inv.Kind == "Secret",
		InspectURL:    inspectURL,
	}
}

func (s *Server) evaluateInventoryHealth(
	ctx context.Context,
	inv kilnv1alpha1.InventoryEntry,
) (string, string) {
	if s.applyClient == nil {
		return "Unknown", "dynamic client unavailable"
	}

	live, err := s.fetchLiveObject(
		ctx,
		schema.GroupVersionKind{Group: inv.Group, Version: inv.Version, Kind: inv.Kind},
		inv.Namespace,
		inv.Name,
	)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "Missing", "not found in cluster"
		}
		s.logger.ErrorContext(ctx, "ui failed evaluating inventory health",
			"kind", inv.Kind,
			"namespace", inv.Namespace,
			"name", inv.Name,
			"error", err,
		)
		return "Unknown", "failed to fetch live resource"
	}

	res := health.Evaluate(live)
	return res.Status.String(), res.Message
}

type inspectRequest struct {
	depNS     string
	depName   string
	gvk       schema.GroupVersionKind
	namespace string
	name      string
	tab       string
	logParams logRequestParams
}

func (r inspectRequest) url(suffix, tab string) string {
	return buildInspectorURL(r.depNS, r.depName, suffix, r.gvk, r.namespace, r.name, tab)
}

func buildInspectorURL(
	depNS, depName, suffix string,
	gvk schema.GroupVersionKind,
	resNS, resName, tab string,
) string {
	q := url.Values{}
	q.Set("group", gvk.Group)
	q.Set("version", gvk.Version)
	q.Set("kind", gvk.Kind)
	q.Set("namespace", resNS)
	q.Set("name", resName)
	if tab != "" {
		q.Set("tab", tab)
	}
	return fmt.Sprintf(
		"/partials/deployments/%s/%s/resource%s?%s",
		url.PathEscape(depNS),
		url.PathEscape(depName),
		suffix,
		q.Encode(),
	)
}

func (s *Server) inspectLiveResource(
	ctx context.Context,
	req inspectRequest,
) components.ResourceInspectorData {
	apiVersion := req.gvk.Version
	if req.gvk.Group != "" {
		apiVersion = req.gvk.Group + "/" + req.gvk.Version
	}

	canLog := supportsPodLogs(req.gvk.Kind)
	activeTab := req.tab
	if activeTab == "logs" && !canLog {
		activeTab = "yaml"
	}

	out := components.ResourceInspectorData{
		Kind:         req.gvk.Kind,
		APIVersion:   apiVersion,
		Namespace:    req.namespace,
		Name:         req.name,
		Health:       "Unknown",
		IsSecret:     req.gvk.Kind == "Secret",
		ActiveTab:    activeTab,
		SupportsLogs: canLog,
		YAMLTabURL:   req.url("", "yaml"),
		EventsTabURL: req.url("", "events"),
		LogsTabURL:   req.url("", "logs"),
		Conditions:   []components.ConditionRow{},
		Events:       []components.EventRow{},
		Pods:         []components.PodSummary{},
	}

	if s.applyClient == nil {
		out.Error = "dynamic Kubernetes client is not configured"
		return out
	}

	live, err := s.fetchLiveObject(ctx, req.gvk, req.namespace, req.name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			out.Health = "Missing"
			out.Error = fmt.Sprintf("%s/%s was not found in the cluster", req.gvk.Kind, req.name)
			return out
		}
		s.logger.ErrorContext(ctx, "ui failed fetching live resource for inspector",
			"kind", req.gvk.Kind,
			"namespace", req.namespace,
			"name", req.name,
			"error", err,
		)
		out.Error = "failed to fetch live resource from cluster; check controller logs"
		return out
	}

	res := health.Evaluate(live)
	out.Health = res.Status.String()
	out.Message = res.Message

	var podDiscoverErr error
	if canLog {
		pods, err := s.discoverPodsForObject(ctx, live)
		if err != nil {
			podDiscoverErr = err
		} else {
			out.Pods = pods
		}
	}

	switch activeTab {
	case "events":
		out.Events = s.fetchResourceAndPodEvents(ctx, live, out.Pods)
	case "logs":
		logsURL := req.url("/logs", "")
		var logsData components.ResourceLogsData
		if podDiscoverErr != nil {
			s.logger.ErrorContext(ctx, "ui failed discovering pods for inspector",
				"kind", req.gvk.Kind,
				"namespace", req.namespace,
				"name", req.name,
				"error", podDiscoverErr,
			)
			logsData = components.ResourceLogsData{
				LogsURL:    logsURL,
				Pods:       []components.PodSummary{},
				Containers: []string{},
				TailLines:  req.logParams.tailLines,
				IsPrevious: req.logParams.isPrevious,
				Error:      "failed to discover pods for resource; check controller logs",
			}
		} else {
			logsData = s.buildResourceLogsData(ctx, live, out.Pods, logsURL, req.logParams)
		}
		out.Logs = &logsData
	default:
		out.Conditions = extractUnstructuredConditions(live)
		renderedYAML, renderErr := apply.RenderSafeYAML(live)
		if renderErr != nil {
			s.logger.ErrorContext(ctx, "ui failed rendering live manifest yaml",
				"kind", req.gvk.Kind,
				"namespace", req.namespace,
				"name", req.name,
				"error", renderErr,
			)
			out.Error = "failed to render resource YAML; check controller logs"
			return out
		}
		out.YAML = renderedYAML
	}

	return out
}

func (s *Server) fetchLiveObject(
	ctx context.Context,
	gvk schema.GroupVersionKind,
	namespace, name string,
) (*unstructured.Unstructured, error) {
	mapping, err := s.applyClient.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, fmt.Errorf("resolving rest mapping for %s: %w", gvk.Kind, err)
	}

	var ri dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		ns := namespace
		if ns == "" {
			ns = "default"
		}
		ri = s.applyClient.Dynamic.Resource(mapping.Resource).Namespace(ns)
	} else {
		ri = s.applyClient.Dynamic.Resource(mapping.Resource)
	}

	return ri.Get(ctx, name, metav1.GetOptions{})
}

func extractUnstructuredConditions(obj *unstructured.Unstructured) []components.ConditionRow {
	rawConds, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return []components.ConditionRow{}
	}

	rows := make([]components.ConditionRow, 0, len(rawConds))
	for _, item := range rawConds {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rows = append(rows, components.ConditionRow{
			Type:    fmt.Sprint(m["type"]),
			Status:  fmt.Sprint(m["status"]),
			Reason:  stringOrEmpty(m["reason"]),
			Message: stringOrEmpty(m["message"]),
		})
	}
	return rows
}

func stringOrEmpty(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func (s *Server) fetchDeploymentEvents(
	ctx context.Context,
	namespace, name string,
) []components.EventRow {
	items := s.listEventsForObject(ctx, namespace, kilnv1alpha1.KindPackageDeployment, name)
	if len(items) == 0 {
		return []components.EventRow{}
	}

	now := s.now()
	sort.Slice(items, func(i, j int) bool {
		return eventTimestamp(&items[i]).After(eventTimestamp(&items[j]))
	})

	rows := make([]components.EventRow, 0, len(items))
	for i := range items {
		ev := &items[i]
		count := ev.Count
		if count <= 0 {
			count = 1
		}
		rows = append(rows, components.EventRow{
			Object:    ev.InvolvedObject.Kind + "/" + ev.InvolvedObject.Name,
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

func eventTimestamp(ev *corev1.Event) time.Time {
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	return ev.CreationTimestamp.Time
}
