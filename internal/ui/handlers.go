package ui

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/ui/components"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const sseHeartbeatInterval = 25 * time.Second

func (s *Server) registerRoutes(mux *http.ServeMux) {
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(s.staticFS)))
	mux.Handle("GET /static/{path...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case s.isDevStatic:
			w.Header().Set("Cache-Control", "no-store")
		case r.URL.Query().Get("v") != "":
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		default:
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}
		staticHandler.ServeHTTP(w, r)
	}))

	mux.HandleFunc("GET /events", s.handleSSE)

	// Deployments overview
	mux.HandleFunc("GET /{$}", s.handleDeploymentsPage)
	mux.HandleFunc("GET /partials/deployments", s.handleDeploymentsPartial)

	// Deployment detail & tabs
	mux.HandleFunc("GET /deployments/{namespace}/{name}", s.handleDeploymentDetailPage)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/header", s.handleDeploymentHeaderPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/resources", s.handleDeploymentResourcesPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/diff", s.handleDeploymentDiffPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/history", s.handleDeploymentHistoryPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/events", s.handleDeploymentEventsPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/resource", s.handleResourceInspectorPartial)
	mux.HandleFunc("GET /partials/deployments/{namespace}/{name}/resource/logs", s.handleResourceLogsPartial)

	// Sources
	mux.HandleFunc("GET /sources", s.handleSourcesPage)
	mux.HandleFunc("GET /partials/sources", s.handleSourcesPartial)

	// Mutating actions (HTMX POST)
	mux.HandleFunc("POST /actions/deployments/sync-all", s.handleSyncAllDeployments)
	mux.HandleFunc("POST /actions/deployments/{namespace}/{name}/sync", s.handleSyncDeployment)
	mux.HandleFunc("POST /actions/deployments/{namespace}/{name}/suspend", s.handleToggleSuspendDeployment)
	mux.HandleFunc("POST /actions/deployments/{namespace}/{name}/rollback", s.handleRollbackDeployment)
	mux.HandleFunc("POST /actions/deployments/{namespace}/{name}/resume-latest", s.handleResumeLatestDeployment)
	mux.HandleFunc("POST /actions/sources/{namespace}/{name}/sync", s.handleSyncSource)
	mux.HandleFunc("POST /actions/sources/{namespace}/{name}/suspend", s.handleToggleSuspendSource)
	mux.HandleFunc("POST /actions/function-sources/{namespace}/{name}/suspend", s.handleToggleSuspendFunctionSource)
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	subCh, unsubscribe := s.broker.Subscribe()
	defer unsubscribe()

	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-subCh:
			if !open {
				return
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Name, ev.Data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleDeploymentsPage(w http.ResponseWriter, r *http.Request) {
	view, err := s.loadDeploymentsView(r)
	if err != nil {
		s.renderServerError(w, "loading deployments", err)
		return
	}
	s.renderComponent(w, r, components.DeploymentsPage(view))
}

func (s *Server) handleDeploymentsPartial(w http.ResponseWriter, r *http.Request) {
	view, err := s.loadDeploymentsView(r)
	if err != nil {
		s.renderServerError(w, "loading deployments partial", err)
		return
	}
	s.renderComponent(w, r, components.DeploymentCardsList(view))
}

func (s *Server) handleDeploymentDetailPage(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	tab := sanitizeDetailTab(r.URL.Query().Get("tab"))

	pd, src, allDeps, nav, err := s.loadDeploymentContext(r.Context(), ns, name, "deployments")
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.renderServerError(w, "loading deployment detail", err)
		return
	}

	detail := buildDeploymentDetailBase(pd, src, allDeps, nav, tab, s.now())
	switch tab {
	case "resources":
		detail.Waves = s.fetchLiveWaveColumns(r.Context(), pd)
	case "events":
		detail.Events = s.fetchDeploymentEvents(r.Context(), ns, name)
	}

	s.renderComponent(w, r, components.DeploymentDetailPage(detail))
}

