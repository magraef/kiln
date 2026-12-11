// Package yaml implements the CLI-only plain Kubernetes YAML-to-Kpt package import adapter.
package yaml

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

const (
	defaultHTTPTimeout    = 30 * time.Second
	maxHTTPManifestBytes  = 32 << 20 // 32 MiB safeguard for remote manifest downloads
	defaultMaxYAMLMatches = 10000
)

// Option configures a plain YAML import Adapter.
type Option func(*Adapter)

// WithHTTPClient overrides the HTTP client used to fetch remote HTTP(S) manifest URLs.
func WithHTTPClient(c *http.Client) Option {
	return func(a *Adapter) {
		if c != nil {
			a.httpClient = c
		}
	}
}

// WithGitClient overrides the pure-Go Git client used for Git-backed YAML manifest sources.
func WithGitClient(c *git.Client) Option {
	return func(a *Adapter) {
		if c != nil {
			a.gitClient = c
		}
	}
}

// Adapter imports plain Kubernetes YAML files, directories, HTTP(S) URLs, or Git trees
// into canonical Kpt v1 packages with ImportLock provenance and safe updates.
type Adapter struct {
	httpClient *http.Client
	gitClient  *git.Client
}

// New constructs a new plain YAML import Adapter.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		gitClient:  git.NewClient(),
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Spec configures a `kiln import yaml` operation.
type Spec struct {
	Sources         []string
	Repo            string
	Ref             string
	Subpath         string
	OutputDir       string
	PackageName     string
	Namespace       string
	CreateNamespace bool
	Recursive       bool
}

// UpdateSpec configures `kiln import update` for a plain-YAML-backed Kpt package.
type UpdateSpec struct {
	PackageDir string
	Ref        string
	IsDryRun   bool
	IsForce    bool
}

type loadedDoc struct {
	origin string
	data   []byte
}

// Import ingests plain Kubernetes YAML manifests from files, directories, HTTP(S) URLs,
// or a Git repository and writes a canonical Kpt v1 package to spec.OutputDir.
func (a *Adapter) Import(ctx context.Context, spec Spec) (*importer.Result, error) {
	outDir := strings.TrimSpace(spec.OutputDir)
	if outDir == "" {
		return nil, fmt.Errorf("yaml: output directory is required")
	}

	cleanedSources := make([]string, 0, len(spec.Sources))
	for _, s := range spec.Sources {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			cleanedSources = append(cleanedSources, trimmed)
		}
	}
	repo := strings.TrimSpace(spec.Repo)
	if len(cleanedSources) == 0 && repo == "" {
		return nil, fmt.Errorf("yaml: at least one source file, directory, url, or --repo is required")
	}
	if len(cleanedSources) > 0 && repo != "" {
		return nil, fmt.Errorf("yaml: cannot combine --repo with local/url sources")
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
		sources:         cleanedSources,
		repo:            repo,
		ref:             strings.TrimSpace(spec.Ref),
		subpath:         strings.TrimSpace(spec.Subpath),
		outputDir:       outDir,
		pkgName:         pkgName,
		namespace:       strings.TrimSpace(spec.Namespace),
		createNamespace: spec.CreateNamespace,
		recursive:       spec.Recursive,
		existingKptfile: existingKptfile,
	})
}

