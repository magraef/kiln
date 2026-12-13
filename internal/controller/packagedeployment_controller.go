package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/secrets/sops"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlpkg "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	sigsyaml "sigs.k8s.io/yaml"
)

// SourceRefIndexField is the field indexer key mapping PackageSource names to referencing PackageDeployments.
const SourceRefIndexField = ".spec.sourceRef.name"

// PackageDeploymentReconciler reconciles PackageDeployments against a target cluster without caching workload objects.
type PackageDeploymentReconciler struct {
	Client                  client.Client
	APIReader               client.Reader
	ApplyClient             *apply.Client
	Artifacts               *source.ArtifactStore
	OCIClientFactory        func(opts oci.ClientOptions) *oci.Client
	GitClient               *git.Client
	GitWorkDir              string
	Runner                  *pipeline.Runner
	Recorder                record.EventRecorder
	Logger                  *slog.Logger
	MaxConcurrentReconciles int
	GlobalSecretNamespace   string
	Now                     func() time.Time
}

// Reconcile executes the full GitOps render, ephemeral SOPS decrypt, wave SSA apply, health wait, and prune loop.
func (r *PackageDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, retErr error) {
	start := time.Now()
	defer func() {
		resultLabel := "success"
		if retErr != nil {
			resultLabel = "error"
		}
		reconcileDurationSeconds.WithLabelValues("packagedeployment", resultLabel).Observe(time.Since(start).Seconds())
	}()

	var pd kilnv1alpha1.PackageDeployment
	if err := r.Client.Get(ctx, req.NamespacedName, &pd); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 1. Handle deletion with finalizer pruning.
	if !pd.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &pd)
	}

	if !controllerutil.ContainsFinalizer(&pd, kilnv1alpha1.FinalizerName) {
		controllerutil.AddFinalizer(&pd, kilnv1alpha1.FinalizerName)
		if err := r.Client.Update(ctx, &pd); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 2. Suspend check.
	if pd.Spec.Suspend {
		return ctrl.Result{}, nil
	}

	// 3. Dependency gate (App-of-Apps ordering).
	if blockedBy, err := r.checkDependencies(ctx, &pd); err != nil {
		return ctrl.Result{}, err
	} else if blockedBy != "" {
		msg := fmt.Sprintf("waiting for dependency %s to become Ready", blockedBy)
		r.setCondition(&pd, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "DependencyNotReady", msg)
		r.setCondition(&pd, kilnv1alpha1.ConditionReconciling, metav1.ConditionTrue, "DependencyNotReady", msg)
		pd.Status.ObservedGeneration = pd.Generation
		_ = r.Client.Status().Update(ctx, &pd)
		packageReadyGauge.WithLabelValues(pd.Namespace, pd.Name).Set(0)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	// 4. Lookup referenced PackageSource.
	srcNS := pd.Spec.SourceRef.Namespace
	if srcNS == "" {
		srcNS = pd.Namespace
	}
	var src kilnv1alpha1.PackageSource
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: srcNS, Name: pd.Spec.SourceRef.Name}, &src); err != nil {
		msg := fmt.Sprintf("PackageSource %s/%s not available: %v", srcNS, pd.Spec.SourceRef.Name, err)
		r.setCondition(&pd, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "SourceNotReady", msg)
		pd.Status.ObservedGeneration = pd.Generation
		_ = r.Client.Status().Update(ctx, &pd)
		packageReadyGauge.WithLabelValues(pd.Namespace, pd.Name).Set(0)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	isPinned := pd.Spec.PinnedRevision != nil
	if !isPinned && (src.Status.Artifact == nil || src.Status.Artifact.Digest == "") {
		msg := fmt.Sprintf("PackageSource %s/%s has no artifact yet", srcNS, src.Name)
		r.setCondition(&pd, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "SourceNotReady", msg)
		pd.Status.ObservedGeneration = pd.Generation
		_ = r.Client.Status().Update(ctx, &pd)
		packageReadyGauge.WithLabelValues(pd.Namespace, pd.Name).Set(0)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	// 5. Resolve target artifact (either PackageSource latest or per-deployment pinned revision).
	targetArtifact, err := r.resolveTargetArtifact(ctx, &pd, &src)
	if err != nil {
		attemptedRev := ""
		if isPinned {
			attemptedRev = strings.TrimSpace(pd.Spec.PinnedRevision.Revision)
		}
		return r.failReconcile(ctx, &pd, attemptedRev, "PinnedArtifactFetchFailed", err)
	}

	// 6. Revision & Config Short-Circuit (zero YAML parsing / zero API calls when nothing changed inside interval).
	now := r.now()
	configHash := computeConfigHash(&pd.Spec)
	effectiveKey := targetArtifact.Digest + ":" + targetArtifact.Revision + ":" + configHash
	interval := pd.Spec.EffectiveInterval()
	requestedAt := ""
	if pd.Annotations != nil {
		requestedAt = pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation]
	}
	isForcedReconcile := requestedAt != "" && requestedAt != pd.Status.LastHandledReconcileAt

	isUnchanged := pd.Status.LastAppliedKey == effectiveKey &&
		pd.Status.ObservedGeneration == pd.Generation &&
		pd.Status.LastReconcileTime != nil &&
		apimeta.IsStatusConditionTrue(pd.Status.Conditions, kilnv1alpha1.ConditionReady)
	if !isForcedReconcile && isUnchanged {
		elapsed := now.Sub(pd.Status.LastReconcileTime.Time)
		if elapsed >= 0 && elapsed < interval {
			return ctrl.Result{RequeueAfter: interval - elapsed}, nil
		}
	}

	// Mark actively reconciling so live UI/watchers observe in-flight syncs.
	r.setCondition(&pd, kilnv1alpha1.ConditionReconciling, metav1.ConditionTrue, "Reconciling", "reconciling package deployment")
	_ = r.Client.Status().Update(ctx, &pd)

	// 7. Load Kpt package from bounded artifact store.
	if r.Artifacts == nil {
		return ctrl.Result{}, fmt.Errorf("controller: nil ArtifactStore on PackageDeploymentReconciler")
	}
	artifactFS, err := r.Artifacts.OpenFS(targetArtifact.Digest)
	if err != nil {
		if errors.Is(err, source.ErrArtifactNotFound) {
			msg := fmt.Sprintf("waiting for PackageSource %s/%s artifact cache repopulation", srcNS, src.Name)
			r.setCondition(&pd, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "ArtifactNotCached", msg)
			_ = r.Client.Status().Update(ctx, &pd)
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "ArtifactLoadFailed", err)
	}

	pkgFS, err := subPackageFS(artifactFS, pd.Spec.Path)
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "PathInvalid", err)
	}

	pkg, err := pkgmodel.LoadPackageFromFS(pkgFS)
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "PackageLoadFailed", err)
	}

	// 8. Fetch optional SOPS age key on demand via cacheless APIReader so both local-config
	//    pipeline inputs and rendered live Secrets can be decrypted ephemerally in memory.
	decrypter, cleanupDec, err := r.loadDecrypter(ctx, &pd)
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "DecryptionSetupFailed", err)
	}
	defer cleanupDec()

	// 9. Convert configOverrides and execute in-memory Kptfile pipeline.
	overrides, err := parseConfigOverrides(pd.Spec.ConfigOverrides)
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "InvalidConfigOverride", err)
	}
	runner := r.Runner
	if runner == nil {
		runner = pipeline.New()
	}
	runCtx := WithDeploymentNamespace(ctx, pd.Namespace)
	runRes, err := runner.Run(runCtx, pkg, pipeline.RunOptions{
		Overrides: overrides,
		Decrypter: decrypter,
	})
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "PipelineFailed", err)
	}
	rendered := pkgmodel.StripLocalConfig(runRes.Items)

	// 10. Apply ordered SSA waves, wait for kstatus health, and prune orphans.
	if r.ApplyClient == nil {
		return ctrl.Result{}, fmt.Errorf("controller: nil ApplyClient on PackageDeploymentReconciler")
	}
	ownerID := pd.Namespace + "/" + pd.Name
	statusStore := inventory.NewStatusStore(toInventoryEntries(pd.Status.Inventory), nil)
	engine := apply.NewEngine(r.ApplyClient)

	applyRes, err := engine.Apply(ctx, rendered, apply.Options{
		Owner:            ownerID,
		FieldManager:     "kilnd",
		DefaultNamespace: pd.Spec.TargetNamespace,
		Force:            pd.Spec.Force,
		Prune:            pd.Spec.ShouldPrune(),
		Wait:             pd.Spec.ShouldWait(),
		Timeout:          pd.Spec.EffectiveTimeout(),
		InventoryStore:   statusStore,
		Decrypter:        decrypter,
	})
	if err != nil {
		return r.failReconcile(ctx, &pd, targetArtifact.Revision, "ApplyFailed", err)
	}

	// 11. Persist status inventory, rollout history, conditions, metrics, and Kubernetes Events.
	reconcileTime := metav1.NewTime(now)
	pd.Status.ObservedGeneration = pd.Generation
	pd.Status.LastAttemptedRevision = targetArtifact.Revision
	pd.Status.LastAppliedRevision = targetArtifact.Revision
	pd.Status.ConfigHash = configHash
	pd.Status.LastAppliedKey = effectiveKey
	pd.Status.LastReconcileTime = &reconcileTime
	if requestedAt != "" {
		pd.Status.LastHandledReconcileAt = requestedAt
	}
	pd.Status.Inventory = fromInventoryEntries(applyRes.Inventory)
	recordRolloutHistory(&pd, targetArtifact, reconcileTime)

	pinnedSuffix := ""
	if isPinned {
		pinnedSuffix = " (pinned)"
	}
	msg := fmt.Sprintf(
		"applied %d resource(s), pruned %d at revision %s%s",
		len(applyRes.Applied),
		len(applyRes.Pruned),
		targetArtifact.Revision,
		pinnedSuffix,
	)
	r.setCondition(&pd, kilnv1alpha1.ConditionReady, metav1.ConditionTrue, "ReconciliationSucceeded", msg)
	r.setCondition(&pd, kilnv1alpha1.ConditionStalled, metav1.ConditionFalse, "ReconciliationSucceeded", "")
	r.setCondition(&pd, kilnv1alpha1.ConditionReconciling, metav1.ConditionFalse, "ReconciliationSucceeded", "")

	if err := r.Client.Status().Update(ctx, &pd); err != nil {
		return ctrl.Result{}, err
	}

	packageReadyGauge.WithLabelValues(pd.Namespace, pd.Name).Set(1)
	resourcesManagedGauge.WithLabelValues(pd.Namespace, pd.Name).Set(float64(len(applyRes.Inventory)))
	r.emitEvent(&pd, corev1.EventTypeNormal, "ReconciliationSucceeded", msg)

	if r.Logger != nil {
		r.Logger.Info("reconciled package deployment",
			"deployment", req.NamespacedName.String(),
			"revision", targetArtifact.Revision,
			"pinned", isPinned,
			"applied", len(applyRes.Applied),
			"pruned", len(applyRes.Pruned),
		)
	}

	return ctrl.Result{RequeueAfter: interval}, nil
}

