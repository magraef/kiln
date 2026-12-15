package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/spf13/cobra"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var packageDeploymentGVR = schema.GroupVersionResource{
	Group:    kilnv1alpha1.GroupVersion.Group,
	Version:  kilnv1alpha1.GroupVersion.Version,
	Resource: "packagedeployments",
}

func newRolloutCommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		namespace   string
		kubeContext string
		kubeconfig  string
	)

	cmd := &cobra.Command{
		Use:   "rollout",
		Short: "Inspect rollout history, rollback to a previous successful revision, or resume tracking latest",
	}

	pf := cmd.PersistentFlags()
	pf.StringVarP(&namespace, "namespace", "n", "default", "Namespace of the PackageDeployment")
	pf.StringVar(&kubeContext, "context", "", "Kubeconfig context name")
	pf.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")

	cmd.AddCommand(
		newRolloutHistoryCommand(clientFactory, &namespace, &kubeconfig, &kubeContext),
		newRolloutUndoCommand(clientFactory, &namespace, &kubeconfig, &kubeContext),
		newRolloutResumeCommand(clientFactory, &namespace, &kubeconfig, &kubeContext),
	)
	return cmd
}

func newRolloutHistoryCommand(
	clientFactory ApplyClientFactory,
	namespace, kubeconfig, kubeContext *string,
) *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:   "history <deployment>",
		Short: "Show recent successful rollouts recorded in PackageDeployment status.history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ns := effectiveRolloutNamespace(*namespace)

			applyClient, err := clientFactory(*kubeconfig, *kubeContext)
			if err != nil {
				return err
			}

			pd, err := fetchPackageDeployment(cmd.Context(), applyClient.Dynamic, ns, name)
			if err != nil {
				return err
			}

			if strings.EqualFold(strings.TrimSpace(outputFormat), "json") {
				history := pd.Status.History
				if history == nil {
					history = []kilnv1alpha1.RolloutHistoryEntry{}
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(history)
			}

			return printRolloutHistory(cmd.OutOrStdout(), pd)
		},
	}

	cmd.Flags().StringVarP(&outputFormat, "output", "o", "table", "Output format: table or json")
	return cmd
}

func newRolloutUndoCommand(
	clientFactory ApplyClientFactory,
	namespace, kubeconfig, kubeContext *string,
) *cobra.Command {
	var (
		toTarget string
		isWait   bool
		timeout  time.Duration
	)

	cmd := &cobra.Command{
		Use:   "undo <deployment>",
		Short: "Rollback a PackageDeployment by pinning it to a previous successful revision",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ns := effectiveRolloutNamespace(*namespace)

			applyClient, err := clientFactory(*kubeconfig, *kubeContext)
			if err != nil {
				return err
			}

			pd, err := fetchPackageDeployment(cmd.Context(), applyClient.Dynamic, ns, name)
			if err != nil {
				return err
			}

			target, err := selectRollbackTarget(pd, toTarget)
			if err != nil {
				return err
			}

			requestedAt := time.Now().UTC().Format(time.RFC3339Nano)
			patchBody, err := json.Marshal(map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						kilnv1alpha1.ReconcileRequestedAtAnnotation: requestedAt,
					},
				},
				"spec": map[string]any{
					"pinnedRevision": map[string]string{
						"revision": target.Revision,
						"digest":   target.Digest,
					},
				},
			})
			if err != nil {
				return fmt.Errorf("marshaling rollback patch: %w", err)
			}

			if _, err := applyClient.Dynamic.Resource(packageDeploymentGVR).Namespace(ns).Patch(
				cmd.Context(),
				name,
				types.MergePatchType,
				patchBody,
				metav1.PatchOptions{},
			); err != nil {
				return fmt.Errorf("patching PackageDeployment %s/%s for rollback: %w", ns, name, err)
			}

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "PackageDeployment %s/%s pinned to revision %s", ns, name, shortRolloutRevision(target.Revision))
			if target.Message != "" {
				_, _ = fmt.Fprintf(out, " (%s)", target.Message)
			}
			_, _ = fmt.Fprintln(out)

			if isWait {
				if err := waitForRolloutReconcile(cmd.Context(), applyClient.Dynamic, ns, name, requestedAt, target.Revision, timeout); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "Rollback complete: %s/%s is Ready at revision %s\n", ns, name, shortRolloutRevision(target.Revision))
			}

			_, _ = fmt.Fprintf(out, "Run `kiln rollout resume %s -n %s` to resume tracking the latest PackageSource revision.\n", name, ns)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&toTarget, "to", "", "Target history index (e.g. 2) or revision SHA/tag prefix to rollback to")
	f.BoolVar(&isWait, "wait", false, "Wait until kilnd finishes reconciling the rollback")
	f.DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum duration to wait when --wait is enabled")
	return cmd
}