// Update replays a plain-YAML ImportLock inside spec.PackageDir, refreshing `resources/`
// while preserving user-owned `extra/`, `config/`, `secrets/`, and custom Kptfile steps.
func (a *Adapter) Update(ctx context.Context, spec UpdateSpec) (*importer.Result, error) {
	pkgDir := strings.TrimSpace(spec.PackageDir)
	if pkgDir == "" {
		return nil, fmt.Errorf("yaml: package directory is required")
	}

	lock, err := importer.LoadImportLock(pkgDir)
	if err != nil {
		return nil, err
	}
	if lock.Upstream.Type != importer.UpstreamTypeYAML {
		return nil, fmt.Errorf("yaml: import-lock.yaml upstream type is %q, expected %q", lock.Upstream.Type, importer.UpstreamTypeYAML)
	}

	if !spec.IsForce {
		if err := importer.VerifyManagedTree(pkgDir, lock); err != nil {
			return nil, err
		}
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

	sources := append([]string{}, lock.Upstream.Sources...)
	if len(sources) == 0 && lock.Upstream.Source != "" && lock.Upstream.Repo == "" {
		sources = []string{lock.Upstream.Source}
	}

	return a.execute(ctx, runInput{
		sources:         sources,
		repo:            lock.Upstream.Repo,
		ref:             targetRef,
		subpath:         lock.Upstream.Subpath,
		outputDir:       pkgDir,
		pkgName:         pkgName,
		namespace:       lock.RenderOptions.Namespace,
		createNamespace: lock.RenderOptions.CreateNamespace,
		recursive:       lock.RenderOptions.Recursive,
		existingKptfile: existingKptfile,
		prevIntegrity:   lock.Integrity,
		isDryRun:        spec.IsDryRun,
	})
}

type runInput struct {
	sources         []string
	repo            string
	ref             string
	subpath         string
	outputDir       string
	pkgName         string
	namespace       string
	createNamespace bool
	recursive       bool
	existingKptfile *pkgmodel.Kptfile
	prevIntegrity   kilnv1alpha1.LockIntegrity
	isDryRun        bool
}

func (a *Adapter) execute(ctx context.Context, in runInput) (*importer.Result, error) {
	var docs []loadedDoc
	var gitRevision string
	var gitDigest string

	if in.repo != "" {
		snap, err := importer.FetchGitToTempDir(ctx, a.gitClient, importer.GitFetchSpec{
			URL: in.repo,
			Ref: in.ref,
		})
		if err != nil {
			return nil, err
		}
		defer snap.Cleanup()

		gitRevision = snap.Revision
		gitDigest = snap.Digest

		targetDir := snap.Dir
		if in.subpath != "" {
			targetDir = filepath.Join(snap.Dir, filepath.FromSlash(strings.TrimPrefix(in.subpath, "/")))
		}
		loaded, err := loadLocalPath(targetDir, in.recursive)
		if err != nil {
			return nil, fmt.Errorf("yaml: reading manifests from git repo %q: %w", in.repo, err)
		}
		docs = append(docs, loaded...)
	} else {
		for _, src := range in.sources {
			if importer.IsHTTPURL(src) {
				raw, err := a.fetchHTTPManifest(ctx, src)
				if err != nil {
					return nil, err
				}
				docs = append(docs, loadedDoc{origin: src, data: raw})
				continue
			}

			resolved, err := resolveLocalPath(src, in.outputDir)
			if err != nil {
				return nil, err
			}
			loaded, err := loadLocalPath(resolved, in.recursive)
			if err != nil {
				return nil, err
			}
			docs = append(docs, loaded...)
		}
	}

	if len(docs) == 0 {
		return nil, fmt.Errorf("yaml: no manifest files found in source input")
	}

	allNodes := make([]*kyaml.RNode, 0, len(docs))
	digestChunks := make([][]byte, 0, len(docs)*2)
	for _, d := range docs {
		digestChunks = append(digestChunks, []byte(d.origin), d.data)
		parsed, err := importer.ParseYAMLNodes(d.data)
		if err != nil {
			return nil, fmt.Errorf("yaml: parsing %q: %w", d.origin, err)
		}
		for _, n := range parsed {
			if pkgmodel.IsLocalConfig(n) || n.GetKind() == pkgmodel.KptfileKind {
				continue
			}
			allNodes = append(allNodes, n)
		}
	}

	if len(allNodes) == 0 {
		return nil, fmt.Errorf("yaml: source inputs contained zero kubernetes resources")
	}

	if in.namespace != "" {
		if err := importer.ApplyNamespace(allNodes, in.namespace); err != nil {
			return nil, err
		}
	}

	resMap := make(map[importer.ResourceKey]*kyaml.RNode, len(allNodes))
	diags := []importer.Diagnostic{}
	for _, n := range allNodes {
		key, ok := importer.ExtractResourceKey(n)
		if !ok {
			continue
		}
		if _, dup := resMap[key]; dup {
			diags = append(diags, importer.Diagnostic{
				Severity: importer.SeverityWarning,
				Resource: key.String(),
				Message:  "duplicate resource in yaml sources; keeping later definition",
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
			return nil, fmt.Errorf("yaml: formatting %s: %w", k.String(), err)
		}
		managedFiles[relPaths[k]] = formatted
	}

	managedPaths := []string{"resources/"}
	treeHash := importer.ComputeInMemoryTreeHash(managedFiles, managedPaths)

	digest := gitDigest
	if digest == "" {
		digest = importer.ComputeDigestSHA256(digestChunks...)
	}

	sourceLabel := formatSourceLabel(in.repo, in.subpath, in.sources)
	description := fmt.Sprintf("Imported from yaml %s", sourceLabel)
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
		Type:     importer.UpstreamTypeYAML,
		Repo:     in.repo,
		Subpath:  in.subpath,
		Ref:      in.ref,
		Revision: gitRevision,
		Digest:   digest,
	}
	if len(in.sources) == 1 {
		upstream.Source = in.sources[0]
	} else if len(in.sources) > 1 {
		upstream.Sources = append([]string{}, in.sources...)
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
			Recursive:       in.recursive,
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
		SourceType:      importer.UpstreamTypeYAML,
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

func (a *Adapter) fetchHTTPManifest(ctx context.Context, rawURL string) ([]byte, error) {
	client := a.httpClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("yaml: creating http request for %q: %w", rawURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("yaml: fetching %q: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("yaml: fetching %q returned http %d", rawURL, resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, maxHTTPManifestBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("yaml: reading response from %q: %w", rawURL, err)
	}
	if len(body) > maxHTTPManifestBytes {
		return nil, fmt.Errorf("yaml: manifest %q exceeds maximum size of %d bytes", rawURL, maxHTTPManifestBytes)
	}
	return body, nil
}

func resolveLocalPath(src, pkgDir string) (string, error) {
	if _, err := os.Stat(src); err == nil {
		return src, nil
	}
	if !filepath.IsAbs(src) && pkgDir != "" {
		alt := filepath.Join(pkgDir, src)
		if _, err := os.Stat(alt); err == nil {
			return alt, nil
		}
	}
	return "", fmt.Errorf("yaml: source path %q does not exist", src)
}

func loadLocalPath(target string, recursive bool) ([]loadedDoc, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, fmt.Errorf("yaml: stat %q: %w", target, err)
	}

	if !info.IsDir() {
		raw, err := os.ReadFile(target)
		if err != nil {
			return nil, fmt.Errorf("yaml: reading %q: %w", target, err)
		}
		return []loadedDoc{{origin: filepath.ToSlash(target), data: raw}}, nil
	}

	matched := make([]string, 0, 16)
	walkErr := filepath.WalkDir(target, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			if p == target {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || !recursive {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".yaml" && ext != ".yml" {
			return nil
		}
		if len(matched) >= defaultMaxYAMLMatches {
			return fmt.Errorf("yaml: exceeded maximum file limit (%d) under %q", defaultMaxYAMLMatches, target)
		}
		matched = append(matched, p)
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	sort.Strings(matched)
	docs := make([]loadedDoc, 0, len(matched))
	for _, filePath := range matched {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("yaml: reading %q: %w", filePath, err)
		}
		rel, relErr := filepath.Rel(target, filePath)
		if relErr != nil {
			rel = filePath
		}
		docs = append(docs, loadedDoc{origin: filepath.ToSlash(rel), data: raw})
	}
	return docs, nil
}

func formatSourceLabel(repo, subpath string, sources []string) string {
	if repo != "" {
		if subpath != "" {
			return repo + "//" + strings.TrimPrefix(subpath, "/")
		}
		return repo
	}
	if len(sources) == 1 {
		return sources[0]
	}
	return fmt.Sprintf("%d sources", len(sources))
}
