package source_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/source/oci"
)

func TestArtifactStore_PutGetAndLRUEviction(t *testing.T) {
	t.Parallel()

	store, err := source.NewArtifactStore(t.TempDir(), 20)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}

	if err := store.Put("sha256:aaa", bytes.Repeat([]byte("a"), 10)); err != nil {
		t.Fatalf("Put aaa: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := store.Put("sha256:bbb", bytes.Repeat([]byte("b"), 10)); err != nil {
		t.Fatalf("Put bbb: %v", err)
	}
	// Touch aaa so bbb becomes LRU victim
	time.Sleep(2 * time.Millisecond)
	if _, err := store.Get("sha256:aaa"); err != nil {
		t.Fatalf("Get aaa: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := store.Put("sha256:ccc", bytes.Repeat([]byte("c"), 10)); err != nil {
		t.Fatalf("Put ccc: %v", err)
	}

	if !store.Has("sha256:aaa") || !store.Has("sha256:ccc") {
		t.Fatalf("expected aaa and ccc to remain cached")
	}
	if store.Has("sha256:bbb") {
		t.Fatalf("expected bbb to be evicted by LRU")
	}
	if _, err := store.Get("sha256:bbb"); !errors.Is(err, source.ErrArtifactNotFound) {
		t.Fatalf("expected ErrArtifactNotFound for evicted entry, got %v", err)
	}
}

func TestArtifactStore_OpenSubFS(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	for rel, content := range map[string]string{
		"pkg-a/Kptfile":        "apiVersion: kpt.dev/v1\nkind: Kptfile\n",
		"pkg-a/resources.yaml": "apiVersion: v1\nkind: ConfigMap\n",
		"pkg-b/Kptfile":        "apiVersion: kpt.dev/v1\nkind: Kptfile\n",
		"unrelated.txt":        "ignore-me",
	} {
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	archive, _, err := oci.PackDir(srcDir)
	if err != nil {
		t.Fatalf("PackDir: %v", err)
	}

	store, err := source.NewArtifactStore(t.TempDir(), 1024*1024)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}
	if err := store.Put("sha256:subtest", archive); err != nil {
		t.Fatalf("Put: %v", err)
	}

	subFS, err := store.OpenSubFS("sha256:subtest", "./pkg-a")
	if err != nil {
		t.Fatalf("OpenSubFS: %v", err)
	}
	if _, err := fs.ReadFile(subFS, "Kptfile"); err != nil {
		t.Fatalf("expected Kptfile in subFS: %v", err)
	}
	if _, err := fs.ReadFile(subFS, "resources.yaml"); err != nil {
		t.Fatalf("expected resources.yaml in subFS: %v", err)
	}
	if _, err := fs.ReadFile(subFS, "pkg-b/Kptfile"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected unrelated pkg-b to be excluded, got err=%v", err)
	}
	if _, err := fs.ReadFile(subFS, "unrelated.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected unrelated.txt to be excluded, got err=%v", err)
	}

	if _, err := store.OpenSubFS("sha256:subtest", "../escape"); !errors.Is(err, oci.ErrInvalidArchivePath) {
		t.Fatalf("expected ErrInvalidArchivePath for traversal subpath, got %v", err)
	}
}

func TestArtifactStore_SubpathDigest(t *testing.T) {
	t.Parallel()

	pack := func(files map[string]string) []byte {
		t.Helper()
		dir := t.TempDir()
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}
		archive, _, err := oci.PackDir(dir)
		if err != nil {
			t.Fatalf("PackDir: %v", err)
		}
		return archive
	}

	rev1 := pack(map[string]string{
		"packages/pkg-a/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-a\n",
		"packages/pkg-a/cm.yaml": "data:\n  v: v1\n",
		"packages/pkg-b/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-b\n",
		"packages/pkg-b/cm.yaml": "data:\n  v: stable\n",
	})
	rev2 := pack(map[string]string{
		"packages/pkg-a/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-a\n",
		"packages/pkg-a/cm.yaml": "data:\n  v: v2\n",
		"packages/pkg-b/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-b\n",
		"packages/pkg-b/cm.yaml": "data:\n  v: stable\n",
	})

	store, err := source.NewArtifactStore(t.TempDir(), 4*1024*1024)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}
	if err := store.Put("sha256:rev1", rev1); err != nil {
		t.Fatalf("Put rev1: %v", err)
	}
	if err := store.Put("sha256:rev2", rev2); err != nil {
		t.Fatalf("Put rev2: %v", err)
	}

	bRev1, err := store.SubpathDigest("sha256:rev1", "./packages/pkg-b")
	if err != nil {
		t.Fatalf("SubpathDigest rev1 pkg-b: %v", err)
	}
	bRev2, err := store.SubpathDigest("sha256:rev2", "packages/pkg-b")
	if err != nil {
		t.Fatalf("SubpathDigest rev2 pkg-b: %v", err)
	}
	if bRev1 != bRev2 {
		t.Fatalf("expected identical subpath digest for unchanged pkg-b across revisions: rev1=%s rev2=%s", bRev1, bRev2)
	}

	// Memoized lookup with alternate normalized path spelling returns identical digest.
	bRev1Again, err := store.SubpathDigest("sha256:rev1", "packages/pkg-b/")
	if err != nil {
		t.Fatalf("SubpathDigest cached pkg-b: %v", err)
	}
	if bRev1Again != bRev1 {
		t.Fatalf("memoized digest mismatch: got %s want %s", bRev1Again, bRev1)
	}

	aRev1, err := store.SubpathDigest("sha256:rev1", "packages/pkg-a")
	if err != nil {
		t.Fatalf("SubpathDigest rev1 pkg-a: %v", err)
	}
	aRev2, err := store.SubpathDigest("sha256:rev2", "packages/pkg-a")
	if err != nil {
		t.Fatalf("SubpathDigest rev2 pkg-a: %v", err)
	}
	if aRev1 == aRev2 {
		t.Fatalf("expected different subpath digest for modified pkg-a, both were %s", aRev1)
	}

	if _, err := store.SubpathDigest("sha256:rev1", "../escape"); !errors.Is(err, oci.ErrInvalidArchivePath) {
		t.Fatalf("expected ErrInvalidArchivePath for traversal subpath, got %v", err)
	}
	if _, err := store.SubpathDigest("sha256:missing", "packages/pkg-a"); !errors.Is(err, source.ErrArtifactNotFound) {
		t.Fatalf("expected ErrArtifactNotFound for missing artifact, got %v", err)
	}
}