func (s *Server) handleDeploymentHeaderPartial(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	tab := sanitizeDetailTab(r.URL.Query().Get("tab"))

	pd, src, allDeps, nav, err := s.loadDeploymentContext(r.Context(), ns, name, "deployments")
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.renderServerError(w, "loading deployment header", err)
		return
	}

	detail := buildDeploymentDetailBase(pd, src, allDeps, nav, tab, s.now())
	s.renderComponent(w, r, components.DeploymentDetailHeader(detail))
}

func (s *Server) handleDeploymentResourcesPartial(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &pd); err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.renderServerError(w, "loading deployment resources", err)
		return
	}

	waves := s.fetchLiveWaveColumns(r.Context(), &pd)
	s.renderComponent(w, r, components.SyncWaveBoard(waves))
}

func (s *Server) handleDeploymentDiffPartial(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	pd, src, _, _, err := s.loadDeploymentContext(r.Context(), ns, name, "deployments")
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.renderServerError(w, "loading deployment diff", err)
		return
	}

	diffView := s.computeDeploymentDiff(r.Context(), pd, src)
	s.renderComponent(w, r, components.DiffPanel(diffView))
}

func (s *Server) handleDeploymentHistoryPartial(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	pd, src, allDeps, nav, err := s.loadDeploymentContext(r.Context(), ns, name, "deployments")
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.renderServerError(w, "loading deployment history", err)
		return
	}

	detail := buildDeploymentDetailBase(pd, src, allDeps, nav, "history", s.now())
	s.renderComponent(w, r, components.HistoryPanel(detail))
}

func (s *Server) handleDeploymentEventsPartial(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	events := s.fetchDeploymentEvents(r.Context(), ns, name)
	s.renderComponent(w, r, components.EventsPanel(events))
}

func (s *Server) handleResourceInspectorPartial(w http.ResponseWriter, r *http.Request) {
	req, ok := s.parseAndAuthorizeResourceInspect(w, r)
	if !ok {
		return
	}

	data := s.inspectLiveResource(r.Context(), req)
	s.renderComponent(w, r, components.ResourceInspectorDrawer(data))
}

func (s *Server) handleResourceLogsPartial(w http.ResponseWriter, r *http.Request) {
	req, ok := s.parseAndAuthorizeResourceInspect(w, r)
	if !ok {
		return
	}

	if s.applyClient == nil {
		s.renderComponent(w, r, components.ResourceInspectorLogsBody(components.ResourceLogsData{
			Error: "dynamic Kubernetes client is not configured",
		}))
		return
	}

	live, err := s.fetchLiveObject(r.Context(), req.gvk, req.namespace, req.name)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "ui failed fetching live object for logs",
			"kind", req.gvk.Kind,
			"namespace", req.namespace,
			"name", req.name,
			"error", err,
		)
		s.renderComponent(w, r, components.ResourceInspectorLogsBody(components.ResourceLogsData{
			Error: "failed to fetch live resource from cluster; check controller logs",
		}))
		return
	}

	logsURL := req.url("/logs", "")
	data := s.fetchResourceLogs(r.Context(), live, logsURL, req.logParams)
	s.renderComponent(w, r, components.ResourceInspectorLogsBody(data))
}

