// Package kustomize implements the CLI-only Kustomize-to-Kpt package import adapter.
// This package must never be imported by cmd/kilnd or cmd/kiln-fn/*.
package kustomize

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

const (
	// LoadRestrictorRootOnly restricts Kustomize file loads to the kustomization root directory.
	LoadRestrictorRootOnly = "rootOnly"

	// LoadRestrictorNone disables Kustomize root-only file loading restrictions.
	LoadRestrictorNone = "none"
)

// Option configures a Kustomize import Adapter.
type Option func(*Adapter)

// WithGitClient overrides the pure-Go Git client used for remote Git Kustomize sources.
func WithGitClient(c *git.Client) Option {
	return func(a *Adapter) {
		if c != nil {
			a.gitClient = c
		}
	}
}

// Adapter builds Kustomize overlays/directories into strictly Kpt v1 packages with ImportLock tracking.
type Adapter struct {
	gitClient *git.Client
}

// New constructs a new Kustomize import Adapter.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		gitClient: git.NewClient(),
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Spec configures a `kiln import kustomize` operation.
type Spec struct {
	Source          string
	Subpath         string
	Ref             string
	OutputDir       string
	PackageName     string
	Namespace       string
	CreateNamespace bool
	LoadRestrictor  string
	EnableHelm      bool
}

// UpdateSpec configures `kiln import update` for a Kustomize-backed Kpt package.
type UpdateSpec struct {
	PackageDir string
	Ref        string
	IsDryRun   bool
	IsForce    bool
}

// Import builds a local or Git-hosted Kustomize directory into a Kpt package at spec.OutputDir.
func (a *Adapter) Import(ctx context.Context, spec Spec) (*importer.Result, error) {
	src := strings.TrimSpace(spec.Source)
	if src == "" {
		return nil, fmt.Errorf("kustomize: source directory or git url is required")
	}
	outDir := strings.TrimSpace(spec.OutputDir)
	if outDir == "" {
		return nil, fmt.Errorf("kustomize: output directory is required")
	}

	restrictor, err := normalizeLoadRestrictor(spec.LoadRestrictor)
	if err != nil {
		return nil, err
	}

	pkgName := strings.TrimSpace(spec.PackageName)
	if pkgName == "" {
		pkgName = filepath.Base(filepath.Clean(outDir))
	}

	var existingKptfile *pkgmodel.Kptfile
	if kf, loadErr := pkgmodel.LoadKptfile(filepath.Join(outDir, pkgmodel.KptfileName)); loadErr == nil {
		existingKptfile = kf
	}

	return a.execute(ctx, runInput{
		source:          src,
		subpath:         strings.TrimSpace(spec.Subpath),
		ref:             strings.TrimSpace(spec.Ref),
		outputDir:       outDir,
		pkgName:         pkgName,
		namespace:       strings.TrimSpace(spec.Namespace),
		createNamespace: spec.CreateNamespace,
		loadRestrictor:  restrictor,
		enableHelm:      spec.EnableHelm,
		existingKptfile: existingKptfile,
	})
}

// Update replays a Kustomize ImportLock inside spec.PackageDir, refreshing `resources/`
// while preserving user-owned `extra/`, `config/`, `secrets/`, and custom Kptfile steps.
func (a *Adapter) Update(ctx context.Context, spec UpdateSpec) (*importer.Result, error) {
	pkgDir := strings.TrimSpace(spec.PackageDir)
	if pkgDir == "" {
		return nil, fmt.Errorf("kustomize: package directory is required")
	}

	lock, err := importer.LoadImportLock(pkgDir)
	if err != nil {
		return nil, err
	}
	if lock.Upstream.Type != importer.UpstreamTypeKustomize {
		return nil, fmt.Errorf("kustomize: import-lock.yaml upstream type is %q, expected %q", lock.Upstream.Type, importer.UpstreamTypeKustomize)
	}

	if !spec.IsForce {
		if err := importer.VerifyManagedTree(pkgDir, lock); err != nil {
			return nil, err
		}
	}

	restrictor, err := normalizeLoadRestrictor(lock.RenderOptions.LoadRestrictor)
	if err != nil {
		return nil, err
	}

	targetRef := strings.TrimSpace(spec.Ref)
	if targetRef == "" {
		targetRef = lock.Upstream.Ref
	}

	var existingKptfile *pkgmodel.Kptfile
	if kf, loadErr := pkgmodel.LoadKptfile(filepath.Join(pkgDir, pkgmodel.KptfileName)); loadErr == nil {
		existingKptfile = kf
	}

	pkgName := strings.TrimSpace(lock.Metadata.Name)
	if pkgName == "" {
		pkgName = filepath.Base(filepath.Clean(pkgDir))
	}

	src := lock.Upstream.Source
	if src == "" {
		src = lock.Upstream.Repo
	}

	return a.execute(ctx, runInput{
		source:          src,
		subpath:         lock.Upstream.Subpath,
		ref:             targetRef,
		outputDir:       pkgDir,
		pkgName:         pkgName,
		namespace:       lock.RenderOptions.Namespace,
		createNamespace: lock.RenderOptions.CreateNamespace,
		loadRestrictor:  restrictor,
		enableHelm:      lock.RenderOptions.EnableHelm,
		existingKptfile: existingKptfile,
		prevIntegrity:   lock.Integrity,
		isDryRun:        spec.IsDryRun,
	})
}

