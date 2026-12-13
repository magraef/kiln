package importer_test

import (
	"os"
	"path/filepath"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestMarshalLoadAndVerifyImportLock(t *testing.T) {
	dir := t.TempDir()
	managed := map[string][]byte{
		"resources/cm.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n"),
	}
	if err := os.MkdirAll(filepath.Join(dir, "resources"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "resources", "cm.yaml"), managed["resources/cm.yaml"], 0o644); err != nil {
		t.Fatalf("write managed file: %v", err)
	}

	hash, err := importer.ComputeManagedTreeHash(dir, []string{"resources/cm.yaml"})
	if err != nil {
		t.Fatalf("ComputeManagedTreeHash: %v", err)
	}
	lock := &kilnv1alpha1.ImportLock{
		Metadata: kilnv1alpha1.ObjectMeta{Name: "demo"},
		Upstream: kilnv1alpha1.Upstream{Type: "yaml"},
		Integrity: kilnv1alpha1.LockIntegrity{
			ManagedPaths:    []string{"resources/"},
			ManagedFiles:    []string{"resources/cm.yaml"},
			ManagedTreeHash: hash,
		},
	}

	raw, err := importer.MarshalImportLock(lock)
	if err != nil {
		t.Fatalf("MarshalImportLock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, importer.LockFileName), raw, 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}

	loaded, err := importer.LoadImportLock(dir)
	if err != nil {
		t.Fatalf("LoadImportLock: %v", err)
	}
	if loaded.Integrity.ManagedTreeHash != hash {
		t.Fatalf("hash mismatch: got %q, want %q", loaded.Integrity.ManagedTreeHash, hash)
	}

	if err := importer.VerifyManagedTree(dir, loaded); err != nil {
		t.Fatalf("VerifyManagedTree unexpected error: %v", err)
	}

	// Tamper with managed file and verify detection.
	if err := os.WriteFile(filepath.Join(dir, "resources", "cm.yaml"), []byte("tampered: true\n"), 0o644); err != nil {
		t.Fatalf("tamper file: %v", err)
	}
	if err := importer.VerifyManagedTree(dir, loaded); err == nil {
		t.Fatalf("expected VerifyManagedTree error after tampering")
	}
}

func TestShouldSynthesizeNamespaceAndCanonicalOrder(t *testing.T) {
	resources := map[importer.ResourceKey]*yaml.RNode{}
	for _, sysNS := range []string{"", "default", "kube-system", "kube-public", "kube-node-lease"} {
		if importer.ShouldSynthesizeNamespace(sysNS, resources) {
			t.Errorf("expected system namespace %q not to be synthesized", sysNS)
		}
	}
	if !importer.ShouldSynthesizeNamespace("apps", resources) {
		t.Errorf("expected user namespace %q to be synthesized", "apps")
	}

	node, err := yaml.Parse("spec:\n  replicas: 1\nmetadata:\n  name: web\nkind: Deployment\napiVersion: apps/v1\n")
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}
	importer.CanonicalizeTopLevelOrder(node)
	keys := make([]string, 0, 4)
	for i := 0; i+1 < len(node.YNode().Content); i += 2 {
		keys = append(keys, node.YNode().Content[i].Value)
	}
	want := []string{"apiVersion", "kind", "metadata", "spec"}
	for i, w := range want {
		if keys[i] != w {
			t.Fatalf("canonical order[%d] = %q, want %q (all=%v)", i, keys[i], w, keys)
		}
	}
}

func TestHelpers(t *testing.T) {
	if !importer.BelongsToManagedPaths("resources/deploy.yaml", []string{"resources/"}) {
		t.Errorf("expected resources/deploy.yaml to match resources/")
	}
	if importer.BelongsToManagedPaths("extra/custom.yaml", []string{"resources/"}) {
		t.Errorf("expected extra/custom.yaml not to match resources/")
	}
	if !importer.IsGitURL("https://github.com/org/repo.git") || !importer.IsGitURL("git@github.com:org/repo") {
		t.Errorf("expected git URLs to be detected")
	}
	if importer.IsGitURL("oci://ghcr.io/org/pkg:v1") {
		t.Errorf("expected oci:// not to be detected as git URL")
	}
	sorted := importer.SortedKeys(map[string]int{"b": 2, "a": 1, "c": 3})
	if len(sorted) != 3 || sorted[0] != "a" || sorted[2] != "c" {
		t.Fatalf("unexpected SortedKeys: %v", sorted)
	}
}