func (r *PackageDeploymentReconciler) reconcileDelete(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(pd, kilnv1alpha1.FinalizerName) {
		return ctrl.Result{}, nil
	}

	if pd.Spec.ShouldPrune() && len(pd.Status.Inventory) > 0 && r.ApplyClient != nil {
		ownerID := pd.Namespace + "/" + pd.Name
		statusStore := inventory.NewStatusStore(toInventoryEntries(pd.Status.Inventory), nil)
		engine := apply.NewEngine(r.ApplyClient)
		if _, err := engine.Destroy(ctx, apply.Options{
			Owner:          ownerID,
			InventoryStore: statusStore,
		}); err != nil {
			r.emitEvent(pd, corev1.EventTypeWarning, "PruneOnDeleteFailed", err.Error())
			return ctrl.Result{RequeueAfter: pd.Spec.EffectiveRetryInterval()}, nil
		}
	}

	controllerutil.RemoveFinalizer(pd, kilnv1alpha1.FinalizerName)
	if err := r.Client.Update(ctx, pd); err != nil {
		return ctrl.Result{}, err
	}

	packageReadyGauge.DeleteLabelValues(pd.Namespace, pd.Name)
	resourcesManagedGauge.DeleteLabelValues(pd.Namespace, pd.Name)
	return ctrl.Result{}, nil
}

