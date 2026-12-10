package oci_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/oci"
)

func TestPackDir_DeterministicAndSkipsGit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: demo\n")
	writeFile(t, filepath.Join(dir, "resources", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c1\n")
	writeFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(dir, ".DS_Store"), "junk")

	b1, d1, err := oci.PackDir(dir)
	if err != nil {
		t.Fatalf("PackDir #1: %v", err)
	}
	b2, d2, err := oci.PackDir(dir)
	if err != nil {
		t.Fatalf("PackDir #2: %v", err)
	}
	if d1 != d2 || !bytes.Equal(b1, b2) {
		t.Fatalf("PackDir not deterministic: %s vs %s", d1, d2)
	}

	fsys, err := oci.UnpackToFS(b1, 0)
	if err != nil {
		t.Fatalf("UnpackToFS: %v", err)
	}
	pkg, err := pkgmodel.LoadPackageFromFS(fsys)
	if err != nil {
		t.Fatalf("LoadPackageFromFS: %v", err)
	}
	if pkg.Kptfile.Metadata.Name != "demo" {
		t.Errorf("package name = %q, want demo", pkg.Kptfile.Metadata.Name)
	}
	if len(pkg.Resources) != 1 {
		t.Errorf("resources len = %d, want 1", len(pkg.Resources))
	}
}

func TestUnpackToFS_RejectsPathTraversalAndOversize(t *testing.T) {
	t.Parallel()

	t.Run("path traversal", func(t *testing.T) {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		data := []byte("evil")
		_ = tw.WriteHeader(&tar.Header{Name: "../escape.yaml", Size: int64(len(data)), Mode: 0o644})
		_, _ = tw.Write(data)
		_ = tw.Close()
		_ = gw.Close()

		if _, err := oci.UnpackToFS(buf.Bytes(), 0); !errors.Is(err, oci.ErrInvalidArchivePath) {
			t.Fatalf("expected ErrInvalidArchivePath, got %v", err)
		}
	})

	t.Run("oversize", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "big.yaml"), strings.Repeat("a", 4096))
		tarGz, _, err := oci.PackDir(dir)
		if err != nil {
			t.Fatalf("PackDir: %v", err)
		}
		if _, err := oci.UnpackToFS(tarGz, 512); !errors.Is(err, oci.ErrArchiveTooLarge) {
			t.Fatalf("expected ErrArchiveTooLarge, got %v", err)
		}
	})
}

