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
