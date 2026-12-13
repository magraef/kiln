package ui

import (
	"context"
	"errors"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/ui/components"
)

func (s *Server) computeDeploymentDiff(
	ctx context.Context,
	pd *kilnv1alpha1.PackageDeployment,
	src *kilnv1alpha1.PackageSource,
) components.DiffView {
	if s.applyClient == nil || s.artifacts == nil {
		return components.DiffView{Error: "live diff is unavailable in this controller configuration"}
	}
	targetDigest := ""
	if pd.Spec.PinnedRevision != nil && pd.Spec.PinnedRevision.Digest != "" {
		targetDigest = pd.Spec.PinnedRevision.Digest
	} else if src != nil && src.Status.Artifact != nil {
		targetDigest = src.Status.Artifact.Digest
	}
	if targetDigest == "" {
		return components.DiffView{Error: "referenced PackageSource has no cached artifact yet"}
	}

	artifactFS, err := s.artifacts.OpenFS(targetDigest)
	if err != nil {
		if errors.Is(err, source.ErrArtifactNotFound) {
			return components.DiffView{Error: "target artifact is not currently cached; trigger sync and retry"}
		}
		s.logger.ErrorContext(ctx, "ui live diff failed loading source artifact",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "failed to load cached source artifact; check controller logs"}
	}

	pkgFS, err := controller.SubPackageFS(artifactFS, pd.Spec.Path)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed opening package path",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"path", pd.Spec.Path,
			"error", err,
		)
		return components.DiffView{Error: "invalid package path configured on deployment; check controller logs"}
	}

	pkg, err := pkgmodel.LoadPackageFromFS(pkgFS)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed loading kpt package",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "failed to load Kpt package; check controller logs"}
	}

	decrypter, cleanupDec, err := controller.LoadDeploymentDecrypter(ctx, s.apiReader, pd, s.globalSecretNamespace)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed loading decryption key",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "failed to load decryption credentials; check controller logs"}
	}
	defer cleanupDec()

	overrides, err := controller.ParseConfigOverrides(pd.Spec.ConfigOverrides)
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed parsing config overrides",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "invalid configOverrides on deployment; check controller logs"}
	}

	runner := s.runner
	if runner == nil {
		runner = pipeline.New()
	}
	runCtx := controller.WithDeploymentNamespace(ctx, pd.Namespace)
	runRes, err := runner.Run(runCtx, pkg, pipeline.RunOptions{
		Overrides: overrides,
		Decrypter: decrypter,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed executing kpt pipeline",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "Kpt pipeline execution failed; check controller logs"}
	}

	rendered := pkgmodel.StripLocalConfig(runRes.Items)
	statusStore := inventory.NewStatusStore(controller.ToInventoryEntries(pd.Status.Inventory), nil)
	engine := apply.NewEngine(s.applyClient)

	report, err := engine.Diff(ctx, rendered, apply.Options{
		Owner:            pd.Namespace + "/" + pd.Name,
		FieldManager:     "kilnd",
		DefaultNamespace: pd.Spec.TargetNamespace,
		Force:            pd.Spec.Force,
		Prune:            pd.Spec.ShouldPrune(),
		InventoryStore:   statusStore,
		Decrypter:        decrypter,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "ui live diff failed executing ssa dry-run",
			"namespace", pd.Namespace,
			"name", pd.Name,
			"error", err,
		)
		return components.DiffView{Error: "live Server-Side Apply dry-run failed; check controller logs"}
	}

	entries := make([]components.DiffEntryView, 0, len(report.Created)+len(report.Updated)+len(report.Pruned))
	for _, e := range report.Created {
		entries = append(entries, toDiffEntryView(e))
	}
	for _, e := range report.Updated {
		entries = append(entries, toDiffEntryView(e))
	}
	for _, e := range report.Pruned {
		entries = append(entries, toDiffEntryView(e))
	}

	return components.DiffView{
		CreatedCount:   len(report.Created),
		UpdatedCount:   len(report.Updated),
		PrunedCount:    len(report.Pruned),
		UnchangedCount: len(report.Unchanged),
		Entries:        entries,
	}
}

func toDiffEntryView(e apply.DiffEntry) components.DiffEntryView {
	return components.DiffEntryView{
		Kind:      e.Kind,
		Namespace: e.Namespace,
		Name:      e.Name,
		Action:    e.Action.String(),
		Lines:     parseUnifiedDiffLines(e.UnifiedDiff),
	}
}

func parseUnifiedDiffLines(raw string) []components.DiffLine {
	trimmed := strings.TrimRight(raw, "\n")
	if trimmed == "" {
		return nil
	}
	rawLines := strings.Split(trimmed, "\n")
	lines := make([]components.DiffLine, 0, len(rawLines))
	for _, line := range rawLines {
		cls := "diff-ctx"
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"), strings.HasPrefix(line, "@@"):
			cls = "diff-meta"
		case strings.HasPrefix(line, "+"):
			cls = "diff-add"
		case strings.HasPrefix(line, "-"):
			cls = "diff-del"
		}
		lines = append(lines, components.DiffLine{
			Class: cls,
			Text:  line,
		})
	}
	return lines
}