func TestClient_PushResolvePullRoundTrip(t *testing.T) {
	t.Parallel()

	srv := newMemoryOCIRegistry(t)
	defer srv.Close()

	pkgDir := t.TempDir()
	writeFile(t, filepath.Join(pkgDir, "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: argo\n")
	writeFile(t, filepath.Join(pkgDir, "resources", "ns.yaml"), "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: argo\n")

	host := strings.TrimPrefix(srv.URL, "http://")
	ref := fmt.Sprintf("oci://%s/org/packages/argo:v1.0.0", host)

	client := oci.NewClient(oci.ClientOptions{
		PlainHTTP:  true,
		HTTPClient: srv.Client(),
	})

	res1, err := client.Push(context.Background(), pkgDir, ref, oci.PushOptions{
		PackageName: "argo",
		Revision:    "abc1234",
	})
	if err != nil {
		t.Fatalf("Push #1: %v", err)
	}
	res2, err := client.Push(context.Background(), pkgDir, ref, oci.PushOptions{
		PackageName: "argo",
		Revision:    "abc1234",
	})
	if err != nil {
		t.Fatalf("Push #2: %v", err)
	}
	if res1.Digest != res2.Digest {
		t.Fatalf("expected reproducible manifest digest, got %s vs %s", res1.Digest, res2.Digest)
	}

	resolved, err := client.ResolveDigest(context.Background(), ref)
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if resolved != res1.Digest {
		t.Fatalf("ResolveDigest = %s, want %s", resolved, res1.Digest)
	}

	pulled, err := client.Pull(context.Background(), fmt.Sprintf("oci://%s", res1.Reference))
	if err != nil {
		t.Fatalf("Pull by digest: %v", err)
	}
	if pulled.Digest != res1.Digest {
		t.Errorf("pulled digest = %s, want %s", pulled.Digest, res1.Digest)
	}
	if pulled.Revision != "abc1234" {
		t.Errorf("pulled revision = %q, want abc1234", pulled.Revision)
	}

	outDir := filepath.Join(t.TempDir(), "unpacked")
	if err := oci.UnpackToDir(pulled.TarGz, outDir, 0); err != nil {
		t.Fatalf("UnpackToDir: %v", err)
	}
	pkg, err := pkgmodel.LoadPackage(outDir)
	if err != nil {
		t.Fatalf("LoadPackage(unpacked): %v", err)
	}
	if pkg.Kptfile.Metadata.Name != "argo" || len(pkg.Resources) != 1 {
		t.Fatalf("unexpected unpacked package: name=%q resources=%d", pkg.Kptfile.Metadata.Name, len(pkg.Resources))
	}
}

func TestClient_ListTagsAndResolveSemver(t *testing.T) {
	t.Parallel()

	srv := newMemoryOCIRegistry(t)
	defer srv.Close()

	pkgDir := t.TempDir()
	writeFile(t, filepath.Join(pkgDir, "Kptfile"), "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: argo\n")
	writeFile(t, filepath.Join(pkgDir, "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")

	host := strings.TrimPrefix(srv.URL, "http://")
	repoURL := fmt.Sprintf("oci://%s/org/packages/argo", host)
	client := oci.NewClient(oci.ClientOptions{
		PlainHTTP:  true,
		HTTPClient: srv.Client(),
	})

	for _, tag := range []string{"v1.0.0", "v1.2.3", "v1.10.0", "v2.0.0", "latest", "sha-abc123"} {
		if _, err := client.Push(context.Background(), pkgDir, repoURL+":"+tag, oci.PushOptions{PackageName: "argo"}); err != nil {
			t.Fatalf("Push(%s): %v", tag, err)
		}
	}

	tags, err := client.ListTags(context.Background(), repoURL)
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}
	if len(tags) != 6 {
		t.Fatalf("ListTags len = %d, want 6: %v", len(tags), tags)
	}

	got, err := client.ResolveSemverTag(context.Background(), repoURL, "^1.0.0")
	if err != nil {
		t.Fatalf("ResolveSemverTag(^1.0.0): %v", err)
	}
	if got != "v1.10.0" {
		t.Errorf("ResolveSemverTag(^1.0.0) = %q, want v1.10.0", got)
	}

	got2, err := client.ResolveSemverTag(context.Background(), repoURL, ">=1.0.0 <1.5.0")
	if err != nil {
		t.Fatalf("ResolveSemverTag(>=1.0.0 <1.5.0): %v", err)
	}
	if got2 != "v1.2.3" {
		t.Errorf("ResolveSemverTag(>=1.0.0 <1.5.0) = %q, want v1.2.3", got2)
	}

	if _, err := client.ResolveSemverTag(context.Background(), repoURL, "^3.0.0"); !errors.Is(err, oci.ErrNoMatchingSemverTag) {
		t.Fatalf("expected ErrNoMatchingSemverTag for ^3.0.0, got %v", err)
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

// newMemoryOCIRegistry serves a minimal OCI Distribution Spec v2 registry over httptest.Server.
func newMemoryOCIRegistry(t *testing.T) *httptest.Server {
	t.Helper()

	type storedManifest struct {
		mediaType string
		data      []byte
		digest    string
	}

	var (
		mu        sync.Mutex
		blobs     = make(map[string][]byte)
		uploads   = make(map[string][]byte)
		manifests = make(map[string]storedManifest) // key: repo + ":" + refOrDigest
		repoTags  = make(map[string]map[string]bool)
		uploadSeq int
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/v2/" || p == "/v2" {
			w.WriteHeader(http.StatusOK)
			return
		}
		trimmed := strings.TrimPrefix(p, "/v2/")

		// Tag list: GET /v2/<repo>/tags/list
		if strings.HasSuffix(trimmed, "/tags/list") && r.Method == http.MethodGet {
			repo := strings.TrimSuffix(trimmed, "/tags/list")
			mu.Lock()
			tagSet := repoTags[repo]
			tags := make([]string, 0, len(tagSet))
			for tag := range tagSet {
				tags = append(tags, tag)
			}
			mu.Unlock()
			sort.Strings(tags)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": repo,
				"tags": tags,
			})
			return
		}

		// Blob upload start: POST /v2/<repo>/blobs/uploads/
		if strings.HasSuffix(trimmed, "/blobs/uploads/") && r.Method == http.MethodPost {
			mu.Lock()
			uploadSeq++
			id := fmt.Sprintf("u-%d", uploadSeq)
			uploads[id] = nil
			mu.Unlock()
			w.Header().Set("Location", r.URL.Path+id)
			w.WriteHeader(http.StatusAccepted)
			return
		}

		// Blob upload finalize/patch: PUT/PATCH /v2/<repo>/blobs/uploads/<id>
		if idx := strings.Index(trimmed, "/blobs/uploads/"); idx > 0 {
			id := trimmed[idx+len("/blobs/uploads/"):]
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads[id] = append(uploads[id], body...)
			if r.Method == http.MethodPut {
				dgst := r.URL.Query().Get("digest")
				blobs[dgst] = uploads[id]
				delete(uploads, id)
				mu.Unlock()
				w.Header().Set("Docker-Content-Digest", dgst)
				w.WriteHeader(http.StatusCreated)
				return
			}
			mu.Unlock()
			w.Header().Set("Location", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
			return
		}

		// Blob GET/HEAD: /v2/<repo>/blobs/<digest>
		if idx := strings.Index(trimmed, "/blobs/"); idx > 0 {
			dgst := trimmed[idx+len("/blobs/"):]
			mu.Lock()
			data, ok := blobs[dgst]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Docker-Content-Digest", dgst)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}

		// Manifest PUT/GET/HEAD: /v2/<repo>/manifests/<ref>
		if idx := strings.Index(trimmed, "/manifests/"); idx > 0 {
			repo := trimmed[:idx]
			ref := trimmed[idx+len("/manifests/"):]
			switch r.Method {
			case http.MethodPut:
				body, _ := io.ReadAll(r.Body)
				sum := sha256.Sum256(body)
				dgst := "sha256:" + hex.EncodeToString(sum[:])
				ct := r.Header.Get("Content-Type")
				if ct == "" {
					ct = "application/vnd.oci.image.manifest.v1+json"
				}
				entry := storedManifest{mediaType: ct, data: body, digest: dgst}
				mu.Lock()
				manifests[repo+":"+ref] = entry
				manifests[repo+":"+dgst] = entry
				if !strings.HasPrefix(ref, "sha256:") {
					if repoTags[repo] == nil {
						repoTags[repo] = make(map[string]bool)
					}
					repoTags[repo][ref] = true
				}
				mu.Unlock()
				w.Header().Set("Docker-Content-Digest", dgst)
				w.WriteHeader(http.StatusCreated)
				return
			case http.MethodHead, http.MethodGet:
				mu.Lock()
				entry, ok := manifests[repo+":"+ref]
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", entry.mediaType)
				w.Header().Set("Docker-Content-Digest", entry.digest)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(entry.data)))
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write(entry.data)
				}
				return
			}
		}

		w.WriteHeader(http.StatusNotFound)
	})

	return httptest.NewServer(handler)
}
