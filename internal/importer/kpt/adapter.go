// Package kpt implements the CLI-only upstream Kpt-package import and update adapter.
// It imports any Kpt v1 package from OCI, Git, or a local directory while tracking
// upstream-managed files (resources/, functions/) in import-lock.yaml so user-owned
// config/, extra/, secrets/, and custom Kptfile steps survive `kiln import update`.
package kpt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// Option configures a Kpt package import Adapter.
type Option func(*Adapter)

// WithGitClient overrides the Git client used for Git-hosted Kpt packages.
func WithGitClient(c *git.Client) Option {
	return func(a *Adapter) {
		if c != nil {
			a.gitClient = c
		}
	}
}

// WithOCIClientFactory overrides OCI client construction (for example in tests).
func WithOCIClientFactory(fn func(opts oci.ClientOptions) *oci.Client) Option {
	return func(a *Adapter) {
		if fn != nil {
			a.ociFactory = fn
		}
	}
}

// Adapter imports and updates upstream Kpt v1 packages with ImportLock provenance and tamper protection.
type Adapter struct {
	gitClient  *git.Client
	ociFactory func(opts oci.ClientOptions) *oci.Client
}

// New constructs a new Kpt package import Adapter.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		gitClient:  git.NewClient(),
		ociFactory: oci.NewClient,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Spec configures `kiln import kpt`.
type Spec struct {
	Source      string
	Subpath     string
	Ref         string
	Semver      string
	Insecure    bool
	OutputDir   string
	PackageName string
}

// UpdateSpec configures `kiln import update` for a `type: kpt` package.
type UpdateSpec struct {
	PackageDir string
	Version    string
	Ref        string
	IsDryRun   bool
	IsForce    bool
}

type fetchedUpstream struct {
	rootDir  string
	upstream kilnv1alpha1.Upstream
	cleanup  func()
}

// Import fetches an upstream Kpt package (OCI, Git, or local dir) and writes a managed Kpt package to spec.OutputDir.
func (a *Adapter) Import(ctx context.Context, spec Spec) (*importer.Result, error) {
	src := strings.TrimSpace(spec.Source)
	if src == "" {
		return nil, fmt.Errorf("kpt: source (oci://..., git URL, or local directory) is required")
	}
	outDir := strings.TrimSpace(spec.OutputDir)
	if outDir == "" {
		return nil, fmt.Errorf("kpt: output directory is required")
	}

	fetched, err := a.fetchUpstream(ctx, src, spec.Subpath, spec.Ref, spec.Semver, spec.Insecure)
	if err != nil {
		return nil, err
	}
	defer fetched.cleanup()

	pkgName := strings.TrimSpace(spec.PackageName)
	if pkgName == "" {
		pkgName = filepath.Base(filepath.Clean(outDir))
	}

	upPkg, err := pkgmodel.LoadPackage(fetched.rootDir)
	if err != nil {
		return nil, fmt.Errorf("kpt: loading upstream Kpt package: %w", err)
	}
	if upPkg.Kptfile == nil {
		return nil, fmt.Errorf("kpt: upstream source %q does not contain a Kptfile", src)
	}

	managedFiles, configFiles, err := collectUpstreamFiles(fetched.rootDir)
	if err != nil {
		return nil, err
	}

	kf := cloneKptfile(upPkg.Kptfile)
	kf.Metadata.Name = pkgName

	managedMutators := mutatorNames(kf)
	managedPaths := sortedKeys(managedFiles)
	treeHash := computeBytesTreeHash(managedFiles)

	lock := &kilnv1alpha1.ImportLock{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: kilnv1alpha1.APIVersion,
			Kind:       kilnv1alpha1.KindImportLock,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: pkgName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Upstream: fetched.upstream,
		Integrity: kilnv1alpha1.LockIntegrity{
			ManagedPaths:    managedPaths,
			ManagedFiles:    managedPaths,
			ManagedMutators: managedMutators,
			ManagedTreeHash: treeHash,
		},
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("kpt: creating output directory %q: %w", outDir, err)
	}

	for _, rel := range managedPaths {
		if err := writeRelFile(outDir, rel, managedFiles[rel]); err != nil {
			return nil, err
		}
	}
	for _, rel := range sortedKeys(configFiles) {
		if err := writeRelFile(outDir, rel, configFiles[rel]); err != nil {
			return nil, err
		}
	}
	if err := writeKptfile(outDir, kf); err != nil {
		return nil, err
	}
	if err := writeImportLock(outDir, lock); err != nil {
		return nil, err
	}

	// Validate the written package end-to-end through the Kptfile pipeline.
	if err := validatePackageDir(ctx, outDir); err != nil {
		return nil, fmt.Errorf("kpt: validating imported package: %w", err)
	}

	return &importer.Result{
		PackageName:     pkgName,
		SourceType:      "kpt",
		SourceRef:       upstreamDisplayRef(fetched.upstream),
		Digest:          fetched.upstream.Digest,
		ManagedTreeHash: treeHash,
		ResourceCount:   len(managedPaths),
	}, nil
}