func (r *PackageDeploymentReconciler) checkDependencies(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
) (string, error) {
	for _, depRef := range pd.Spec.DependsOn {
		ns := depRef.Namespace
		if ns == "" {
			ns = pd.Namespace
		}
		var dep kilnv1alpha1.PackageDeployment
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: depRef.Name}, &dep)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return ns + "/" + depRef.Name, nil
			}
			return "", err
		}
		if !apimeta.IsStatusConditionTrue(dep.Status.Conditions, kilnv1alpha1.ConditionReady) {
			return ns + "/" + depRef.Name, nil
		}
	}
	return "", nil
}

func (r *PackageDeploymentReconciler) loadDecrypter(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
) (secrets.Decrypter, func(), error) {
	if pd.Spec.Decryption == nil {
		return nil, func() {}, nil
	}
	if !strings.EqualFold(pd.Spec.Decryption.Provider, "sops") {
		return nil, func() {}, fmt.Errorf("unsupported decryption provider %q", pd.Spec.Decryption.Provider)
	}
	if pd.Spec.Decryption.SecretRef == nil || pd.Spec.Decryption.SecretRef.Name == "" {
		return nil, func() {}, fmt.Errorf("decryption.secretRef.name is required for sops provider")
	}

	secretNS, err := ResolveSecretNamespace(pd.Namespace, pd.Spec.Decryption.SecretRef.Namespace, r.GlobalSecretNamespace)
	if err != nil {
		return nil, func() {}, err
	}

	// Strictly cacheless read via APIReader so Secret contents never sit in controller-runtime cache.
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: secretNS,
		Name:      pd.Spec.Decryption.SecretRef.Name,
	}, &sec); err != nil {
		return nil, func() {}, fmt.Errorf("reading decryption secret %s/%s: %w", secretNS, pd.Spec.Decryption.SecretRef.Name, err)
	}

	var keyBuf []byte
	for k, v := range sec.Data {
		if strings.HasSuffix(k, ".agekey") || k == "keys.txt" || strings.Contains(string(v), "AGE-SECRET-KEY-") {
			keyBuf = append(keyBuf, v...)
			keyBuf = append(keyBuf, '\n')
		}
	}
	for _, v := range sec.Data {
		secrets.ZeroBytes(v)
	}

	cleanup := func() {
		secrets.ZeroBytes(keyBuf)
	}
	if len(keyBuf) == 0 {
		cleanup()
		return nil, func() {}, fmt.Errorf("secret %s/%s contains no age private key entries", pd.Namespace, pd.Spec.Decryption.SecretRef.Name)
	}

	dec, err := sops.NewAgeDecrypterFromKeyBytes(keyBuf)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return dec, cleanup, nil
}

