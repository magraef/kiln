package helm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pipeline"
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
			var enableVals, disableVals map[string]any
			var featParams map[string]ParamInput
			if cand.IsScalarToggle {
				enableVals = map[string]any{cand.ToggleHelmPath: "kiln-enabled-sentinel"}
				disableVals = map[string]any{cand.ToggleHelmPath: ""}
				featParams = map[string]ParamInput{
					"value": {
						HelmPath:    cand.ToggleHelmPath,
						Type:        "string",
						Default:     "",
						Description: cand.Description,
					},
				}
			} else if cand.CollectionKind == "array" {
				itemType := cand.ItemType
				if itemType == "" {
					itemType = "object"
				}
				var probeElem any = map[string]any{"name": "kiln-probe-item"}
				if itemType == "string" {
					probeElem = "kiln-probe-item"
				}
				enableVals = map[string]any{cand.ToggleHelmPath: []any{probeElem}}
				disableVals = map[string]any{cand.ToggleHelmPath: []any{}}
				featParams = map[string]ParamInput{
					"items": {
						HelmPath:    cand.ToggleHelmPath,
						Type:        "array",
						ItemType:    itemType,
						Default:     []any{},
						Description: cand.Description,
					},
				}
			} else if cand.CollectionKind == "object" {
				enableVals = map[string]any{cand.ToggleHelmPath: map[string]any{"kiln-probe-key": "kiln-probe-val"}}
				disableVals = map[string]any{cand.ToggleHelmPath: map[string]any{}}
				featParams = map[string]ParamInput{
					"items": {
						HelmPath:    cand.ToggleHelmPath,
						Type:        "object",
						Default:     map[string]any{},
						Description: cand.Description,
					},
				}
			} else {
				enableVals = map[string]any{cand.ToggleHelmPath: true}
				if defEnabled {
					disableVals = map[string]any{cand.ToggleHelmPath: false}
				}
			}
			featureInputs[cand.Name] = FeatureInput{
				Name:             cand.Name,
				Description:      cand.Description,
				DefaultEnable:    &defEnabled,
				EnableValues:     enableVals,
				DisableValues:    disableVals,
				Params:           featParams,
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

	paramInputs := make(map[string]ParamInput, len(spec.Params))
	autoParams := map[string]bool{}
	extractReleaseName := spec.ExtractReleaseName
	if spec.AutoExtractParams {
		for k, v := range DiscoverAutoBaseParams(loaded.Chart, effectiveValues, resolvedFeatures, extractReleaseName) {
			paramInputs[k] = v
			autoParams[k] = true
		}
	}
	for k, v := range spec.Params {
		paramInputs[k] = v
		delete(autoParams, k)
	}
	resolvedParams := ResolveBaseParamSpecs(effectiveValues, releaseName, extractReleaseName, paramInputs)

	renderOpts := kilnv1alpha1.RenderOptions{
		ReleaseName:        releaseName,
		Namespace:          strings.TrimSpace(spec.Namespace),
		CreateNamespace:    spec.CreateNamespace,
		KubeVersion:        kubeVer,
		APIVersions:        spec.APIVersions,
		IncludeCRDs:        !spec.SkipCRDs,
		CRDsAsFeature:      spec.CRDsAsFeature,
		IncludeTests:       spec.IncludeTests,
		HookPolicy:         hookPolicy.String(),
		BaseValues:         spec.BaseValues,
		BaseValuesFiles:    relValueFiles,
		FeatureSpecs:       resolvedFeatures,
		ParamSpecs:         resolvedParams,
		ExtractReleaseName: extractReleaseName,
	}

	var existingKptfile *pkgmodel.Kptfile
	kptfilePath := filepath.Join(spec.OutputDir, pkgmodel.KptfileName)
	if kf, loadErr := pkgmodel.LoadKptfile(kptfilePath); loadErr == nil {
		existingKptfile = kf
	}

	return a.executePipeline(ctx, pipelineRunInput{
		loaded:               loaded,
		outputDir:            spec.OutputDir,
		pkgName:              pkgName,
		mergedBaseVals:       mergedBaseVals,
		renderOpts:           renderOpts,
		autoDiscovered:       autoDiscovered,
		autoParams:           autoParams,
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

	// Refresh base parameter defaults against updated chart values while preserving requested bindings.
	if len(updatedRenderOpts.ParamSpecs) > 0 || updatedRenderOpts.ExtractReleaseName {
		effectiveVals := MergeMaps(loaded.Chart.Values, mergedBaseVals)
		refreshedInputs := make(map[string]ParamInput, len(updatedRenderOpts.ParamSpecs))
		for pname, pspec := range updatedRenderOpts.ParamSpecs {
			if updatedRenderOpts.ExtractReleaseName && pname == releaseNameParamKey && pspec.HelmPath == "" {
				continue
			}
			refreshedInputs[pname] = ParamInput{
				HelmPath:    pspec.HelmPath,
				Type:        pspec.Type,
				Format:      pspec.Format,
				Description: pspec.Description,
			}
		}
		updatedRenderOpts.ParamSpecs = ResolveBaseParamSpecs(
			effectiveVals,
			updatedRenderOpts.ReleaseName,
			updatedRenderOpts.ExtractReleaseName,
			refreshedInputs,
		)
	}

	return a.executePipeline(ctx, pipelineRunInput{
		loaded:            loaded,
		outputDir:         pkgDir,
		pkgName:           pkgName,
		mergedBaseVals:    mergedBaseVals,
		renderOpts:        updatedRenderOpts,
		hookPolicy:        hookPolicy,
		nonDetPolicy:      nonDetPolicy,
		existingKptfile:   existingKptfile,
		previousIntegrity: lock.Integrity,
		isUpdate:          true,
		isDryRun:          spec.IsDryRun,
	})
}

type pipelineRunInput struct {
	loaded               *LoadedChart
	outputDir            string
	pkgName              string
	mergedBaseVals       map[string]any
	renderOpts           kilnv1alpha1.RenderOptions
	autoDiscovered       map[string]bool
	autoParams           map[string]bool
	hookPolicy           HookPolicy
	nonDetPolicy         NonDetPolicy
	keepOriginAnnotation bool
	isStrict             bool
	existingKptfile      *pkgmodel.Kptfile
	previousIntegrity    kilnv1alpha1.LockIntegrity
	isUpdate             bool
	isDryRun             bool
}

func (a *Adapter) executePipeline(ctx context.Context, in pipelineRunInput) (*importer.Result, error) {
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
		CRDsAsFeature:  in.renderOpts.CRDsAsFeature,
	})
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, genRes.Diagnostics...)

	paramRes, err := AnnotateBaseParams(AnnotateBaseParamsInput{
		Chart:              in.loaded.Chart,
		BaseRequest:        baseReq,
		NormalizeOpts:      normOpts,
		BaseResources:      genRes.BaseResources,
		Features:           genRes.Features,
		ParamSpecs:         in.renderOpts.ParamSpecs,
		AutoParams:         in.autoParams,
		ExtractReleaseName: in.renderOpts.ExtractReleaseName,
	})
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, paramRes.Diagnostics...)

	effectiveRenderOpts := in.renderOpts
	effectiveRenderOpts.FeatureSpecs = genRes.ActiveFeatureSpecs
	if len(paramRes.ActiveParamSpecs) > 0 || len(in.autoParams) > 0 {
		effectiveRenderOpts.ParamSpecs = paramRes.ActiveParamSpecs
	}

	plan, err := BuildPackagePlan(PlanInput{
		OutputDir:               in.outputDir,
		PackageName:             in.pkgName,
		Loaded:                  in.loaded,
		RenderOpts:              effectiveRenderOpts,
		GenResult:               genRes,
		BaseParamDefaults:       paramRes.Defaults,
		ExistingKptfile:         in.existingKptfile,
		PreviousManagedMutators: in.previousIntegrity.ManagedMutators,
	})
	if err != nil {
		return nil, err
	}
	diagnostics = append(diagnostics, plan.Diagnostics...)

	if in.isUpdate {
		pipeDiags := validateUpdatedPackageInMemory(ctx, in.outputDir, plan, in.previousIntegrity)
		diagnostics = append(diagnostics, pipeDiags...)
	}

	if !in.isDryRun {
		if err := WritePackagePlan(in.outputDir, plan, in.previousIntegrity); err != nil {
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

// validateUpdatedPackageInMemory assembles an in-memory view of the updated package (regenerated
// managed files + preserved on-disk user files) and runs the full Kpt pipeline to catch broken
// ApplyFeature configs, invalid CEL constraints, or mismatched ApplyReplacements selectors.
func validateUpdatedPackageInMemory(
	ctx context.Context,
	pkgDir string,
	plan *PackagePlan,
	prevIntegrity kilnv1alpha1.LockIntegrity,
) []importer.Diagnostic {
	memFS := fstest.MapFS{}

	prevManagedFiles := map[string]bool{}
	for _, f := range prevIntegrity.ManagedFiles {
		prevManagedFiles[strings.TrimPrefix(filepath.ToSlash(f), "./")] = true
	}

	// Copy preserved user-owned files from disk.
	walkErr := filepath.WalkDir(pkgDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(pkgDir, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == pkgmodel.KptfileName || relSlash == LockFileName {
			return nil
		}
		if len(prevManagedFiles) > 0 {
			if prevManagedFiles[relSlash] {
				return nil
			}
		} else if importer.BelongsToManagedPaths(relSlash, prevIntegrity.ManagedPaths) {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		memFS[relSlash] = &fstest.MapFile{Data: raw, Mode: 0o644}
		return nil
	})
	if walkErr != nil {
		return []importer.Diagnostic{{
			Severity: importer.SeverityWarning,
			Resource: pkgDir,
			Message:  fmt.Sprintf("post-update package walk warning: %v", walkErr),
		}}
	}

	// Overlay regenerated managed files, Kptfile, and ImportLock.
	for rel, data := range plan.ManagedFiles {
		memFS[rel] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
	for rel, data := range plan.UserSeedFiles {
		if _, exists := memFS[rel]; !exists {
			memFS[rel] = &fstest.MapFile{Data: data, Mode: 0o644}
			continue
		}
		if rel == ParamsConfigRelPath && len(plan.ParamsDefaults) > 0 {
			absCfg := filepath.Join(pkgDir, filepath.FromSlash(rel))
			if merged, _, mergeErr := MergeParamsConfigMap(absCfg, plan.ParamsDefaults); mergeErr == nil {
				memFS[rel] = &fstest.MapFile{Data: merged, Mode: 0o644}
			}
		}
	}
	memFS[pkgmodel.KptfileName] = &fstest.MapFile{Data: plan.KptfileBytes, Mode: 0o644}
	memFS[LockFileName] = &fstest.MapFile{Data: plan.ImportLockBytes, Mode: 0o644}

	pkg, err := pkgmodel.LoadPackageFromFS(memFS)
	if err != nil {
		return []importer.Diagnostic{{
			Severity: importer.SeverityWarning,
			Resource: pkgDir,
			Message:  fmt.Sprintf("post-update package load warning: %v", err),
		}}
	}

	runner := pipeline.New()
	if _, err := runner.Run(ctx, pkg, pipeline.RunOptions{}); err != nil {
		if valErr, ok := errors.AsType[*pipeline.ValidationError](err); ok {
			diags := make([]importer.Diagnostic, 0, len(valErr.Results))
			for _, res := range valErr.Results {
				if res == nil {
					continue
				}
				fieldPath := ""
				if res.Field != nil {
					fieldPath = res.Field.Path
				}
				diags = append(diags, importer.Diagnostic{
					Severity:  importer.SeverityWarning,
					Resource:  "pipeline",
					FieldPath: fieldPath,
					Message:   fmt.Sprintf("post-update pipeline validation: %s", res.Message),
				})
			}
			return diags
		}
		return []importer.Diagnostic{{
			Severity: importer.SeverityWarning,
			Resource: "pipeline",
			Message:  fmt.Sprintf("post-update pipeline verification failed: %v", err),
		}}
	}
	return nil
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
