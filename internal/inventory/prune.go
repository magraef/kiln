package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
)

// PruneOptions controls ownership-verified orphan resource deletion.
type PruneOptions struct {
	Owner           string
	PruneCRDs       bool
	PruneNamespaces bool
	DryRun          bool
}

// SkippedEntry records an orphan resource that was intentionally not deleted along with the reason.
type SkippedEntry struct {
	Entry  Entry
	Reason string
}

// PruneResult summarizes which orphaned objects were pruned or safely skipped.
type PruneResult struct {
	Pruned  []Entry
	Skipped []SkippedEntry
}

// Prune deletes orphaned cluster resources in reverse wave order after performing a scoped GET
// to verify `kiln.dev/owner` ownership and `kiln.dev/prune != disabled`.
func Prune(
	ctx context.Context,
	client dynamic.Interface,
	mapper meta.RESTMapper,
	orphans []Entry,
	opts PruneOptions,
) (*PruneResult, error) {
	sorted := append([]Entry{}, orphans...)
	SortReverseWave(sorted)

	res := &PruneResult{
		Pruned:  []Entry{},
		Skipped: []SkippedEntry{},
	}

	bgPolicy := metav1.DeletePropagationBackground
	var errs []error

	for _, entry := range sorted {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}

		if entry.Kind == "CustomResourceDefinition" && !opts.PruneCRDs {
			res.Skipped = append(res.Skipped, SkippedEntry{
				Entry:  entry,
				Reason: "crd pruning is disabled by default",
			})
			continue
		}
		if entry.Kind == "Namespace" && !opts.PruneNamespaces {
			res.Skipped = append(res.Skipped, SkippedEntry{
				Entry:  entry,
				Reason: "namespace pruning is disabled by default",
			})
			continue
		}

		mapping, err := mapper.RESTMapping(entry.GroupVersionKind().GroupKind(), entry.Version)
		if err != nil {
			if meta.IsNoMatchError(err) {
				res.Skipped = append(res.Skipped, SkippedEntry{
					Entry:  entry,
					Reason: "resource type no longer registered in cluster",
				})
				continue
			}
			errs = append(errs, fmt.Errorf("resolving rest mapping for orphan %s: %w", entry.IdentityKey(), err))
			continue
		}

		var ri dynamic.ResourceInterface
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			ns := entry.Namespace
			if ns == "" {
				ns = "default"
			}
			ri = client.Resource(mapping.Resource).Namespace(ns)
		} else {
			ri = client.Resource(mapping.Resource)
		}

		live, err := ri.Get(ctx, entry.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("verifying ownership of orphan %s: %w", entry.IdentityKey(), err))
			continue
		}

		annos := live.GetAnnotations()
		if strings.EqualFold(strings.TrimSpace(annos[kilnv1alpha1.AnnotationPrune]), "disabled") {
			res.Skipped = append(res.Skipped, SkippedEntry{
				Entry:  entry,
				Reason: "annotated with kiln.dev/prune=disabled",
			})
			continue
		}

		liveOwner := strings.TrimSpace(annos[kilnv1alpha1.AnnotationOwner])
		if opts.Owner != "" && liveOwner != opts.Owner {
			res.Skipped = append(res.Skipped, SkippedEntry{
				Entry:  entry,
				Reason: fmt.Sprintf("owner mismatch (live=%q, expected=%q)", liveOwner, opts.Owner),
			})
			continue
		}

		if !opts.DryRun {
			delOpts := metav1.DeleteOptions{
				PropagationPolicy: &bgPolicy,
			}
			if err := ri.Delete(ctx, entry.Name, delOpts); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting orphan %s: %w", entry.IdentityKey(), err))
				continue
			}
		}

		res.Pruned = append(res.Pruned, entry)
	}

	return res, errors.Join(errs...)
}