func (s *Server) parseAndAuthorizeResourceInspect(w http.ResponseWriter, r *http.Request) (inspectRequest, bool) {
	q := r.URL.Query()
	gvk := schema.GroupVersionKind{
		Group:   q.Get("group"),
		Version: q.Get("version"),
		Kind:    q.Get("kind"),
	}
	resNS := q.Get("namespace")
	resName := q.Get("name")

	if gvk.Version == "" || gvk.Kind == "" || resName == "" {
		http.Error(w, "version, kind, and name query parameters are required", http.StatusBadRequest)
		return inspectRequest{}, false
	}

	// Ensure the requested resource belongs to the deployment's inventory so the UI
	// cannot be used as an arbitrary cluster resource or log browser.
	depNS := r.PathValue("namespace")
	depName := r.PathValue("name")
	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: depNS, Name: depName}, &pd); err != nil {
		if apierrors.IsNotFound(err) {
			http.NotFound(w, r)
			return inspectRequest{}, false
		}
		s.renderServerError(w, "verifying resource ownership", err)
		return inspectRequest{}, false
	}

	if !inventoryContains(pd.Status.Inventory, gvk, resNS, resName) {
		http.Error(w, "resource is not tracked in this deployment's inventory", http.StatusNotFound)
		return inspectRequest{}, false
	}

	return inspectRequest{
		depNS:     depNS,
		depName:   depName,
		gvk:       gvk,
		namespace: resNS,
		name:      resName,
		tab:       sanitizeInspectorTab(q.Get("tab")),
		logParams: parseLogRequestParams(q.Get("pod"), q.Get("container"), q.Get("tail"), q.Get("previous")),
	}, true
}

func sanitizeInspectorTab(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "events", "logs":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "yaml"
	}
}

func (s *Server) handleSourcesPage(w http.ResponseWriter, r *http.Request) {
	view, err := s.loadSourcesView(r)
	if err != nil {
		s.renderServerError(w, "loading sources", err)
		return
	}
	s.renderComponent(w, r, components.SourcesPage(view))
}

func (s *Server) handleSourcesPartial(w http.ResponseWriter, r *http.Request) {
	view, err := s.loadSourcesView(r)
	if err != nil {
		s.renderServerError(w, "loading sources partial", err)
		return
	}
	s.renderComponent(w, r, components.SourcesList(view))
}

func (s *Server) handleSyncDeployment(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	withSource := strings.EqualFold(r.URL.Query().Get("withSource"), "true")

	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &pd); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to find deployment %s/%s", ns, name), err)
		return
	}

	nowStamp := s.now().UTC().Format(time.RFC3339Nano)
	if withSource {
		srcNS := effectiveNamespace(pd.Spec.SourceRef.Namespace, pd.Namespace)
		if err := s.patchReconcileAnnotation(r.Context(), &kilnv1alpha1.PackageSource{}, srcNS, pd.Spec.SourceRef.Name, nowStamp); err != nil {
			s.renderToastError(w, r, fmt.Sprintf("Failed to trigger source refresh for %s", pd.Spec.SourceRef.Name), err)
			return
		}
		s.broker.Publish(Event{Name: eventSourcesChanged, Data: "sync-requested"})
	}

	if err := s.patchReconcileAnnotation(r.Context(), &kilnv1alpha1.PackageDeployment{}, ns, name, nowStamp); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to trigger sync for %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "sync-requested"})
	s.broker.Publish(Event{Name: deploymentSSEEvent(ns, name), Data: "sync-requested"})

	msg := fmt.Sprintf("Sync triggered for %s/%s", ns, name)
	if withSource {
		msg = fmt.Sprintf("Source refresh & sync triggered for %s/%s", ns, name)
	}
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{Variant: "success", Message: msg}))
}

func (s *Server) handleSyncAllDeployments(w http.ResponseWriter, r *http.Request) {
	var list kilnv1alpha1.PackageDeploymentList
	if err := s.client.List(r.Context(), &list); err != nil {
		s.renderToastError(w, r, "Failed to list deployments", err)
		return
	}

	nowStamp := s.now().UTC().Format(time.RFC3339Nano)
	triggered := 0
	for i := range list.Items {
		pd := &list.Items[i]
		if pd.Spec.Suspend {
			continue
		}
		if err := s.patchReconcileAnnotation(r.Context(), &kilnv1alpha1.PackageDeployment{}, pd.Namespace, pd.Name, nowStamp); err != nil {
			s.logger.Warn("failed triggering sync during sync-all",
				"deployment", pd.Namespace+"/"+pd.Name,
				"error", err,
			)
			continue
		}
		triggered++
	}

	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "sync-all"})
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("Sync triggered for %d deployment(s)", triggered),
	}))
}