type runInput struct {
	source          string
	subpath         string
	ref             string
	outputDir       string
	pkgName         string
	namespace       string
	createNamespace bool
	loadRestrictor  string
	enableHelm      bool
	existingKptfile *pkgmodel.Kptfile
	prevIntegrity   kilnv1alpha1.LockIntegrity
	isDryRun        bool
}

func (a *Adapter) execute(ctx context.Context, in runInput) (*importer.Result, error) {
	buildDir := in.source
	var gitRevision string
	var gitDigest string
	isGit := importer.IsGitURL(in.source) || in.ref != ""

	if isGit {
		snap, err := importer.FetchGitToTempDir(ctx, a.gitClient, importer.GitFetchSpec{
			URL: in.source,
			Ref: in.ref,
		})
		if err != nil {
			return nil, err
		}
		defer snap.Cleanup()

		gitRevision = snap.Revision
		gitDigest = snap.Digest
		buildDir = snap.Dir
		if in.subpath != "" {
			buildDir = filepath.Join(snap.Dir, filepath.FromSlash(strings.TrimPrefix(in.subpath, "/")))
		}
	} else {
		resolved, err := resolveLocalDir(in.source, in.subpath, in.outputDir)
		if err != nil {
			return nil, err
		}
		buildDir = resolved
	}

	builtYAML, err := buildKustomizeDir(buildDir, in.loadRestrictor, in.enableHelm)
	if err != nil {
		return nil, err
	}

	nodes, err := importer.ParseYAMLNodes(builtYAML)
	if err != nil {
		return nil, fmt.Errorf("kustomize: parsing built manifests: %w", err)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("kustomize: build of %q produced zero kubernetes resources", in.source)
	}

	if in.namespace != "" {
		if err := importer.ApplyNamespace(nodes, in.namespace); err != nil {
			return nil, err
		}
	}

	resMap := make(map[importer.ResourceKey]*yaml.RNode, len(nodes))
	diags := []importer.Diagnostic{}
	for _, n := range nodes {
		key, ok := importer.ExtractResourceKey(n)
		if !ok {
			continue
		}
		if _, dup := resMap[key]; dup {
			diags = append(diags, importer.Diagnostic{
				Severity: importer.SeverityWarning,
				Resource: key.String(),
				Message:  "duplicate resource in kustomize build output; keeping later definition",
			})
		}
		resMap[key] = n
	}

	if in.createNamespace && importer.ShouldSynthesizeNamespace(in.namespace, resMap) {
		nsNode, nsKey, err := importer.BuildNamespaceNode(in.namespace)
		if err != nil {
			return nil, err
		}
		resMap[nsKey] = nsNode
	}

	relPaths := importer.AssignResourcePaths(resMap, in.namespace)
	sortedKeys := make([]importer.ResourceKey, 0, len(resMap))
	for k := range resMap {
		sortedKeys = append(sortedKeys, k)
	}
	importer.SortResourceKeys(sortedKeys)

	managedFiles := make(map[string][]byte, len(sortedKeys))
	for _, k := range sortedKeys {
		formatted, err := importer.FormatNode(resMap[k])
		if err != nil {
			return nil, fmt.Errorf("kustomize: formatting %s: %w", k.String(), err)
		}
		managedFiles[relPaths[k]] = formatted
	}

	managedPaths := []string{"resources/"}
	treeHash := importer.ComputeInMemoryTreeHash(managedFiles, managedPaths)

	digest := gitDigest
	if digest == "" {
		digest = importer.ComputeDigestSHA256(builtYAML)
	}

	sourceLabel := in.source
	if in.subpath != "" {
		sourceLabel = sourceLabel + "//" + strings.TrimPrefix(in.subpath, "/")
	}
	description := fmt.Sprintf("Imported from kustomize %s", sourceLabel)
	mergedKptfile := pkgmodel.MergeManagedPipelineWithOptions(pkgmodel.MergePipelineInput{
		Existing:                in.existingKptfile,
		PackageName:             in.pkgName,
		Description:             description,
		PreviousManagedMutators: in.prevIntegrity.ManagedMutators,
	})
	kptfileBytes, err := pkgmodel.MarshalKptfile(mergedKptfile)
	if err != nil {
		return nil, err
	}

	upstream := kilnv1alpha1.Upstream{
		Type:     importer.UpstreamTypeKustomize,
		Source:   in.source,
		Subpath:  in.subpath,
		Ref:      in.ref,
		Revision: gitRevision,
		Digest:   digest,
	}
	if isGit {
		upstream.Repo = in.source
	}

	lock := kilnv1alpha1.ImportLock{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: kilnv1alpha1.APIVersion,
			Kind:       kilnv1alpha1.KindImportLock,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: in.pkgName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Upstream: upstream,
		RenderOptions: kilnv1alpha1.RenderOptions{
			Namespace:       in.namespace,
			CreateNamespace: in.createNamespace,
			LoadRestrictor:  in.loadRestrictor,
			EnableHelm:      in.enableHelm,
		},
		Integrity: kilnv1alpha1.LockIntegrity{
			ManagedTreeHash: treeHash,
			ManagedPaths:    managedPaths,
			ManagedFiles:    importer.SortedKeys(managedFiles),
		},
	}
	lockBytes, err := importer.MarshalImportLock(&lock)
	if err != nil {
		return nil, err
	}

	plan := &importer.SimplePackagePlan{
		ManagedFiles:    managedFiles,
		KptfileBytes:    kptfileBytes,
		ImportLock:      lock,
		ImportLockBytes: lockBytes,
	}

	valDiags, err := importer.ValidatePackageInMemory(ctx, in.outputDir, plan, in.prevIntegrity)
	if err != nil {
		return nil, err
	}
	diags = append(diags, valDiags...)

	if !in.isDryRun {
		if err := importer.WriteSimplePackagePlan(in.outputDir, plan, in.prevIntegrity); err != nil {
			return nil, err
		}
	}

	return &importer.Result{
		PackageDir:      in.outputDir,
		PackageName:     in.pkgName,
		SourceType:      importer.UpstreamTypeKustomize,
		SourceRef:       sourceLabel,
		Digest:          digest,
		ResourceCount:   len(managedFiles),
		FeatureNames:    []string{},
		ManagedPaths:    managedPaths,
		ManagedTreeHash: treeHash,
		IsDryRun:        in.isDryRun,
		Diagnostics:     diags,
	}, nil
}