// Update regenerates upstream-managed files (resources/, functions/) for a Kpt-imported package
// while preserving user-owned config/, extra/, secrets/, and custom Kptfile steps.
func (a *Adapter) Update(ctx context.Context, spec UpdateSpec) (*importer.Result, error) {
	pkgDir := strings.TrimSpace(spec.PackageDir)
	if pkgDir == "" {
		return nil, fmt.Errorf("kpt: package directory is required")
	}

	lock, err := loadImportLock(pkgDir)
	if err != nil {
		return nil, err
	}
	if lock.Upstream.Type != "kpt" {
		return nil, fmt.Errorf("kpt: import-lock.yaml has upstream type %q, expected \"kpt\"", lock.Upstream.Type)
	}

	// Verify tamper integrity of previously managed files unless --force is set.
	if !spec.IsForce && lock.Integrity.ManagedTreeHash != "" {
		currentHash, err := computeDiskTreeHash(pkgDir, lock.Integrity.ManagedFiles)
		if err != nil {
			return nil, fmt.Errorf("kpt: checking managed tree integrity: %w", err)
		}
		if currentHash != lock.Integrity.ManagedTreeHash {
			return nil, fmt.Errorf(
				"kpt: managed files in %q have been modified since import (expected %s, got %s); put custom manifests in extra/ or secrets/, or pass --force to overwrite",
				pkgDir, lock.Integrity.ManagedTreeHash, currentHash,
			)
		}
	}

	src := lock.Upstream.Source
	ref := lock.Upstream.Ref
	if lock.Upstream.OCIRef != "" {
		src = lock.Upstream.OCIRef
		if strings.TrimSpace(spec.Version) != "" {
			src = replaceOCITag(src, strings.TrimSpace(spec.Version))
		}
	} else {
		if strings.TrimSpace(spec.Ref) != "" {
			ref = strings.TrimSpace(spec.Ref)
		} else if strings.TrimSpace(spec.Version) != "" {
			ref = strings.TrimSpace(spec.Version)
		}
	}

	fetched, err := a.fetchUpstream(ctx, src, lock.Upstream.Subpath, ref, "", false)
	if err != nil {
		return nil, err
	}
	defer fetched.cleanup()

	upPkg, err := pkgmodel.LoadPackage(fetched.rootDir)
	if err != nil {
		return nil, fmt.Errorf("kpt: loading upstream Kpt package: %w", err)
	}
	managedFiles, configFiles, err := collectUpstreamFiles(fetched.rootDir)
	if err != nil {
		return nil, err
	}

	existingPkg, err := pkgmodel.LoadPackage(pkgDir)
	if err != nil {
		return nil, fmt.Errorf("kpt: loading existing package %q: %w", pkgDir, err)
	}
	pkgName := lock.Metadata.Name
	if existingPkg.Kptfile != nil && existingPkg.Kptfile.Metadata.Name != "" {
		pkgName = existingPkg.Kptfile.Metadata.Name
	}

	mergedKptfile := mergeKptfiles(existingPkg.Kptfile, upPkg.Kptfile, lock.Integrity.ManagedMutators, pkgName)
	newManagedMutators := mutatorNames(upPkg.Kptfile)
	newManagedPaths := sortedKeys(managedFiles)
	newTreeHash := computeBytesTreeHash(managedFiles)

	newLock := &kilnv1alpha1.ImportLock{
		TypeMeta: kilnv1alpha1.TypeMeta{
			APIVersion: kilnv1alpha1.APIVersion,
			Kind:       kilnv1alpha1.KindImportLock,
		},
		Metadata: kilnv1alpha1.ObjectMeta{
			Name: pkgName,
			Annotations: map[string]string{
				kilnv1alpha1.AnnotationLocalConfig: "true",
			},
		},
		Upstream: fetched.upstream,
		Integrity: kilnv1alpha1.LockIntegrity{
			ManagedPaths:    newManagedPaths,
			ManagedFiles:    newManagedPaths,
			ManagedMutators: newManagedMutators,
			ManagedTreeHash: newTreeHash,
		},
	}

	// Stage the full merged package into a temp directory and validate through pipeline.Runner before touching disk!
	stageDir, err := os.MkdirTemp("", "kiln-kpt-update-*")
	if err != nil {
		return nil, fmt.Errorf("kpt: creating staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	if err := copyDirAll(pkgDir, stageDir); err != nil {
		return nil, fmt.Errorf("kpt: staging existing package: %w", err)
	}
	if err := applyStagedUpdate(stageDir, lock.Integrity.ManagedFiles, managedFiles, configFiles, mergedKptfile, newLock); err != nil {
		return nil, err
	}
	if err := validatePackageDir(ctx, stageDir); err != nil {
		return nil, fmt.Errorf("kpt: post-update pipeline validation failed: %w", err)
	}

	if !spec.IsDryRun {
		if err := applyStagedUpdate(pkgDir, lock.Integrity.ManagedFiles, managedFiles, configFiles, mergedKptfile, newLock); err != nil {
			return nil, err
		}
	}

	return &importer.Result{
		PackageName:     pkgName,
		SourceType:      "kpt",
		SourceRef:       upstreamDisplayRef(fetched.upstream),
		Digest:          fetched.upstream.Digest,
		ManagedTreeHash: newTreeHash,
		ResourceCount:   len(newManagedPaths),
	}, nil
}

func (a *Adapter) fetchUpstream(
	ctx context.Context,
	src, subpath, ref, semverExpr string,
	insecure bool,
) (*fetchedUpstream, error) {
	if strings.HasPrefix(strings.ToLower(src), "oci://") {
		var u, p, tok string
		if cfg, err := config.Load(); err == nil {
			if parsedRef, refErr := oci.ParseReference(src); refErr == nil {
				u, p, tok = oci.ResolveLocalCredentials(ctx, parsedRef.Registry, cfg.ResolveDockerConfigPath())
			}
		}
		client := a.ociFactory(oci.ClientOptions{
			PlainHTTP: insecure,
			Username:  u,
			Password:  p,
			Token:     tok,
		})
		pullRef := src
		version := ""
		if strings.TrimSpace(semverExpr) != "" {
			tag, err := client.ResolveSemverTag(ctx, src, semverExpr)
			if err != nil {
				return nil, fmt.Errorf("kpt: resolving OCI semver %q: %w", semverExpr, err)
			}
			pullRef = strings.TrimSuffix(src, ":"+tag) + ":" + tag
			version = tag
		}
		res, err := client.Pull(ctx, pullRef)
		if err != nil {
			return nil, fmt.Errorf("kpt: pulling OCI package %q: %w", pullRef, err)
		}
		tmpDir, err := os.MkdirTemp("", "kiln-import-kpt-oci-*")
		if err != nil {
			return nil, err
		}
		if err := oci.UnpackToDir(res.TarGz, tmpDir, 0); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, fmt.Errorf("kpt: unpacking OCI package: %w", err)
		}
		rootDir := tmpDir
		if sp := strings.TrimSpace(subpath); sp != "" {
			rootDir = filepath.Join(tmpDir, filepath.FromSlash(sp))
		}
		return &fetchedUpstream{
			rootDir: rootDir,
			upstream: kilnv1alpha1.Upstream{
				Type:     "kpt",
				OCIRef:   pullRef,
				Version:  version,
				Digest:   res.Digest,
				Revision: res.Revision,
				Subpath:  strings.TrimSpace(subpath),
			},
			cleanup: func() { _ = os.RemoveAll(tmpDir) },
		}, nil
	}

	if isGitURL(src) || strings.TrimSpace(ref) != "" {
		snap, err := importer.FetchGitToTempDir(ctx, a.gitClient, importer.GitFetchSpec{
			URL: src,
			Ref: ref,
		})
		if err != nil {
			return nil, err
		}
		rootDir := snap.Dir
		if sp := strings.TrimSpace(subpath); sp != "" {
			rootDir = filepath.Join(snap.Dir, filepath.FromSlash(sp))
		}
		return &fetchedUpstream{
			rootDir: rootDir,
			upstream: kilnv1alpha1.Upstream{
				Type:     "kpt",
				Source:   src,
				Subpath:  strings.TrimSpace(subpath),
				Ref:      strings.TrimSpace(ref),
				Revision: snap.Revision,
				Digest:   snap.Digest,
			},
			cleanup: snap.Cleanup,
		}, nil
	}

	absDir, err := filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	rootDir := absDir
	if sp := strings.TrimSpace(subpath); sp != "" {
		rootDir = filepath.Join(absDir, filepath.FromSlash(sp))
	}
	info, err := os.Stat(rootDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("kpt: local package directory %q does not exist", rootDir)
	}
	managed, _, err := collectUpstreamFiles(rootDir)
	if err != nil {
		return nil, err
	}
	return &fetchedUpstream{
		rootDir: rootDir,
		upstream: kilnv1alpha1.Upstream{
			Type:    "kpt",
			Source:  src,
			Subpath: strings.TrimSpace(subpath),
			Digest:  computeBytesTreeHash(managed),
		},
		cleanup: func() {},
	}, nil
}

