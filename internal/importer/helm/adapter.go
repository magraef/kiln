package helm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pkgmodel"
)

// ChartLoader abstracts chart retrieval for the Helm import adapter.
type ChartLoader interface {
	Fetch(ctx context.Context, src ChartSource) (*LoadedChart, error)
}

// Option configures an Adapter using functional options.
type Option func(*Adapter)

// WithFetcher overrides the ChartLoader used to fetch upstream Helm charts.
func WithFetcher(loader ChartLoader) Option {
	return func(a *Adapter) {
		if loader != nil {
			a.fetcher = loader
		}
	}
}

// WithDefaultKubeVersion overrides the default Kubernetes version used when Spec.KubeVersion is empty.
func WithDefaultKubeVersion(kubeVersion string) Option {
	return func(a *Adapter) {
		if strings.TrimSpace(kubeVersion) != "" {
			a.kubeVersion = strings.TrimSpace(kubeVersion)
		}
	}
}

// Adapter orchestrates deterministic Helm chart importing, KRM feature generation, and safe updates.
type Adapter struct {
	fetcher     ChartLoader
	kubeVersion string
}

// New creates a new Helm import Adapter configured with the given functional options.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		fetcher:     NewFetcher(),
		kubeVersion: DefaultKubeVersion,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func (a *Adapter) chartFetcher() ChartLoader {
	if a.fetcher == nil {
		a.fetcher = NewFetcher()
	}
	return a.fetcher
}

func (a *Adapter) defaultKubeVer() string {
	if strings.TrimSpace(a.kubeVersion) == "" {
		return DefaultKubeVersion
	}
	return a.kubeVersion
}