func buildKustomizeDir(dir, restrictor string, enableHelm bool) ([]byte, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("kustomize: stat %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("kustomize: %q is not a directory", dir)
	}

	opts := krusty.MakeDefaultOptions()
	opts.AddManagedbyLabel = false
	if restrictor == LoadRestrictorNone {
		opts.LoadRestrictions = types.LoadRestrictionsNone
	} else {
		opts.LoadRestrictions = types.LoadRestrictionsRootOnly
	}
	if enableHelm {
		opts.PluginConfig.HelmConfig.Enabled = true
	}

	k := krusty.MakeKustomizer(opts)
	resMap, err := k.Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		return nil, fmt.Errorf("kustomize: building %q: %w", dir, err)
	}
	out, err := resMap.AsYaml()
	if err != nil {
		return nil, fmt.Errorf("kustomize: encoding built resources from %q: %w", dir, err)
	}
	return out, nil
}

func normalizeLoadRestrictor(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "rootonly", "loadrestrictionsrootonly":
		return LoadRestrictorRootOnly, nil
	case "none", "loadrestrictionsnone":
		return LoadRestrictorNone, nil
	default:
		return "", fmt.Errorf("kustomize: unsupported load restrictor %q (expected rootOnly or none)", raw)
	}
}

func resolveLocalDir(src, subpath, pkgDir string) (string, error) {
	target := src
	if subpath != "" {
		target = filepath.Join(target, filepath.FromSlash(strings.TrimPrefix(subpath, "/")))
	}
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	if !filepath.IsAbs(target) && pkgDir != "" {
		alt := filepath.Join(pkgDir, target)
		if _, err := os.Stat(alt); err == nil {
			return alt, nil
		}
	}
	return "", fmt.Errorf("kustomize: source directory %q does not exist", target)
}
