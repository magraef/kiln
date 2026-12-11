package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/health"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/secrets"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// Options configures an Apply, Diff, or Destroy execution.
type Options struct {
	Owner            string
	FieldManager     string
	DefaultNamespace string
	Force            bool
	DryRun           bool
	Prune            bool
	PruneCRDs        bool
	PruneNamespaces  bool
	Wait             bool
	Timeout          time.Duration
	InventoryStore   inventory.Store
	Decrypter        secrets.Decrypter
}

// AppliedResource records a single resource delivered during Apply.
type AppliedResource struct {
	Group     string
	Version   string
	Kind      string
	Namespace string
	Name      string
	Wave      int
	Replaced  bool
}

// Result summarizes the outcome of an Apply execution.
type Result struct {
	Applied   []AppliedResource
	Pruned    []inventory.Entry
	Skipped   []inventory.SkippedEntry
	Inventory []inventory.Entry
}

// Engine executes wave-ordered Server-Side Apply, live dry-run diff, and inventory-backed pruning.
type Engine struct {
	client *Client
}

// NewEngine creates an Engine backed by the given cacheless Kubernetes Client.
func NewEngine(client *Client) *Engine {
	return &Engine{client: client}
}

// Apply delivers rendered KRM nodes in deterministic waves using Server-Side Apply,
// optional health waiting, and ownership-verified inventory pruning.
func (e *Engine) Apply(ctx context.Context, nodes []*yaml.RNode, opts Options) (*Result, error) {
	if e == nil || e.client == nil {
		return nil, fmt.Errorf("apply: nil engine client")
	}

	effectiveNodes := nodes
	if secrets.HasEncryptedNodes(nodes) {
		decrypted, cleanup, err := secrets.DecryptNodes(ctx, opts.Decrypter, nodes)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		effectiveNodes = decrypted
	}

	objs, err := NodesToUnstructured(effectiveNodes)
	if err != nil {
		return nil, err
	}

	for _, obj := range objs {
		stampOwnership(obj, opts.Owner)
	}

	waves := GroupIntoWaves(objs)
	res := &Result{
		Applied:   make([]AppliedResource, 0, len(objs)),
		Pruned:    []inventory.Entry{},
		Skipped:   []inventory.SkippedEntry{},
		Inventory: make([]inventory.Entry, 0, len(objs)),
	}

	fieldManager := effectiveFieldManager(opts)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	for _, wave := range waves {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		waveApplied := make([]*unstructured.Unstructured, 0, len(wave.Objects))
		for _, obj := range wave.Objects {
			prepared, replaced, err := e.applySingle(ctx, obj, opts, fieldManager)
			if err != nil {
				return res, err
			}
			waveApplied = append(waveApplied, prepared)

			gvk := prepared.GroupVersionKind()
			res.Applied = append(res.Applied, AppliedResource{
				Group:     gvk.Group,
				Version:   gvk.Version,
				Kind:      gvk.Kind,
				Namespace: prepared.GetNamespace(),
				Name:      prepared.GetName(),
				Wave:      wave.Number,
				Replaced:  replaced,
			})

			entry, err := inventory.EntryFromUnstructured(prepared)
			if err != nil {
				return res, err
			}
			entry.Wave = wave.Number
			res.Inventory = append(res.Inventory, entry)
		}

		if wave.HasCRDs() && !opts.DryRun {
			crdObjs := filterCRDs(waveApplied)
			crdWaitTimeout := min(timeout, 60*time.Second)
			if err := health.Wait(ctx, e.client.Dynamic, e.client.Mapper, crdObjs, crdWaitTimeout); err != nil {
				return res, fmt.Errorf("waiting for crd wave %d: %w", wave.Number, err)
			}
			e.client.ResetRESTMapper()
		}

		if opts.Wait && !opts.DryRun {
			if err := health.Wait(ctx, e.client.Dynamic, e.client.Mapper, waveApplied, timeout); err != nil {
				return res, fmt.Errorf("waiting for wave %d health: %w", wave.Number, err)
			}
		}
	}

	if opts.Prune && opts.InventoryStore != nil {
		prev, err := opts.InventoryStore.Load(ctx)
		if err != nil {
			return res, fmt.Errorf("loading previous inventory: %w", err)
		}
		orphans := inventory.ComputeOrphans(prev, res.Inventory)
		if len(orphans) > 0 {
			pruneRes, err := inventory.Prune(ctx, e.client.Dynamic, e.client.Mapper, orphans, inventory.PruneOptions{
				Owner:           opts.Owner,
				PruneCRDs:       opts.PruneCRDs,
				PruneNamespaces: opts.PruneNamespaces,
				DryRun:          opts.DryRun,
			})
			if err != nil {
				return res, fmt.Errorf("pruning orphaned resources: %w", err)
			}
			res.Pruned = pruneRes.Pruned
			res.Skipped = pruneRes.Skipped
		}
	}

	if !opts.DryRun && opts.InventoryStore != nil {
		if err := opts.InventoryStore.Save(ctx, res.Inventory); err != nil {
			return res, fmt.Errorf("saving inventory: %w", err)
		}
	}

	return res, nil
}