func collectUpstreamFiles(rootDir string) (managed map[string][]byte, cfgFiles map[string][]byte, err error) {
	managed = map[string][]byte{}
	cfgFiles = map[string][]byte{}
	err = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		base := filepath.Base(p)
		if strings.HasPrefix(base, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Skip Kptfile, import-lock.yaml, non-YAML Go/embed helper files (e.g. deploy/kilnd/embed.go).
		if rel == pkgmodel.KptfileName || rel == "import-lock.yaml" {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(base))
		if ext != ".yaml" && ext != ".yml" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(rel, "config/"):
			cfgFiles[rel] = raw
		case strings.HasPrefix(rel, "extra/"), strings.HasPrefix(rel, "secrets/"):
			// User-owned directories are never imported as upstream managed files.
			return nil
		default:
			managed[rel] = raw
		}
		return nil
	})
	return managed, cfgFiles, err
}

func applyStagedUpdate(
	targetDir string,
	prevManaged []string,
	newManaged map[string][]byte,
	newConfigs map[string][]byte,
	mergedKptfile *pkgmodel.Kptfile,
	newLock *kilnv1alpha1.ImportLock,
) error {
	// 1. Delete previously managed files that are no longer in upstream.
	for _, oldRel := range prevManaged {
		if _, keep := newManaged[oldRel]; !keep {
			_ = os.Remove(filepath.Join(targetDir, filepath.FromSlash(oldRel)))
		}
	}
	// 2. Write all updated managed files.
	for _, rel := range sortedKeys(newManaged) {
		if err := writeRelFile(targetDir, rel, newManaged[rel]); err != nil {
			return err
		}
	}
	// 3. Preserve existing user config/*.yaml; add new ones; additively merge config/params.yaml.
	for _, rel := range sortedKeys(newConfigs) {
		dest := filepath.Join(targetDir, filepath.FromSlash(rel))
		existing, err := os.ReadFile(dest)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if err := writeRelFile(targetDir, rel, newConfigs[rel]); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if rel == "config/params.yaml" {
			merged, err := mergeParamsConfigMap(existing, newConfigs[rel])
			if err != nil {
				return err
			}
			if err := writeRelFile(targetDir, rel, merged); err != nil {
				return err
			}
		}
	}
	// 4. Write merged Kptfile and updated import-lock.yaml.
	if err := writeKptfile(targetDir, mergedKptfile); err != nil {
		return err
	}
	return writeImportLock(targetDir, newLock)
}