// Import fetches an upstream Helm chart, renders KRM baseline resources, generates Kpt FeatureDefinitions
// and ApplyFeature configs, and writes a complete Kpt v1 package to spec.OutputDir.
func (a *Adapter) Import(ctx context.Context, spec Spec) (*importer.Result, error) {
	if strings.TrimSpace(spec.OutputDir) == "" {
		return nil, fmt.Errorf("helm: output directory is required")
	}

	loaded, err := a.chartFetcher().Fetch(ctx, spec.Source)
	if err != nil {
		return nil, fmt.Errorf("fetching chart: %w", err)
	}

	pkgName := firstNonEmpty(spec.PackageName, filepath.Base(filepath.Clean(spec.OutputDir)), loaded.Chart.Name())
	releaseName := firstNonEmpty(spec.ReleaseName, pkgName)
	kubeVer := firstNonEmpty(spec.KubeVersion, a.defaultKubeVer())
	hookPolicy := spec.HookPolicy
	if hookPolicy == HookPolicyUnknown {
		hookPolicy = HookPolicyTranslate
	}
	nonDetPolicy := spec.NonDetPolicy
	if nonDetPolicy == NonDetPolicyUnknown {
		nonDetPolicy = NonDetPolicyWarn
	}

	mergedBaseVals, relValueFiles, err := loadAndMergeBaseValues(spec.OutputDir, spec.ValuesFiles, spec.BaseValues)
	if err != nil {
		return nil, err
	}

	effectiveValues := MergeMaps(loaded.Chart.Values, mergedBaseVals)
	candidates := DiscoverCandidateFeaturesWithValues(loaded.Chart, effectiveValues, loaded.RawValuesYAML)
	candByName := make(map[string]CandidateFeature, len(candidates))
	for _, cand := range candidates {
		candByName[cand.Name] = cand
	}

	featureInputs := make(map[string]FeatureInput, len(spec.Features)+len(candidates))
	autoDiscovered := map[string]bool{}
	for name, fi := range spec.Features {
		if len(fi.EnableValues) == 0 {
			if cand, ok := candByName[name]; ok {
				defEnabled := cand.DefaultEnabled
				fi.EnableValues = map[string]any{cand.ToggleHelmPath: true}
				if fi.DefaultEnable == nil {
					fi.DefaultEnable = &defEnabled
				}
				if fi.Description == "" {
					fi.Description = cand.Description
				}
			}
		}
		featureInputs[name] = fi
		if fi.IsAutoDiscovered {
			autoDiscovered[name] = true
		}
	}

	if spec.AutoExtractFeatures {
		for _, cand := range candidates {
			if _, exists := featureInputs[cand.Name]; exists {
				continue
			}
			defEnabled := cand.DefaultEnabled
			enableVals := map[string]any{cand.ToggleHelmPath: true}
			var disableVals map[string]any
			if defEnabled {
				disableVals = map[string]any{cand.ToggleHelmPath: false}
			}
			featureInputs[cand.Name] = FeatureInput{
				Name:             cand.Name,
				Description:      cand.Description,
				DefaultEnable:    &defEnabled,
				EnableValues:     enableVals,
				DisableValues:    disableVals,
				IsAutoDiscovered: true,
			}
			autoDiscovered[cand.Name] = true
		}
	}

	baseReq := RenderRequest{
		ReleaseName: releaseName,
		Namespace:   strings.TrimSpace(spec.Namespace),
		KubeVersion: kubeVer,
		APIVersions: spec.APIVersions,
		Values:      mergedBaseVals,
		IncludeCRDs: !spec.SkipCRDs,
		IsStrict:    spec.IsStrict,
	}

	resolvedFeatures, err := ResolveFeatureSpecs(loaded.Chart, loaded.RawValuesYAML, baseReq, featureInputs)
	if err != nil {
		return nil, err
	}

	renderOpts := kilnv1alpha1.RenderOptions{
		ReleaseName:     releaseName,
		Namespace:       strings.TrimSpace(spec.Namespace),
		CreateNamespace: spec.CreateNamespace,
		KubeVersion:     kubeVer,
		APIVersions:     spec.APIVersions,
		IncludeCRDs:     !spec.SkipCRDs,
		IncludeTests:    spec.IncludeTests,
		HookPolicy:      hookPolicy.String(),
		BaseValues:      spec.BaseValues,
		BaseValuesFiles: relValueFiles,
		FeatureSpecs:    resolvedFeatures,
	}

	var existingKptfile *pkgmodel.Kptfile
	kptfilePath := filepath.Join(spec.OutputDir, pkgmodel.KptfileName)
	if kf, loadErr := pkgmodel.LoadKptfile(kptfilePath); loadErr == nil {
		existingKptfile = kf
	}

	return a.executePipeline(pipelineRunInput{
		loaded:               loaded,
		outputDir:            spec.OutputDir,
		pkgName:              pkgName,
		mergedBaseVals:       mergedBaseVals,
		renderOpts:           renderOpts,
		autoDiscovered:       autoDiscovered,
		hookPolicy:           hookPolicy,
		nonDetPolicy:         nonDetPolicy,
		keepOriginAnnotation: spec.KeepOriginAnnotation,
		isStrict:             spec.IsStrict,
		existingKptfile:      existingKptfile,
	})
}