func (s *Server) handleToggleSuspendDeployment(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &pd); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to load deployment %s/%s", ns, name), err)
		return
	}

	orig := pd.DeepCopy()
	pd.Spec.Suspend = !pd.Spec.Suspend
	if err := s.client.Patch(r.Context(), &pd, client.MergeFrom(orig)); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to update suspend state for %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "suspend-toggled"})
	s.broker.Publish(Event{Name: deploymentSSEEvent(ns, name), Data: "suspend-toggled"})

	actionLabel := "Resumed"
	if pd.Spec.Suspend {
		actionLabel = "Suspended"
	}
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("%s %s/%s", actionLabel, ns, name),
	}))
}

func (s *Server) handleRollbackDeployment(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")
	reqRev := strings.TrimSpace(r.URL.Query().Get("revision"))
	reqDigest := strings.TrimSpace(r.URL.Query().Get("digest"))

	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &pd); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to load deployment %s/%s", ns, name), err)
		return
	}

	// Only allow rolling back to a recorded successful revision from status.history.
	var target *kilnv1alpha1.RolloutHistoryEntry
	for i := range pd.Status.History {
		entry := &pd.Status.History[i]
		if reqRev != "" && entry.Revision == reqRev {
			if reqDigest == "" || entry.Digest == reqDigest {
				target = entry
				break
			}
		}
	}
	if target == nil {
		w.WriteHeader(http.StatusBadRequest)
		s.renderComponent(w, r, components.ToastOOB(components.ToastData{
			Variant: "error",
			Message: fmt.Sprintf("Revision %q not found in rollout history for %s/%s", shortRevision(reqRev), ns, name),
		}))
		return
	}

	orig := pd.DeepCopy()
	pd.Spec.PinnedRevision = &kilnv1alpha1.PinnedRevisionSpec{
		Revision: target.Revision,
		Digest:   target.Digest,
	}
	if pd.Annotations == nil {
		pd.Annotations = map[string]string{}
	}
	pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] = s.now().UTC().Format(time.RFC3339Nano)

	if err := s.client.Patch(r.Context(), &pd, client.MergeFrom(orig)); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to rollback %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "rollback-requested"})
	s.broker.Publish(Event{Name: deploymentSSEEvent(ns, name), Data: "rollback-requested"})
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("Rolling back %s/%s to %s (pinned)", ns, name, shortRevision(target.Revision)),
	}))
}

func (s *Server) handleResumeLatestDeployment(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &pd); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to load deployment %s/%s", ns, name), err)
		return
	}

	orig := pd.DeepCopy()
	pd.Spec.PinnedRevision = nil
	if pd.Annotations == nil {
		pd.Annotations = map[string]string{}
	}
	pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] = s.now().UTC().Format(time.RFC3339Nano)

	if err := s.client.Patch(r.Context(), &pd, client.MergeFrom(orig)); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to resume latest for %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "resume-latest"})
	s.broker.Publish(Event{Name: deploymentSSEEvent(ns, name), Data: "resume-latest"})
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("Resumed tracking latest source revision for %s/%s", ns, name),
	}))
}

func (s *Server) handleSyncSource(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var src kilnv1alpha1.PackageSource
	nowStamp := s.now().UTC().Format(time.RFC3339Nano)
	if err := s.patchReconcileAnnotation(r.Context(), &src, ns, name, nowStamp); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to pull source %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventSourcesChanged, Data: "sync-requested"})
	s.broker.Publish(Event{Name: eventDeploymentsChanged, Data: "source-sync-requested"})
	msg := fmt.Sprintf("Refresh triggered for source %s/%s", ns, name)
	if src.Spec.Git != nil {
		msg = fmt.Sprintf("Pull triggered for Git source %s/%s", ns, name)
	}
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: msg,
	}))
}