// Destroy prunes every resource recorded in opts.InventoryStore in reverse wave order
// after verifying ownership, then deletes or clears the inventory store.
func (e *Engine) Destroy(ctx context.Context, opts Options) (*inventory.PruneResult, error) {
	if e == nil || e.client == nil {
		return nil, fmt.Errorf("apply: nil engine client")
	}
	if opts.InventoryStore == nil {
		return nil, fmt.Errorf("apply: destroy requires an inventory store")
	}

	prev, err := opts.InventoryStore.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading inventory for destroy: %w", err)
	}

	pruneRes, err := inventory.Prune(ctx, e.client.Dynamic, e.client.Mapper, prev, inventory.PruneOptions{
		Owner:           opts.Owner,
		PruneCRDs:       opts.PruneCRDs,
		PruneNamespaces: opts.PruneNamespaces,
		DryRun:          opts.DryRun,
	})
	if err != nil {
		return pruneRes, err
	}

	if !opts.DryRun {
		if del, ok := opts.InventoryStore.(inventory.Deleter); ok && len(pruneRes.Skipped) == 0 {
			if err := del.Delete(ctx); err != nil {
				return pruneRes, err
			}
		} else {
			remaining := make([]inventory.Entry, 0, len(pruneRes.Skipped))
			for _, sk := range pruneRes.Skipped {
				remaining = append(remaining, sk.Entry)
			}
			if err := opts.InventoryStore.Save(ctx, remaining); err != nil {
				return pruneRes, err
			}
		}
	}

	return pruneRes, nil
}

func (e *Engine) applySingle(
	ctx context.Context,
	obj *unstructured.Unstructured,
	opts Options,
	fieldManager string,
) (*unstructured.Unstructured, bool, error) {
	prepared := obj.DeepCopy()
	ri, mapping, err := e.resourceInterfaceFor(prepared, opts.DefaultNamespace)
	if err != nil {
		return nil, false, err
	}

	isReplaceImmutable := strings.EqualFold(
		strings.TrimSpace(prepared.GetAnnotations()[kilnv1alpha1.AnnotationReplaceImmutable]),
		"true",
	)
	replaced := false

	if isReplaceImmutable {
		specHash, hashErr := inventory.ComputeSpecHash(prepared)
		if hashErr != nil {
			return nil, false, hashErr
		}
		annos := prepared.GetAnnotations()
		if annos == nil {
			annos = map[string]string{}
		}
		annos[kilnv1alpha1.AnnotationSpecHash] = specHash
		prepared.SetAnnotations(annos)

		if !opts.DryRun {
			wasReplaced, repErr := e.deleteIfImmutableChanged(ctx, ri, prepared, specHash)
			if repErr != nil {
				return nil, false, repErr
			}
			replaced = wasReplaced
		}
	}

	body, err := json.Marshal(prepared.Object)
	if err != nil {
		return nil, replaced, fmt.Errorf("marshaling %s/%s for ssa: %w", prepared.GetKind(), prepared.GetName(), err)
	}
	// Ensure serialized buffers (especially Secret manifests) are zeroed immediately after the API call.
	defer zeroBytes(body)

	force := opts.Force
	patchOpts := metav1.PatchOptions{
		FieldManager: fieldManager,
		Force:        &force,
	}
	if opts.DryRun {
		patchOpts.DryRun = []string{metav1.DryRunAll}
	}

	_, err = ri.Patch(ctx, prepared.GetName(), types.ApplyPatchType, body, patchOpts)
	if err != nil {
		return nil, replaced, fmt.Errorf(
			"server-side apply %s (%s) %s: %w",
			mapping.Resource.Resource,
			prepared.GetKind(),
			objectDisplayName(prepared),
			err,
		)
	}

	return prepared, replaced, nil
}