func (r *PackageDeploymentReconciler) failReconcile(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
	revision, reason string,
	err error,
) (ctrl.Result, error) {
	pd.Status.ObservedGeneration = pd.Generation
	if pd.Annotations != nil {
		if requestedAt := pd.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation]; requestedAt != "" {
			pd.Status.LastHandledReconcileAt = requestedAt
		}
	}
	if revision != "" {
		pd.Status.LastAttemptedRevision = revision
	}
	r.setCondition(pd, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, reason, err.Error())
	r.setCondition(pd, kilnv1alpha1.ConditionReconciling, metav1.ConditionFalse, reason, err.Error())
	_ = r.Client.Status().Update(ctx, pd)

	packageReadyGauge.WithLabelValues(pd.Namespace, pd.Name).Set(0)
	r.emitEvent(pd, corev1.EventTypeWarning, reason, err.Error())
	return ctrl.Result{RequeueAfter: pd.Spec.EffectiveRetryInterval()}, nil
}

func (r *PackageDeploymentReconciler) setCondition(
	pd *kilnv1alpha1.PackageDeployment,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
) {
	apimeta.SetStatusCondition(&pd.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: pd.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func (r *PackageDeploymentReconciler) emitEvent(pd *kilnv1alpha1.PackageDeployment, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(pd, eventType, reason, message)
	}
}

func (r *PackageDeploymentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager registers PackageDeploymentReconciler watching only PackageDeployment and PackageSource CRDs.
func (r *PackageDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&kilnv1alpha1.PackageDeployment{},
		SourceRefIndexField,
		func(rawObj client.Object) []string {
			pd, ok := rawObj.(*kilnv1alpha1.PackageDeployment)
			if !ok || pd.Spec.SourceRef.Name == "" {
				return nil
			}
			return []string{pd.Spec.SourceRef.Name}
		},
	); err != nil {
		return fmt.Errorf("indexing PackageDeployment %s: %w", SourceRefIndexField, err)
	}

	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = 2
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&kilnv1alpha1.PackageDeployment{}).
		Watches(
			&kilnv1alpha1.PackageSource{},
			handler.EnqueueRequestsFromMapFunc(r.mapSourceToDeployments),
		).
		WithOptions(ctrlpkg.Options{
			MaxConcurrentReconciles: concurrency,
		}).
		Complete(r)
}

