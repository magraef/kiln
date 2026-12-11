package importer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

const (
	// LockFileName is the filename of the local-config ImportLock KRM manifest.
	LockFileName = "import-lock.yaml"

	// UpstreamTypeKustomize identifies packages imported from Kustomize directories or Git overlays.
	UpstreamTypeKustomize = "kustomize"

	// UpstreamTypeYAML identifies packages imported from plain Kubernetes YAML manifests.
	UpstreamTypeYAML = "yaml"
)

var (
	// ErrManagedTreeModified is returned on update when importer-managed files were edited manually.
	ErrManagedTreeModified = errors.New("importer: managed package files were modified outside importer")

	// ErrMissingImportLock is returned when `kiln import update` targets a directory without import-lock.yaml.
	ErrMissingImportLock = errors.New("importer: import-lock.yaml not found in package directory")
)

// ModifiedTreeError lists specific files inside managedPaths that diverged from managedTreeHash.
type ModifiedTreeError struct {
	Modified []string
}

// Error implements the error interface.
func (e *ModifiedTreeError) Error() string {
	return fmt.Sprintf(
		"%s: %s (place custom resources in extra/ or secrets/, or pass --force to overwrite)",
		ErrManagedTreeModified.Error(),
		strings.Join(e.Modified, ", "),
	)
}

// Unwrap allows errors.Is(err, ErrManagedTreeModified) to succeed.
func (e *ModifiedTreeError) Unwrap() error {
	return ErrManagedTreeModified
}

// LoadImportLock reads and parses `import-lock.yaml` from pkgDir.
func LoadImportLock(pkgDir string) (*kilnv1alpha1.ImportLock, error) {
	lockPath := filepath.Join(pkgDir, LockFileName)
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrMissingImportLock, lockPath)
		}
		return nil, fmt.Errorf("reading %q: %w", lockPath, err)
	}

	var lock kilnv1alpha1.ImportLock
	if err := yaml.Unmarshal(raw, &lock); err != nil {
		return nil, fmt.Errorf("unmarshaling %q: %w", lockPath, err)
	}
	return &lock, nil
}

// MarshalImportLock serializes an ImportLock KRM object with local-config annotation ensured.
func MarshalImportLock(lock *kilnv1alpha1.ImportLock) ([]byte, error) {
	lock.APIVersion = kilnv1alpha1.APIVersion
	lock.Kind = kilnv1alpha1.KindImportLock
	if lock.Metadata.Annotations == nil {
		lock.Metadata.Annotations = map[string]string{}
	}
	lock.Metadata.Annotations[kilnv1alpha1.AnnotationLocalConfig] = "true"

	out, err := yaml.Marshal(lock)
	if err != nil {
		return nil, fmt.Errorf("marshaling %s: %w", LockFileName, err)
	}
	return out, nil
}

// ComputeManagedTreeHash calculates a deterministic SHA-256 digest across all files inside managedPaths on disk.
func ComputeManagedTreeHash(pkgDir string, managedPaths []string) (string, error) {
	files := map[string][]byte{}

	for _, relEntry := range managedPaths {
		cleanRel := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relEntry)), "/")
		if cleanRel == "" {
			continue
		}
		absTarget := filepath.Join(pkgDir, filepath.FromSlash(cleanRel))
		info, err := os.Stat(absTarget)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("stat managed path %q: %w", absTarget, err)
		}

		if !info.IsDir() {
			data, err := os.ReadFile(absTarget)
			if err != nil {
				return "", fmt.Errorf("reading managed file %q: %w", absTarget, err)
			}
			files[cleanRel] = data
			continue
		}

		err = filepath.WalkDir(absTarget, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			relFile, err := filepath.Rel(pkgDir, p)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(relFile)] = data
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("walking managed directory %q: %w", absTarget, err)
		}
	}

	return ComputeInMemoryTreeHash(files, managedPaths), nil
}

// ComputeInMemoryTreeHash computes the canonical SHA-256 tree hash over an in-memory map of relative slash paths.
func ComputeInMemoryTreeHash(files map[string][]byte, managedPaths []string) string {
	matching := make([]string, 0, len(files))
	for relPath := range files {
		if BelongsToManagedPaths(relPath, managedPaths) {
			matching = append(matching, relPath)
		}
	}
	sort.Strings(matching)

	h := sha256.New()
	for _, rel := range matching {
		_, _ = io.WriteString(h, rel)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(files[rel])
		_, _ = h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// VerifyManagedTree checks that importer-managed files in pkgDir match lock.Integrity.ManagedTreeHash.
func VerifyManagedTree(pkgDir string, lock *kilnv1alpha1.ImportLock) error {
	expected := strings.TrimSpace(lock.Integrity.ManagedTreeHash)
	if expected == "" {
		return nil
	}

	actual, err := ComputeManagedTreeHash(pkgDir, lock.Integrity.ManagedPaths)
	if err != nil {
		return err
	}
	if actual == expected {
		return nil
	}

	missingOrTouched := make([]string, 0, len(lock.Integrity.ManagedPaths))
	for _, mp := range lock.Integrity.ManagedPaths {
		absTarget := filepath.Join(pkgDir, filepath.FromSlash(strings.TrimSuffix(mp, "/")))
		if _, statErr := os.Stat(absTarget); errors.Is(statErr, os.ErrNotExist) {
			missingOrTouched = append(missingOrTouched, mp+" (missing)")
			continue
		}
		missingOrTouched = append(missingOrTouched, mp)
	}
	sort.Strings(missingOrTouched)
	return &ModifiedTreeError{Modified: missingOrTouched}
}

// BelongsToManagedPaths reports whether relFile falls within any of managedPaths.
func BelongsToManagedPaths(relFile string, managedPaths []string) bool {
	normFile := strings.TrimPrefix(filepath.ToSlash(relFile), "./")
	for _, mp := range managedPaths {
		normMP := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(mp)), "./"), "/")
		if normMP == "" {
			continue
		}
		if normFile == normMP || strings.HasPrefix(normFile, normMP+"/") {
			return true
		}
	}
	return false
}