func (e *Engine) deleteIfImmutableChanged(
	ctx context.Context,
	ri dynamic.ResourceInterface,
	desired *unstructured.Unstructured,
	desiredHash string,
) (bool, error) {
	live, err := ri.Get(ctx, desired.GetName(), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("checking immutable object %s: %w", objectDisplayName(desired), err)
	}

	liveHash := strings.TrimSpace(live.GetAnnotations()[kilnv1alpha1.AnnotationSpecHash])
	hashChanged := liveHash != desiredHash

	jobTerminal := false
	if desired.GetKind() == "Job" {
		st := health.Evaluate(live).Status
		jobTerminal = st == health.StatusCurrent || st == health.StatusFailed
	}

	if !hashChanged && !jobTerminal {
		return false, nil
	}

	bgPolicy := metav1.DeletePropagationBackground
	if err := ri.Delete(ctx, desired.GetName(), metav1.DeleteOptions{PropagationPolicy: &bgPolicy}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("deleting immutable object %s before replace: %w", objectDisplayName(desired), err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		_, getErr := ri.Get(waitCtx, desired.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			return true, nil
		}
		if getErr != nil {
			return false, fmt.Errorf("waiting for deletion of %s: %w", objectDisplayName(desired), getErr)
		}
		select {
		case <-waitCtx.Done():
			return false, fmt.Errorf("timed out waiting for deletion of immutable object %s: %w", objectDisplayName(desired), waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (e *Engine) resourceInterfaceFor(
	obj *unstructured.Unstructured,
	defaultNamespace string,
) (dynamic.ResourceInterface, *meta.RESTMapping, error) {
	gvk := obj.GroupVersionKind()
	mapping, err := e.client.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving rest mapping for %s (%s): %w", gvk.String(), obj.GetName(), err)
	}

	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		ns := strings.TrimSpace(obj.GetNamespace())
		if ns == "" {
			if defaultNamespace != "" {
				ns = defaultNamespace
			} else {
				ns = "default"
			}
			obj.SetNamespace(ns)
		}
		return e.client.Dynamic.Resource(mapping.Resource).Namespace(ns), mapping, nil
	}

	return e.client.Dynamic.Resource(mapping.Resource), mapping, nil
}

func stampOwnership(obj *unstructured.Unstructured, owner string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[kilnv1alpha1.LabelManagedBy] = "kiln"
	obj.SetLabels(labels)

	if strings.TrimSpace(owner) != "" {
		annos := obj.GetAnnotations()
		if annos == nil {
			annos = map[string]string{}
		}
		annos[kilnv1alpha1.AnnotationOwner] = owner
		obj.SetAnnotations(annos)
	}
}

func effectiveFieldManager(opts Options) string {
	if strings.TrimSpace(opts.FieldManager) != "" {
		return opts.FieldManager
	}
	if strings.TrimSpace(opts.Owner) != "" {
		sanitized := strings.ReplaceAll(opts.Owner, "/", "-")
		return "kiln.dev/" + sanitized
	}
	return "kiln.dev/cli"
}

func filterCRDs(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	out := []*unstructured.Unstructured{}
	for _, obj := range objs {
		if obj != nil && obj.GetKind() == "CustomResourceDefinition" {
			out = append(out, obj)
		}
	}
	return out
}

func objectDisplayName(obj *unstructured.Unstructured) string {
	if obj.GetNamespace() != "" {
		return obj.GetNamespace() + "/" + obj.GetName()
	}
	return obj.GetName()
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