func (r *PackageDeploymentReconciler) mapSourceToDeployments(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	src, ok := obj.(*kilnv1alpha1.PackageSource)
	if !ok {
		return nil
	}

	var list kilnv1alpha1.PackageDeploymentList
	if err := r.Client.List(ctx, &list, client.MatchingFields{SourceRefIndexField: src.Name}); err != nil {
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, pd := range list.Items {
		refNS := pd.Spec.SourceRef.Namespace
		if refNS == "" {
			refNS = pd.Namespace
		}
		if refNS != src.Namespace {
			continue
		}
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: pd.Namespace,
				Name:      pd.Name,
			},
		})
	}
	return reqs
}

func subPackageFS(root fs.FS, rawPath string) (fs.FS, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." || trimmed == "./" || trimmed == "/" {
		return root, nil
	}
	cleaned := path.Clean(strings.TrimPrefix(trimmed, "./"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return root, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid spec.path %q: path traversal not allowed", rawPath)
	}
	sub, err := fs.Sub(root, cleaned)
	if err != nil {
		return nil, fmt.Errorf("opening package subpath %q: %w", cleaned, err)
	}
	return sub, nil
}

func parseConfigOverrides(specs []kilnv1alpha1.ConfigOverrideSpec) ([]pkgmodel.ConfigOverride, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]pkgmodel.ConfigOverride, 0, len(specs))
	for _, spec := range specs {
		patchMap := map[string]any{}
		if len(spec.Patch.Raw) > 0 {
			if err := sigsyaml.Unmarshal(spec.Patch.Raw, &patchMap); err != nil {
				return nil, fmt.Errorf("unmarshaling configOverride patch for %s/%s: %w", spec.Kind, spec.Name, err)
			}
		}
		out = append(out, pkgmodel.ConfigOverride{
			APIVersion: spec.APIVersion,
			Kind:       spec.Kind,
			Name:       spec.Name,
			Namespace:  spec.Namespace,
			Patch:      patchMap,
		})
	}
	return out, nil
}