func newRolloutResumeCommand(
	clientFactory ApplyClientFactory,
	namespace, kubeconfig, kubeContext *string,
) *cobra.Command {
	var (
		isWait  bool
		timeout time.Duration
	)

	cmd := &cobra.Command{
		Use:   "resume <deployment>",
		Short: "Clear spec.pinnedRevision so the PackageDeployment tracks its PackageSource head again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ns := effectiveRolloutNamespace(*namespace)

			applyClient, err := clientFactory(*kubeconfig, *kubeContext)
			if err != nil {
				return err
			}

			pd, err := fetchPackageDeployment(cmd.Context(), applyClient.Dynamic, ns, name)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if pd.Spec.PinnedRevision == nil {
				_, _ = fmt.Fprintf(out, "PackageDeployment %s/%s is not pinned; already tracking latest source revision.\n", ns, name)
				return nil
			}

			requestedAt := time.Now().UTC().Format(time.RFC3339Nano)
			patchBody, err := json.Marshal(map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						kilnv1alpha1.ReconcileRequestedAtAnnotation: requestedAt,
					},
				},
				"spec": map[string]any{
					"pinnedRevision": nil,
				},
			})
			if err != nil {
				return fmt.Errorf("marshaling resume patch: %w", err)
			}

			if _, err := applyClient.Dynamic.Resource(packageDeploymentGVR).Namespace(ns).Patch(
				cmd.Context(),
				name,
				types.MergePatchType,
				patchBody,
				metav1.PatchOptions{},
			); err != nil {
				return fmt.Errorf("clearing pinnedRevision on PackageDeployment %s/%s: %w", ns, name, err)
			}

			_, _ = fmt.Fprintf(out, "PackageDeployment %s/%s unpinned; resuming latest PackageSource revision.\n", ns, name)
			if isWait {
				if err := waitForRolloutReconcile(cmd.Context(), applyClient.Dynamic, ns, name, requestedAt, "", timeout); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "Resume complete: %s/%s is Ready.\n", ns, name)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.BoolVar(&isWait, "wait", false, "Wait until kilnd finishes reconciling the latest revision")
	f.DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum duration to wait when --wait is enabled")
	return cmd
}

func fetchPackageDeployment(
	ctx context.Context,
	dyn dynamic.Interface,
	namespace, name string,
) (*kilnv1alpha1.PackageDeployment, error) {
	u, err := dyn.Resource(packageDeploymentGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("fetching package deployment %s/%s: %w", namespace, name, err)
	}
	var pd kilnv1alpha1.PackageDeployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &pd); err != nil {
		return nil, fmt.Errorf("decoding package deployment %s/%s: %w", namespace, name, err)
	}
	return &pd, nil
}