func (s *Server) handleToggleSuspendSource(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var src kilnv1alpha1.PackageSource
	if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &src); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to load source %s/%s", ns, name), err)
		return
	}

	orig := src.DeepCopy()
	src.Spec.Suspend = !src.Spec.Suspend
	if err := s.client.Patch(r.Context(), &src, client.MergeFrom(orig)); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to update suspend state for %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventSourcesChanged, Data: "suspend-toggled"})
	actionLabel := "Resumed"
	if src.Spec.Suspend {
		actionLabel = "Suspended"
	}
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("%s source %s/%s", actionLabel, ns, name),
	}))
}

func (s *Server) handleToggleSuspendFunctionSource(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	var fnSrc kilnv1alpha1.FunctionSource
	if err := s.apiReader.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: name}, &fnSrc); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to load function source %s/%s", ns, name), err)
		return
	}

	orig := fnSrc.DeepCopy()
	fnSrc.Spec.Suspend = !fnSrc.Spec.Suspend
	if err := s.client.Patch(r.Context(), &fnSrc, client.MergeFrom(orig)); err != nil {
		s.renderToastError(w, r, fmt.Sprintf("Failed to update suspend state for %s/%s", ns, name), err)
		return
	}

	s.broker.Publish(Event{Name: eventSourcesChanged, Data: "function-source-suspend-toggled"})
	actionLabel := "Resumed"
	if fnSrc.Spec.Suspend {
		actionLabel = "Suspended"
	}
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "success",
		Message: fmt.Sprintf("%s function source %s/%s", actionLabel, ns, name),
	}))
}

func (s *Server) patchReconcileAnnotation(
	ctx context.Context,
	obj client.Object,
	namespace, name, timestamp string,
) error {
	if err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		return fmt.Errorf("fetching object %s/%s: %w", namespace, name, err)
	}
	orig, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("unexpected deep-copy type %T for %s/%s", obj, namespace, name)
	}
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation] = timestamp
	obj.SetAnnotations(annotations)
	if err := s.client.Patch(ctx, obj, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patching reconcile annotation on %s/%s: %w", namespace, name, err)
	}
	return nil
}

func (s *Server) loadDeploymentsView(r *http.Request) (components.DeploymentsView, error) {
	var depList kilnv1alpha1.PackageDeploymentList
	if err := s.client.List(r.Context(), &depList); err != nil {
		return components.DeploymentsView{}, fmt.Errorf("listing package deployments: %w", err)
	}

	var srcList kilnv1alpha1.PackageSourceList
	if err := s.client.List(r.Context(), &srcList); err != nil {
		return components.DeploymentsView{}, fmt.Errorf("listing package sources: %w", err)
	}

	fnSources := s.listFunctionSourcesBestEffort(r.Context())

	q := r.URL.Query()
	filter := components.DeploymentFilter{
		Query:     strings.TrimSpace(q.Get("q")),
		Namespace: strings.TrimSpace(q.Get("namespace")),
		Status:    strings.TrimSpace(q.Get("status")),
	}
	nav := s.newNavState("deployments", len(depList.Items), len(srcList.Items)+len(fnSources))

	return buildDeploymentsView(depList.Items, srcList.Items, filter, nav, s.now()), nil
}

func (s *Server) loadSourcesView(r *http.Request) (components.SourcesView, error) {
	var srcList kilnv1alpha1.PackageSourceList
	if err := s.client.List(r.Context(), &srcList); err != nil {
		return components.SourcesView{}, fmt.Errorf("listing package sources: %w", err)
	}

	var depList kilnv1alpha1.PackageDeploymentList
	if err := s.client.List(r.Context(), &depList); err != nil {
		return components.SourcesView{}, fmt.Errorf("listing package deployments: %w", err)
	}

	fnSources := s.listFunctionSourcesBestEffort(r.Context())
	nav := s.newNavState("sources", len(depList.Items), len(srcList.Items)+len(fnSources))
	q := r.URL.Query()

	return buildSourcesView(
		srcList.Items,
		fnSources,
		depList.Items,
		q.Get("q"),
		q.Get("kind"),
		s.globalSecretNamespace,
		nav,
		s.now(),
	), nil
}