// Update replays the ImportLock inside spec.PackageDir against a new (or re-verified) upstream version,
// preserving user ApplyFeature configs and custom Kptfile pipeline steps while guarding against tampering.
func (a *Adapter) Update(ctx context.Context, spec UpdateSpec) (*importer.Result, error) {
	pkgDir := strings.TrimSpace(spec.PackageDir)
	if pkgDir == "" {
		return nil, fmt.Errorf("helm: package directory is required")
	}

	lock, err := LoadImportLock(pkgDir)
	if err != nil {
		return nil, err
	}

	if !spec.IsForce {
		if err := VerifyManagedTree(pkgDir, lock); err != nil {
			return nil, err
		}
	}

	targetVersion := strings.TrimSpace(spec.Version)
	if targetVersion == "" {
		targetVersion = lock.Upstream.Version
	}

	chartRef := lock.Upstream.Chart
	if lock.Upstream.Type == SourceOCI.String() && lock.Upstream.OCIRef != "" && !strings.HasPrefix(chartRef, "oci://") {
		chartRef = lock.Upstream.OCIRef
	}

	src := ChartSource{
		Repo:              lock.Upstream.Repo,
		Chart:             chartRef,
		Version:           targetVersion,
		BuildDependencies: lock.Upstream.BuildDeps,
	}
	loaded, err := a.chartFetcher().Fetch(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("fetching updated chart: %w", err)
	}

	hookPolicy, err := ParseHookPolicy(lock.RenderOptions.HookPolicy)
	if err != nil {
		return nil, err
	}
	nonDetPolicy := spec.NonDetPolicy
	if nonDetPolicy == NonDetPolicyUnknown {
		nonDetPolicy = NonDetPolicyWarn
	}

	mergedBaseVals, _, err := loadAndMergeBaseValues(
		pkgDir,
		lock.RenderOptions.BaseValuesFiles,
		lock.RenderOptions.BaseValues,
	)
	if err != nil {
		return nil, err
	}

	existingKptfile, err := pkgmodel.LoadKptfile(filepath.Join(pkgDir, pkgmodel.KptfileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	pkgName := firstNonEmpty(lock.Metadata.Name, filepath.Base(filepath.Clean(pkgDir)))

	// Re-probe any newly added required guards in the updated chart while preserving existing bindings.
	updatedRenderOpts := lock.RenderOptions
	if len(updatedRenderOpts.FeatureSpecs) > 0 {
		hazards := ScanTemplates(loaded.Chart)
		if hazards.HasRequiredGuard {
			baseReq := RenderRequest{
				ReleaseName: updatedRenderOpts.ReleaseName,
				Namespace:   updatedRenderOpts.Namespace,
				KubeVersion: firstNonEmpty(updatedRenderOpts.KubeVersion, a.defaultKubeVer()),
				APIVersions: updatedRenderOpts.APIVersions,
				Values:      mergedBaseVals,
				IncludeCRDs: updatedRenderOpts.IncludeCRDs,
			}
			refreshed := make(map[string]kilnv1alpha1.FeatureSpec, len(updatedRenderOpts.FeatureSpecs))
			for fname, fspec := range updatedRenderOpts.FeatureSpecs {
				paramsCopy := make(map[string]kilnv1alpha1.ParamSpec, len(fspec.Params))
				for pk, pv := range fspec.Params {
					paramsCopy[pk] = pv
				}
				probeRequiredGuards(loaded.Chart, baseReq, fspec.EnableValues, fspec.APIVersions, paramsCopy)
				fspec.Params = paramsCopy
				refreshed[fname] = fspec
			}
			updatedRenderOpts.FeatureSpecs = refreshed
		}
	}

	return a.executePipeline(pipelineRunInput{
		loaded:               loaded,
		outputDir:            pkgDir,
		pkgName:              pkgName,
		mergedBaseVals:       mergedBaseVals,
		renderOpts:           updatedRenderOpts,
		hookPolicy:           hookPolicy,
		nonDetPolicy:         nonDetPolicy,
		existingKptfile:      existingKptfile,
		previousManagedPaths: lock.Integrity.ManagedPaths,
		isDryRun:             spec.IsDryRun,
	})
}

type pipelineRunInput struct {
	loaded               *LoadedChart
	outputDir            string
	pkgName              string
	mergedBaseVals       map[string]any
	renderOpts           kilnv1alpha1.RenderOptions
	autoDiscovered       map[string]bool
	hookPolicy           HookPolicy
	nonDetPolicy         NonDetPolicy
	keepOriginAnnotation bool
	isStrict             bool
	existingKptfile      *pkgmodel.Kptfile
	previousManagedPaths []string
	isDryRun             bool
}

func (a *Adapter) executePipeline(in pipelineRunInput) (*importer.Result, error) {
	var diagnostics []importer.Diagnostic

	hazards := ScanTemplates(in.loaded.Chart)
	for _, tmpl := range hazards.LookupTemplates {
		diagnostics = append(diagnostics, importer.Diagnostic{
			Severity: importer.SeverityWarning,
			Resource: tmpl,
			Message: fmt.Sprintf(
				"template %q invokes helm `lookup`; client-only import stubs lookup empty to preserve hermetic kpt reproducibility",
				tmpl,
			),
		})
	}

	baseReq := RenderRequest{
		ReleaseName: in.renderOpts.ReleaseName,
		Namespace:   in.renderOpts.Namespace,
		KubeVersion: in.renderOpts.KubeVersion,
		APIVersions: in.renderOpts.APIVersions,
		Values:      in.mergedBaseVals,
		IncludeCRDs: in.renderOpts.IncludeCRDs,
		IsStrict:    in.isStrict,
	}

	rawBase, nonDetDiags, err := CheckDeterminism(in.loaded.Chart, baseReq, in.nonDetPolicy)
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, nonDetDiags...)

	normOpts := NormalizeOptions{
		Namespace:            in.renderOpts.Namespace,
		CreateNamespace:      in.renderOpts.CreateNamespace,
		IncludeTests:         in.renderOpts.IncludeTests,
		HookPolicy:           in.hookPolicy,
		KeepOriginAnnotation: in.keepOriginAnnotation,
		ChartOrigin:          fmt.Sprintf("%s-%s", in.loaded.Chart.Name(), in.loaded.ResolvedVersion),
	}

	baseNorm, err := NormalizeRender(rawBase, normOpts)
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, baseNorm.Diagnostics...)

	genRes, err := GenerateFeatures(GenerateInput{
		Chart:          in.loaded.Chart,
		BaseRequest:    baseReq,
		NormalizeOpts:  normOpts,
		BaseSet:        baseNorm,
		FeatureSpecs:   in.renderOpts.FeatureSpecs,
		AutoDiscovered: in.autoDiscovered,
	})
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, genRes.Diagnostics...)

	effectiveRenderOpts := in.renderOpts
	effectiveRenderOpts.FeatureSpecs = genRes.ActiveFeatureSpecs

	plan, err := BuildPackagePlan(PlanInput{
		OutputDir:       in.outputDir,
		PackageName:     in.pkgName,
		Loaded:          in.loaded,
		RenderOpts:      effectiveRenderOpts,
		GenResult:       genRes,
		ExistingKptfile: in.existingKptfile,
	})
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, plan.Diagnostics...)

	if !in.isDryRun {
		if err := WritePackagePlan(in.outputDir, plan, in.previousManagedPaths); err != nil {
			return nil, err
		}
	}

	featNames := make([]string, 0, len(genRes.Features))
	for _, f := range genRes.Features {
		featNames = append(featNames, f.Name)
	}
	sort.Strings(featNames)

	if diagnostics == nil {
		diagnostics = []importer.Diagnostic{}
	}

	return &importer.Result{
		PackageDir:         in.outputDir,
		PackageName:        in.pkgName,
		ChartName:          in.loaded.Chart.Name(),
		ChartVersion:       in.loaded.ResolvedVersion,
		Digest:             in.loaded.Digest,
		ResourceCount:      len(genRes.BaseResources),
		FeatureNames:       featNames,
		HasChecksumMutator: genRes.HasChecksumTargets,
		ManagedPaths:       plan.ImportLock.Integrity.ManagedPaths,
		ManagedTreeHash:    plan.ImportLock.Integrity.ManagedTreeHash,
		IsDryRun:           in.isDryRun,
		Diagnostics:        diagnostics,
	}, nil
}