func selectRollbackTarget(pd *kilnv1alpha1.PackageDeployment, rawTarget string) (kilnv1alpha1.RolloutHistoryEntry, error) {
	history := pd.Status.History
	if len(history) == 0 {
		return kilnv1alpha1.RolloutHistoryEntry{}, fmt.Errorf("package deployment %s/%s has no successful rollouts in status.history", pd.Namespace, pd.Name)
	}

	target := strings.TrimSpace(rawTarget)
	if target == "" {
		// If the latest reconcile attempt failed on a newer revision, roll back to the
		// most recent known-good revision (history[0]). Otherwise roll back to the previous
		// successful revision (history[1]).
		readyTrue := apimeta.IsStatusConditionTrue(pd.Status.Conditions, kilnv1alpha1.ConditionReady)
		if !readyTrue && pd.Status.LastAttemptedRevision != "" && pd.Status.LastAttemptedRevision != history[0].Revision {
			return history[0], nil
		}
		activeRev := pd.Status.LastAppliedRevision
		if pd.Spec.PinnedRevision != nil && strings.TrimSpace(pd.Spec.PinnedRevision.Revision) != "" {
			activeRev = strings.TrimSpace(pd.Spec.PinnedRevision.Revision)
		}
		for _, entry := range history {
			if entry.Revision != activeRev {
				return entry, nil
			}
		}
		return kilnv1alpha1.RolloutHistoryEntry{}, fmt.Errorf("package deployment %s/%s has no earlier rollout in status.history to rollback to", pd.Namespace, pd.Name)
	}

	// Support 1-based history index (e.g. "2" or "#2").
	trimmedIdx := strings.TrimPrefix(target, "#")
	if idx, err := strconv.Atoi(trimmedIdx); err == nil {
		if idx < 1 || idx > len(history) {
			return kilnv1alpha1.RolloutHistoryEntry{}, fmt.Errorf("history index %d out of range (1..%d)", idx, len(history))
		}
		return history[idx-1], nil
	}

	// Otherwise match exact revision/digest or unique prefix (including commit SHA after '@').
	matches := make([]kilnv1alpha1.RolloutHistoryEntry, 0, len(history))
	for _, entry := range history {
		if entry.Revision == target || entry.Digest == target {
			return entry, nil
		}
		_, commitPart, hasAt := strings.Cut(entry.Revision, "@")
		if strings.HasPrefix(entry.Revision, target) ||
			strings.HasPrefix(entry.Digest, target) ||
			(hasAt && strings.HasPrefix(commitPart, target)) {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return kilnv1alpha1.RolloutHistoryEntry{}, fmt.Errorf("revision selector %q matches %d history entries; specify a longer revision or index", target, len(matches))
	}
	return kilnv1alpha1.RolloutHistoryEntry{}, fmt.Errorf("revision %q not found in status.history for %s/%s", target, pd.Namespace, pd.Name)
}

func waitForRolloutReconcile(
	ctx context.Context,
	dyn dynamic.Interface,
	namespace, name, requestedAt, expectedRevision string,
	timeout time.Duration,
) error {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		pd, err := fetchPackageDeployment(waitCtx, dyn, namespace, name)
		if err != nil {
			return err
		}
		if pd.Status.LastHandledReconcileAt == requestedAt {
			readyCond := apimeta.FindStatusCondition(pd.Status.Conditions, kilnv1alpha1.ConditionReady)
			if readyCond != nil && readyCond.Status == metav1.ConditionTrue {
				if expectedRevision == "" || pd.Status.LastAppliedRevision == expectedRevision {
					return nil
				}
			}
			if readyCond != nil && readyCond.Status == metav1.ConditionFalse {
				return fmt.Errorf("reconciliation failed (%s): %s", readyCond.Reason, readyCond.Message)
			}
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out waiting for %s/%s reconciliation: %w", namespace, name, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func printRolloutHistory(w io.Writer, pd *kilnv1alpha1.PackageDeployment) error {
	_, _ = fmt.Fprintf(w, "PackageDeployment: %s/%s\n", pd.Namespace, pd.Name)
	if pd.Spec.PinnedRevision != nil && pd.Spec.PinnedRevision.Revision != "" {
		_, _ = fmt.Fprintf(w, "Pinned Revision:   %s\n", pd.Spec.PinnedRevision.Revision)
	}
	if len(pd.Status.History) == 0 {
		_, err := fmt.Fprintln(w, "No successful rollouts recorded in status.history yet.")
		return err
	}

	isPinned := pd.Spec.PinnedRevision != nil && strings.TrimSpace(pd.Spec.PinnedRevision.Revision) != ""
	hasExactActive := false
	if !isPinned && pd.Status.LastAppliedRevision != "" {
		for _, entry := range pd.Status.History {
			if entry.Revision == pd.Status.LastAppliedRevision {
				hasExactActive = true
				break
			}
		}
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "#\tREVISION\tSTATUS\tDEPLOYED\tAUTHOR\tMESSAGE")
	for i, entry := range pd.Status.History {
		status := ""
		if isPinned && entry.Revision == strings.TrimSpace(pd.Spec.PinnedRevision.Revision) {
			status = "pinned"
		} else if !isPinned && pd.Status.LastAppliedRevision != "" &&
			(entry.Revision == pd.Status.LastAppliedRevision || (!hasExactActive && i == 0)) {
			status = "active"
		}
		deployed := "-"
		if !entry.DeployedAt.IsZero() {
			deployed = entry.DeployedAt.UTC().Format(time.RFC3339)
		}
		author := entry.Author
		if author == "" {
			author = "-"
		}
		msg := entry.Message
		if msg == "" {
			msg = "-"
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n",
			i+1,
			shortRolloutRevision(entry.Revision),
			status,
			deployed,
			author,
			msg,
		)
	}
	return tw.Flush()
}

func effectiveRolloutNamespace(ns string) string {
	if trimmed := strings.TrimSpace(ns); trimmed != "" {
		return trimmed
	}
	return "default"
}

func shortRolloutRevision(rev string) string {
	rev = strings.TrimSpace(rev)
	if tag, digest, ok := strings.Cut(rev, "@"); ok {
		if strings.HasPrefix(digest, "sha256:") && len(digest) > 19 {
			return tag + "@" + digest[:15]
		}
		if len(digest) > 12 {
			return tag + "@" + digest[:12]
		}
		return rev
	}
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}