func (s *Server) listFunctionSourcesBestEffort(ctx context.Context) []kilnv1alpha1.FunctionSource {
	if s.apiReader == nil {
		return nil
	}
	var fnList kilnv1alpha1.FunctionSourceList
	if err := s.apiReader.List(ctx, &fnList); err != nil {
		s.logger.DebugContext(ctx, "skipping function sources in ui list", "error", err)
		return nil
	}
	return fnList.Items
}

func (s *Server) loadDeploymentContext(
	ctx context.Context,
	namespace, name, activeNav string,
) (*kilnv1alpha1.PackageDeployment, *kilnv1alpha1.PackageSource, []kilnv1alpha1.PackageDeployment, components.NavState, error) {
	var pd kilnv1alpha1.PackageDeployment
	if err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pd); err != nil {
		return nil, nil, nil, components.NavState{}, err
	}

	var depList kilnv1alpha1.PackageDeploymentList
	if err := s.client.List(ctx, &depList); err != nil {
		return nil, nil, nil, components.NavState{}, fmt.Errorf("listing deployments: %w", err)
	}

	var srcList kilnv1alpha1.PackageSourceList
	if err := s.client.List(ctx, &srcList); err != nil {
		return nil, nil, nil, components.NavState{}, fmt.Errorf("listing sources: %w", err)
	}

	var srcPtr *kilnv1alpha1.PackageSource
	srcNS := effectiveNamespace(pd.Spec.SourceRef.Namespace, pd.Namespace)
	for i := range srcList.Items {
		if srcList.Items[i].Namespace == srcNS && srcList.Items[i].Name == pd.Spec.SourceRef.Name {
			cp := srcList.Items[i]
			srcPtr = &cp
			break
		}
	}

	fnSources := s.listFunctionSourcesBestEffort(ctx)
	nav := s.newNavState(activeNav, len(depList.Items), len(srcList.Items)+len(fnSources))

	return &pd, srcPtr, depList.Items, nav, nil
}

func (s *Server) newNavState(activeTab string, deploymentCount, sourceCount int) components.NavState {
	return components.NavState{
		ActiveTab:       activeTab,
		Version:         s.version,
		CSSVersion:      s.cssVersionTag(),
		DeploymentCount: deploymentCount,
		SourceCount:     sourceCount,
		IsReadOnly:      s.isReadOnly,
	}
}

func (s *Server) renderComponent(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.Render(r.Context(), w); err != nil {
		s.logger.ErrorContext(r.Context(), "rendering ui template failed", "path", r.URL.Path, "error", err)
	}
}

func (s *Server) renderServerError(w http.ResponseWriter, action string, err error) {
	s.logger.Error("ui handler error", "action", action, "error", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

func (s *Server) renderToastError(w http.ResponseWriter, r *http.Request, message string, err error) {
	s.logger.ErrorContext(r.Context(), "ui action failed", "path", r.URL.Path, "error", err)
	w.WriteHeader(http.StatusInternalServerError)
	s.renderComponent(w, r, components.ToastOOB(components.ToastData{
		Variant: "error",
		Message: message,
	}))
}

func sanitizeDetailTab(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "diff", "overrides", "history", "events":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "resources"
	}
}

func inventoryContains(
	entries []kilnv1alpha1.InventoryEntry,
	gvk schema.GroupVersionKind,
	namespace, name string,
) bool {
	for _, e := range entries {
		if e.Group == gvk.Group &&
			e.Version == gvk.Version &&
			e.Kind == gvk.Kind &&
			e.Namespace == namespace &&
			e.Name == name {
			return true
		}
	}
	return false
}
