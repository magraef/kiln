package git_test

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
)

func TestGitClient_ResolveAndSparseFetch(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	repoDir := t.TempDir()
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.email", "test@kiln.dev")
	runGitCmd(t, repoDir, "config", "user.name", "Kiln Test")

	writeText(t, filepath.Join(repoDir, "packages", "app-a", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: app-a\n")
	writeText(t, filepath.Join(repoDir, "packages", "app-a", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-a\n")
	writeText(t, filepath.Join(repoDir, "packages", "app-b", "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: app-b\n")

	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "initial packages")

	client := git.NewClient()
	workDir := t.TempDir()

	commit, err := client.ResolveCommit(context.Background(), git.FetchOptions{
		URL:    repoDir,
		Branch: "main",
	})
	if err != nil {
		t.Fatalf("ResolveCommit: %v", err)
	}
	if len(commit) < 7 {
		t.Fatalf("unexpected commit sha %q", commit)
	}

	res, err := client.Fetch(context.Background(), git.FetchOptions{
		URL:        repoDir,
		Branch:     "main",
		SparsePath: "packages/app-a",
		WorkDir:    workDir,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Revision != commit {
		t.Errorf("revision = %q, want %q", res.Revision, commit)
	}

	// Verify temporary checkout directory was cleaned up immediately
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir(workDir): %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected temporary checkout worktree to be deleted, found %d entries", len(entries))
	}

	// Verify only packages/app-a was fetched and loads via pkgmodel.LoadPackageFromFS
	fsys, err := oci.UnpackToFS(res.TarGz, 0)
	if err != nil {
		t.Fatalf("UnpackToFS: %v", err)
	}
	if _, err := fs.Stat(fsys, "packages/app-b/Kptfile"); err == nil {
		t.Errorf("expected packages/app-b to be excluded by sparse checkout")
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
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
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