func loadAndMergeBaseValues(
	pkgDir string,
	valuesFiles []string,
	inlineBase map[string]any,
) (map[string]any, []string, error) {
	merged := map[string]any{}
	var recordedPaths []string

	for _, vf := range valuesFiles {
		trimmed := strings.TrimSpace(vf)
		if trimmed == "" {
			continue
		}
		loadPath := trimmed
		if !filepath.IsAbs(loadPath) {
			if _, err := os.Stat(loadPath); err != nil {
				candidate := filepath.Join(pkgDir, loadPath)
				if _, candErr := os.Stat(candidate); candErr == nil {
					loadPath = candidate
				}
			}
		}
		fileVals, err := LoadValuesFile(loadPath)
		if err != nil {
			return nil, nil, err
		}
		merged = MergeMaps(merged, fileVals)

		relRecorded := trimmed
		if filepath.IsAbs(trimmed) && pkgDir != "" {
			if rel, relErr := filepath.Rel(pkgDir, trimmed); relErr == nil && !strings.HasPrefix(rel, "..") {
				relRecorded = filepath.ToSlash(rel)
			}
		}
		recordedPaths = append(recordedPaths, relRecorded)
	}

	if len(inlineBase) > 0 {
		expandedInline, err := ExpandDottedMap(inlineBase)
		if err != nil {
			return nil, nil, fmt.Errorf("expanding inline base values: %w", err)
		}
		merged = MergeMaps(merged, expandedInline)
	}

	return merged, recordedPaths, nil
}
