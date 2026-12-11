package kustomize_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/importer/kustomize"
	"github.com/magraef/kiln/internal/pkgmodel"
)

func TestKustomizeImportAndSafeUpdate(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "web-app")

	// Build a realistic base + overlay kustomization tree.
	writeFile(t, filepath.Join(srcRoot, "base", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - crd.yaml
  - deployment.yaml
  - service.yaml
`)
	writeFile(t, filepath.Join(srcRoot, "base", "crd.yaml"), `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.com
spec:
  group: example.com
  names:
    kind: Widget
    plural: widgets
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
`)
	writeFile(t, filepath.Join(srcRoot, "base", "deployment.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: web
          image: nginx:1.25
`)
	writeFile(t, filepath.Join(srcRoot, "base", "service.yaml"), `apiVersion: v1
kind: Service
metadata:
  name: web
spec:
  ports:
    - port: 80
`)
	writeFile(t, filepath.Join(srcRoot, "overlays", "prod", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../base
patches:
  - target:
      kind: Deployment
      name: web
    patch: |-
      - op: replace
        path: /spec/replicas
        value: 3
`)

	adapter := kustomize.New()
	overlayDir := filepath.Join(srcRoot, "overlays", "prod")

	res, err := adapter.Import(ctx, kustomize.Spec{
		Source:          overlayDir,
		OutputDir:       outDir,
		Namespace:       "apps",
		CreateNamespace: true,
	})
	if err != nil {
		t.Fatalf("kustomize import failed: %v", err)
	}
	if res.SourceType != importer.UpstreamTypeKustomize {
		t.Errorf("expected sourceType=%q, got %q", importer.UpstreamTypeKustomize, res.SourceType)
	}
	if res.ResourceCount != 4 {
		t.Errorf("expected 4 resources (CRD, Namespace, Deployment, Service), got %d", res.ResourceCount)
	}

	// Verify CRD placement, synthesized Namespace, and Kustomize patch applied.
	if _, err := os.Stat(filepath.Join(outDir, "resources", "crds", "widgets.example.com.yaml")); err != nil {
		t.Errorf("expected CRD in resources/crds/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "resources", "namespace-apps.yaml")); err != nil {
		t.Errorf("expected synthesized Namespace in resources/: %v", err)
	}
	depBytes, err := os.ReadFile(filepath.Join(outDir, "resources", "deployment-web.yaml"))
	if err != nil {
		t.Fatalf("reading deployment-web.yaml: %v", err)
	}
	if !strings.Contains(string(depBytes), "replicas: 3") || !strings.Contains(string(depBytes), "namespace: apps") {
		t.Errorf("expected patched replicas=3 and namespace=apps in deployment, got:\n%s", string(depBytes))
	}

	// Verify ImportLock integrity.
	lock, err := importer.LoadImportLock(outDir)
	if err != nil {
		t.Fatalf("loading import-lock.yaml: %v", err)
	}
	if lock.Upstream.Type != importer.UpstreamTypeKustomize {
		t.Errorf("expected upstream type %q, got %q", importer.UpstreamTypeKustomize, lock.Upstream.Type)
	}
	if err := importer.VerifyManagedTree(outDir, lock); err != nil {
		t.Errorf("freshly imported package failed VerifyManagedTree: %v", err)
	}

	// Add user-owned extra/ resource and custom Kptfile mutator.
	writeFile(t, filepath.Join(outDir, "extra", "configmap-custom.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: custom-user-cm
  namespace: apps
data:
  owner: platform
`)
	kf, err := pkgmodel.LoadKptfile(filepath.Join(outDir, pkgmodel.KptfileName))
	if err != nil {
		t.Fatalf("loading Kptfile: %v", err)
	}
	kf.Pipeline = &pkgmodel.Pipeline{
		Mutators: []pkgmodel.Function{{
			Name:  "user-labels",
			Image: "ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0",
			ConfigMap: map[string]string{
				"env": "prod",
			},
		}},
	}
	kfBytes, err := pkgmodel.MarshalKptfile(kf)
	if err != nil {
		t.Fatalf("marshaling Kptfile: %v", err)
	}
	writeFile(t, filepath.Join(outDir, pkgmodel.KptfileName), string(kfBytes))

	// Update upstream overlay: remove service.yaml and bump replicas to 5.
	writeFile(t, filepath.Join(srcRoot, "base", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - crd.yaml
  - deployment.yaml
`)
	writeFile(t, filepath.Join(srcRoot, "overlays", "prod", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../base
patches:
  - target:
      kind: Deployment
      name: web
    patch: |-
      - op: replace
        path: /spec/replicas
        value: 5
`)

	// Dry-run update must not modify disk.
	dryRes, err := adapter.Update(ctx, kustomize.UpdateSpec{
		PackageDir: outDir,
		IsDryRun:   true,
	})
	if err != nil {
		t.Fatalf("dry-run update failed: %v", err)
	}
	if !dryRes.IsDryRun || dryRes.ResourceCount != 3 {
		t.Errorf("expected dry-run with 3 resources, got dryRun=%v count=%d", dryRes.IsDryRun, dryRes.ResourceCount)
	}
	if _, err := os.Stat(filepath.Join(outDir, "resources", "service-web.yaml")); err != nil {
		t.Errorf("dry-run must not remove service-web.yaml on disk: %v", err)
	}

	// Real update cleans deleted Service, updates Deployment, preserves extra/ and user Kptfile mutator.
	updRes, err := adapter.Update(ctx, kustomize.UpdateSpec{
		PackageDir: outDir,
	})
	if err != nil {
		t.Fatalf("kustomize update failed: %v", err)
	}
	if updRes.ResourceCount != 3 {
		t.Errorf("expected 3 resources after update, got %d", updRes.ResourceCount)
	}
	if _, err := os.Stat(filepath.Join(outDir, "resources", "service-web.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected removed service-web.yaml to be cleaned on update, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "extra", "configmap-custom.yaml")); err != nil {
		t.Errorf("expected extra/configmap-custom.yaml preserved after update: %v", err)
	}
	depAfter, _ := os.ReadFile(filepath.Join(outDir, "resources", "deployment-web.yaml"))
	if !strings.Contains(string(depAfter), "replicas: 5") {
		t.Errorf("expected updated replicas=5, got:\n%s", string(depAfter))
	}
	kfAfter, err := pkgmodel.LoadKptfile(filepath.Join(outDir, pkgmodel.KptfileName))
	if err != nil {
		t.Fatalf("reloading Kptfile: %v", err)
	}
	if kfAfter.Pipeline == nil || len(kfAfter.Pipeline.Mutators) != 1 || kfAfter.Pipeline.Mutators[0].Name != "user-labels" {
		t.Errorf("expected user Kptfile mutator preserved, got %+v", kfAfter.Pipeline)
	}

	// Manual edit inside resources/ must block update unless --force is passed.
	writeFile(t, filepath.Join(outDir, "resources", "deployment-web.yaml"), string(depAfter)+"\n# tampered\n")
	if _, err := adapter.Update(ctx, kustomize.UpdateSpec{PackageDir: outDir}); !errors.Is(err, importer.ErrManagedTreeModified) {
		t.Fatalf("expected ErrManagedTreeModified after manual edit, got %v", err)
	}
	if _, err := adapter.Update(ctx, kustomize.UpdateSpec{PackageDir: outDir, IsForce: true}); err != nil {
		t.Fatalf("expected --force update to succeed, got %v", err)
	}
}

func TestKustomizeImportFromGitAndRefUpdate(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	repo, err := gogit.PlainInit(repoDir, false)
	if err != nil {
		t.Fatalf("git init: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}

	writeFile(t, filepath.Join(repoDir, "base", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - cm.yaml
`)
	writeFile(t, filepath.Join(repoDir, "base", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  version: v1
`)
	writeFile(t, filepath.Join(repoDir, "overlays", "prod", "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../base
`)
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	sig := &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()}
	hash1, err := wt.Commit("v1", &gogit.CommitOptions{Author: sig})
	if err != nil {
		t.Fatalf("commit v1: %v", err)
	}
	if _, err := repo.CreateTag("v1.0.0", hash1, nil); err != nil {
		t.Fatalf("tag v1.0.0: %v", err)
	}

	// Commit v2 on a second tag.
	writeFile(t, filepath.Join(repoDir, "base", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  version: v2
`)
	if _, err := wt.Add("."); err != nil {
		t.Fatalf("git add v2: %v", err)
	}
	hash2, err := wt.Commit("v2", &gogit.CommitOptions{Author: sig})
	if err != nil {
		t.Fatalf("commit v2: %v", err)
	}
	if _, err := repo.CreateTag("v2.0.0", hash2, nil); err != nil {
		t.Fatalf("tag v2.0.0: %v", err)
	}

	// Ensure default branch ref exists cleanly.
	_ = plumbing.NewHashReference(plumbing.HEAD, hash2)

	outDir := filepath.Join(t.TempDir(), "git-kustomize")
	adapter := kustomize.New()

	if _, err := adapter.Import(ctx, kustomize.Spec{
		Source:    "file://" + repoDir,
		Subpath:   "overlays/prod",
		Ref:       "v1.0.0",
		OutputDir: outDir,
	}); err != nil {
		t.Fatalf("git kustomize import v1.0.0 failed: %v", err)
	}

	cm1, err := os.ReadFile(filepath.Join(outDir, "resources", "configmap-settings.yaml"))
	if err != nil {
		t.Fatalf("reading configmap-settings.yaml: %v", err)
	}
	if !strings.Contains(string(cm1), "version: v1") {
		t.Fatalf("expected version: v1, got:\n%s", string(cm1))
	}

	if _, err := adapter.Update(ctx, kustomize.UpdateSpec{
		PackageDir: outDir,
		Ref:        "v2.0.0",
	}); err != nil {
		t.Fatalf("git kustomize update to v2.0.0 failed: %v", err)
	}

	cm2, err := os.ReadFile(filepath.Join(outDir, "resources", "configmap-settings.yaml"))
	if err != nil {
		t.Fatalf("reading updated configmap-settings.yaml: %v", err)
	}
	if !strings.Contains(string(cm2), "version: v2") {
		t.Fatalf("expected version: v2 after update, got:\n%s", string(cm2))
	}
	lock, err := importer.LoadImportLock(outDir)
	if err != nil {
		t.Fatalf("loading lock: %v", err)
	}
	if lock.Upstream.Ref != "v2.0.0" || lock.Upstream.Revision != hash2.String() {
		t.Errorf("expected ref=v2.0.0 revision=%s, got ref=%q revision=%q", hash2.String(), lock.Upstream.Ref, lock.Upstream.Revision)
	}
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
