package helm

import (
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
)

// LoadImportLock reads and parses `import-lock.yaml` from pkgDir.
func LoadImportLock(pkgDir string) (*kilnv1alpha1.ImportLock, error) {
	return importer.LoadImportLock(pkgDir)
}

// MarshalImportLock serializes an ImportLock KRM object with local-config annotation ensured.
func MarshalImportLock(lock *kilnv1alpha1.ImportLock) ([]byte, error) {
	return importer.MarshalImportLock(lock)
}

// ComputeManagedTreeHash calculates a deterministic SHA-256 digest across all files inside managedPaths on disk.
func ComputeManagedTreeHash(pkgDir string, managedPaths []string) (string, error) {
	return importer.ComputeManagedTreeHash(pkgDir, managedPaths)
}

// ComputeInMemoryTreeHash computes the canonical SHA-256 tree hash over an in-memory map of relative slash paths.
func ComputeInMemoryTreeHash(files map[string][]byte, managedPaths []string) string {
	return importer.ComputeInMemoryTreeHash(files, managedPaths)
}

// VerifyManagedTree checks that importer-managed files in pkgDir match lock.Integrity.ManagedTreeHash.
func VerifyManagedTree(pkgDir string, lock *kilnv1alpha1.ImportLock) error {
	return importer.VerifyManagedTree(pkgDir, lock)
}