func mergeParamsConfigMap(existingRaw, upstreamRaw []byte) ([]byte, error) {
	exNode, err := yaml.Parse(string(existingRaw))
	if err != nil {
		return existingRaw, nil
	}
	upNode, err := yaml.Parse(string(upstreamRaw))
	if err != nil {
		return existingRaw, nil
	}
	upData, err := upNode.Pipe(yaml.Lookup("data"))
	if err != nil || upData == nil {
		return existingRaw, nil
	}
	exData, err := exNode.Pipe(yaml.LookupCreate(yaml.MappingNode, "data"))
	if err != nil || exData == nil {
		return existingRaw, nil
	}
	_ = upData.VisitFields(func(mn *yaml.MapNode) error {
		k := yaml.GetValue(mn.Key)
		if exData.Field(k) == nil {
			_ = exData.PipeE(yaml.SetField(k, mn.Value.Copy()))
		}
		return nil
	})
	out, err := exNode.String()
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

func mergeKptfiles(existing, upstream *pkgmodel.Kptfile, oldManagedMutators []string, pkgName string) *pkgmodel.Kptfile {
	if existing == nil {
		out := cloneKptfile(upstream)
		out.Metadata.Name = pkgName
		return out
	}
	out := cloneKptfile(existing)
	out.Metadata.Name = pkgName
	if upstream != nil && upstream.Info != nil && out.Info == nil {
		infoCopy := *upstream.Info
		out.Info = &infoCopy
	}

	oldSet := map[string]bool{}
	for _, n := range oldManagedMutators {
		oldSet[n] = true
	}

	var beforeUser, afterUser []pkgmodel.Function
	seenManaged := false
	if existing.Pipeline != nil {
		for _, fn := range existing.Pipeline.Mutators {
			if oldSet[fn.Name] {
				seenManaged = true
				continue
			}
			if seenManaged {
				afterUser = append(afterUser, fn)
			} else {
				beforeUser = append(beforeUser, fn)
			}
		}
	}

	var upMutators, upValidators []pkgmodel.Function
	if upstream != nil && upstream.Pipeline != nil {
		upMutators = append(upMutators, upstream.Pipeline.Mutators...)
		upValidators = append(upValidators, upstream.Pipeline.Validators...)
	}

	mergedMutators := make([]pkgmodel.Function, 0, len(beforeUser)+len(upMutators)+len(afterUser))
	mergedMutators = append(mergedMutators, beforeUser...)
	mergedMutators = append(mergedMutators, upMutators...)
	mergedMutators = append(mergedMutators, afterUser...)

	validatorSet := map[string]bool{}
	mergedValidators := make([]pkgmodel.Function, 0, len(upValidators))
	for _, v := range upValidators {
		validatorSet[v.Name] = true
		mergedValidators = append(mergedValidators, v)
	}
	if existing.Pipeline != nil {
		for _, v := range existing.Pipeline.Validators {
			if !validatorSet[v.Name] {
				mergedValidators = append(mergedValidators, v)
			}
		}
	}

	if len(mergedMutators) > 0 || len(mergedValidators) > 0 {
		out.Pipeline = &pkgmodel.Pipeline{
			Mutators:   mergedMutators,
			Validators: mergedValidators,
		}
	}
	return out
}

func validatePackageDir(ctx context.Context, dir string) error {
	pkg, err := pkgmodel.LoadPackage(dir)
	if err != nil {
		return err
	}
	_, err = pipeline.New().Run(ctx, pkg, pipeline.RunOptions{})
	return err
}

func cloneKptfile(kf *pkgmodel.Kptfile) *pkgmodel.Kptfile {
	if kf == nil {
		return &pkgmodel.Kptfile{
			TypeMeta: kilnv1alpha1.TypeMeta{
				APIVersion: pkgmodel.KptfileAPIVersion,
				Kind:       pkgmodel.KptfileKind,
			},
		}
	}
	raw, _ := sigsyaml.Marshal(kf)
	var out pkgmodel.Kptfile
	_ = sigsyaml.Unmarshal(raw, &out)
	return &out
}

func mutatorNames(kf *pkgmodel.Kptfile) []string {
	if kf == nil || kf.Pipeline == nil {
		return nil
	}
	names := make([]string, 0, len(kf.Pipeline.Mutators))
	for _, m := range kf.Pipeline.Mutators {
		if m.Name != "" {
			names = append(names, m.Name)
		}
	}
	return names
}

func writeRelFile(rootDir, rel string, content []byte) error {
	dest := filepath.Join(rootDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dest, content, 0o644)
}

func writeKptfile(rootDir string, kf *pkgmodel.Kptfile) error {
	raw, err := sigsyaml.Marshal(kf)
	if err != nil {
		return fmt.Errorf("kpt: marshaling Kptfile: %w", err)
	}
	return os.WriteFile(filepath.Join(rootDir, pkgmodel.KptfileName), raw, 0o644)
}

func writeImportLock(rootDir string, lock *kilnv1alpha1.ImportLock) error {
	raw, err := sigsyaml.Marshal(lock)
	if err != nil {
		return fmt.Errorf("kpt: marshaling import-lock.yaml: %w", err)
	}
	return os.WriteFile(filepath.Join(rootDir, "import-lock.yaml"), raw, 0o644)
}

func loadImportLock(pkgDir string) (*kilnv1alpha1.ImportLock, error) {
	raw, err := os.ReadFile(filepath.Join(pkgDir, "import-lock.yaml"))
	if err != nil {
		return nil, fmt.Errorf("kpt: reading import-lock.yaml: %w", err)
	}
	var lock kilnv1alpha1.ImportLock
	if err := sigsyaml.Unmarshal(raw, &lock); err != nil {
		return nil, fmt.Errorf("kpt: parsing import-lock.yaml: %w", err)
	}
	return &lock, nil
}

func computeBytesTreeHash(files map[string][]byte) string {
	h := sha256.New()
	for _, k := range sortedKeys(files) {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(files[k])
		_, _ = h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func computeDiskTreeHash(rootDir string, relPaths []string) (string, error) {
	files := make(map[string][]byte, len(relPaths))
	for _, rel := range relPaths {
		raw, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil // missing managed file triggers hash mismatch
			}
			return "", err
		}
		files[rel] = raw
	}
	return computeBytesTreeHash(files), nil
}

func copyDirAll(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dest := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, raw, 0o644)
	})
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isGitURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "ssh://") ||
		strings.HasPrefix(lower, "git@") ||
		strings.HasSuffix(lower, ".git")
}

func replaceOCITag(ociRef, newTag string) string {
	trimmed := strings.TrimSpace(ociRef)
	if at := strings.IndexByte(trimmed, '@'); at >= 0 {
		trimmed = trimmed[:at]
	}
	lastSlash := strings.LastIndexByte(trimmed, '/')
	if colon := strings.LastIndexByte(trimmed, ':'); colon > lastSlash {
		trimmed = trimmed[:colon]
	}
	return trimmed + ":" + newTag
}

func upstreamDisplayRef(u kilnv1alpha1.Upstream) string {
	if u.OCIRef != "" {
		return u.OCIRef
	}
	if u.Ref != "" {
		return u.Source + "@" + u.Ref
	}
	return u.Source
}