func computeConfigHash(spec *kilnv1alpha1.PackageDeploymentSpec) string {
	payload := struct {
		Path            string                            `json:"path"`
		TargetNamespace string                            `json:"targetNamespace"`
		Force           bool                              `json:"force"`
		Prune           bool                              `json:"prune"`
		Wait            bool                              `json:"wait"`
		ConfigOverrides []kilnv1alpha1.ConfigOverrideSpec `json:"configOverrides"`
	}{
		Path:            spec.Path,
		TargetNamespace: spec.TargetNamespace,
		Force:           spec.Force,
		Prune:           spec.ShouldPrune(),
		Wait:            spec.ShouldWait(),
		ConfigOverrides: spec.ConfigOverrides,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func toInventoryEntries(in []kilnv1alpha1.InventoryEntry) []inventory.Entry {
	out := make([]inventory.Entry, 0, len(in))
	for _, e := range in {
		out = append(out, inventory.Entry{
			Group:     e.Group,
			Version:   e.Version,
			Kind:      e.Kind,
			Namespace: e.Namespace,
			Name:      e.Name,
			Wave:      e.Wave,
			SpecHash:  e.SpecHash,
		})
	}
	return out
}

func fromInventoryEntries(in []inventory.Entry) []kilnv1alpha1.InventoryEntry {
	out := make([]kilnv1alpha1.InventoryEntry, 0, len(in))
	for _, e := range in {
		out = append(out, kilnv1alpha1.InventoryEntry{
			Group:     e.Group,
			Version:   e.Version,
			Kind:      e.Kind,
			Namespace: e.Namespace,
			Name:      e.Name,
			Wave:      e.Wave,
			SpecHash:  e.SpecHash,
		})
	}
	return out
}

func (r *PackageDeploymentReconciler) resolveTargetArtifact(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
	src *kilnv1alpha1.PackageSource,
) (*kilnv1alpha1.Artifact, error) {
	if pd.Spec.PinnedRevision == nil {
		return src.Status.Artifact, nil
	}

	pinnedRev := strings.TrimSpace(pd.Spec.PinnedRevision.Revision)
	pinnedDigest := strings.TrimSpace(pd.Spec.PinnedRevision.Digest)
	if pinnedRev == "" {
		return nil, fmt.Errorf("spec.pinnedRevision.revision must be non-empty")
	}

	// Preserve human-readable commit/OCI metadata from rollout history or current source artifact.
	var msg, author string
	for _, entry := range pd.Status.History {
		if entry.Revision == pinnedRev || (pinnedDigest != "" && entry.Digest == pinnedDigest) {
			msg = entry.Message
			author = entry.Author
			if pinnedDigest == "" {
				pinnedDigest = entry.Digest
			}
			break
		}
	}
	if src.Status.Artifact != nil &&
		(src.Status.Artifact.Revision == pinnedRev || (pinnedDigest != "" && src.Status.Artifact.Digest == pinnedDigest)) {
		if msg == "" {
			msg = src.Status.Artifact.Message
		}
		if author == "" {
			author = src.Status.Artifact.Author
		}
		if pinnedDigest == "" {
			pinnedDigest = src.Status.Artifact.Digest
		}
	}

	// Fast path: reuse artifact if it is already present in the bounded local ArtifactStore.
	if pinnedDigest != "" && r.Artifacts != nil && r.Artifacts.Has(pinnedDigest) {
		return &kilnv1alpha1.Artifact{
			Revision: pinnedRev,
			Digest:   pinnedDigest,
			Message:  msg,
			Author:   author,
		}, nil
	}

	// Slow path (evicted from cache or after controller restart): fetch the exact pinned revision on demand.
	fetched, err := r.fetchPinnedArtifact(ctx, src, pinnedRev, pinnedDigest)
	if err != nil {
		return nil, err
	}
	if fetched.Message == "" {
		fetched.Message = msg
	}
	if fetched.Author == "" {
		fetched.Author = author
	}
	return fetched, nil
}

func (r *PackageDeploymentReconciler) fetchPinnedArtifact(
	ctx context.Context,
	src *kilnv1alpha1.PackageSource,
	pinnedRev, pinnedDigest string,
) (*kilnv1alpha1.Artifact, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	switch {
	case src.Spec.Git != nil:
		spec := src.Spec.Git
		creds, cleanup, err := loadSourceCredentials(ctx, reader, src.Namespace, spec.SecretRef, "", r.GlobalSecretNamespace)
		if err != nil {
			return nil, err
		}
		defer cleanup()

		gitClient := r.GitClient
		if gitClient == nil {
			gitClient = git.NewClient()
		}

		commitSHA := extractGitCommit(pinnedRev)
		fetched, err := gitClient.Fetch(ctx, git.FetchOptions{
			URL:            spec.URL,
			Commit:         commitSHA,
			SparsePath:     spec.SparsePath,
			Username:       creds.username,
			Password:       creds.password,
			Token:          creds.token,
			SSHPrivateKey:  creds.sshPrivateKey,
			SSHKeyPassword: creds.sshKeyPassword,
			SSHUser:        creds.sshUser,
			KnownHosts:     creds.knownHosts,
			WorkDir:        r.GitWorkDir,
		})
		if err != nil {
			return nil, fmt.Errorf("fetching pinned git revision %q: %w", pinnedRev, err)
		}
		if r.Artifacts != nil {
			if err := r.Artifacts.Put(fetched.Digest, fetched.TarGz); err != nil {
				return nil, fmt.Errorf("caching pinned git artifact: %w", err)
			}
		}
		return &kilnv1alpha1.Artifact{
			Revision:       pinnedRev,
			Digest:         fetched.Digest,
			Message:        fetched.Message,
			Author:         fetched.Author,
			LastUpdateTime: metav1.Now(),
			Size:           fetched.Size,
		}, nil

	case src.Spec.OCI != nil:
		spec := src.Spec.OCI
		targetRegistry := ""
		if parsedRef, err := oci.ParseReference(spec.URL); err == nil {
			targetRegistry = parsedRef.Registry
		}
		creds, cleanup, err := loadSourceCredentials(ctx, reader, src.Namespace, spec.SecretRef, targetRegistry, r.GlobalSecretNamespace)
		if err != nil {
			return nil, err
		}
		defer cleanup()

		factory := r.OCIClientFactory
		if factory == nil {
			factory = oci.NewClient
		}
		ociClient := factory(oci.ClientOptions{
			PlainHTTP: spec.Insecure,
			Username:  creds.username,
			Password:  creds.password,
			Token:     creds.token,
		})

		base := strings.TrimSpace(spec.URL)
		fullRef := base
		if targetDigest := extractOCIDigest(pinnedRev, pinnedDigest); targetDigest != "" {
			fullRef = base + "@" + targetDigest
		} else {
			fullRef = base + ":" + pinnedRev
		}

		pulled, err := ociClient.Pull(ctx, fullRef)
		if err != nil {
			return nil, fmt.Errorf("fetching pinned oci revision %q: %w", pinnedRev, err)
		}
		if r.Artifacts != nil {
			if err := r.Artifacts.Put(pulled.Digest, pulled.TarGz); err != nil {
				return nil, fmt.Errorf("caching pinned oci artifact: %w", err)
			}
		}
		return &kilnv1alpha1.Artifact{
			Revision:       pinnedRev,
			Digest:         pulled.Digest,
			Message:        truncateSummary(firstNonEmptyString(pulled.Annotations["org.opencontainers.image.description"], pulled.Annotations["org.opencontainers.image.title"]), 120),
			Author:         truncateSummary(pulled.Annotations["org.opencontainers.image.authors"], 80),
			LastUpdateTime: metav1.Now(),
			Size:           pulled.Size,
		}, nil

	default:
		return nil, fmt.Errorf("PackageSource %s/%s configures neither git nor oci", src.Namespace, src.Name)
	}
}

func extractGitCommit(rev string) string {
	rev = strings.TrimSpace(rev)
	if _, after, ok := strings.Cut(rev, "@"); ok && after != "" {
		return after
	}
	return rev
}

func extractOCIDigest(rev, digest string) string {
	if strings.HasPrefix(digest, "sha256:") {
		return digest
	}
	if _, after, ok := strings.Cut(rev, "@"); ok && strings.HasPrefix(after, "sha256:") {
		return after
	}
	if strings.HasPrefix(rev, "sha256:") {
		return rev
	}
	return ""
}

func recordRolloutHistory(
	pd *kilnv1alpha1.PackageDeployment,
	artifact *kilnv1alpha1.Artifact,
	deployedAt metav1.Time,
) {
	if pd == nil || artifact == nil || artifact.Revision == "" {
		return
	}
	limit := pd.Spec.EffectiveRevisionHistoryLimit()
	if limit == 0 {
		pd.Status.History = nil
		return
	}

	// Deduplicate periodic re-syncs of the same top revision so older rollouts stay available.
	if len(pd.Status.History) > 0 &&
		pd.Status.History[0].Revision == artifact.Revision &&
		pd.Status.History[0].Digest == artifact.Digest {
		if pd.Status.History[0].Message == "" && artifact.Message != "" {
			pd.Status.History[0].Message = artifact.Message
		}
		if pd.Status.History[0].Author == "" && artifact.Author != "" {
			pd.Status.History[0].Author = artifact.Author
		}
		if len(pd.Status.History) > limit {
			pd.Status.History = pd.Status.History[:limit]
		}
		return
	}

	entry := kilnv1alpha1.RolloutHistoryEntry{
		Revision:   artifact.Revision,
		Digest:     artifact.Digest,
		Message:    artifact.Message,
		Author:     artifact.Author,
		DeployedAt: deployedAt,
	}

	next := make([]kilnv1alpha1.RolloutHistoryEntry, 0, limit)
	next = append(next, entry)
	for _, existing := range pd.Status.History {
		if existing.Revision == entry.Revision && existing.Digest == entry.Digest {
			continue
		}
		if len(next) >= limit {
			break
		}
		next = append(next, existing)
	}
	pd.Status.History = next
}
