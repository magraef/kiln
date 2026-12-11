package git_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
)

func TestGitClient_PureGoResolveAndFetchBranchTagCommitSparse(t *testing.T) {
	t.Parallel()

	repoDir, c1, c2 := buildPureGoTestRepo(t)
	client := git.NewClient()
	workDir := t.TempDir()

	// 1. Branch resolution & sparse fetch
	commit, err := client.ResolveCommit(context.Background(), git.FetchOptions{
		URL:    repoDir,
		Branch: "main",
	})
	if err != nil {
		t.Fatalf("ResolveCommit(main): %v", err)
	}
	if commit != c2 {
		t.Fatalf("ResolveCommit(main) = %q, want %q", commit, c2)
	}

	res, err := client.Fetch(context.Background(), git.FetchOptions{
		URL:        repoDir,
		Branch:     "main",
		SparsePath: "packages/app-a",
		WorkDir:    workDir,
	})
	if err != nil {
		t.Fatalf("Fetch(main, sparse): %v", err)
	}
	if res.Revision != c2 {
		t.Errorf("revision = %q, want %q", res.Revision, c2)
	}

	// Verify temporary on-disk Git storage was deleted immediately
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir(workDir): %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected temporary git storage to be deleted, found %d entries", len(entries))
	}

	// Verify only packages/app-a was packed and loads via pkgmodel.LoadPackageFromFS
	fsys, err := oci.UnpackToFS(res.TarGz, 0)
	if err != nil {
		t.Fatalf("UnpackToFS: %v", err)
	}
	if _, err := fs.Stat(fsys, "packages/app-b/Kptfile"); err == nil {
		t.Errorf("expected packages/app-b to be excluded by sparsePath")
	}
	sub, err := fs.Sub(fsys, "packages/app-a")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	pkg, err := pkgmodel.LoadPackageFromFS(sub)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}
	if pkg.Kptfile.Metadata.Name != "app-a" || len(pkg.Resources) != 1 {
		t.Errorf("unexpected package loaded: name=%q resources=%d", pkg.Kptfile.Metadata.Name, len(pkg.Resources))
	}

	// 2. Annotated tag resolution & fetch (v1.0.0 points to commit c1)
	tagCommit, err := client.ResolveCommit(context.Background(), git.FetchOptions{
		URL: repoDir,
		Tag: "v1.0.0",
	})
	if err != nil {
		t.Fatalf("ResolveCommit(tag v1.0.0): %v", err)
	}
	if tagCommit != c1 {
		t.Errorf("ResolveCommit(v1.0.0) = %q, want %q", tagCommit, c1)
	}

	tagRes, err := client.Fetch(context.Background(), git.FetchOptions{
		URL:     repoDir,
		Tag:     "v1.0.0",
		WorkDir: workDir,
	})
	if err != nil {
		t.Fatalf("Fetch(tag v1.0.0): %v", err)
	}
	if tagRes.Revision != c1 {
		t.Errorf("tag fetch revision = %q, want %q", tagRes.Revision, c1)
	}

	// 3. Exact commit SHA fetch
	shaRes, err := client.Fetch(context.Background(), git.FetchOptions{
		URL:     repoDir,
		Commit:  c1,
		WorkDir: workDir,
	})
	if err != nil {
		t.Fatalf("Fetch(commit %s): %v", c1, err)
	}
	if shaRes.Revision != c1 {
		t.Errorf("commit fetch revision = %q, want %q", shaRes.Revision, c1)
	}
	if shaRes.Digest != tagRes.Digest {
		t.Errorf("expected deterministic archive digest for same commit, got %s vs %s", shaRes.Digest, tagRes.Digest)
	}

	// 4. Bounded archive size enforcement
	_, err = client.Fetch(context.Background(), git.FetchOptions{
		URL:             repoDir,
		Branch:          "main",
		WorkDir:         workDir,
		MaxArchiveBytes: 16,
	})
	if !errors.Is(err, oci.ErrArchiveTooLarge) {
		t.Fatalf("expected oci.ErrArchiveTooLarge, got %v", err)
	}
}

func TestGitClient_SSHAuthRequiresKnownHosts(t *testing.T) {
	t.Parallel()

	client := git.NewClient()
	_, err := client.ResolveCommit(context.Background(), git.FetchOptions{
		URL:           "ssh://git@example.com/org/repo.git",
		SSHPrivateKey: []byte("not-a-valid-key"),
	})
	if err == nil || !strings.Contains(err.Error(), "parsing ssh private key") {
		t.Fatalf("expected ssh key parse error, got %v", err)
	}
}

func buildPureGoTestRepo(t *testing.T) (repoDir, firstCommit, secondCommit string) {
	t.Helper()

	repoDir = t.TempDir()
	repo, err := gogit.PlainInitWithOptions(repoDir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{
			DefaultBranch: plumbing.NewBranchReferenceName("main"),
		},
	})
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}

	sig := &object.Signature{
		Name:  "Kiln Test",
		Email: "test@kiln.dev",
		When:  time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
	}

	writeText(t, filepath.Join(repoDir, "packages", "app-a", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: app-a\n")
	writeText(t, filepath.Join(repoDir, "packages", "app-a", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-a\ndata:\n  v: v1\n")
	writeText(t, filepath.Join(repoDir, "packages", "app-b", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: app-b\n")

	if _, err := wt.Add("."); err != nil {
		t.Fatalf("wt.Add #1: %v", err)
	}
	h1, err := wt.Commit("initial packages", &gogit.CommitOptions{Author: sig, Committer: sig})
	if err != nil {
		t.Fatalf("wt.Commit #1: %v", err)
	}
	if _, err := repo.CreateTag("v1.0.0", h1, &gogit.CreateTagOptions{
		Tagger:  sig,
		Message: "release v1.0.0",
	}); err != nil {
		t.Fatalf("CreateTag v1.0.0: %v", err)
	}

	// Second commit updates app-a ConfigMap
	writeText(t, filepath.Join(repoDir, "packages", "app-a", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-a\ndata:\n  v: v2\n")
	if _, err := wt.Add("packages/app-a/cm.yaml"); err != nil {
		t.Fatalf("wt.Add #2: %v", err)
	}
	h2, err := wt.Commit("update app-a to v2", &gogit.CommitOptions{Author: sig, Committer: sig})
	if err != nil {
		t.Fatalf("wt.Commit #2: %v", err)
	}

	return repoDir, h1.String(), h2.String()
}

func writeText(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}
