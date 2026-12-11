package yaml_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/magraef/kiln/internal/importer"
	yamlimporter "github.com/magraef/kiln/internal/importer/yaml"
)

func TestYAMLImportMultiDocDirHTTPAndUpdate(t *testing.T) {
	ctx := context.Background()
	manifestDir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "plain-app")

	// Multi-doc file + nested subdirectory file.
	writeFile(t, filepath.Join(manifestDir, "bundle.yaml"), `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gadgets.example.com
spec:
  group: example.com
  names:
    kind: Gadget
    plural: gadgets
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  replicas: 2
`)
	writeFile(t, filepath.Join(manifestDir, "nested", "service.yaml"), `apiVersion: v1
kind: Service
metadata:
  name: api
spec:
  ports:
    - port: 8080
`)

	remoteVersion := "v1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: remote-cfg\ndata:\n  release: " + remoteVersion + "\n"))
	}))
	defer srv.Close()

	adapter := yamlimporter.New(yamlimporter.WithHTTPClient(srv.Client()))
	res, err := adapter.Import(ctx, yamlimporter.Spec{
		Sources:         []string{manifestDir, srv.URL + "/install.yaml"},
		OutputDir:       outDir,
		Namespace:       "demo",
		CreateNamespace: true,
		Recursive:       true,
	})
	if err != nil {
		t.Fatalf("yaml import failed: %v", err)
	}
	if res.SourceType != importer.UpstreamTypeYAML {
		t.Errorf("expected sourceType=%q, got %q", importer.UpstreamTypeYAML, res.SourceType)
	}
	if res.ResourceCount != 5 {
		t.Errorf("expected 5 resources (CRD, Namespace, Deployment, Service, ConfigMap), got %d", res.ResourceCount)
	}

	// Verify CRD stayed cluster-scoped (no namespace) while Deployment got namespace=demo.
	crdBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "crds", "gadgets.example.com.yaml"))
	if err != nil {
		t.Fatalf("expected CRD in resources/crds/: %v", err)
	}
	if strings.Contains(string(crdBytes), "namespace: demo") {
		t.Errorf("CRD must remain cluster-scoped, got:\n%s", string(crdBytes))
	}
	depBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "deployment-api.yaml"))
	if err != nil {
		t.Fatalf("reading deployment-api.yaml: %v", err)
	}
	if !strings.Contains(string(depBytes), "namespace: demo") {
		t.Errorf("expected namespace: demo on Deployment, got:\n%s", string(depBytes))
	}

	// Preserve user extra/ file during update.
	writeFile(t, filepath.Join(outDir, "extra", "networkpolicy.yaml"), `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-internal
  namespace: demo
spec:
  podSelector: {}
`)

	// Update remote HTTP source and remove nested/service.yaml upstream.
	remoteVersion = "v2"
	if err := os.Remove(filepath.Join(manifestDir, "nested", "service.yaml")); err != nil {
		t.Fatalf("removing upstream service.yaml: %v", err)
	}

	// Dry-run does not modify disk.
	dryRes, err := adapter.Update(ctx, yamlimporter.UpdateSpec{
		PackageDir: outDir,
		IsDryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run update failed: %v", err)
	}
	if !dryRes.IsDryRun || dryRes.ResourceCount != 4 {
		t.Errorf("expected dry-run with 4 resources, got dryRun=%v count=%d", dryRes.IsDryRun, dryRes.ResourceCount)
	}
	if _, err := os.Stat(filepath.Join(outDir, "resources", "service-api.yaml")); err != nil {
		t.Errorf("dry-run must not delete service-api.yaml on disk: %v", err)
	}

	// Real update reflects remote v2, deletes removed Service, preserves extra/.
	if _, err := adapter.Update(ctx, yamlimporter.UpdateSpec{PackageDir: outDir}); err != nil {
		t.Fatalf("yaml update failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "resources", "service-api.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected removed service-api.yaml cleaned on update, stat err=%v", err)
	}
	cmBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "configmap-remote-cfg.yaml"))
	if err != nil {
		t.Fatalf("reading configmap-remote-cfg.yaml: %v", err)
	}
	if !strings.Contains(string(cmBytes), "release: v2") {
		t.Errorf("expected release: v2 after update, got:\n%s", string(cmBytes))
	}
	if _, err := os.Stat(filepath.Join(outDir, "extra", "networkpolicy.yaml")); err != nil {
		t.Errorf("expected extra/networkpolicy.yaml preserved: %v", err)
	}

	// Tampering with managed resources blocks update without --force.
	writeFile(t, filepath.Join(outDir, "resources", "configmap-remote-cfg.yaml"), string(cmBytes)+"\n# local hack\n")
	if _, err := adapter.Update(ctx, yamlimporter.UpdateSpec{PackageDir: outDir}); !errors.Is(err, importer.ErrManagedTreeModified) {
		t.Fatalf("expected ErrManagedTreeModified, got %v", err)
	}
	if _, err := adapter.Update(ctx, yamlimporter.UpdateSpec{PackageDir: outDir, IsForce: true}); err != nil {
		t.Fatalf("expected --force update to succeed, got %v", err)
	}
}

func TestYAMLImportNonRecursiveAndGitSource(t *testing.T) {
	ctx := context.Background()

	t.Run("non-recursive directory ignores nested files", func(t *testing.T) {
		srcDir := t.TempDir()
		outDir := filepath.Join(t.TempDir(), "flat-pkg")
		writeFile(t, filepath.Join(srcDir, "top.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: top
data:
  k: v
`)
		writeFile(t, filepath.Join(srcDir, "sub", "deep.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: deep
data:
  k: v
`)

		res, err := yamlimporter.New().Import(ctx, yamlimporter.Spec{
			Sources:   []string{srcDir},
			OutputDir: outDir,
			Recursive: false,
		})
		if err != nil {
			t.Fatalf("non-recursive yaml import failed: %v", err)
		}
		if res.ResourceCount != 1 {
			t.Errorf("expected only 1 top-level resource, got %d", res.ResourceCount)
		}
	})

	t.Run("git repo subpath import and tag update", func(t *testing.T) {
		repoDir := t.TempDir()
		repo, err := gogit.PlainInit(repoDir, false)
		if err != nil {
			t.Fatalf("git init: %v", err)
		}
		wt, err := repo.Worktree()
		if err != nil {
			t.Fatalf("worktree: %v", err)
		}

		writeFile(t, filepath.Join(repoDir, "manifests", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: git-cm
data:
  rev: first
`)
		if _, err := wt.Add("."); err != nil {
			t.Fatalf("git add: %v", err)
		}
		sig := &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()}
		h1, err := wt.Commit("first", &gogit.CommitOptions{Author: sig})
		if err != nil {
			t.Fatalf("commit 1: %v", err)
		}
		if _, err := repo.CreateTag("r1", h1, nil); err != nil {
			t.Fatalf("tag r1: %v", err)
		}

		writeFile(t, filepath.Join(repoDir, "manifests", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: git-cm
data:
  rev: second
`)
		if _, err := wt.Add("."); err != nil {
			t.Fatalf("git add 2: %v", err)
		}
		h2, err := wt.Commit("second", &gogit.CommitOptions{Author: sig})
		if err != nil {
			t.Fatalf("commit 2: %v", err)
		}
		if _, err := repo.CreateTag("r2", h2, nil); err != nil {
			t.Fatalf("tag r2: %v", err)
		}

		outDir := filepath.Join(t.TempDir(), "git-yaml")
		adapter := yamlimporter.New()
		if _, err := adapter.Import(ctx, yamlimporter.Spec{
			Repo:      "file://" + repoDir,
			Ref:       "r1",
			Subpath:   "manifests",
			OutputDir: outDir,
			Recursive: true,
		}); err != nil {
			t.Fatalf("git yaml import failed: %v", err)
		}

		if _, err := adapter.Update(ctx, yamlimporter.UpdateSpec{
			PackageDir: outDir,
			Ref:        "r2",
		}); err != nil {
			t.Fatalf("git yaml update failed: %v", err)
		}

		cmBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "configmap-git-cm.yaml"))
		if err != nil {
			t.Fatalf("reading configmap-git-cm.yaml: %v", err)
		}
		if !strings.Contains(string(cmBytes), "rev: second") {
			t.Errorf("expected rev: second after git tag update, got:\n%s", string(cmBytes))
		}
	})
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}
